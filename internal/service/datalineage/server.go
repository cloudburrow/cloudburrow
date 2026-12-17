// Package datalineage serves the Data Lineage API (datalineage.googleapis.com
// v1, #2783): processes, runs and lineage events, ProcessOpenLineageRunEvent,
// the links lineage events make (SearchLinks, BatchSearchLinkProcesses,
// SearchLineageStreaming), the deletions' operations, and the Config
// Management service's config.
//
// As Google documents it (googleapis google/cloud/datacatalog/lineage/v1
// lineage.proto and configmanagement.proto, and the Data Lineage pages of
// docs.cloud.google.com/dataplex/docs, read 2026-12-16):
//
//   - a process, run or lineage event ID is at most 200 characters of
//     a-zA-Z0-9_-:. and is the caller's or assigned; a display name is at
//     most 200 characters of letters, numbers, spaces and _-:&.; a process
//     or run has at most 100 attributes;
//   - a run has a start time and a state; a lineage event has a start time
//     and at most 100 links, each a source and a target entity named by its
//     fully qualified name, with at most 20 field levels of at most 500
//     characters each;
//   - lists default to 50 and cut page sizes over 100 to 100; processes
//     list newest first, runs by start time descending; SearchLinks
//     defaults to 10 links a page, at most 100; BatchSearchLinkProcesses
//     takes at most 100 links (more is INVALID_ARGUMENT); a
//     MultipleEntityReference names at most 20 entities of one fully
//     qualified name;
//   - a request_id makes a create idempotent (at most 36 characters);
//   - links are stored in the project and location of the lineage events
//     that make them, and SearchLinks and BatchSearchLinkProcesses read
//     every project's ("the project provided in the URL is used for
//     Billing and Quota");
//   - DeleteProcess and DeleteRun are long-running operations whose
//     metadata is an OperationMetadata (DELETE); deleting a process
//     deletes its runs and their lineage events;
//   - a process's Origin other than CUSTOM names the reporting system by a
//     resource name whose project and location must be the process's.
//
// What the docs leave unsaid is marked UNVERIFIED where it is decided.
// Docs re-read 2026-12-16, still unanswered: https://docs.cloud.google.com/dataplex/docs/reference/data-lineage/rest
package datalineage

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	lpb "cloud.google.com/go/datacatalog/lineage/apiv1/lineagepb"
	cmpb "cloud.google.com/go/datacatalog/lineage/configmanagement/apiv1/configmanagementpb"
	longrunningpb "cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/paging"
	"github.com/cloudburrow/cloudburrow/internal/resource"
)

// Limits the proto documents.
const (
	maxIDLength          = 200
	maxDisplayNameLength = 200
	maxAttributes        = 100
	maxEventLinks        = 100
	maxFieldLength       = 500
	maxFieldDepth        = 20
	defaultListSize      = 50
	maxListSize          = 100
	defaultLinksSize     = 10
	maxLinksSize         = 100
	maxBatchLinks        = 100
	maxMultipleEntities  = 20
	maxRequestIDLength   = 36
	maxFQNLength         = 4000
)

// Projects resolves the projects named in requests.
type Projects interface {
	// Number is the number of the live project ref (an ID or a number)
	// names; ok is false when there is no such project.
	Number(ref string) (number string, ok bool)
}

// Options are the server's collaborators.
type Options struct {
	// Now is the clock; nil is time.Now.
	Now func() time.Time
	// Projects resolves projects; nil accepts every well-formed ID.
	Projects Projects
}

// Server serves google.cloud.datacatalog.lineage.v1.Lineage and
// google.cloud.datacatalog.lineage.configmanagement.v1.ConfigManagementService.
type Server struct {
	lpb.UnimplementedLineageServer

	opts  Options
	state string

	mu        sync.Mutex
	processes map[string]*process
	runs      map[string]*lpb.Run
	events    map[string]*lpb.LineageEvent
	configs   map[string]*cmpb.Config
	ops       map[string]*longrunningpb.Operation
	// requests are the resource names created under request IDs, by
	// method and request ID.
	requests map[string]string
	// seq orders processes by insertion.
	seq int64
}

// process is a stored process: the message, its insertion order, and,
// for a process ProcessOpenLineageRunEvent made, the OpenLineage job it
// stands for.
type process struct {
	P   *lpb.Process
	Seq int64
	Job string
}

// NewServer loads the records in state ("" keeps them in memory).
func NewServer(state string, opts Options) (*Server, error) {
	s := &Server{opts: opts, state: state}
	s.clear()
	if state != "" {
		if err := s.load(); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func (s *Server) clear() {
	s.processes = map[string]*process{}
	s.runs = map[string]*lpb.Run{}
	s.events = map[string]*lpb.LineageEvent{}
	s.configs = map[string]*cmpb.Config{}
	s.ops = map[string]*longrunningpb.Operation{}
	s.requests = map[string]string{}
	s.seq = 0
}

func (s *Server) now() time.Time {
	if s.opts.Now != nil {
		return s.opts.Now().UTC()
	}
	return time.Now().UTC()
}

var (
	parentRE  = regexp.MustCompile(`^projects/([^/]+)/locations/([^/]+)$`)
	processRE = regexp.MustCompile(`^(projects/[^/]+/locations/[^/]+)/processes/([^/]+)$`)
	runRE     = regexp.MustCompile(`^(projects/[^/]+/locations/[^/]+/processes/[^/]+)/runs/([^/]+)$`)
	eventRE   = regexp.MustCompile(`^(projects/[^/]+/locations/[^/]+/processes/[^/]+/runs/[^/]+)/lineageEvents/([^/]+)$`)
	// locationOfRE is a name's project and location.
	locationOfRE = regexp.MustCompile(`^projects/([^/]+)/locations/([^/]+)(?:/|$)`)
	linkRE       = regexp.MustCompile(`^projects/([^/]+)/locations/([^/]+)/links/([^/]+)$`)
	idRE         = regexp.MustCompile(`^[a-zA-Z0-9_\-:.]+$`)
	projectRE    = regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]$|^[0-9]+$`)
	// locationRE is a location ID: a region or multi-region, lower case.
	locationRE = regexp.MustCompile(`^[a-z][a-z0-9-]*[a-z0-9]$|^[a-z]$`)
)

// checkParent checks projects/{project}/locations/{location} and returns
// it with the project's number, and the location.
func (s *Server) checkParent(field, parent string) (string, string, error) {
	m := parentRE.FindStringSubmatch(parent)
	if m == nil {
		return "", "", apierror.InvalidArgument("%s %q must be projects/{project}/locations/{location}", field, parent)
	}
	n, err := s.projectNumber(m[1], m[2])
	if err != nil {
		return "", "", err
	}
	return "projects/" + n + "/locations/" + m[2], m[2], nil
}

// checkName checks a resource name's form, and returns it with its
// project's number.
func (s *Server) checkName(re *regexp.Regexp, kind, name string) (string, error) {
	if !re.MatchString(name) {
		return "", apierror.InvalidArgument("%q is not a %s name", name, kind)
	}
	m := locationOfRE.FindStringSubmatch(name)
	n, err := s.projectNumber(m[1], m[2])
	if err != nil {
		return "", err
	}
	return "projects/" + n + name[len("projects/")+len(m[1]):], nil
}

// projectNumber checks a project reference and a location ID, and returns
// the project's number: Data Lineage names resources by it ("Process.name:
// projects/PROJECT_NUMBER/locations/LOCATION/processes/...", the
// OpenLineage mapping; Google's examples name projects by number
// throughout). UNVERIFIED for resources a caller names by project ID.
// Docs re-read 2026-12-16, still unanswered: https://docs.cloud.google.com/dataplex/docs/reference/data-lineage/rest
func (s *Server) projectNumber(project, location string) (string, error) {
	if !projectRE.MatchString(project) {
		return "", apierror.InvalidArgument("%q is not a project ID or number", project)
	}
	if !locationRE.MatchString(location) {
		return "", apierror.InvalidArgument("%q is not a location", location)
	}
	if s.opts.Projects == nil {
		if _, err := strconv.ParseInt(project, 10, 64); err == nil {
			return project, nil
		}
		return strconv.FormatInt(resource.ProjectNumber(project), 10), nil
	}
	n, ok := s.opts.Projects.Number(project)
	if !ok {
		return "", apierror.NotFound("project %q not found", project)
	}
	return n, nil
}

// checkID checks a resource ID's length and characters.
func checkID(kind, id string) error {
	if id == "" || len(id) > maxIDLength || !idRE.MatchString(id) {
		return apierror.InvalidArgument("%s ID %q must be 1 to %d characters of a-zA-Z0-9_-:.", kind, id, maxIDLength)
	}
	return nil
}

// checkDisplayName checks a display name: at most 200 characters of
// UTF-8 letters or numbers, spaces or _-:&.
func checkDisplayName(name string) error {
	if len([]rune(name)) > maxDisplayNameLength {
		return apierror.InvalidArgument("display_name is longer than %d characters", maxDisplayNameLength)
	}
	for _, r := range name {
		if unicode.IsLetter(r) || unicode.IsNumber(r) || r == ' ' || strings.ContainsRune("_-:&.", r) {
			continue
		}
		return apierror.InvalidArgument("display_name %q may only contain letters, numbers, spaces and _-:&.", name)
	}
	return nil
}

func checkRequestID(id string) error {
	if len(id) > maxRequestIDLength {
		return apierror.InvalidArgument("request_id is longer than %d characters", maxRequestIDLength)
	}
	for _, r := range id {
		if r > unicode.MaxASCII {
			return apierror.InvalidArgument("request_id must be ASCII")
		}
	}
	return nil
}

// newID is an assigned resource ID.
func newID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// clampList is a list page size: 50 when unset, at most 100.
func clampList(size int32, def, max int) (int, error) {
	switch {
	case size < 0:
		return 0, apierror.InvalidArgument("page_size must not be negative")
	case size == 0:
		return def, nil
	case int(size) > max:
		return max, nil
	}
	return int(size), nil
}

// pageOf returns the page of keys (already in list order) after token.
func pageOf(scope string, keys []string, token string, size int) ([]string, string, error) {
	after, err := paging.DecodeToken(scope, token)
	if err != nil {
		return nil, "", apierror.InvalidArgument("page_token: %v", err)
	}
	start := 0
	if after != "" {
		start = len(keys)
		for i, k := range keys {
			if k == after {
				start = i + 1
				break
			}
		}
	}
	if start >= len(keys) {
		return nil, "", nil
	}
	end := min(start+size, len(keys))
	next := ""
	if end < len(keys) {
		next = paging.EncodeToken(scope, keys[end-1])
	}
	return keys[start:end], next, nil
}

func clone[T proto.Message](m T) T { return proto.Clone(m).(T) }

// ---- persistence ----

type diskState struct {
	Processes []diskProcess              `json:"processes,omitempty"`
	Runs      map[string]json.RawMessage `json:"runs,omitempty"`
	Events    map[string]json.RawMessage `json:"events,omitempty"`
	Configs   map[string]json.RawMessage `json:"configs,omitempty"`
	Ops       map[string]json.RawMessage `json:"operations,omitempty"`
	Requests  map[string]string          `json:"requests,omitempty"`
	Seq       int64                      `json:"seq,omitempty"`
}

type diskProcess struct {
	Process json.RawMessage `json:"process"`
	Seq     int64           `json:"seq"`
	Job     string          `json:"job,omitempty"`
}

func marshalAll[T proto.Message](m map[string]T) (map[string]json.RawMessage, error) {
	out := make(map[string]json.RawMessage, len(m))
	for k, v := range m {
		b, err := protojson.Marshal(v)
		if err != nil {
			return nil, err
		}
		out[k] = b
	}
	return out, nil
}

func unmarshalAll[T proto.Message](in map[string]json.RawMessage, mk func() T, into map[string]T) error {
	for k, b := range in {
		v := mk()
		if err := protojson.Unmarshal(b, v); err != nil {
			return fmt.Errorf("%s: %w", k, err)
		}
		into[k] = v
	}
	return nil
}

// save writes the records; the caller holds mu.
func (s *Server) save() error {
	if s.state == "" {
		return nil
	}
	st := diskState{Requests: s.requests, Seq: s.seq}
	names := make([]string, 0, len(s.processes))
	for k := range s.processes {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		p := s.processes[k]
		b, err := protojson.Marshal(p.P)
		if err != nil {
			return err
		}
		st.Processes = append(st.Processes, diskProcess{Process: b, Seq: p.Seq, Job: p.Job})
	}
	var err error
	if st.Runs, err = marshalAll(s.runs); err != nil {
		return err
	}
	if st.Events, err = marshalAll(s.events); err != nil {
		return err
	}
	if st.Configs, err = marshalAll(s.configs); err != nil {
		return err
	}
	if st.Ops, err = marshalAll(s.ops); err != nil {
		return err
	}
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.state), 0o755); err != nil {
		return err
	}
	tmp := s.state + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.state)
}

func (s *Server) load() error {
	b, err := os.ReadFile(s.state)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var st diskState
	if err := json.Unmarshal(b, &st); err != nil {
		return fmt.Errorf("data lineage state %s: %w", s.state, err)
	}
	for _, p := range st.Processes {
		m := &lpb.Process{}
		if err := protojson.Unmarshal(p.Process, m); err != nil {
			return fmt.Errorf("data lineage state %s: %w", s.state, err)
		}
		s.processes[m.GetName()] = &process{P: m, Seq: p.Seq, Job: p.Job}
	}
	errs := []error{
		unmarshalAll(st.Runs, func() *lpb.Run { return &lpb.Run{} }, s.runs),
		unmarshalAll(st.Events, func() *lpb.LineageEvent { return &lpb.LineageEvent{} }, s.events),
		unmarshalAll(st.Configs, func() *cmpb.Config { return &cmpb.Config{} }, s.configs),
		unmarshalAll(st.Ops, func() *longrunningpb.Operation { return &longrunningpb.Operation{} }, s.ops),
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("data lineage state %s: %w", s.state, err)
	}
	if st.Requests != nil {
		s.requests = st.Requests
	}
	s.seq = st.Seq
	return nil
}

// ResetProject deletes project's records; "" deletes everything.
func (s *Server) ResetProject(project string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if project == "" {
		s.clear()
		return s.save()
	}
	prefixes := []string{"projects/" + project + "/"}
	if _, err := strconv.ParseInt(project, 10, 64); err != nil {
		// Without asking Resource Manager, which would register it.
		prefixes = append(prefixes, "projects/"+strconv.FormatInt(resource.ProjectNumber(project), 10)+"/")
	}
	has := func(k string) bool {
		for _, p := range prefixes {
			if strings.HasPrefix(k, p) {
				return true
			}
		}
		return false
	}
	for k := range s.processes {
		if has(k) {
			delete(s.processes, k)
		}
	}
	for k := range s.runs {
		if has(k) {
			delete(s.runs, k)
		}
	}
	for k := range s.events {
		if has(k) {
			delete(s.events, k)
		}
	}
	for k := range s.configs {
		if has(k) {
			delete(s.configs, k)
		}
	}
	for k := range s.ops {
		if has(k) {
			delete(s.ops, k)
		}
	}
	for k, v := range s.requests {
		if has(v) {
			delete(s.requests, k)
		}
	}
	return s.save()
}
