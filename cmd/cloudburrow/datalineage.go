package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"path/filepath"
	"strconv"

	lpb "cloud.google.com/go/datacatalog/lineage/apiv1/lineagepb"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/cloudburrow/cloudburrow/internal/apienable"
	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/lifecycle"
	"github.com/cloudburrow/cloudburrow/internal/service/datalineage"
	"github.com/cloudburrow/cloudburrow/internal/service/resourcemanager"
	"github.com/cloudburrow/cloudburrow/internal/telemetry"
	grpctransport "github.com/cloudburrow/cloudburrow/internal/transport/grpc"
	"github.com/cloudburrow/cloudburrow/internal/transport/rest"
)

// dataLineageAPI is the Data Lineage API's googleapis.com name.
const dataLineageAPI = "datalineage.googleapis.com"

// dataLineageSvc serves datalineage.googleapis.com v1 (the Lineage and
// Config Management services, and the Operations mixin) in the CLI
// process, gRPC and JSON on one port as Google serves both. Dataform's
// invocations send it their OpenLineage events.
type dataLineageSvc struct {
	cfg       config.Config
	tracing   *telemetry.Tracing
	calls     grpctransport.Observer
	interpose []grpc.UnaryServerInterceptor
	requests  func(rest.Request)
	// apiGate refuses calls in a project where the API is disabled
	// (#1914).
	apiGate apienable.Decider
	// registry is Resource Manager's: projects and their numbers.
	registry func() *resourcemanager.Registry
	server   *grpctransport.Server
	api      *datalineage.Server
}

func newDataLineageService(cfg config.Config) *dataLineageSvc {
	if !dataLineageEnabled(cfg) {
		return nil
	}
	return &dataLineageSvc{cfg: cfg}
}

// dataLineageEnabled is whether `up` binds the Data Lineage port: when
// BigQuery is enabled, as Google records BigQuery's and Dataform's lineage
// there.
func dataLineageEnabled(cfg config.Config) bool {
	return serviceEnabled(cfg, config.ServiceBigQuery) && cfg.Endpoints.DataLineage >= 0
}

func (s *dataLineageSvc) register(coord *lifecycle.Coordinator) {
	if s != nil {
		coord.Register(s)
	}
}

func (s *dataLineageSvc) Name() string { return "datalineage" }

// API is the server, available after Start.
func (s *dataLineageSvc) API() *datalineage.Server {
	if s == nil {
		return nil
	}
	return s.api
}

// Addr is the bound address.
func (s *dataLineageSvc) Addr() string {
	if s == nil || s.server == nil {
		return ""
	}
	return s.server.Addr()
}

func (s *dataLineageSvc) Start(ctx context.Context) error {
	state := ""
	if s.cfg.Mode == config.ModePersistent {
		state = filepath.Join(s.cfg.InstanceDir(), "datalineage.json")
	}
	opts := datalineage.Options{}
	if s.registry != nil {
		opts.Projects = lineageProjects{appHubProjects{registry: s.registry}}
	}
	api, err := datalineage.NewServer(state, opts)
	if err != nil {
		return err
	}
	s.api = api
	s.server = grpctransport.New(net.JoinHostPort(s.cfg.BindAddress, strconv.Itoa(s.cfg.Endpoints.DataLineage)))
	s.server.Observe(s.calls)
	if s.tracing != nil {
		s.server.ServerOptions(s.tracing.ServerOptions()...)
	}
	for _, i := range s.interpose {
		s.server.Interpose(i)
	}
	s.server.Gate(s.apiGate, dataLineageAPI)
	var jsonAPI http.Handler = datalineage.NewRESTHandler(api)
	if s.requests != nil {
		jsonAPI = rest.Observe(jsonAPI, s.requests)
	}
	s.server.ServeHTTP(jsonAPI)
	if err := s.server.Register(func(g *grpc.Server) { api.Register(g) }); err != nil {
		return err
	}
	return s.server.Start(ctx)
}

func (s *dataLineageSvc) Stop(ctx context.Context) error {
	if s.server == nil {
		return nil
	}
	return s.server.Stop(ctx)
}

// emit is Dataform's lineage emitter: ProcessOpenLineageRunEvent on the
// in-process server, refused as Google refuses it when the API is
// disabled in the target's project.
func (s *dataLineageSvc) emit(ctx context.Context, parent string, event *structpb.Struct) error {
	api := s.API()
	if api == nil {
		return apierror.FailedPrecondition("the Data Lineage API has not started")
	}
	if s.apiGate != nil {
		if d, off := s.apiGate.Disabled(ctx, apienable.ProjectOfName(parent), dataLineageAPI); off {
			return d.Err()
		}
	}
	_, err := api.ProcessOpenLineageRunEvent(ctx, &lpb.ProcessOpenLineageRunEventRequest{Parent: parent, OpenLineage: event})
	return err
}

// lineageProjects resolves the projects Data Lineage names through
// Resource Manager, by ID or number.
type lineageProjects struct{ p appHubProjects }

func (l lineageProjects) Number(ref string) (string, bool) {
	_, n, ok := l.p.Project(ref)
	if !ok {
		return "", false
	}
	return strconv.FormatInt(n, 10), true
}

// dataLineageResetter forgets a project's processes, runs, lineage events
// and config.
type dataLineageResetter struct{ svc *dataLineageSvc }

func (r *dataLineageResetter) Name() string { return "datalineage" }

func (r *dataLineageResetter) Reset(ctx context.Context) error { return r.ResetProject(ctx, "") }

func (r *dataLineageResetter) ResetProject(_ context.Context, project string) error {
	api := r.svc.API()
	if api == nil {
		return errors.New("the Data Lineage API has not started")
	}
	return api.ResetProject(project)
}
