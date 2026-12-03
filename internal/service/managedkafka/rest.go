package managedkafka

import (
	"context"
	"net/http"
	"regexp"
	"sort"
	"strings"

	longrunningpb "cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/genproto/googleapis/api/annotations"
	locationpb "google.golang.org/genproto/googleapis/cloud/location"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/cloudburrow/cloudburrow/internal/aipfilter"
	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/locations"
	"github.com/cloudburrow/cloudburrow/internal/paging"
	"github.com/cloudburrow/cloudburrow/internal/transport/rest"
)

// Mixins are the bindings managedkafka_v1.yaml adds: Locations and
// Operations.
func Mixins() []*annotations.HttpRule {
	return []*annotations.HttpRule{
		{Selector: "google.cloud.location.Locations.GetLocation",
			Pattern: &annotations.HttpRule_Get{Get: "/v1/{name=projects/*/locations/*}"}},
		{Selector: "google.cloud.location.Locations.ListLocations",
			Pattern: &annotations.HttpRule_Get{Get: "/v1/{name=projects/*}/locations"}},
		{Selector: "google.longrunning.Operations.CancelOperation",
			Pattern: &annotations.HttpRule_Post{Post: "/v1/{name=projects/*/locations/*/operations/*}:cancel"}, Body: "*"},
		{Selector: "google.longrunning.Operations.DeleteOperation",
			Pattern: &annotations.HttpRule_Delete{Delete: "/v1/{name=projects/*/locations/*/operations/*}"}},
		{Selector: "google.longrunning.Operations.GetOperation",
			Pattern: &annotations.HttpRule_Get{Get: "/v1/{name=projects/*/locations/*/operations/*}"}},
		{Selector: "google.longrunning.Operations.ListOperations",
			Pattern: &annotations.HttpRule_Get{Get: "/v1/{name=projects/*/locations/*}/operations"}},
	}
}

// Transcoder is the JSON API's configuration, with nothing registered.
func Transcoder() *rest.Transcoder {
	return &rest.Transcoder{Packages: []string{"google.cloud.managedkafka.v1"}, Mixins: Mixins(), SnakeCaseMasks: true, Overlay: overlay}
}

// RegistryTranscoder is the schema registry's JSON API, with nothing
// registered: the Confluent Schema Registry's REST API under a registry's
// name, whose methods answer its JSON (google.api.HttpBody) as their body,
// whose "**" bindings (config/**, mode/**) take the registry's own
// .../config and .../mode, and whose more specific bindings (schemas/types,
// schemas/ids/N/versions) win over a "**" that also matches them.
func RegistryTranscoder() *rest.Transcoder {
	return &rest.Transcoder{Packages: []string{"google.cloud.managedkafka.schemaregistry.v1"}, SnakeCaseMasks: true,
		HTTPBody: true, EmptyDoubleStar: true, BySpecificity: true}
}

// registryPathRE is a schema registry's JSON API path.
var registryPathRE = regexp.MustCompile(`^/v1/projects/[^/]+/locations/[^/]+/schemaRegistries(/|$)`)

// NewRESTHandler is the JSON API over s, the schema registry's with it.
// interceptor, when set, checks the schema registry's calls as gRPC's
// interceptors do (IAM enforcement).
func NewRESTHandler(s *Server, interceptor ...grpc.UnaryServerInterceptor) http.Handler {
	t := Transcoder()
	s.Register(t)
	rt := RegistryTranscoder()
	if len(interceptor) > 0 {
		rt.Interceptor = interceptor[0]
	}
	s.registry.Register(rt)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if registryPathRE.MatchString(r.URL.Path) {
			rt.ServeHTTP(w, r)
			return
		}
		if r.Method == http.MethodGet && r.URL.Query().Has("view") {
			v, ok := views[r.URL.Query().Get("view")]
			if !ok || !viewPathRE.MatchString(r.URL.Path) {
				// The transcoder's own refusal of the parameter.
				t.ServeHTTP(w, r)
				return
			}
			q := r.URL.Query()
			q.Del("view")
			r = r.Clone(context.WithValue(r.Context(), viewKey{}, v))
			r.URL.RawQuery = q.Encode()
		}
		if r.Method == http.MethodPatch && strings.Contains(r.URL.Query().Get("updateMask"), "[") {
			// gcloud's mask of one topic configuration, configs["KEY"]:
			// no FieldMask path, so the transcoder refuses it; the method
			// reads it from the context, the mask given to it as configs.
			q := r.URL.Query()
			raw := splitMask(q.Get("updateMask"))
			var clean []string
			for _, p := range raw {
				if configKeyRE.MatchString(p) {
					p = "configs"
				}
				clean = append(clean, p)
			}
			q.Set("updateMask", strings.Join(clean, ","))
			r = r.Clone(context.WithValue(r.Context(), maskKey{}, raw))
			r.URL.RawQuery = q.Encode()
		}
		t.ServeHTTP(w, r)
	})
}

type maskKey struct{}

// queryMask is the update mask's paths as the JSON API's query gave them,
// nil when the transcoder's mask is the request's.
func queryMask(ctx context.Context) []string {
	m, _ := ctx.Value(maskKey{}).([]string)
	return m
}

// splitMask splits a mask's paths at the commas outside brackets and
// quotes: configs["a,b"] is one path.
func splitMask(m string) []string {
	var out []string
	depth, quoted, start := 0, false, 0
	for i := 0; i < len(m); i++ {
		switch c := m[i]; {
		case c == '"':
			quoted = !quoted
		case quoted:
		case c == '[':
			depth++
		case c == ']':
			depth--
		case c == ',' && depth == 0:
			out = append(out, strings.TrimSpace(m[start:i]))
			start = i + 1
		}
	}
	return append(out, strings.TrimSpace(m[start:]))
}

// GetCluster's and ListConsumerGroups' view, which the discovery document
// has and no proto yet (overlay.go): the transcoder resolves a query
// parameter against the generated request, so the handler takes view off
// the query and gives it to the method in the context. A view of a
// consumer group list changes nothing: every group is answered whole.
var (
	viewPathRE = regexp.MustCompile(`^/v1/projects/[^/]+/locations/[^/]+/clusters/[^/]+(/consumerGroups)?$`)
	views      = map[string]int32{"CLUSTER_VIEW_UNSPECIFIED": 0, "CLUSTER_VIEW_BASIC": clusterViewBasic, "CLUSTER_VIEW_FULL": clusterViewFull,
		"0": 0, "1": clusterViewBasic, "2": clusterViewFull,
		"CONSUMER_GROUP_VIEW_UNSPECIFIED": 0, "CONSUMER_GROUP_VIEW_BASIC": 1, "CONSUMER_GROUP_VIEW_FULL": 2}
)

type viewKey struct{}

// queryView is the view the JSON API's query asked for.
func queryView(ctx context.Context) int32 {
	v, _ := ctx.Value(viewKey{}).(int32)
	return v
}

// Locations are the regions the service answers.
func Locations() []string { return append([]string(nil), locations.Regions...) }

type locationsServer struct {
	locationpb.UnimplementedLocationsServer
}

var projectRE = regexp.MustCompile(`^projects/[^/]+$`)

func (l *locationsServer) ListLocations(_ context.Context, req *locationpb.ListLocationsRequest) (*locationpb.ListLocationsResponse, error) {
	if !projectRE.MatchString(req.GetName()) {
		return nil, apierror.InvalidArgument("name %q must be projects/{project}", req.GetName())
	}
	mk := func(id string) *locationpb.Location {
		return &locationpb.Location{Name: req.GetName() + "/locations/" + id, LocationId: id, DisplayName: id}
	}
	ids, err := aipfilter.LocationIDs(req.GetFilter(), Locations(), func(id string) (*locationpb.Location, error) { return mk(id), nil })
	if err != nil {
		return nil, err
	}
	page, next, err := paging.Page("mk-locations:"+req.GetName(), ids, req.GetPageToken(), int(req.GetPageSize()))
	if err != nil {
		return nil, apierror.InvalidArgument("invalid page_token")
	}
	out := &locationpb.ListLocationsResponse{NextPageToken: next}
	for _, id := range page {
		out.Locations = append(out.Locations, mk(id))
	}
	return out, nil
}

func (l *locationsServer) GetLocation(_ context.Context, req *locationpb.GetLocationRequest) (*locationpb.Location, error) {
	m := parentRE.FindStringSubmatch(req.GetName())
	if m == nil {
		return nil, apierror.InvalidArgument("name %q must be projects/{project}/locations/{location}", req.GetName())
	}
	if !validLocation(m[2]) {
		return nil, apierror.NotFound("Location '%s' was not found", req.GetName())
	}
	return &locationpb.Location{Name: req.GetName(), LocationId: m[2], DisplayName: m[2]}, nil
}

// operationsServer serves google.longrunning.Operations for the clusters'
// operations.
type operationsServer struct {
	longrunningpb.UnimplementedOperationsServer
	s *Server
}

var opNameRE = regexp.MustCompile(`^projects/([^/]+)/locations/([^/]+)/operations/([^/]+)$`)

func (o *operationsServer) GetOperation(_ context.Context, req *longrunningpb.GetOperationRequest) (*longrunningpb.Operation, error) {
	if !opNameRE.MatchString(req.GetName()) {
		return nil, apierror.InvalidArgument("name %q must be projects/{project}/locations/{location}/operations/{operation}", req.GetName())
	}
	o.s.mu.Lock()
	defer o.s.mu.Unlock()
	rec, ok := o.s.ops[req.GetName()]
	if !ok {
		return nil, apierror.NotFound("Resource '%s' was not found", req.GetName())
	}
	return proto.Clone(rec.Op).(*longrunningpb.Operation), nil
}

// ListOperations lists a location's operations, newest first.
func (o *operationsServer) ListOperations(_ context.Context, req *longrunningpb.ListOperationsRequest) (*longrunningpb.ListOperationsResponse, error) {
	m := parentRE.FindStringSubmatch(req.GetName())
	if m == nil {
		return nil, apierror.InvalidArgument("name %q must be projects/{project}/locations/{location}", req.GetName())
	}
	o.s.mu.Lock()
	var ops []*longrunningpb.Operation
	for name, rec := range o.s.ops {
		om := opNameRE.FindStringSubmatch(name)
		if om[1] != m[1] || (m[2] != "-" && om[2] != m[2]) {
			continue
		}
		ops = append(ops, proto.Clone(rec.Op).(*longrunningpb.Operation))
	}
	o.s.mu.Unlock()
	sort.Slice(ops, func(i, j int) bool { return ops[i].GetName() > ops[j].GetName() })
	if f := strings.TrimSpace(req.GetFilter()); f != "" {
		var err error
		if ops, err = aipfilter.Apply(f, ops); err != nil {
			return nil, err
		}
	}
	page, next, err := aipfilter.Page("mk-operations:"+req.GetName()+"|"+req.GetFilter(), ops, req.GetPageToken(), pageSize(req.GetPageSize()))
	if err != nil {
		return nil, err
	}
	return &longrunningpb.ListOperationsResponse{Operations: page, NextPageToken: next}, nil
}

// DeleteOperation forgets a done operation.
func (o *operationsServer) DeleteOperation(_ context.Context, req *longrunningpb.DeleteOperationRequest) (*emptypb.Empty, error) {
	o.s.mu.Lock()
	defer o.s.mu.Unlock()
	rec, ok := o.s.ops[req.GetName()]
	if !ok {
		return nil, apierror.NotFound("Resource '%s' was not found", req.GetName())
	}
	if !rec.Op.GetDone() {
		return nil, apierror.FailedPrecondition("Operation %s is not done", req.GetName())
	}
	delete(o.s.ops, req.GetName())
	return &emptypb.Empty{}, nil
}

// CancelOperation is refused: a cluster's brokers are started or removed
// as one step, which cannot be stopped part way. UNVERIFIED what Google
// answers. Docs re-read 2026-12-02, still unanswered: https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/create-cluster.
func (o *operationsServer) CancelOperation(_ context.Context, req *longrunningpb.CancelOperationRequest) (*emptypb.Empty, error) {
	o.s.mu.Lock()
	defer o.s.mu.Unlock()
	rec, ok := o.s.ops[req.GetName()]
	if !ok {
		return nil, apierror.NotFound("Resource '%s' was not found", req.GetName())
	}
	if rec.Op.GetDone() {
		return &emptypb.Empty{}, nil
	}
	return nil, apierror.FailedPrecondition("Operation %s cannot be cancelled", req.GetName())
}
