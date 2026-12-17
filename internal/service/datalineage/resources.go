package datalineage

import (
	"context"
	"fmt"
	"sort"
	"strings"

	lpb "cloud.google.com/go/datacatalog/lineage/apiv1/lineagepb"
	longrunningpb "cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// ---- processes ----

// checkProcess checks a process's settable fields; sent and parent are its
// projects/{p}/locations/{l}, as the caller named it and by number.
func checkProcess(p *lpb.Process, sent, parent string) error {
	if err := checkDisplayName(p.GetDisplayName()); err != nil {
		return err
	}
	if len(p.GetAttributes()) > maxAttributes {
		return apierror.InvalidArgument("a process has at most %d attributes, not %d", maxAttributes, len(p.GetAttributes()))
	}
	return checkOrigin(p.GetOrigin(), sent, parent)
}

// checkOrigin checks a non-CUSTOM origin's name: "the project and location
// parts of the resource name must match the project and location of the
// lineage resource being created" (by the project's ID or number).
func checkOrigin(o *lpb.Origin, sent, parent string) error {
	switch o.GetSourceType() {
	case lpb.Origin_SOURCE_TYPE_UNSPECIFIED, lpb.Origin_CUSTOM:
		return nil
	}
	if _, ok := lpb.Origin_SourceType_name[int32(o.GetSourceType())]; !ok {
		return apierror.InvalidArgument("origin.source_type %d is not a SourceType", o.GetSourceType())
	}
	name := o.GetName()
	for _, p := range []string{sent, parent} {
		if name == p || strings.HasPrefix(name, p+"/") {
			return nil
		}
	}
	return apierror.InvalidArgument("origin.name %q must be a resource of %s, the process's project and location", name, sent)
}

// remember records the resource a request ID made; the caller holds mu.
func (s *Server) remember(method, requestID, name string) {
	if requestID != "" {
		s.requests[method+"/"+requestID] = name
	}
}

// replay is the resource a request ID already made, if any; the caller
// holds mu.
func (s *Server) replay(method, requestID string) string {
	if requestID == "" {
		return ""
	}
	return s.requests[method+"/"+requestID]
}

// nameChild checks or assigns a new child's name: a given name must be
// {parent}/{collection}/{id} (parent as sent, or with the project's
// number), with a valid ID, and must not exist; an empty one is assigned.
// The name is given the project's number. The caller holds mu.
func nameChild(name *string, sent, parent, collection, kind string, exists func(string) bool) error {
	if *name == "" {
		*name = parent + "/" + collection + "/" + newID()
		return nil
	}
	id, ok := strings.CutPrefix(*name, sent+"/"+collection+"/")
	if !ok {
		if id, ok = strings.CutPrefix(*name, parent+"/"+collection+"/"); !ok {
			return apierror.InvalidArgument("%s name %q must be %s/%s/{%s}", kind, *name, sent, collection, kind)
		}
	}
	if err := checkID(kind, id); err != nil {
		return err
	}
	*name = parent + "/" + collection + "/" + id
	if exists(*name) {
		return apierror.AlreadyExists("%s %s already exists", strings.ToUpper(kind[:1])+kind[1:], *name)
	}
	return nil
}

func (s *Server) CreateProcess(_ context.Context, req *lpb.CreateProcessRequest) (*lpb.Process, error) {
	parent, _, err := s.checkParent("parent", req.GetParent())
	if err != nil {
		return nil, err
	}
	if req.GetProcess() == nil {
		return nil, apierror.InvalidArgument("process is required")
	}
	if err := checkRequestID(req.GetRequestId()); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if n := s.replay("CreateProcess", req.GetRequestId()); n != "" {
		if p, ok := s.processes[n]; ok {
			return clone(p.P), nil
		}
	}
	p := clone(req.GetProcess())
	if err := nameChild(&p.Name, req.GetParent(), parent, "processes", "process", func(n string) bool { _, ok := s.processes[n]; return ok }); err != nil {
		return nil, err
	}
	if err := checkProcess(p, req.GetParent(), parent); err != nil {
		return nil, err
	}
	s.seq++
	s.processes[p.GetName()] = &process{P: p, Seq: s.seq}
	s.remember("CreateProcess", req.GetRequestId(), p.GetName())
	if err := s.save(); err != nil {
		return nil, apierror.Wrap(err)
	}
	return clone(p), nil
}

func (s *Server) GetProcess(_ context.Context, req *lpb.GetProcessRequest) (*lpb.Process, error) {
	name, err := s.checkName(processRE, "process", req.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.processes[name]
	if !ok {
		return nil, apierror.NotFound("Process %s not found", req.GetName())
	}
	return clone(p.P), nil
}

func (s *Server) ListProcesses(_ context.Context, req *lpb.ListProcessesRequest) (*lpb.ListProcessesResponse, error) {
	parent, _, err := s.checkParent("parent", req.GetParent())
	if err != nil {
		return nil, err
	}
	size, err := clampList(req.GetPageSize(), defaultListSize, maxListSize)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var all []*process
	for k, p := range s.processes {
		if strings.HasPrefix(k, parent+"/processes/") {
			all = append(all, p)
		}
	}
	// "List order is descending by insertion time."
	sort.Slice(all, func(i, j int) bool { return all[i].Seq > all[j].Seq })
	keys := make([]string, len(all))
	for i, p := range all {
		keys[i] = p.P.GetName()
	}
	page, next, err := pageOf("processes:"+parent, keys, req.GetPageToken(), size)
	if err != nil {
		return nil, err
	}
	out := &lpb.ListProcessesResponse{NextPageToken: next}
	for _, k := range page {
		out.Processes = append(out.Processes, clone(s.processes[k].P))
	}
	return out, nil
}

func (s *Server) UpdateProcess(_ context.Context, req *lpb.UpdateProcessRequest) (*lpb.Process, error) {
	in := req.GetProcess()
	if in == nil {
		return nil, apierror.InvalidArgument("process is required")
	}
	name, err := s.checkName(processRE, "process", in.GetName())
	if err != nil {
		return nil, err
	}
	m := processRE.FindStringSubmatch(name)
	if err := checkRequestID(req.GetRequestId()); err != nil {
		return nil, err
	}
	if err := checkProcess(in, processRE.FindStringSubmatch(in.GetName())[1], m[1]); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	old, ok := s.processes[name]
	if !ok {
		if !req.GetAllowMissing() {
			return nil, apierror.NotFound("Process %s not found", in.GetName())
		}
		// "If set to true and the process is not found, the request
		// inserts it."
		if err := checkID("process", m[2]); err != nil {
			return nil, err
		}
		s.seq++
		old = &process{Seq: s.seq}
		s.processes[name] = old
	}
	// "The list of fields to update. Currently not used. The whole message
	// is updated."
	old.P = clone(in)
	old.P.Name = name
	if err := s.save(); err != nil {
		return nil, apierror.Wrap(err)
	}
	return clone(old.P), nil
}

// deleteOperation records a done deletion of resource and returns it.
// The caller holds mu.
func (s *Server) deleteOperation(resource string) (*longrunningpb.Operation, error) {
	m := locationOfRE.FindStringSubmatch(resource)
	now := timestamppb.New(s.now())
	md, err := anypb.New(&lpb.OperationMetadata{State: lpb.OperationMetadata_SUCCEEDED, OperationType: lpb.OperationMetadata_DELETE,
		Resource: resource, CreateTime: now, EndTime: now})
	if err != nil {
		return nil, err
	}
	resp, err := anypb.New(&emptypb.Empty{})
	if err != nil {
		return nil, err
	}
	op := &longrunningpb.Operation{Name: fmt.Sprintf("projects/%s/locations/%s/operations/%s", m[1], m[2], newID()),
		Metadata: md, Done: true, Result: &longrunningpb.Operation_Response{Response: resp}}
	s.ops[op.GetName()] = op
	return clone(op), nil
}

func (s *Server) DeleteProcess(_ context.Context, req *lpb.DeleteProcessRequest) (*longrunningpb.Operation, error) {
	name, err := s.checkName(processRE, "process", req.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.processes[name]; !ok {
		if !req.GetAllowMissing() {
			return nil, apierror.NotFound("Process %s not found", req.GetName())
		}
	} else {
		// A process's runs and their lineage events go with it.
		// UNVERIFIED: the docs do not say; a run cannot outlive the
		// process it is named under.
		// Docs re-read 2026-12-16, still unanswered: https://docs.cloud.google.com/dataplex/docs/reference/data-lineage/rest
		delete(s.processes, name)
		s.deleteUnder(name + "/")
	}
	op, err := s.deleteOperation(name)
	if err != nil {
		return nil, apierror.Wrap(err)
	}
	if err := s.save(); err != nil {
		return nil, apierror.Wrap(err)
	}
	return op, nil
}

// deleteUnder deletes the runs and events whose names start with prefix;
// the caller holds mu.
func (s *Server) deleteUnder(prefix string) {
	for k := range s.runs {
		if strings.HasPrefix(k, prefix) {
			delete(s.runs, k)
		}
	}
	for k := range s.events {
		if strings.HasPrefix(k, prefix) {
			delete(s.events, k)
		}
	}
}

// ---- runs ----

// checkRun checks a run's fields.
func checkRun(r *lpb.Run) error {
	if err := checkDisplayName(r.GetDisplayName()); err != nil {
		return err
	}
	if len(r.GetAttributes()) > maxAttributes {
		return apierror.InvalidArgument("a run has at most %d attributes, not %d", maxAttributes, len(r.GetAttributes()))
	}
	if r.GetStartTime() == nil {
		return apierror.InvalidArgument("run.start_time is required")
	}
	if _, ok := lpb.Run_State_name[int32(r.GetState())]; !ok {
		return apierror.InvalidArgument("run.state %d is not a State", r.GetState())
	}
	// UNVERIFIED: state is REQUIRED and UNKNOWN is its zero value, so an
	// unset state is refused as a missing required field.
	// Docs re-read 2026-12-16, still unanswered: https://docs.cloud.google.com/dataplex/docs/reference/data-lineage/rest
	if r.GetState() == lpb.Run_UNKNOWN {
		return apierror.InvalidArgument("run.state is required")
	}
	if e := r.GetEndTime(); e != nil && e.AsTime().Before(r.GetStartTime().AsTime()) {
		return apierror.InvalidArgument("run.end_time must not be before run.start_time")
	}
	return nil
}

func (s *Server) CreateRun(_ context.Context, req *lpb.CreateRunRequest) (*lpb.Run, error) {
	parent, err := s.checkName(processRE, "process", req.GetParent())
	if err != nil {
		return nil, err
	}
	if req.GetRun() == nil {
		return nil, apierror.InvalidArgument("run is required")
	}
	if err := checkRequestID(req.GetRequestId()); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if n := s.replay("CreateRun", req.GetRequestId()); n != "" {
		if r, ok := s.runs[n]; ok {
			return clone(r), nil
		}
	}
	if _, ok := s.processes[parent]; !ok {
		return nil, apierror.NotFound("Process %s not found", req.GetParent())
	}
	r := clone(req.GetRun())
	if err := nameChild(&r.Name, req.GetParent(), parent, "runs", "run", func(n string) bool { _, ok := s.runs[n]; return ok }); err != nil {
		return nil, err
	}
	if err := checkRun(r); err != nil {
		return nil, err
	}
	s.runs[r.GetName()] = r
	s.remember("CreateRun", req.GetRequestId(), r.GetName())
	if err := s.save(); err != nil {
		return nil, apierror.Wrap(err)
	}
	return clone(r), nil
}

func (s *Server) GetRun(_ context.Context, req *lpb.GetRunRequest) (*lpb.Run, error) {
	name, err := s.checkName(runRE, "run", req.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.runs[name]
	if !ok {
		return nil, apierror.NotFound("Run %s not found", req.GetName())
	}
	return clone(r), nil
}

// sortRuns orders runs by start time, latest first ("List order is
// descending by start_time"), then by name.
func sortRuns(all []*lpb.Run) {
	sort.Slice(all, func(i, j int) bool {
		a, b := all[i].GetStartTime().AsTime(), all[j].GetStartTime().AsTime()
		if !a.Equal(b) {
			return a.After(b)
		}
		return all[i].GetName() < all[j].GetName()
	})
}

func (s *Server) ListRuns(_ context.Context, req *lpb.ListRunsRequest) (*lpb.ListRunsResponse, error) {
	parent, err := s.checkName(processRE, "process", req.GetParent())
	if err != nil {
		return nil, err
	}
	size, err := clampList(req.GetPageSize(), defaultListSize, maxListSize)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.processes[parent]; !ok {
		return nil, apierror.NotFound("Process %s not found", req.GetParent())
	}
	var all []*lpb.Run
	for k, r := range s.runs {
		if runRE.FindStringSubmatch(k)[1] == parent {
			all = append(all, r)
		}
	}
	sortRuns(all)
	keys := make([]string, len(all))
	for i, r := range all {
		keys[i] = r.GetName()
	}
	page, next, err := pageOf("runs:"+parent, keys, req.GetPageToken(), size)
	if err != nil {
		return nil, err
	}
	out := &lpb.ListRunsResponse{NextPageToken: next}
	for _, k := range page {
		out.Runs = append(out.Runs, clone(s.runs[k]))
	}
	return out, nil
}

func (s *Server) UpdateRun(_ context.Context, req *lpb.UpdateRunRequest) (*lpb.Run, error) {
	in := req.GetRun()
	if in == nil {
		return nil, apierror.InvalidArgument("run is required")
	}
	name, err := s.checkName(runRE, "run", in.GetName())
	if err != nil {
		return nil, err
	}
	m := runRE.FindStringSubmatch(name)
	if err := checkRun(in); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.runs[name]; !ok {
		if !req.GetAllowMissing() {
			return nil, apierror.NotFound("Run %s not found", in.GetName())
		}
		// "If set to true and the run is not found, the request creates
		// it."
		if _, ok := s.processes[m[1]]; !ok {
			return nil, apierror.NotFound("Process %s not found", m[1])
		}
		if err := checkID("run", m[2]); err != nil {
			return nil, err
		}
	}
	// "Currently not used. The whole message is updated."
	r := clone(in)
	r.Name = name
	s.runs[name] = r
	if err := s.save(); err != nil {
		return nil, apierror.Wrap(err)
	}
	return clone(r), nil
}

func (s *Server) DeleteRun(_ context.Context, req *lpb.DeleteRunRequest) (*longrunningpb.Operation, error) {
	name, err := s.checkName(runRE, "run", req.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.runs[name]; !ok {
		if !req.GetAllowMissing() {
			return nil, apierror.NotFound("Run %s not found", req.GetName())
		}
	} else {
		delete(s.runs, name)
		s.deleteUnder(name + "/")
	}
	op, err := s.deleteOperation(name)
	if err != nil {
		return nil, apierror.Wrap(err)
	}
	if err := s.save(); err != nil {
		return nil, apierror.Wrap(err)
	}
	return op, nil
}

// ---- lineage events ----

// checkEntity checks an entity reference: a fully qualified name of at
// most 4,000 characters ("The maximum length is 4,000 characters",
// fully-qualified-names), and at most 20 field levels of at most 500
// characters each.
func checkEntity(what string, e *lpb.EntityReference) error {
	if e == nil {
		return apierror.InvalidArgument("%s is required", what)
	}
	fqn := e.GetFullyQualifiedName()
	if strings.TrimSpace(fqn) == "" {
		return apierror.InvalidArgument("%s.fully_qualified_name is required", what)
	}
	if len([]rune(fqn)) > maxFQNLength {
		return apierror.InvalidArgument("%s.fully_qualified_name is longer than %d characters", what, maxFQNLength)
	}
	if len(e.GetField()) > maxFieldDepth {
		return apierror.InvalidArgument("%s.field nests %d levels; the maximum is %d", what, len(e.GetField()), maxFieldDepth)
	}
	for _, f := range e.GetField() {
		if f == "" || len([]rune(f)) > maxFieldLength {
			return apierror.InvalidArgument("%s.field values must be 1 to %d characters", what, maxFieldLength)
		}
	}
	return nil
}

// checkEvent checks a lineage event's fields.
func checkEvent(e *lpb.LineageEvent) error {
	if e.GetStartTime() == nil {
		return apierror.InvalidArgument("lineage_event.start_time is required")
	}
	if t := e.GetEndTime(); t != nil && t.AsTime().Before(e.GetStartTime().AsTime()) {
		return apierror.InvalidArgument("lineage_event.end_time must not be before lineage_event.start_time")
	}
	if len(e.GetLinks()) > maxEventLinks {
		return apierror.InvalidArgument("a lineage event has at most %d links, not %d", maxEventLinks, len(e.GetLinks()))
	}
	for i, l := range e.GetLinks() {
		if err := checkEntity(fmt.Sprintf("links[%d].source", i), l.GetSource()); err != nil {
			return err
		}
		if err := checkEntity(fmt.Sprintf("links[%d].target", i), l.GetTarget()); err != nil {
			return err
		}
		if d := l.GetDependencyInfo(); d != nil {
			if _, ok := lpb.DependencyType_name[int32(d.GetDependencyType())]; !ok {
				return apierror.InvalidArgument("links[%d].dependency_info.dependency_type %d is not a DependencyType", i, d.GetDependencyType())
			}
		}
	}
	return nil
}

func (s *Server) CreateLineageEvent(_ context.Context, req *lpb.CreateLineageEventRequest) (*lpb.LineageEvent, error) {
	parent, err := s.checkName(runRE, "run", req.GetParent())
	if err != nil {
		return nil, err
	}
	if req.GetLineageEvent() == nil {
		return nil, apierror.InvalidArgument("lineage_event is required")
	}
	if err := checkRequestID(req.GetRequestId()); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if n := s.replay("CreateLineageEvent", req.GetRequestId()); n != "" {
		if e, ok := s.events[n]; ok {
			return clone(e), nil
		}
	}
	if _, ok := s.runs[parent]; !ok {
		return nil, apierror.NotFound("Run %s not found", req.GetParent())
	}
	e := clone(req.GetLineageEvent())
	if err := nameChild(&e.Name, req.GetParent(), parent, "lineageEvents", "lineageEvent", func(n string) bool { _, ok := s.events[n]; return ok }); err != nil {
		return nil, err
	}
	if err := checkEvent(e); err != nil {
		return nil, err
	}
	s.events[e.GetName()] = e
	s.remember("CreateLineageEvent", req.GetRequestId(), e.GetName())
	if err := s.save(); err != nil {
		return nil, apierror.Wrap(err)
	}
	return clone(e), nil
}

func (s *Server) GetLineageEvent(_ context.Context, req *lpb.GetLineageEventRequest) (*lpb.LineageEvent, error) {
	name, err := s.checkName(eventRE, "lineage event", req.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.events[name]
	if !ok {
		return nil, apierror.NotFound("LineageEvent %s not found", req.GetName())
	}
	return clone(e), nil
}

func (s *Server) ListLineageEvents(_ context.Context, req *lpb.ListLineageEventsRequest) (*lpb.ListLineageEventsResponse, error) {
	parent, err := s.checkName(runRE, "run", req.GetParent())
	if err != nil {
		return nil, err
	}
	size, err := clampList(req.GetPageSize(), defaultListSize, maxListSize)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.runs[parent]; !ok {
		return nil, apierror.NotFound("Run %s not found", req.GetParent())
	}
	// "The list order is not defined": by name here.
	var keys []string
	for k := range s.events {
		if eventRE.FindStringSubmatch(k)[1] == parent {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	page, next, err := pageOf("events:"+parent, keys, req.GetPageToken(), size)
	if err != nil {
		return nil, err
	}
	out := &lpb.ListLineageEventsResponse{NextPageToken: next}
	for _, k := range page {
		out.LineageEvents = append(out.LineageEvents, clone(s.events[k]))
	}
	return out, nil
}

func (s *Server) DeleteLineageEvent(_ context.Context, req *lpb.DeleteLineageEventRequest) (*emptypb.Empty, error) {
	name, err := s.checkName(eventRE, "lineage event", req.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.events[name]; !ok {
		if req.GetAllowMissing() {
			return &emptypb.Empty{}, nil
		}
		return nil, apierror.NotFound("LineageEvent %s not found", req.GetName())
	}
	delete(s.events, name)
	if err := s.save(); err != nil {
		return nil, apierror.Wrap(err)
	}
	return &emptypb.Empty{}, nil
}
