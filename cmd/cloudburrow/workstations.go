package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"time"

	"cloud.google.com/go/iam/apiv1/iampb"
	"google.golang.org/grpc"

	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/hostguard"
	"github.com/cloudburrow/cloudburrow/internal/iameval"
	"github.com/cloudburrow/cloudburrow/internal/lifecycle"
	"github.com/cloudburrow/cloudburrow/internal/portrange"
	"github.com/cloudburrow/cloudburrow/internal/service/compute"
	"github.com/cloudburrow/cloudburrow/internal/service/workstations"
	"github.com/cloudburrow/cloudburrow/internal/telemetry"
	grpctransport "github.com/cloudburrow/cloudburrow/internal/transport/grpc"
	"github.com/cloudburrow/cloudburrow/internal/transport/rest"
)

// workstationsService serves Cloud Workstations (#3374) in the CLI
// process: gRPC and JSON, and the workstations' hosts (the gateway), on
// one port. Its workstations run as pods in the instance's cluster
// (workstationsBackend).
type workstationsService struct {
	cfg       config.Config
	tracing   *telemetry.Tracing
	calls     grpctransport.Observer
	interpose []grpc.UnaryServerInterceptor
	requests  func(rest.Request)
	wrapJSON  func(http.Handler) http.Handler
	// compute is Compute Engine's API (a cluster's network), nil without
	// it.
	compute func() *compute.Server
	// logw is up.log.
	logw io.Writer

	server  *grpctransport.Server
	gateway *http.Server
	api     *workstations.Server
	ca      *workstations.CA
	port    int
}

func newWorkstationsService(cfg config.Config) *workstationsService {
	if !workstationsEnabled(cfg) {
		return nil
	}
	return &workstationsService{cfg: cfg}
}

// workstationsEnabled is whether `up` binds the Cloud Workstations port.
func workstationsEnabled(cfg config.Config) bool {
	return serviceEnabled(cfg, config.ServiceWorkstations) && cfg.Endpoints.Workstations >= 0
}

func (s *workstationsService) register(coord *lifecycle.Coordinator) {
	if s != nil {
		coord.Register(s)
	}
}

func (s *workstationsService) Name() string { return "workstations" }

// API is the server, available after Start.
func (s *workstationsService) API() *workstations.Server {
	if s == nil {
		return nil
	}
	return s.api
}

// Addr is the bound address.
func (s *workstationsService) Addr() string {
	if s == nil || s.server == nil {
		return ""
	}
	return s.server.Addr()
}

// workstationsCAFile is the gateway's CA certificate's file.
func workstationsCAFile(cfg config.Config) string {
	return filepath.Join(cfg.InstanceDir(), "workstations-ca.pem")
}

func (s *workstationsService) Start(ctx context.Context) error {
	state := ""
	if s.cfg.Mode == config.ModePersistent {
		state = filepath.Join(s.cfg.InstanceDir(), "workstations.json")
	}
	ca, err := workstations.LoadCA(s.cfg.InstanceDir())
	if err != nil {
		return fmt.Errorf("the Cloud Workstations gateway's CA: %w", err)
	}
	s.ca = ca
	ln, err := portrange.ListenContext(ctx, "tcp", net.JoinHostPort(s.cfg.BindAddress, strconv.Itoa(s.cfg.Endpoints.Workstations)))
	if err != nil {
		return fmt.Errorf("bind Cloud Workstations: %w", err)
	}
	s.port = ln.Addr().(*net.TCPAddr).Port
	backend, err := newWorkstationsBackend(s.cfg, s.logw)
	if err != nil {
		_ = ln.Close()
		return err
	}
	opts := workstations.Options{Backend: backend,
		Gateway: func() string { return workstations.HostDomain + ":" + strconv.Itoa(s.port) }}
	if s.compute != nil {
		get := s.compute
		opts.Network = func(_ context.Context, project, network, subnetwork string) error {
			c := get()
			if c == nil {
				return errors.New("Compute Engine has not started")
			}
			if network != "" && !c.HasNetwork(network, project) {
				return fmt.Errorf("the network %s does not exist", network)
			}
			_ = subnetwork
			return nil
		}
	}
	api, err := workstations.NewServer(state, opts)
	if err != nil {
		_ = ln.Close()
		return err
	}
	s.api = api
	apiLn, gwLn := workstations.Split(ln, ca.TLSConfig())
	s.server = grpctransport.New(ln.Addr().String())
	s.server.UseListener(apiLn)
	s.server.Observe(s.calls)
	if s.tracing != nil {
		s.server.ServerOptions(s.tracing.ServerOptions()...)
	}
	for _, i := range s.interpose {
		s.server.Interpose(i)
	}
	var jsonAPI http.Handler = workstations.NewRESTHandler(api)
	if s.wrapJSON != nil {
		jsonAPI = s.wrapJSON(jsonAPI)
	}
	if s.requests != nil {
		jsonAPI = rest.Observe(jsonAPI, s.requests)
	}
	s.server.ServeHTTP(jsonAPI)
	if err := s.server.Register(func(g *grpc.Server) { api.Register(g) }); err != nil {
		_ = ln.Close()
		return err
	}
	if err := s.server.Start(ctx); err != nil {
		_ = ln.Close()
		return err
	}
	s.gateway = &http.Server{Handler: hostguard.WrapHost(api.Gateway()), ReadHeaderTimeout: 30 * time.Second}
	go func() { _ = s.gateway.Serve(gwLn) }()
	// The workstations that ran when CloudBurrow stopped are taken back
	// (or marked STOPPED), and the timeouts are kept from then on.
	go func() {
		api.Resume(context.Background())
		api.Run()
	}()
	return nil
}

func (s *workstationsService) Stop(ctx context.Context) error {
	var errs []error
	if s.gateway != nil {
		errs = append(errs, s.gateway.Shutdown(ctx))
	}
	if s.server != nil {
		errs = append(errs, s.server.Stop(ctx))
	}
	if s.api != nil {
		s.api.Close()
	}
	return errors.Join(errs...)
}

// workstationsResetter forgets the records and stops the workstations.
type workstationsResetter struct{ svc *workstationsService }

func (r *workstationsResetter) Name() string { return "workstations" }

func (r *workstationsResetter) Reset(ctx context.Context) error { return r.ResetProject(ctx, "") }

func (r *workstationsResetter) ResetProject(ctx context.Context, project string) error {
	api := r.svc.API()
	if api == nil {
		return errors.New("the Cloud Workstations API has not started")
	}
	return api.ResetProject(ctx, project)
}

// useIAMEnforcementWorkstations checks Cloud Workstations' callers
// (#3374): each method's documented permission (iameval.Workstations),
// over gRPC and JSON, on the project's policy and the workstation
// configuration's and workstation's own.
func useIAMEnforcementWorkstations(e *iameval.Enforcer, s *workstationsService) {
	if s == nil || e == nil {
		return
	}
	s.interpose = append(s.interpose, e.Interceptor(iameval.Workstations))
	s.wrapJSON = jsonEnforcer(e, iameval.Workstations, workstations.Mixins())
	e.Policies[iameval.Workstations.Name] = iameval.GRPCPolicyGetter(func() func(context.Context, *iampb.GetIamPolicyRequest) (*iampb.Policy, error) {
		api := s.API()
		if api == nil {
			return nil
		}
		return api.IAMPolicy().GetIamPolicy
	})
}
