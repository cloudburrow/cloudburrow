// Package dataplex serves Dataplex Universal Catalog's API v1
// (dataplex.googleapis.com, #3041), part one: lakes, zones and assets
// (DataplexService), the metadata API's entities and partitions
// (MetadataService), and their long-running operations. Google's three
// Dataplex Dataflow templates (Dataplex_BigQuery_to_GCS,
// Dataplex_File_Format_Conversion and Dataplex_JDBC_Ingestion, module
// v2/dataplex) call exactly these through their CloudDataplex REST client:
// zones.get, assets.get, entities list/get (view FULL)/create/update and
// partitions list/create/delete.
//
// As Google documents them (the v1 protos' comments, which are the REST
// reference's text, and https://docs.cloud.google.com/dataplex/docs, read
// 2026-12-16):
//
//   - lake, zone and asset IDs are lower-case letters, digits and hyphens,
//     starting with a letter and ending with a letter or digit, 1 to 63
//     characters; a zone ID is not one of the reserved default and
//     global-temp;
//   - a zone has a type (RAW or CURATED), a resource spec's location type
//     and a discovery spec, all required; an asset a resource spec naming a
//     Cloud Storage bucket or a BigQuery dataset, immutable;
//   - a lake cannot be deleted while it has zones, a zone while it has
//     assets (DeleteLake's and DeleteZone's comments);
//   - an entity's ID is letters, digits and underscores, at most 256; its
//     type, asset, data path and system are immutable; its etag is required
//     to update or delete it; list responses carry no schema, GetEntity's
//     SCHEMA and FULL views do; ListEntities's page size defaults to 100
//     and is at most 500, as is ListPartitions's;
//   - a partition's values correspond to its entity's partition fields;
//     its name is the entity's followed by /partitions/ and the values
//     joined by "/".
//
// The templates' own code is evidence for two answers the reference does
// not give: an entity ID already taken in the zone is ALREADY_EXISTS (HTTP
// 409, DataplexUtils.createEntityWithUniqueId), and a partition whose
// values are taken is an HTTP 400 whose message says "already exists"
// (DefaultDataplexClient.createOrUpdatePartition); changing the number of
// an entity's partition fields is refused with "The number of the
// partition fields N is inconsistent with the current count M"
// (DataplexBigQueryToGcs.createNewEntity's comment quotes it).
//
// Data quality and data profile scans (DataScanService) are #3064's, in
// datascans.go.
//
// Not served yet (UNIMPLEMENTED): discovery (a zone or asset whose
// discovery spec is enabled is refused), tasks and jobs, the
// catalog (entry groups, entries, aspect and entry types), content, data
// taxonomies, glossaries and data products, CMEK configs. What the docs
// leave unsaid is marked UNVERIFIED where it is decided.
// Proto re-read 2026-12-16: google/cloud/dataplex/v1 in cloud.google.com/go/dataplex v1.39.0.
package dataplex

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	pb "cloud.google.com/go/dataplex/apiv1/dataplexpb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/cloudburrow/cloudburrow/internal/paging"
	"github.com/cloudburrow/cloudburrow/internal/store"
)

// Service is the API's name.
const Service = "dataplex.googleapis.com"

// Package is the API's proto package, whose HTTP bindings are transcoded.
const Package = "google.cloud.dataplex.v1"

// keyPrefix prefixes every store key.
const keyPrefix = "dataplex/"

// Projects resolves a project ID or number.
type Projects interface {
	// Project is the ID and number of the project ref names; ok is false
	// when there is no such project.
	Project(ref string) (id string, number int64, ok bool)
}

// Server is the Dataplex API: DataplexService and MetadataService, with
// the Operations its long-running methods return.
type Server struct {
	pb.UnimplementedDataplexServiceServer
	st       store.Store
	now      func() time.Time
	projects Projects

	mu sync.Mutex
	// pending are the operations not yet done, by name: each finishes the
	// first time anything is asked of the API after it was returned.
	pending map[string]func() (proto.Message, error)
	// ops are every operation returned, by name (bounded, oldest first
	// dropped).
	ops   map[string]*longrunningpb.Operation
	order []string
	seq   int64

	// wh runs the data scans (#3064) and mail sends their notification
	// reports; jobState is the data scan jobs in flight.
	wh   Warehouse
	mail Mailer
	jobState
}

// NewServer keeps the API's resources in st. projects, when set, resolves
// a project ID or number in a name; nil accepts every project as given.
func NewServer(st store.Store, projects Projects) *Server {
	return &Server{st: st, now: time.Now, projects: projects, pending: map[string]func() (proto.Message, error){},
		ops: map[string]*longrunningpb.Operation{}, jobState: jobState{running: map[string]map[string]context.CancelFunc{},
			cancelled: map[string]bool{}, scanLocks: map[string]*sync.Mutex{}}}
}

// Desc is DataplexService's gRPC description.
func Desc() *grpc.ServiceDesc { return &pb.DataplexService_ServiceDesc }

// MetadataDesc is MetadataService's.
func MetadataDesc() *grpc.ServiceDesc { return &pb.MetadataService_ServiceDesc }

// Metadata is the MetadataService the server serves.
func (s *Server) Metadata() pb.MetadataServiceServer { return metadataServer{s: s} }

// Operations is the Operations service for the API's operations.
func (s *Server) Operations() longrunningpb.OperationsServer { return opsServer{s: s} }

// OwnsOperation says whether name is one of the API's operations, or the
// location its operations are listed under: projects/P/locations/L
// [/operations/ID].
func OwnsOperation(name string) bool {
	return opNameRE.MatchString(name) || locRE.MatchString(name)
}

var (
	idRE      = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,61}[a-z0-9])?$`)
	entityID  = regexp.MustCompile(`^[a-zA-Z0-9_]{1,256}$`)
	locRE     = regexp.MustCompile(`^projects/([^/]+)/locations/([^/]+)$`)
	lakeRE    = regexp.MustCompile(`^projects/([^/]+)/locations/([^/]+)/lakes/([^/]+)$`)
	zoneRE    = regexp.MustCompile(`^projects/([^/]+)/locations/([^/]+)/lakes/([^/]+)/zones/([^/]+)$`)
	assetRE   = regexp.MustCompile(`^projects/([^/]+)/locations/([^/]+)/lakes/([^/]+)/zones/([^/]+)/assets/([^/]+)$`)
	entityRE  = regexp.MustCompile(`^projects/([^/]+)/locations/([^/]+)/lakes/([^/]+)/zones/([^/]+)/entities/([^/]+)$`)
	partRE    = regexp.MustCompile(`^(projects/[^/]+/locations/[^/]+/lakes/[^/]+/zones/[^/]+/entities/[^/]+)/partitions/(.+)$`)
	opNameRE  = regexp.MustCompile(`^projects/([^/]+)/locations/([^/]+)/operations/([^/]+)$`)
	mimeRE    = regexp.MustCompile(`^[a-zA-Z0-9.+-]+/[a-zA-Z0-9.+-]+$`)
	reserved  = map[string]bool{"default": true, "global-temp": true}
	maxLabels = 64
)

const (
	maxDisplayName = 256
	maxDescription = 1024
	// defaultPage and maxPage are ListEntities's and ListPartitions's
	// page sizes (100 by default, at most 500, larger values truncated).
	defaultPage = 100
	maxPage     = 500
	// maxOps bounds the operations kept.
	maxOps = 2000
)

// regions are the locations Dataplex serves lakes in (UNVERIFIED as a
// whole list: the locations page names Google Cloud regions; a lake's
// location_id "refers to a Google Cloud region").
// Proto re-read 2026-12-16: google/cloud/dataplex/v1 in cloud.google.com/go/dataplex v1.39.0.
var regions = map[string]bool{}

func init() {
	for _, r := range []string{"africa-south1",
		"asia-east1", "asia-east2", "asia-northeast1", "asia-northeast2", "asia-northeast3",
		"asia-south1", "asia-south2", "asia-southeast1", "asia-southeast2",
		"australia-southeast1", "australia-southeast2",
		"europe-central2", "europe-north1", "europe-southwest1",
		"europe-west1", "europe-west10", "europe-west12", "europe-west2", "europe-west3",
		"europe-west4", "europe-west6", "europe-west8", "europe-west9",
		"me-central1", "me-central2", "me-west1",
		"northamerica-northeast1", "northamerica-northeast2", "northamerica-south1",
		"southamerica-east1", "southamerica-west1",
		"us-central1", "us-east1", "us-east4", "us-east5", "us-south1",
		"us-west1", "us-west2", "us-west3", "us-west4"} {
		regions[r] = true
	}
}

// Regions are the locations lakes can be created in, sorted.
func Regions() []string {
	out := make([]string, 0, len(regions))
	for r := range regions {
		out = append(out, r)
	}
	sort.Strings(out)
	return out
}

func invalid(format string, a ...any) error {
	return status.Errorf(codes.InvalidArgument, format, a...)
}

func notFound(kind, name string) error {
	return status.Errorf(codes.NotFound, "%s %s not found.", kind, name)
}

// project canonicalizes a project ID or number: names keep the form the
// caller wrote (UNVERIFIED: the reference spells
// projects/{project_number}, its examples a project ID), and both forms
// name the same resource.
// Proto re-read 2026-12-16: google/cloud/dataplex/v1 in cloud.google.com/go/dataplex v1.39.0.
func (s *Server) project(ref string) (key string, err error) {
	if s.projects == nil {
		return ref, nil
	}
	id, _, ok := s.projects.Project(ref)
	if !ok {
		return "", status.Errorf(codes.NotFound, "Project %s not found.", ref)
	}
	return id, nil
}

// projectNumber is ref's number, or "" when it cannot be resolved.
func (s *Server) projectNumber(ref string) string {
	if s.projects == nil {
		if _, err := strconv.ParseInt(ref, 10, 64); err == nil {
			return ref
		}
		return ""
	}
	_, n, ok := s.projects.Project(ref)
	if !ok {
		return ""
	}
	return strconv.FormatInt(n, 10)
}

func (s *Server) location(project, loc string) (string, error) {
	p, err := s.project(project)
	if err != nil {
		return "", err
	}
	if !regions[loc] {
		return "", invalid("Location %q is not a Google Cloud region Dataplex serves.", loc)
	}
	return p, nil
}

func checkID(what, id string) error {
	if !idRE.MatchString(id) {
		return invalid("Invalid %s_id %q: it must contain only lowercase letters, numbers and hyphens, start with a letter, end with a number or a letter, and be between 1-63 characters.", what, id)
	}
	return nil
}

func checkCommon(display, description string, labels map[string]string) error {
	if len([]rune(display)) > maxDisplayName {
		return invalid("display_name must be at most %d characters.", maxDisplayName)
	}
	if len([]rune(description)) > maxDescription {
		return invalid("description must be at most %d characters.", maxDescription)
	}
	if len(labels) > maxLabels {
		return invalid("A resource can have at most %d labels.", maxLabels)
	}
	return nil
}

func newUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

func (s *Server) ts() *timestamppb.Timestamp { return timestamppb.New(s.now().UTC()) }

// --- Store.

func (s *Server) load(k string, into proto.Message) error {
	b, err := s.st.Get(k)
	if err != nil {
		return err
	}
	return protojson.Unmarshal(b, into)
}

func (s *Server) save(k string, m proto.Message) error {
	b, err := protojson.Marshal(m)
	if err != nil {
		return err
	}
	return s.st.Put(k, b)
}

func (s *Server) exists(k string) (bool, error) {
	if _, err := s.st.Get(k); err == nil {
		return true, nil
	} else if errors.Is(err, store.ErrNotFound) {
		return false, nil
	} else {
		return false, err
	}
}

// keys lists the direct children under prefix (no deeper "/").
func (s *Server) keys(prefix string) ([]string, error) {
	all, err := s.st.List(prefix)
	if err != nil {
		return nil, err
	}
	out := all[:0]
	for _, k := range all {
		if !strings.Contains(k[len(prefix):], "/") {
			out = append(out, k)
		}
	}
	return out, nil
}

func (s *Server) del(k string) error {
	if err := s.st.Delete(k); err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	return nil
}

// ResetProject deletes a project's lakes and what is in them, or every
// resource when project is "".
func (s *Server) ResetProject(project string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Resources are keyed by project ID. A number is resolved to its ID; an
	// ID is used as given, without asking Resource Manager, which would
	// register it: a purge resets a project after its record is gone
	// (#3086).
	if _, err := strconv.ParseInt(project, 10, 64); err == nil && project != "" {
		if p, err := s.project(project); err == nil {
			project = p
		}
	}
	if err := s.resetScans(project); err != nil {
		return err
	}
	for _, kind := range []string{"lake", "zone", "asset", "entity", "partition"} {
		prefix := keyPrefix + kind + "/"
		if project != "" {
			prefix += project + "/"
		}
		ks, err := s.st.List(prefix)
		if err != nil {
			return err
		}
		for _, k := range ks {
			if err := s.del(k); err != nil {
				return err
			}
		}
	}
	return nil
}

// --- Operations.

// startOp returns a new operation for verb on target in project/location,
// not done: finish runs the first time anything is asked of the API after
// it (settle), and its result is the operation's response.
func (s *Server) startOp(project, location, target, verb string, finish func() (proto.Message, error)) (*longrunningpb.Operation, error) {
	s.seq++
	name := fmt.Sprintf("projects/%s/locations/%s/operations/operation-%d-%s", project, location, s.now().UnixMilli(), newUID()[:8]+strconv.FormatInt(s.seq, 10))
	md, err := anypb.New(&pb.OperationMetadata{CreateTime: s.ts(), Target: target, Verb: verb, ApiVersion: "v1"})
	if err != nil {
		return nil, err
	}
	op := &longrunningpb.Operation{Name: name, Metadata: md}
	s.ops[name] = op
	s.order = append(s.order, name)
	if len(s.order) > maxOps {
		old := s.order[0]
		s.order = s.order[1:]
		if _, busy := s.pending[old]; !busy {
			delete(s.ops, old)
		}
	}
	s.pending[name] = finish
	return proto.Clone(op).(*longrunningpb.Operation), nil
}

// settle finishes every pending operation. Called, with mu held, before
// each method does anything else, so a resource a long-running method
// changes is in its final state for whatever is asked next, while the
// operation the method returned was not yet done.
func (s *Server) settle() {
	if len(s.pending) == 0 {
		return
	}
	names := make([]string, 0, len(s.pending))
	for n := range s.pending {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		finish := s.pending[n]
		delete(s.pending, n)
		op := s.ops[n]
		if op == nil {
			continue
		}
		resp, err := finish()
		md := &pb.OperationMetadata{}
		_ = op.GetMetadata().UnmarshalTo(md)
		md.EndTime = s.ts()
		if a, e := anypb.New(md); e == nil {
			op.Metadata = a
		}
		op.Done = true
		if err != nil {
			st, _ := status.FromError(err)
			op.Result = &longrunningpb.Operation_Error{Error: st.Proto()}
			continue
		}
		if resp == nil {
			resp = &emptypb.Empty{}
		}
		a, e := anypb.New(resp)
		if e != nil {
			op.Result = &longrunningpb.Operation_Error{Error: status.New(codes.Internal, e.Error()).Proto()}
			continue
		}
		op.Result = &longrunningpb.Operation_Response{Response: a}
	}
}

type opsServer struct {
	longrunningpb.UnimplementedOperationsServer
	s *Server
}

func (o opsServer) GetOperation(_ context.Context, req *longrunningpb.GetOperationRequest) (*longrunningpb.Operation, error) {
	s := o.s
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settle()
	op, ok := s.ops[req.GetName()]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "Operation %s not found.", req.GetName())
	}
	return proto.Clone(op).(*longrunningpb.Operation), nil
}

func (o opsServer) ListOperations(_ context.Context, req *longrunningpb.ListOperationsRequest) (*longrunningpb.ListOperationsResponse, error) {
	s := o.s
	m := locRE.FindStringSubmatch(req.GetName())
	if m == nil {
		return nil, invalid("Invalid name %q: it must be projects/PROJECT/locations/LOCATION.", req.GetName())
	}
	if req.GetFilter() != "" {
		return nil, status.Error(codes.Unimplemented, "ListOperations filter is not supported.")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settle()
	prefix := req.GetName() + "/operations/"
	var names []string
	for _, n := range s.order {
		if strings.HasPrefix(n, prefix) {
			names = append(names, n)
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names)))
	page, next, err := pageOf(req.GetName()+"|ops", names, req.GetPageToken(), req.GetPageSize(), defaultPage, maxPage)
	if err != nil {
		return nil, err
	}
	resp := &longrunningpb.ListOperationsResponse{NextPageToken: next}
	for _, n := range page {
		resp.Operations = append(resp.Operations, proto.Clone(s.ops[n]).(*longrunningpb.Operation))
	}
	return resp, nil
}

func (o opsServer) DeleteOperation(_ context.Context, req *longrunningpb.DeleteOperationRequest) (*emptypb.Empty, error) {
	s := o.s
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settle()
	if _, ok := s.ops[req.GetName()]; !ok {
		return nil, status.Errorf(codes.NotFound, "Operation %s not found.", req.GetName())
	}
	delete(s.ops, req.GetName())
	for i, n := range s.order {
		if n == req.GetName() {
			s.order = append(s.order[:i], s.order[i+1:]...)
			break
		}
	}
	return &emptypb.Empty{}, nil
}

// CancelOperation: every operation is done by the time it can be named
// again, and cancelling a done operation does nothing (google.longrunning's
// contract: "If the server doesn't support this method, it returns
// UNIMPLEMENTED"; a finished one is left as it is).
func (o opsServer) CancelOperation(_ context.Context, req *longrunningpb.CancelOperationRequest) (*emptypb.Empty, error) {
	s := o.s
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settle()
	if _, ok := s.ops[req.GetName()]; !ok {
		return nil, status.Errorf(codes.NotFound, "Operation %s not found.", req.GetName())
	}
	return &emptypb.Empty{}, nil
}

// pageOf pages keys (already in order) with an opaque token bound to scope.
func pageOf(scope string, keys []string, token string, size int32, def, max int) ([]string, string, error) {
	if size < 0 {
		return nil, "", invalid("page_size must not be negative.")
	}
	n := int(size)
	if n == 0 {
		n = def
	}
	if n > max {
		n = max
	}
	start := 0
	if token != "" {
		after, err := paging.DecodeToken(scope, token)
		if err != nil {
			return nil, "", invalid("Invalid page_token.")
		}
		if start, err = strconv.Atoi(after); err != nil || start < 0 {
			return nil, "", invalid("Invalid page_token.")
		}
	}
	start = min(start, len(keys))
	end := min(start+n, len(keys))
	next := ""
	if end < len(keys) {
		next = paging.EncodeToken(scope, strconv.Itoa(end))
	}
	return keys[start:end], next, nil
}

// Impl is one gRPC service of the API and its implementation.
type Impl struct {
	Desc *grpc.ServiceDesc
	Impl any
}

// The services not served yet: each method answers UNIMPLEMENTED.
type (
	catalogService struct {
		pb.UnimplementedCatalogServiceServer
	}
	dataTaxonomyService struct {
		pb.UnimplementedDataTaxonomyServiceServer
	}
	businessGlossaryService struct {
		pb.UnimplementedBusinessGlossaryServiceServer
	}
	dataProductService struct {
		pb.UnimplementedDataProductServiceServer
	}
	cmekService struct {
		pb.UnimplementedCmekServiceServer
	}
)

// Services are the API's gRPC services: DataplexService, MetadataService
// and DataScanService (#3064) served, the others (catalog, data
// taxonomies, business glossaries, data products, CMEK) registered so
// each of their methods answers UNIMPLEMENTED rather than not found.
func (s *Server) Services() []Impl {
	return []Impl{
		{Desc(), s},
		{MetadataDesc(), s.Metadata()},
		{&pb.CatalogService_ServiceDesc, catalogService{}},
		{&pb.DataScanService_ServiceDesc, s.DataScans()},
		{&pb.DataTaxonomyService_ServiceDesc, dataTaxonomyService{}},
		{&pb.BusinessGlossaryService_ServiceDesc, businessGlossaryService{}},
		{&pb.DataProductService_ServiceDesc, dataProductService{}},
		{&pb.CmekService_ServiceDesc, cmekService{}},
	}
}
