// Package datastream serves Datastream (datastream.googleapis.com v1,
// #3040): connection profiles, private connections and their routes,
// streams and their stream objects, with a change data capture engine
// that backfills and streams MySQL (binary log) and PostgreSQL (logical
// decoding with pgoutput) sources into Cloud Storage, in Datastream's
// file layout and event format, and into BigQuery.
package datastream

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	pb "cloud.google.com/go/datastream/apiv1/datastreampb"
	longrunningpb "cloud.google.com/go/longrunning/autogen/longrunningpb"
	spb "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/cloudburrow/cloudburrow/internal/aipfilter"
	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/locations"
)

// Package is the API's proto package.
const Package = "google.cloud.datastream.v1"

// Storage is the instance's Cloud Storage, which a stream writes its
// files to.
type Storage interface {
	// Bucket checks that bucket exists.
	Bucket(ctx context.Context, bucket string) error
	// Write stores one object.
	Write(ctx context.Context, bucket, object, contentType string, data []byte) error
}

// BigQuery is the instance's BigQuery, which a stream writes its tables
// to.
type BigQuery interface {
	// EnsureDataset creates project:dataset in location unless it exists.
	EnsureDataset(ctx context.Context, project, dataset, location, kmsKey string) error
	// EnsureTable creates the table with schema unless it exists; an
	// existing table gains the columns it lacks.
	EnsureTable(ctx context.Context, project, dataset, table string, schema []BQField, primaryKeys []string) error
	// Apply writes rows: appended, or, with merge set, upserted and deleted
	// by primaryKeys (a row whose datastream_metadata.is_deleted is true
	// deletes its key).
	Apply(ctx context.Context, project, dataset, table string, schema []BQField, primaryKeys []string, merge bool, rows []map[string]any) error
}

// BQField is one BigQuery column.
type BQField struct {
	Name     string
	Type     string // STRING, INT64, NUMERIC, BIGNUMERIC, FLOAT64, BOOL, BYTES, DATE, TIME, DATETIME, TIMESTAMP, JSON, RECORD
	Repeated bool
	Fields   []BQField
}

// Options are the server's connections to the rest of the instance.
type Options struct {
	// Now is the clock; nil is time.Now.
	Now func() time.Time
	// Dial connects to a source's address as a stream reaches it: from
	// the instance, or through private, a private connection's name.
	Dial func(ctx context.Context, project, location, private, host string, port int) (net.Conn, error)
	// Storage and BigQuery are the destinations; nil is not served.
	Storage  Storage
	BigQuery BigQuery
	// StaticIPs are the addresses a stream's connections leave from,
	// which FetchStaticIps answers.
	StaticIPs func() []string
	// Network checks that a VPC network exists (projects/P/global/networks/N).
	Network func(ctx context.Context, network string) error
	// Secret reads a Secret Manager secret version's payload.
	Secret func(ctx context.Context, version string) (string, error)
	// Poll is how often a stream reads its source's changes; 0 is a
	// second.
	Poll time.Duration
}

// Server serves google.cloud.datastream.v1.Datastream.
type Server struct {
	pb.UnimplementedDatastreamServer

	opts  Options
	state string

	mu       sync.Mutex
	profiles map[string]*pb.ConnectionProfile
	privates map[string]*pb.PrivateConnection
	routes   map[string]*pb.Route
	streams  map[string]*pb.Stream
	objects  map[string]*pb.StreamObject
	ops      map[string]*longrunningpb.Operation
	requests map[string]string
	// positions are each stream's CDC position, its source's own words.
	positions map[string]string
	// runners are the running streams' engines.
	runners map[string]*runner
	work    sync.WaitGroup
}

// NewServer loads the records in state ("" keeps them in memory).
func NewServer(state string, opts Options) (*Server, error) {
	s := &Server{opts: opts, state: state, runners: map[string]*runner{}}
	s.clear()
	if state != "" {
		if err := s.load(); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func (s *Server) clear() {
	s.profiles = map[string]*pb.ConnectionProfile{}
	s.privates = map[string]*pb.PrivateConnection{}
	s.routes = map[string]*pb.Route{}
	s.streams = map[string]*pb.Stream{}
	s.objects = map[string]*pb.StreamObject{}
	s.ops = map[string]*longrunningpb.Operation{}
	s.requests = map[string]string{}
	s.positions = map[string]string{}
}

// Resume restarts the streams that were RUNNING when the instance
// stopped.
func (s *Server) Resume() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, k := range sortedKeys(s.streams, "") {
		st := s.streams[k]
		if st.GetState() == pb.Stream_RUNNING || st.GetState() == pb.Stream_STARTING {
			s.startRunner(st, nil)
		}
	}
}

// Close stops every stream's engine, flushing what it has read.
func (s *Server) Close() {
	s.mu.Lock()
	var rs []*runner
	for _, r := range s.runners {
		rs = append(rs, r)
	}
	s.mu.Unlock()
	for _, r := range rs {
		r.stop()
	}
	s.work.Wait()
}

// Wait waits for the server's background work.
func (s *Server) Wait() { s.work.Wait() }

func (s *Server) now() time.Time {
	if s.opts.Now != nil {
		return s.opts.Now()
	}
	return time.Now()
}

func (s *Server) poll() time.Duration {
	if s.opts.Poll > 0 {
		return s.opts.Poll
	}
	return time.Second
}

var (
	projectRE = regexp.MustCompile(`^projects/([^/]+)$`)
	parentRE  = regexp.MustCompile(`^projects/([^/]+)/locations/([^/]+)$`)
	profileRE = regexp.MustCompile(`^projects/([^/]+)/locations/([^/]+)/connectionProfiles/([^/]+)$`)
	privateRE = regexp.MustCompile(`^projects/([^/]+)/locations/([^/]+)/privateConnections/([^/]+)$`)
	routeRE   = regexp.MustCompile(`^projects/([^/]+)/locations/([^/]+)/privateConnections/([^/]+)/routes/([^/]+)$`)
	streamRE  = regexp.MustCompile(`^projects/([^/]+)/locations/([^/]+)/streams/([^/]+)$`)
	objectRE  = regexp.MustCompile(`^projects/([^/]+)/locations/([^/]+)/streams/([^/]+)/objects/([^/]+)$`)
	opRE      = regexp.MustCompile(`^projects/([^/]+)/locations/([^/]+)/operations/([^/]+)$`)
	// idRE is a resource ID. Google's console asks for "lowercase letters,
	// numbers and hyphens", starting with a letter; the length limit, 60,
	// is UNVERIFIED (the reference names no rule).
	// Docs re-read 2026-12-16: https://docs.cloud.google.com/datastream/docs/reference/rest/v1/projects.locations.streams/create
	idRE = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,58}[a-z0-9])?$`)
	// requestRE is a request ID, "a valid UUID with the exception that
	// zero UUID is not supported" (the reference's requestId); CloudBurrow
	// accepts any letters, digits, hyphens and underscores up to 40, as
	// the client libraries send a UUID.
	requestRE = regexp.MustCompile(`^[A-Za-z0-9_-]{1,40}$`)
)

// Locations are the regions Datastream runs in.
func Locations() []string { return locations.Regions }

func validLocation(loc string) bool {
	for _, r := range locations.Regions {
		if r == loc {
			return true
		}
	}
	return false
}

// checkParent is a parent's project and location.
func checkParent(field, parent string) (string, string, error) {
	m := parentRE.FindStringSubmatch(parent)
	if m == nil {
		return "", "", apierror.InvalidArgument("%s %q must be projects/{project}/locations/{location}", field, parent)
	}
	if !validLocation(m[2]) {
		return "", "", apierror.InvalidArgument("location %q is not a Datastream location", m[2])
	}
	return m[1], m[2], nil
}

func checkID(kind, id string) error {
	if id == "" {
		return apierror.InvalidArgument("%s_id is required", kind)
	}
	if !idRE.MatchString(id) {
		return apierror.InvalidArgument("%s_id %q must be 1 to 60 lower-case letters, digits or hyphens, starting with a letter and not ending with a hyphen", kind, id)
	}
	return nil
}

func checkRequestID(id string) error {
	if id != "" && !requestRE.MatchString(id) {
		return apierror.InvalidArgument("request_id %q may contain only letters, numbers, underscores and hyphens, at most 40 characters", id)
	}
	return nil
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func uuid() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

func clone[T proto.Message](m T) T { return proto.Clone(m).(T) }

func ts(t time.Time) *timestamppb.Timestamp { return timestamppb.New(t) }

// startOp records a pending operation for target; the caller holds mu.
func (s *Server) startOp(parent, verb, target, requestID string) (*longrunningpb.Operation, error) {
	md, err := anypb.New(&pb.OperationMetadata{CreateTime: ts(s.now()), Target: target, Verb: verb, ApiVersion: "v1"})
	if err != nil {
		return nil, apierror.Wrap(err)
	}
	op := &longrunningpb.Operation{Name: parent + "/operations/operation-" + randomHex(16), Metadata: md}
	s.ops[op.Name] = op
	if requestID != "" {
		s.requests[requestID] = op.Name
	}
	return op, nil
}

// finishOp ends op with resp or err; the caller holds mu.
func (s *Server) finishOp(name string, resp proto.Message, err error, vr *pb.ValidationResult) {
	op := s.ops[name]
	if op == nil {
		return
	}
	var md pb.OperationMetadata
	if op.GetMetadata() != nil && op.GetMetadata().UnmarshalTo(&md) == nil {
		md.EndTime = ts(s.now())
		if vr != nil {
			md.ValidationResult = vr
		}
		if a, e := anypb.New(&md); e == nil {
			op.Metadata = a
		}
	}
	op.Done = true
	if err != nil {
		op.Result = &longrunningpb.Operation_Error{Error: statusOf(err)}
		return
	}
	// A delete's operation answers google.protobuf.Empty, as Google's
	// does: the clients' Wait refuses an operation with no result.
	if resp == nil {
		resp = &emptypb.Empty{}
	}
	if a, e := anypb.New(resp); e == nil {
		op.Result = &longrunningpb.Operation_Response{Response: a}
	}
}

// done records a finished operation; the caller holds mu.
func (s *Server) done(parent, verb, target, requestID string, resp proto.Message, vr *pb.ValidationResult) (*longrunningpb.Operation, error) {
	op, err := s.startOp(parent, verb, target, requestID)
	if err != nil {
		return nil, err
	}
	s.finishOp(op.Name, resp, nil, vr)
	if err := s.save(); err != nil {
		return nil, apierror.Wrap(err)
	}
	return clone(s.ops[op.Name]), nil
}

func statusOf(err error) *spb.Status {
	e := apierror.From(err)
	msg := e.Message
	if e.Code == codes.Internal && e.Cause != nil {
		msg = e.Cause.Error()
	}
	return &spb.Status{Code: int32(e.Code), Message: msg, Details: e.Details}
}

// replay is the operation an earlier request with requestID returned; the
// caller holds mu.
func (s *Server) replay(requestID string) (*longrunningpb.Operation, bool) {
	if requestID == "" {
		return nil, false
	}
	if name, ok := s.requests[requestID]; ok {
		if op, ok := s.ops[name]; ok {
			return clone(op), true
		}
	}
	return nil, false
}

func (s *Server) background(f func()) {
	s.work.Add(1)
	go func() {
		defer s.work.Done()
		f()
	}()
}

func sortedKeys[V any](m map[string]V, prefix string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		if strings.HasPrefix(k, prefix) {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

func listPage[T proto.Message](scope, filter, orderBy string, items []T, token string, size int32) ([]T, string, error) {
	out, next, err := aipfilter.ListPage(scope+"|"+filter+"|"+orderBy, filter, orderBy, items, token, int(size))
	if err != nil {
		return nil, "", apierror.InvalidArgument("%v", err)
	}
	return out, next, nil
}

func pageStrings(scope string, items []string, token string, size int32) ([]string, string, error) {
	out, next, err := aipfilter.Page(scope, items, token, int(size))
	if err != nil {
		return nil, "", apierror.InvalidArgument("invalid page_token")
	}
	return out, next, nil
}

func quotaExceeded(format string, a ...any) error {
	return &apierror.Error{Code: codes.ResourceExhausted, Message: "Quota exceeded: " + fmt.Sprintf(format, a...), Reason: "RATE_LIMIT_EXCEEDED"}
}

func unimplemented(what, why string) error {
	return apierror.Unimplemented("%s is not implemented in CloudBurrow: %s", what, why)
}

func failedPrecondition(format string, a ...any) error {
	return &apierror.Error{Code: codes.FailedPrecondition, Message: fmt.Sprintf(format, a...), Reason: "conditionNotMet"}
}

// ResetProject deletes project's records ("" everything), stopping its
// streams.
func (s *Server) ResetProject(project string) error {
	prefix := "projects/" + project + "/"
	s.mu.Lock()
	var rs []*runner
	for k, r := range s.runners {
		if project == "" || strings.HasPrefix(k, prefix) {
			rs = append(rs, r)
			delete(s.runners, k)
		}
	}
	s.mu.Unlock()
	for _, r := range rs {
		r.stop()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if project == "" {
		s.clear()
		return s.save()
	}
	for _, m := range []any{s.profiles, s.privates, s.routes, s.streams, s.objects, s.ops, s.positions} {
		switch m := m.(type) {
		case map[string]*pb.ConnectionProfile:
			deletePrefix(m, prefix)
		case map[string]*pb.PrivateConnection:
			deletePrefix(m, prefix)
		case map[string]*pb.Route:
			deletePrefix(m, prefix)
		case map[string]*pb.Stream:
			deletePrefix(m, prefix)
		case map[string]*pb.StreamObject:
			deletePrefix(m, prefix)
		case map[string]*longrunningpb.Operation:
			deletePrefix(m, prefix)
		case map[string]string:
			deletePrefix(m, prefix)
		}
	}
	return s.save()
}

func deletePrefix[V any](m map[string]V, prefix string) {
	for k := range m {
		if strings.HasPrefix(k, prefix) {
			delete(m, k)
		}
	}
}

// ---- state ----

type diskState struct {
	Profiles  []json.RawMessage `json:"connectionProfiles,omitempty"`
	Privates  []json.RawMessage `json:"privateConnections,omitempty"`
	Routes    []json.RawMessage `json:"routes,omitempty"`
	Streams   []json.RawMessage `json:"streams,omitempty"`
	Objects   []json.RawMessage `json:"objects,omitempty"`
	Ops       []json.RawMessage `json:"operations,omitempty"`
	Requests  map[string]string `json:"requests,omitempty"`
	Positions map[string]string `json:"positions,omitempty"`
}

func marshalAll[T proto.Message](m map[string]T) ([]json.RawMessage, error) {
	var out []json.RawMessage
	for _, k := range sortedKeys(m, "") {
		b, err := protojson.Marshal(m[k])
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, nil
}

func unmarshalAll[T proto.Message](raw []json.RawMessage, mk func() T, name func(T) string, into map[string]T) error {
	for _, b := range raw {
		m := mk()
		if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(b, m); err != nil {
			return err
		}
		into[name(m)] = m
	}
	return nil
}

// save writes the records; the caller holds mu. Passwords are kept, as
// Google keeps a profile's to connect with, in a file only the user
// reads.
func (s *Server) save() error {
	if s.state == "" {
		return nil
	}
	var st diskState
	var err error
	if st.Profiles, err = marshalAll(s.profiles); err != nil {
		return err
	}
	if st.Privates, err = marshalAll(s.privates); err != nil {
		return err
	}
	if st.Routes, err = marshalAll(s.routes); err != nil {
		return err
	}
	if st.Streams, err = marshalAll(s.streams); err != nil {
		return err
	}
	if st.Objects, err = marshalAll(s.objects); err != nil {
		return err
	}
	if st.Ops, err = marshalAll(s.ops); err != nil {
		return err
	}
	st.Requests, st.Positions = s.requests, s.positions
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
		return fmt.Errorf("datastream: %s: %w", s.state, err)
	}
	if err := unmarshalAll(st.Profiles, func() *pb.ConnectionProfile { return &pb.ConnectionProfile{} },
		(*pb.ConnectionProfile).GetName, s.profiles); err != nil {
		return err
	}
	if err := unmarshalAll(st.Privates, func() *pb.PrivateConnection { return &pb.PrivateConnection{} },
		(*pb.PrivateConnection).GetName, s.privates); err != nil {
		return err
	}
	if err := unmarshalAll(st.Routes, func() *pb.Route { return &pb.Route{} }, (*pb.Route).GetName, s.routes); err != nil {
		return err
	}
	if err := unmarshalAll(st.Streams, func() *pb.Stream { return &pb.Stream{} }, (*pb.Stream).GetName, s.streams); err != nil {
		return err
	}
	if err := unmarshalAll(st.Objects, func() *pb.StreamObject { return &pb.StreamObject{} }, (*pb.StreamObject).GetName, s.objects); err != nil {
		return err
	}
	if err := unmarshalAll(st.Ops, func() *longrunningpb.Operation { return &longrunningpb.Operation{} },
		(*longrunningpb.Operation).GetName, s.ops); err != nil {
		return err
	}
	if st.Requests != nil {
		s.requests = st.Requests
	}
	if st.Positions != nil {
		s.positions = st.Positions
	}
	return nil
}
