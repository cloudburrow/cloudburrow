package vertexai

// Vector Search's REST surface and v1beta1 MatchService (#2360). The Python
// SDK's MatchingEngineIndexEndpoint queries a public endpoint through
// v1beta1's MatchService (its MatchClientWithOverride), so v1beta1's
// FindNeighbors and ReadIndexDatapoints serve what v1's do, converted
// through the JSON mapping (betabridge.go).

import (
	"context"
	"net/http"

	"cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
	betapb "cloud.google.com/go/aiplatform/apiv1beta1/aiplatformpb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"

	"github.com/cloudburrow/cloudburrow/internal/transport/rest"
)

type betaMatch struct {
	betapb.UnimplementedMatchServiceServer
	s *Server
}

func (b *betaMatch) FindNeighbors(ctx context.Context, req *betapb.FindNeighborsRequest) (*betapb.FindNeighborsResponse, error) {
	return unary(req, &aiplatformpb.FindNeighborsRequest{}, &betapb.FindNeighborsResponse{},
		func(v *aiplatformpb.FindNeighborsRequest) (*aiplatformpb.FindNeighborsResponse, error) {
			return (&matchService{s: b.s}).FindNeighbors(ctx, v)
		})
}

func (b *betaMatch) ReadIndexDatapoints(ctx context.Context, req *betapb.ReadIndexDatapointsRequest) (*betapb.ReadIndexDatapointsResponse, error) {
	return unary(req, &aiplatformpb.ReadIndexDatapointsRequest{}, &betapb.ReadIndexDatapointsResponse{},
		func(v *aiplatformpb.ReadIndexDatapointsRequest) (*aiplatformpb.ReadIndexDatapointsResponse, error) {
			return (&matchService{s: b.s}).ReadIndexDatapoints(ctx, v)
		})
}

// vectorSearchREST is the transcoder for the indexes and indexEndpoints
// paths, v1's and v1beta1's MatchService, and their operations, as
// gcloud (v1) and the Python SDK (/ui) poll them.
func (s *Server) vectorSearchREST() *rest.Transcoder {
	s.vsRESTOnce.Do(func() {
		t := &rest.Transcoder{Packages: []string{"google.cloud.aiplatform.v1", "google.cloud.aiplatform.v1beta1"}, SnakeCaseMasks: true}
		for _, c := range []string{"indexes", "indexEndpoints"} {
			for _, v := range []string{"v1", "v1beta1", "ui"} {
				t.Mixins = append(t.Mixins, opRule("/"+v+"/{name=projects/*/locations/*/"+c+"/*/operations/*}"))
			}
		}
		s.registerVectorSearch(t)
		betapb.RegisterMatchServiceServer(t, &betaMatch{s: s})
		longrunningpb.RegisterOperationsServer(t, &operations{s: s})
		s.vectors()
		s.vsTranscoder = t
	})
	return s.vsTranscoder
}

func (s *Server) serveVectorSearchREST(w http.ResponseWriter, r *http.Request) {
	s.vectorSearchREST().ServeHTTP(w, r)
}

// vectorSearchRoutes are the paths vectorSearchREST serves.
func (s *Server) vectorSearchRoutes(mux *http.ServeMux) {
	for _, c := range []string{"indexes", "indexEndpoints"} {
		for _, v := range []string{"v1", "v1beta1"} {
			mux.HandleFunc("/"+v+"/projects/{project}/locations/{location}/"+c, s.serveVectorSearchREST)
			mux.HandleFunc("/"+v+"/projects/{project}/locations/{location}/"+c+"/", s.serveVectorSearchREST)
		}
		mux.HandleFunc("GET /ui/projects/{project}/locations/{location}/"+c+"/{id}/operations/{op}", s.serveVectorSearchREST)
	}
}
