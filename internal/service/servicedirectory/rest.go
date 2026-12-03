package servicedirectory

import (
	"context"
	"net/http"
	"regexp"
	"strings"

	sdpb "cloud.google.com/go/servicedirectory/apiv1/servicedirectorypb"
	sdb1 "cloud.google.com/go/servicedirectory/apiv1beta1/servicedirectorypb"
	"google.golang.org/genproto/googleapis/api/annotations"
	locationpb "google.golang.org/genproto/googleapis/cloud/location"
	"google.golang.org/grpc"

	"github.com/cloudburrow/cloudburrow/internal/aipfilter"
	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/locations"
	"github.com/cloudburrow/cloudburrow/internal/paging"
	"github.com/cloudburrow/cloudburrow/internal/transport/rest"
)

// Prefix is the JSON API's path on the Compute Engine port: gcloud's
// servicedirectory override is http://HOST:PORT/servicedirectory/ (it
// appends v1/ or v1beta1/), the Terraform provider's
// service_directory_custom_endpoint .../servicedirectory/v1/, and a client
// library's REST transport takes http://HOST:PORT/servicedirectory.
const Prefix = "/servicedirectory/"

// GRPCPackage is the prefix of both versions' gRPC services.
const GRPCPackage = "google.cloud.servicedirectory"

// Handles is whether r is the JSON API's.
func Handles(r *http.Request) bool { return strings.HasPrefix(r.URL.Path, Prefix) }

// Register serves both versions and their locations on g.
func (s *Server) Register(g grpc.ServiceRegistrar) {
	s.RegisterAPI(g)
	locations.Register(g, &locationsServer{})
}

// RegisterAPI serves both versions' own services on g, without the
// Locations mixin.
func (s *Server) RegisterAPI(g grpc.ServiceRegistrar) {
	sdpb.RegisterRegistrationServiceServer(g, &V1{s: s})
	sdpb.RegisterLookupServiceServer(g, &V1Lookup{s: s})
	sdb1.RegisterRegistrationServiceServer(g, &V1Beta1{s: s})
	sdb1.RegisterLookupServiceServer(g, &V1Beta1Lookup{s: s})
}

type locationsServer struct {
	locationpb.UnimplementedLocationsServer
}

var (
	projectRE  = regexp.MustCompile(`^projects/[^/]+$`)
	locationRE = regexp.MustCompile(`^(projects/[^/]+)/locations/([^/]+)$`)
)

func mkLocation(project, id string) *locationpb.Location {
	return &locationpb.Location{Name: project + "/locations/" + id, LocationId: id}
}

// ListLocations answers Compute Engine's regions.
func (l *locationsServer) ListLocations(_ context.Context, req *locationpb.ListLocationsRequest) (*locationpb.ListLocationsResponse, error) {
	if !projectRE.MatchString(req.GetName()) {
		return nil, apierror.InvalidArgument("name %q must be projects/{project}", req.GetName())
	}
	ids, err := aipfilter.LocationIDs(req.GetFilter(), Locations(), func(id string) (*locationpb.Location, error) { return mkLocation(req.GetName(), id), nil })
	if err != nil {
		return nil, err
	}
	page, next, err := paging.Page("sd-locations:"+req.GetName(), ids, req.GetPageToken(), int(req.GetPageSize()))
	if err != nil {
		return nil, apierror.InvalidArgument("invalid page_token")
	}
	out := &locationpb.ListLocationsResponse{NextPageToken: next}
	for _, id := range page {
		out.Locations = append(out.Locations, mkLocation(req.GetName(), id))
	}
	return out, nil
}

func (l *locationsServer) GetLocation(_ context.Context, req *locationpb.GetLocationRequest) (*locationpb.Location, error) {
	m := locationRE.FindStringSubmatch(req.GetName())
	if m == nil {
		return nil, apierror.InvalidArgument("name %q must be projects/{project}/locations/{location}", req.GetName())
	}
	if !validLocation(m[2]) {
		return nil, apierror.NotFound("Location '%s' not found.", req.GetName())
	}
	return mkLocation(m[1], m[2]), nil
}

// Mixins are the bindings servicedirectory_v1.yaml and _v1beta1.yaml add:
// Locations.
func Mixins() []*annotations.HttpRule {
	var out []*annotations.HttpRule
	for _, v := range []string{"v1", "v1beta1"} {
		out = append(out,
			&annotations.HttpRule{Selector: "google.cloud.location.Locations.GetLocation",
				Pattern: &annotations.HttpRule_Get{Get: "/" + v + "/{name=projects/*/locations/*}"}},
			&annotations.HttpRule{Selector: "google.cloud.location.Locations.ListLocations",
				Pattern: &annotations.HttpRule_Get{Get: "/" + v + "/{name=projects/*}/locations"}})
	}
	return out
}

// Transcoder is the JSON API's configuration, with nothing registered.
func Transcoder() *rest.Transcoder {
	return &rest.Transcoder{Packages: []string{"google.cloud.servicedirectory.v1", "google.cloud.servicedirectory.v1beta1"},
		Mixins: Mixins(), SnakeCaseMasks: true}
}

// NewRESTHandler is the JSON API over s, under Prefix on the Compute
// Engine port and at the root (/v1/, /v1beta1/) on its own. wrap, when set,
// wraps the transcoder (IAM enforcement).
func NewRESTHandler(s *Server, wrap func(http.Handler) http.Handler) http.Handler {
	t := Transcoder()
	// The rate quotas (quota.go), after IAM enforcement's wrap.
	t.Interceptor = s.QuotaInterceptor
	s.Register(t)
	var h http.Handler = t
	if wrap != nil {
		h = wrap(h)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w = &quota413{ResponseWriter: w}
		r2 := r.Clone(r.Context())
		p := "/" + strings.TrimLeft(strings.TrimPrefix(r.URL.Path, strings.TrimSuffix(Prefix, "/")), "/")
		r2.URL.Path = p
		r2.URL.RawPath = ""
		h.ServeHTTP(w, r2)
	})
}

// V1API is the v1 RegistrationService over s, for in-process callers (the
// console's Permissions tabs).
func (s *Server) V1API() *V1 { return &V1{s: s} }
