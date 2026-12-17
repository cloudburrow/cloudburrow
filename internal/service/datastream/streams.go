package datastream

import (
	"context"
	"fmt"
	"strings"
	"time"

	pb "cloud.google.com/go/datastream/apiv1/datastreampb"
	longrunningpb "cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/anypb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// maxStreams is the quota of streams per region per project
// (https://docs.cloud.google.com/datastream/docs/quotas, read
// 2026-12-16: 200).
const maxStreams = 200

// checkStream checks a stream's configuration against its profiles; the
// caller holds mu.
func (s *Server) checkStream(location string, st *pb.Stream) error {
	sc, dc := st.GetSourceConfig(), st.GetDestinationConfig()
	if sc == nil {
		return apierror.InvalidArgument("stream.source_config is required")
	}
	if dc == nil {
		return apierror.InvalidArgument("stream.destination_config is required")
	}
	src, ok := s.profiles[sc.GetSourceConnectionProfile()]
	if !ok {
		if profileRE.FindStringSubmatch(sc.GetSourceConnectionProfile()) == nil {
			return apierror.InvalidArgument("source_config.source_connection_profile %q must be projects/{project}/locations/{location}/connectionProfiles/{id}", sc.GetSourceConnectionProfile())
		}
		return apierror.NotFound("Resource '%s' was not found", sc.GetSourceConnectionProfile())
	}
	if m := profileRE.FindStringSubmatch(src.GetName()); m[2] != location {
		return apierror.InvalidArgument("the source connection profile %s is not in %s, the stream's location", src.GetName(), location)
	}
	switch {
	case sc.GetMysqlSourceConfig() != nil:
		if src.GetMysqlProfile() == nil {
			return apierror.InvalidArgument("source_config.mysql_source_config needs a MySQL connection profile; %s is %s", src.GetName(), profileKind(src))
		}
		mc := sc.GetMysqlSourceConfig()
		if mc.GetMaxConcurrentCdcTasks() < 0 || mc.GetMaxConcurrentBackfillTasks() < 0 {
			return apierror.InvalidArgument("mysql_source_config's max concurrent tasks must not be negative")
		}
	case sc.GetPostgresqlSourceConfig() != nil:
		if src.GetPostgresqlProfile() == nil {
			return apierror.InvalidArgument("source_config.postgresql_source_config needs a PostgreSQL connection profile; %s is %s", src.GetName(), profileKind(src))
		}
		pc := sc.GetPostgresqlSourceConfig()
		if pc.GetReplicationSlot() == "" {
			return apierror.InvalidArgument("postgresql_source_config.replication_slot is required")
		}
		if pc.GetPublication() == "" {
			return apierror.InvalidArgument("postgresql_source_config.publication is required")
		}
	case sc.GetSourceStreamConfig() == nil:
		return apierror.InvalidArgument("source_config must set mysql_source_config or postgresql_source_config")
	default:
		return unimplemented("this stream source", "Datastream's MySQL and PostgreSQL sources are served (#3040)")
	}
	dst, ok := s.profiles[dc.GetDestinationConnectionProfile()]
	if !ok {
		if profileRE.FindStringSubmatch(dc.GetDestinationConnectionProfile()) == nil {
			return apierror.InvalidArgument("destination_config.destination_connection_profile %q must be projects/{project}/locations/{location}/connectionProfiles/{id}", dc.GetDestinationConnectionProfile())
		}
		return apierror.NotFound("Resource '%s' was not found", dc.GetDestinationConnectionProfile())
	}
	switch {
	case dc.GetGcsDestinationConfig() != nil:
		if dst.GetGcsProfile() == nil {
			return apierror.InvalidArgument("destination_config.gcs_destination_config needs a Cloud Storage connection profile; %s is %s", dst.GetName(), profileKind(dst))
		}
		g := dc.GetGcsDestinationConfig()
		if g.GetFileRotationMb() < 0 {
			return apierror.InvalidArgument("gcs_destination_config.file_rotation_mb must not be negative")
		}
		if d := g.GetFileRotationInterval(); d != nil {
			if v := d.AsDuration(); v < 15*time.Second || v > 60*time.Second {
				return apierror.InvalidArgument("gcs_destination_config.file_rotation_interval %s must be between 15 and 60 seconds", v)
			}
		}
	case dc.GetBigqueryDestinationConfig() != nil:
		if dst.GetBigqueryProfile() == nil {
			return apierror.InvalidArgument("destination_config.bigquery_destination_config needs a BigQuery connection profile; %s is %s", dst.GetName(), profileKind(dst))
		}
		bq := dc.GetBigqueryDestinationConfig()
		switch {
		case bq.GetSingleTargetDataset() != nil:
			if bq.GetSingleTargetDataset().GetDatasetId() == "" {
				return apierror.InvalidArgument("single_target_dataset.dataset_id is required")
			}
		case bq.GetSourceHierarchyDatasets() != nil:
			if bq.GetSourceHierarchyDatasets().GetDatasetTemplate().GetLocation() == "" {
				return apierror.InvalidArgument("source_hierarchy_datasets.dataset_template.location is required")
			}
		default:
			return apierror.InvalidArgument("bigquery_destination_config must set single_target_dataset or source_hierarchy_datasets")
		}
		if bq.GetBlmtConfig() != nil {
			return unimplemented("BigLake managed tables (blmt_config)", "the stream writes BigQuery's own tables (#3040)")
		}
	default:
		return apierror.InvalidArgument("destination_config must set gcs_destination_config or bigquery_destination_config")
	}
	if len(st.GetRuleSets()) > 0 {
		return unimplemented("rule_sets", "a stream's customization rules (partitioning, clustering) are not applied (#3040)")
	}
	if st.CustomerManagedEncryptionKey != nil && st.GetCustomerManagedEncryptionKey() != "" {
		return unimplemented("customer_managed_encryption_key", "a stream's CMEK is not applied (#3040)")
	}
	return nil
}

// validateStream runs a stream's validations: the source's checks, and
// the destination's.
func (s *Server) validateStream(ctx context.Context, st *pb.Stream) (*pb.ValidationResult, error) {
	s.mu.Lock()
	src := clone(s.profiles[st.GetSourceConfig().GetSourceConnectionProfile()])
	dst := clone(s.profiles[st.GetDestinationConfig().GetDestinationConnectionProfile()])
	s.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	vr := &pb.ValidationResult{}
	conn, err := s.openSource(ctx, src)
	if err != nil {
		vr.Validations = append(vr.Validations, &pb.Validation{Code: "SOURCE_CONNECTIVITY", Description: "Validates that Datastream can connect to the source database.",
			State: pb.Validation_FAILED, Message: []*pb.ValidationMessage{{Message: apierror.From(err).Message, Level: pb.ValidationMessage_ERROR, Code: "SOURCE_CONNECTIVITY"}}})
		return vr, nil
	}
	vr.Validations = append(vr.Validations, &pb.Validation{Code: "SOURCE_CONNECTIVITY", Description: "Validates that Datastream can connect to the source database.", State: pb.Validation_PASSED})
	vr.Validations = append(vr.Validations, conn.validate(ctx, st)...)
	conn.close()
	v := &pb.Validation{State: pb.Validation_PASSED}
	if dst.GetGcsProfile() != nil {
		v.Code, v.Description = "GCS_VALIDATE_PERMISSIONS", "Cloud Storage permissions"
		if err := s.testProfile(ctx, dst); err != nil {
			v.State = pb.Validation_FAILED
			v.Message = []*pb.ValidationMessage{{Message: apierror.From(err).Message, Level: pb.ValidationMessage_ERROR, Code: v.Code}}
		}
	} else {
		v.Code, v.Description = "BIGQUERY_VALIDATE_PERMISSIONS", "Validates that Datastream can write to BigQuery."
		if err := s.testProfile(ctx, dst); err != nil {
			v.State = pb.Validation_FAILED
			v.Message = []*pb.ValidationMessage{{Message: apierror.From(err).Message, Level: pb.ValidationMessage_ERROR, Code: v.Code}}
		}
	}
	vr.Validations = append(vr.Validations, v)
	return vr, nil
}

func failed(vr *pb.ValidationResult) bool {
	for _, v := range vr.GetValidations() {
		if v.GetState() == pb.Validation_FAILED {
			return true
		}
	}
	return false
}

// validationError is a stream's failed validation: FAILED_PRECONDITION,
// the validations in its details' ErrorInfo metadata (UNVERIFIED: Google
// returns the ValidationResult in the operation's metadata, which the
// done operation here carries too).
// Docs re-read 2026-12-16 (#3040), still unanswered.
func validationError(vr *pb.ValidationResult) error {
	var msgs []string
	for _, v := range vr.GetValidations() {
		if v.GetState() == pb.Validation_FAILED {
			for _, m := range v.GetMessage() {
				msgs = append(msgs, v.GetCode()+": "+m.GetMessage())
			}
		}
	}
	e := failedPrecondition("Stream validation failed: %s", strings.Join(msgs, "; "))
	if ae, ok := e.(*apierror.Error); ok {
		if d, err := anypb.New(&errdetails.ErrorInfo{Reason: "VALIDATION_FAILURE", Domain: "datastream.googleapis.com"}); err == nil {
			ae.Details = append(ae.Details, d)
		}
	}
	return e
}

// failedOp is a done operation that failed, with the validation result in
// its metadata; the caller holds mu.
func (s *Server) failedOp(parent, verb, target string, err error, vr *pb.ValidationResult) (*longrunningpb.Operation, error) {
	op, e := s.startOp(parent, verb, target, "")
	if e != nil {
		return nil, e
	}
	s.finishOp(op.Name, nil, err, vr)
	if e := s.save(); e != nil {
		return nil, apierror.Wrap(e)
	}
	return clone(s.ops[op.Name]), nil
}

func (s *Server) CreateStream(ctx context.Context, req *pb.CreateStreamRequest) (*longrunningpb.Operation, error) {
	project, location, err := checkParent("parent", req.GetParent())
	if err != nil {
		return nil, err
	}
	if err := checkID("stream", req.GetStreamId()); err != nil {
		return nil, err
	}
	if err := checkRequestID(req.GetRequestId()); err != nil {
		return nil, err
	}
	if req.GetStream() == nil {
		return nil, apierror.InvalidArgument("stream is required")
	}
	name := req.GetParent() + "/streams/" + req.GetStreamId()
	st := clone(req.GetStream())
	st.Name = name
	if st.GetBackfillStrategy() == nil {
		// The console's default backfill mode is automatic (UNVERIFIED for
		// the API, whose oneof has no default).
		// Docs re-read 2026-12-16 (#3040), still unanswered.
		st.BackfillStrategy = &pb.Stream_BackfillAll{BackfillAll: &pb.Stream_BackfillAllStrategy{}}
	}
	start := st.GetState() == pb.Stream_RUNNING
	s.mu.Lock()
	if op, ok := s.replay(req.GetRequestId()); ok {
		s.mu.Unlock()
		return op, nil
	}
	if _, ok := s.streams[name]; ok {
		s.mu.Unlock()
		return nil, apierror.AlreadyExists("Resource '%s' already exists", name)
	}
	if n := len(sortedKeys(s.streams, req.GetParent()+"/streams/")); n >= maxStreams {
		s.mu.Unlock()
		return nil, quotaExceeded("a project has at most %d streams in a region", maxStreams)
	}
	err = s.checkStream(location, st)
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	_ = project
	var vr *pb.ValidationResult
	if !req.GetForce() {
		if vr, err = s.validateStream(ctx, st); err != nil {
			return nil, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if failed(vr) {
		return s.failedOp(req.GetParent(), "create", name, validationError(vr), vr)
	}
	if req.GetValidateOnly() {
		return s.done(req.GetParent(), "create", name, "", nil, vr)
	}
	if _, ok := s.streams[name]; ok {
		return nil, apierror.AlreadyExists("Resource '%s' already exists", name)
	}
	now := ts(s.now())
	st.CreateTime, st.UpdateTime, st.State, st.Errors = now, now, pb.Stream_NOT_STARTED, nil
	s.streams[name] = st
	if start {
		st.State = pb.Stream_STARTING
		s.startRunner(st, nil)
	}
	return s.done(req.GetParent(), "create", name, req.GetRequestId(), clone(st), vr)
}

func (s *Server) GetStream(_ context.Context, req *pb.GetStreamRequest) (*pb.Stream, error) {
	if streamRE.FindStringSubmatch(req.GetName()) == nil {
		return nil, apierror.InvalidArgument("name %q must be projects/{project}/locations/{location}/streams/{id}", req.GetName())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.streams[req.GetName()]
	if !ok {
		return nil, apierror.NotFound("Resource '%s' was not found", req.GetName())
	}
	return clone(st), nil
}

func (s *Server) ListStreams(_ context.Context, req *pb.ListStreamsRequest) (*pb.ListStreamsResponse, error) {
	if _, _, err := checkParent("parent", req.GetParent()); err != nil {
		return nil, err
	}
	s.mu.Lock()
	var all []*pb.Stream
	for _, k := range sortedKeys(s.streams, req.GetParent()+"/streams/") {
		all = append(all, clone(s.streams[k]))
	}
	s.mu.Unlock()
	out, next, err := listPage("datastream-streams:"+req.GetParent(), req.GetFilter(), req.GetOrderBy(), all, req.GetPageToken(), pageSize(req.GetPageSize()))
	if err != nil {
		return nil, err
	}
	return &pb.ListStreamsResponse{Streams: out, NextPageToken: next}, nil
}

var streamFields = []string{"display_name", "labels", "source_config", "destination_config", "state", "backfill_all", "backfill_none",
	"customer_managed_encryption_key", "rule_sets"}

// UpdateStream changes a stream's settings and state: RUNNING starts a
// NOT_STARTED, PAUSED or FAILED stream (validated unless force), PAUSED
// pauses a running one, which drains what it read first.
func (s *Server) UpdateStream(ctx context.Context, req *pb.UpdateStreamRequest) (*longrunningpb.Operation, error) {
	in := req.GetStream()
	m := streamRE.FindStringSubmatch(in.GetName())
	if m == nil {
		return nil, apierror.InvalidArgument("stream.name %q must be projects/{project}/locations/{location}/streams/{id}", in.GetName())
	}
	if err := checkRequestID(req.GetRequestId()); err != nil {
		return nil, err
	}
	s.mu.Lock()
	if op, ok := s.replay(req.GetRequestId()); ok {
		s.mu.Unlock()
		return op, nil
	}
	cur, ok := s.streams[in.GetName()]
	if !ok {
		s.mu.Unlock()
		return nil, apierror.NotFound("Resource '%s' was not found", in.GetName())
	}
	if cur.GetState() == pb.Stream_MAINTENANCE {
		s.mu.Unlock()
		return nil, failedPrecondition("the stream %s is in MAINTENANCE; updates are rejected", in.GetName())
	}
	next := clone(cur)
	paths := req.GetUpdateMask().GetPaths()
	if len(paths) == 0 {
		for _, f := range streamFields {
			if fieldSet(in, f) {
				paths = append(paths, f)
			}
		}
	}
	stateChange := false
	for _, p := range paths {
		if string(protoName(p)) == "state" {
			stateChange = true
			continue
		}
		if strings.HasSuffix(string(protoName(p)), "replication_slot") ||
			(string(protoName(p)) == "source_config" && in.GetSourceConfig().GetPostgresqlSourceConfig().GetReplicationSlot() != cur.GetSourceConfig().GetPostgresqlSourceConfig().GetReplicationSlot()) {
			s.mu.Unlock()
			return nil, apierror.InvalidArgument("postgresql_source_config.replication_slot is immutable")
		}
		if err := applyPath(next, in, p, streamFields); err != nil {
			s.mu.Unlock()
			return nil, err
		}
	}
	if (cur.GetSourceConfig().GetSourceConnectionProfile() != next.GetSourceConfig().GetSourceConnectionProfile()) ||
		(cur.GetDestinationConfig().GetDestinationConnectionProfile() != next.GetDestinationConfig().GetDestinationConnectionProfile()) {
		s.mu.Unlock()
		return nil, apierror.InvalidArgument("a stream's connection profiles cannot change")
	}
	err := s.checkStream(m[2], next)
	want := in.GetState()
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	start := stateChange && want == pb.Stream_RUNNING && cur.GetState() != pb.Stream_RUNNING && cur.GetState() != pb.Stream_STARTING
	pause := stateChange && want == pb.Stream_PAUSED
	if stateChange && !start && !pause && want != cur.GetState() {
		return nil, apierror.InvalidArgument("state %s cannot be set; set RUNNING or PAUSED", want)
	}
	if pause && cur.GetState() != pb.Stream_RUNNING && cur.GetState() != pb.Stream_STARTING && cur.GetState() != pb.Stream_FAILED {
		return nil, failedPrecondition("the stream %s is %s; only a running stream can be paused", in.GetName(), cur.GetState())
	}
	if start && cur.GetState() == pb.Stream_FAILED_PERMANENTLY {
		return nil, failedPrecondition("the stream %s failed permanently; recover it with RunStream", in.GetName())
	}
	var vr *pb.ValidationResult
	if start && !req.GetForce() {
		if vr, err = s.validateStream(ctx, next); err != nil {
			return nil, err
		}
	}
	if failed(vr) {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.failedOp(parentOf(in.GetName()), "update", in.GetName(), validationError(vr), vr)
	}
	if req.GetValidateOnly() {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.done(parentOf(in.GetName()), "update", in.GetName(), "", next, vr)
	}
	running := cur.GetState() == pb.Stream_RUNNING || cur.GetState() == pb.Stream_STARTING || cur.GetState() == pb.Stream_FAILED
	if pause || (running && !stateChange) {
		// A paused stream drains; a running one whose settings changed
		// starts again with them.
		s.mu.Lock()
		if st := s.streams[in.GetName()]; st != nil && pause {
			st.State = pb.Stream_DRAINING
		}
		s.mu.Unlock()
		s.stopRunner(in.GetName())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.streams[in.GetName()]; !ok {
		return nil, apierror.NotFound("Resource '%s' was not found", in.GetName())
	}
	next.UpdateTime = ts(s.now())
	switch {
	case pause:
		next.State = pb.Stream_PAUSED
	case start:
		next.State = pb.Stream_STARTING
	default:
		next.State = s.streams[in.GetName()].GetState()
		if running {
			next.State = pb.Stream_STARTING
		}
	}
	s.streams[in.GetName()] = next
	if start || (running && !stateChange) {
		s.startRunner(next, nil)
	}
	return s.done(parentOf(in.GetName()), "update", in.GetName(), req.GetRequestId(), clone(next), vr)
}

func (s *Server) DeleteStream(_ context.Context, req *pb.DeleteStreamRequest) (*longrunningpb.Operation, error) {
	if streamRE.FindStringSubmatch(req.GetName()) == nil {
		return nil, apierror.InvalidArgument("name %q must be projects/{project}/locations/{location}/streams/{id}", req.GetName())
	}
	if err := checkRequestID(req.GetRequestId()); err != nil {
		return nil, err
	}
	s.mu.Lock()
	if op, ok := s.replay(req.GetRequestId()); ok {
		s.mu.Unlock()
		return op, nil
	}
	if _, ok := s.streams[req.GetName()]; !ok {
		s.mu.Unlock()
		return nil, apierror.NotFound("Resource '%s' was not found", req.GetName())
	}
	s.mu.Unlock()
	s.stopRunner(req.GetName())
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.streams, req.GetName())
	delete(s.positions, req.GetName())
	deletePrefix(s.objects, req.GetName()+"/objects/")
	return s.done(parentOf(req.GetName()), "delete", req.GetName(), req.GetRequestId(), nil, nil)
}

// RunStream starts a NOT_STARTED, PAUSED, FAILED or FAILED_PERMANENTLY
// stream from its CDC strategy's position: the most recent (the source's
// current position), the next available (the one it kept, the default),
// or a MySQL binary log position.
func (s *Server) RunStream(ctx context.Context, req *pb.RunStreamRequest) (*longrunningpb.Operation, error) {
	if streamRE.FindStringSubmatch(req.GetName()) == nil {
		return nil, apierror.InvalidArgument("name %q must be projects/{project}/locations/{location}/streams/{id}", req.GetName())
	}
	s.mu.Lock()
	cur, ok := s.streams[req.GetName()]
	if !ok {
		s.mu.Unlock()
		return nil, apierror.NotFound("Resource '%s' was not found", req.GetName())
	}
	st := clone(cur)
	s.mu.Unlock()
	switch st.GetState() {
	case pb.Stream_NOT_STARTED, pb.Stream_PAUSED, pb.Stream_FAILED, pb.Stream_FAILED_PERMANENTLY:
	default:
		return nil, failedPrecondition("the stream %s is %s; RunStream starts a stream that is not running", req.GetName(), st.GetState())
	}
	cs := req.GetCdcStrategy()
	if sp := cs.GetSpecificStartPosition(); sp != nil {
		if sp.GetMysqlLogPosition() == nil {
			return nil, unimplemented("this specific start position", "a MySQL binary log position is the one served (#3040)")
		}
		if st.GetSourceConfig().GetMysqlSourceConfig() == nil {
			return nil, apierror.InvalidArgument("a MySQL log position is a MySQL stream's")
		}
		if sp.GetMysqlLogPosition().GetLogFile() == "" {
			return nil, apierror.InvalidArgument("mysql_log_position.log_file is required")
		}
	}
	if cs.GetMostRecentStartPosition() != nil && st.GetSourceConfig().GetPostgresqlSourceConfig() != nil {
		return nil, apierror.InvalidArgument("a PostgreSQL stream reads from its replication slot: only next_available_start_position applies")
	}
	var vr *pb.ValidationResult
	var err error
	if !req.GetForce() {
		if vr, err = s.validateStream(ctx, st); err != nil {
			return nil, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if failed(vr) {
		return s.failedOp(parentOf(req.GetName()), "run", req.GetName(), validationError(vr), vr)
	}
	cur, ok = s.streams[req.GetName()]
	if !ok {
		return nil, apierror.NotFound("Resource '%s' was not found", req.GetName())
	}
	cur.State, cur.UpdateTime = pb.Stream_STARTING, ts(s.now())
	s.startRunner(cur, cs)
	return s.done(parentOf(req.GetName()), "run", req.GetName(), "", clone(cur), vr)
}

// ---- stream objects ----

func (s *Server) GetStreamObject(_ context.Context, req *pb.GetStreamObjectRequest) (*pb.StreamObject, error) {
	if objectRE.FindStringSubmatch(req.GetName()) == nil {
		return nil, apierror.InvalidArgument("name %q must be projects/{project}/locations/{location}/streams/{id}/objects/{id}", req.GetName())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.objects[req.GetName()]
	if !ok {
		return nil, apierror.NotFound("Resource '%s' was not found", req.GetName())
	}
	return clone(o), nil
}

func (s *Server) ListStreamObjects(_ context.Context, req *pb.ListStreamObjectsRequest) (*pb.ListStreamObjectsResponse, error) {
	if streamRE.FindStringSubmatch(req.GetParent()) == nil {
		return nil, apierror.InvalidArgument("parent %q must be projects/{project}/locations/{location}/streams/{id}", req.GetParent())
	}
	s.mu.Lock()
	if _, ok := s.streams[req.GetParent()]; !ok {
		s.mu.Unlock()
		return nil, apierror.NotFound("Resource '%s' was not found", req.GetParent())
	}
	var all []*pb.StreamObject
	for _, k := range sortedKeys(s.objects, req.GetParent()+"/objects/") {
		all = append(all, clone(s.objects[k]))
	}
	s.mu.Unlock()
	out, next, err := listPage("datastream-objects:"+req.GetParent(), "", "", all, req.GetPageToken(), pageSize(req.GetPageSize()))
	if err != nil {
		return nil, err
	}
	return &pb.ListStreamObjectsResponse{StreamObjects: out, NextPageToken: next}, nil
}

func sameIdentifier(a, b *pb.SourceObjectIdentifier) bool {
	if x, y := a.GetMysqlIdentifier(), b.GetMysqlIdentifier(); x != nil && y != nil {
		return x.GetDatabase() == y.GetDatabase() && x.GetTable() == y.GetTable()
	}
	if x, y := a.GetPostgresqlIdentifier(), b.GetPostgresqlIdentifier(); x != nil && y != nil {
		return x.GetSchema() == y.GetSchema() && x.GetTable() == y.GetTable()
	}
	return false
}

func (s *Server) LookupStreamObject(_ context.Context, req *pb.LookupStreamObjectRequest) (*pb.StreamObject, error) {
	if streamRE.FindStringSubmatch(req.GetParent()) == nil {
		return nil, apierror.InvalidArgument("parent %q must be projects/{project}/locations/{location}/streams/{id}", req.GetParent())
	}
	id := req.GetSourceObjectIdentifier()
	if id.GetMysqlIdentifier() == nil && id.GetPostgresqlIdentifier() == nil {
		return nil, apierror.InvalidArgument("source_object_identifier must set mysql_identifier or postgresql_identifier")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.streams[req.GetParent()]; !ok {
		return nil, apierror.NotFound("Resource '%s' was not found", req.GetParent())
	}
	for _, k := range sortedKeys(s.objects, req.GetParent()+"/objects/") {
		if sameIdentifier(s.objects[k].GetSourceObject(), id) {
			return clone(s.objects[k]), nil
		}
	}
	return nil, apierror.NotFound("the stream %s has no object for that source object", req.GetParent())
}

// StartBackfillJob backfills one object again, MANUAL: refused while its
// backfill is PENDING or ACTIVE (the console's rule). The stream must be
// running; its engine starts the job.
func (s *Server) StartBackfillJob(_ context.Context, req *pb.StartBackfillJobRequest) (*pb.StartBackfillJobResponse, error) {
	m := objectRE.FindStringSubmatch(req.GetObject())
	if m == nil {
		return nil, apierror.InvalidArgument("object %q must be projects/{project}/locations/{location}/streams/{id}/objects/{id}", req.GetObject())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.objects[req.GetObject()]
	if !ok {
		return nil, apierror.NotFound("Resource '%s' was not found", req.GetObject())
	}
	switch o.GetBackfillJob().GetState() {
	case pb.BackfillJob_PENDING, pb.BackfillJob_ACTIVE:
		return nil, failedPrecondition("the object %s's backfill is %s", req.GetObject(), o.GetBackfillJob().GetState())
	}
	stream := strings.SplitN(req.GetObject(), "/objects/", 2)[0]
	r := s.runners[stream]
	if r == nil {
		return nil, failedPrecondition("the stream %s is not running", stream)
	}
	if o.BackfillJob == nil {
		o.BackfillJob = &pb.BackfillJob{}
	}
	o.BackfillJob.State, o.BackfillJob.Trigger, o.BackfillJob.EventFilter = pb.BackfillJob_PENDING, pb.BackfillJob_MANUAL, req.GetEventFilter()
	o.UpdateTime = ts(s.now())
	select {
	case r.backfills <- o.GetDisplayName():
	default:
		return nil, &apierror.Error{Code: codes.Unavailable, Message: fmt.Sprintf("the stream %s has too many backfills waiting; try again", stream)}
	}
	if err := s.save(); err != nil {
		return nil, apierror.Wrap(err)
	}
	return &pb.StartBackfillJobResponse{Object: clone(o)}, nil
}

func (s *Server) StopBackfillJob(_ context.Context, req *pb.StopBackfillJobRequest) (*pb.StopBackfillJobResponse, error) {
	if objectRE.FindStringSubmatch(req.GetObject()) == nil {
		return nil, apierror.InvalidArgument("object %q must be projects/{project}/locations/{location}/streams/{id}/objects/{id}", req.GetObject())
	}
	s.mu.Lock()
	o, ok := s.objects[req.GetObject()]
	if !ok {
		s.mu.Unlock()
		return nil, apierror.NotFound("Resource '%s' was not found", req.GetObject())
	}
	state := o.GetBackfillJob().GetState()
	if state != pb.BackfillJob_PENDING && state != pb.BackfillJob_ACTIVE {
		s.mu.Unlock()
		return nil, failedPrecondition("the object %s's backfill is %s, not running", req.GetObject(), state)
	}
	stream := strings.SplitN(req.GetObject(), "/objects/", 2)[0]
	r := s.runners[stream]
	key := o.GetDisplayName()
	s.mu.Unlock()
	if r != nil {
		r.mu.Lock()
		stop := r.stopBackfill[key]
		r.mu.Unlock()
		if stop != nil {
			stop()
			// The runner marks it STOPPED as the backfill ends.
			deadline := time.Now().Add(30 * time.Second)
			for time.Now().Before(deadline) {
				s.mu.Lock()
				st := s.objects[req.GetObject()].GetBackfillJob().GetState()
				s.mu.Unlock()
				if st != pb.BackfillJob_ACTIVE {
					break
				}
				time.Sleep(50 * time.Millisecond)
			}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	o = s.objects[req.GetObject()]
	if o == nil {
		return nil, apierror.NotFound("Resource '%s' was not found", req.GetObject())
	}
	if st := o.GetBackfillJob().GetState(); st == pb.BackfillJob_PENDING || st == pb.BackfillJob_ACTIVE {
		o.BackfillJob.State, o.BackfillJob.LastEndTime = pb.BackfillJob_STOPPED, ts(s.now())
	}
	o.UpdateTime = ts(s.now())
	if err := s.save(); err != nil {
		return nil, apierror.Wrap(err)
	}
	return &pb.StopBackfillJobResponse{Object: clone(o)}, nil
}
