package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/iameval"
	"github.com/cloudburrow/cloudburrow/internal/lifecycle"
	"github.com/cloudburrow/cloudburrow/internal/metadata"
	"github.com/cloudburrow/cloudburrow/internal/netfwd"
	"github.com/cloudburrow/cloudburrow/internal/service/compute"
	"github.com/cloudburrow/cloudburrow/internal/service/managedkafka"
	"github.com/cloudburrow/cloudburrow/internal/telemetry"
	grpctransport "github.com/cloudburrow/cloudburrow/internal/transport/grpc"
	"github.com/cloudburrow/cloudburrow/internal/transport/rest"
)

// managedKafkaService serves Managed Service for Apache Kafka (#2358) in
// the CLI process: the API, gRPC and JSON on one port, and the clusters'
// SASL_SSL front on another. Each cluster's three brokers run in the
// instance's cluster, reached through a tunnel each.
type managedKafkaService struct {
	cfg       config.Config
	tracing   *telemetry.Tracing
	calls     grpctransport.Observer
	interpose []grpc.UnaryServerInterceptor
	requests  func(rest.Request)
	// wrapJSON wraps the JSON API (IAM enforcement); nil is none.
	wrapJSON func(http.Handler) http.Handler
	// creds are the instance's credentials, whose access tokens the
	// front accepts.
	creds *metadata.Credentials
	// enforcer checks managedkafka.clusters.connect with
	// --iam-enforcement=on.
	enforcer *iameval.Enforcer
	// compute is Compute Engine, whose subnetworks a cluster names; nil
	// without it.
	compute func() *compute.Server
	logf    func(format string, args ...any)

	server *grpctransport.Server
	api    *managedkafka.Server
	front  *managedkafka.Front
	prov   *managedKafkaProvisioner
	cancel context.CancelFunc
}

func newManagedKafkaService(cfg config.Config) *managedKafkaService {
	if !managedKafkaEnabled(cfg) {
		return nil
	}
	return &managedKafkaService{cfg: cfg}
}

// managedKafkaEnabled is whether `up` binds the Managed Service for Apache
// Kafka ports.
func managedKafkaEnabled(cfg config.Config) bool {
	return serviceEnabled(cfg, config.ServiceManagedKafka) && cfg.Endpoints.ManagedKafka >= 0 && cfg.Endpoints.ManagedKafkaBroker >= 0
}

func (s *managedKafkaService) register(coord *lifecycle.Coordinator) {
	if s != nil {
		coord.Register(s)
	}
}

func (s *managedKafkaService) Name() string { return "managedkafka" }

// API is the server, available after Start.
func (s *managedKafkaService) API() *managedkafka.Server {
	if s == nil {
		return nil
	}
	return s.api
}

// Addr is the API's bound address.
func (s *managedKafkaService) Addr() string {
	if s == nil || s.server == nil {
		return ""
	}
	return s.server.Addr()
}

// BrokersAddr is the front's bound address.
func (s *managedKafkaService) BrokersAddr() string {
	if s == nil || s.front == nil {
		return ""
	}
	return s.front.Addr()
}

// managedKafkaCAFile is where the front's CA is, for clients to trust.
func managedKafkaCAFile(cfg config.Config) string {
	return filepath.Join(cfg.InstanceDir(), managedkafka.CAFile)
}

func (s *managedKafkaService) Start(ctx context.Context) error {
	state := ""
	if s.cfg.Mode == config.ModePersistent {
		state = filepath.Join(s.cfg.InstanceDir(), "managedkafka.json")
	}
	bg, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	s.prov = newManagedKafkaProvisioner(s.cfg, bg)
	opts := managedkafka.Options{Provisioner: s.prov, State: state}
	if s.compute != nil {
		opts.Subnets = func(_ context.Context, subnet string) (string, error) {
			api := s.compute()
			if api == nil {
				return "", errors.New("Compute Engine has not started")
			}
			p := strings.Split(subnet, "/")
			network, ok := api.Subnetwork(subnet, p[1], p[3])
			if !ok {
				return "", apierror.NotFound("The subnetwork %s was not found", subnet)
			}
			return network, nil
		}
	}
	api, err := managedkafka.NewServer(opts)
	if err != nil {
		return err
	}
	s.api = api
	front, err := managedkafka.NewFront(api, net.JoinHostPort(s.cfg.BindAddress, strconv.Itoa(s.cfg.Endpoints.ManagedKafkaBroker)),
		managedkafka.FrontOptions{Dir: s.cfg.InstanceDir(), Authorize: s.authorize, Logf: s.logf})
	if err != nil {
		return fmt.Errorf("the Managed Service for Apache Kafka brokers' listener: %w", err)
	}
	s.front = front
	s.prov.frontPort = front.Port()
	api.Restore()
	go func() {
		if s.prov.waitCluster(bg) {
			s.prov.tidy(bg, api.Servers())
		}
	}()
	s.server = grpctransport.New(net.JoinHostPort(s.cfg.BindAddress, strconv.Itoa(s.cfg.Endpoints.ManagedKafka)))
	s.server.Observe(s.calls)
	if s.tracing != nil {
		s.server.ServerOptions(s.tracing.ServerOptions()...)
	}
	for _, i := range s.interpose {
		s.server.Interpose(i)
	}
	var jsonAPI http.Handler = managedkafka.NewRESTHandler(api)
	if s.wrapJSON != nil {
		jsonAPI = s.wrapJSON(jsonAPI)
	}
	if s.requests != nil {
		jsonAPI = rest.Observe(jsonAPI, s.requests)
	}
	s.server.ServeHTTP(jsonAPI)
	if err := s.server.Register(func(g *grpc.Server) { api.Register(g) }); err != nil {
		return err
	}
	return s.server.Start(ctx)
}

// authorize checks a client's access token at the front: one this
// instance minted, unexpired, whose principal, with
// --iam-enforcement=on, holds managedkafka.clusters.connect on the
// cluster (roles/managedkafka.client grants it).
func (s *managedKafkaService) authorize(ctx context.Context, cluster, token string) (string, error) {
	if s.creds == nil {
		return "", errors.New("this instance has no credentials to check the access token against")
	}
	email, ok := s.creds.TokenAccount(token, time.Now())
	if !ok {
		return "", errors.New("the access token is not valid or has expired")
	}
	if err := s.enforcer.Authorize(ctx, iameval.ManagedKafka, token, "managedkafka.clusters.connect", cluster); err != nil {
		return "", fmt.Errorf("%s does not have managedkafka.clusters.connect on %s", email, cluster)
	}
	return email, nil
}

func (s *managedKafkaService) Stop(ctx context.Context) error {
	var err error
	if s.server != nil {
		err = s.server.Stop(ctx)
	}
	if s.front != nil {
		_ = s.front.Close()
	}
	if s.api != nil {
		s.api.Close()
	}
	if s.prov != nil {
		s.prov.stopTunnels(ctx)
	}
	if s.cancel != nil {
		s.cancel()
	}
	return err
}

// managedKafkaResetter deletes the clusters and their brokers.
type managedKafkaResetter struct{ svc *managedKafkaService }

func (r *managedKafkaResetter) Name() string { return "managedkafka" }

func (r *managedKafkaResetter) Reset(ctx context.Context) error { return r.ResetProject(ctx, "") }

func (r *managedKafkaResetter) ResetProject(ctx context.Context, project string) error {
	api := r.svc.API()
	if api == nil {
		return errors.New("Managed Service for Apache Kafka has not started")
	}
	return api.ResetProject(ctx, project)
}

// managedKafkaProvisioner runs a cluster's brokers (#2358): a Deployment
// and Service each (components.KafkaBroker), on a volume of its own in
// persistent mode, and a tunnel each from the host to its client
// listener, which the front carries authenticated clients to.
type managedKafkaProvisioner struct {
	cfg       config.Config
	installer *components.Installer
	bg        context.Context
	// frontPort is the port the brokers advertise: the front's.
	frontPort int

	mu      sync.Mutex
	tunnels map[string]*netfwd.Forwarder
}

func newManagedKafkaProvisioner(cfg config.Config, bg context.Context) *managedKafkaProvisioner {
	return &managedKafkaProvisioner{cfg: cfg, bg: bg, tunnels: map[string]*netfwd.Forwarder{},
		installer: &components.Installer{Kubeconfig: cfg.KubeconfigPath(), Namespace: cfg.Cluster.Namespace, Instance: cfg.Name}}
}

// managedKafkaReadyTimeout bounds the brokers' rollout, which pulls the
// image the first time.
const managedKafkaReadyTimeout = 6 * time.Minute

// waitCluster returns once the instance's cluster answers, so its brokers
// can be applied.
func (p *managedKafkaProvisioner) waitCluster(ctx context.Context) bool {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		if _, err := p.installer.Kubectl(ctx, "get", "namespace", p.cfg.Cluster.Namespace, "-o", "name"); err == nil {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-t.C:
		}
	}
}

// Provision applies the brokers, waits for their rollout, and opens their
// tunnels.
func (p *managedKafkaProvisioner) Provision(ctx context.Context, spec managedkafka.Spec) ([]string, string, error) {
	if !p.waitCluster(ctx) {
		return nil, "", ctx.Err()
	}
	var backends []components.Backend
	for i := 0; i < managedkafka.Brokers; i++ {
		backends = append(backends, components.KafkaBroker(components.KafkaBrokerSettings{
			Name: spec.BrokerName(i), Name0: spec.BrokerName(0), Namespace: p.cfg.Cluster.Namespace, NodeID: i,
			ClusterID: spec.KafkaClusterID, Advertised: net.JoinHostPort(spec.BrokerHost(i), strconv.Itoa(p.frontPort)),
			Rack: spec.Racks[i], Persistent: p.cfg.Mode == config.ModePersistent,
		}))
	}
	if err := p.installer.InstallBackends(ctx, backends, managedKafkaReadyTimeout); err != nil {
		return nil, "", err
	}
	addrs := make([]string, len(backends))
	for i, b := range backends {
		p.mu.Lock()
		old := p.tunnels[b.Name]
		delete(p.tunnels, b.Name)
		p.mu.Unlock()
		if old != nil {
			_ = old.Stop(ctx)
		}
		f := netfwd.New(netfwd.Target{Name: b.Name, Namespace: p.cfg.Cluster.Namespace, ServicePort: components.KafkaClientPort},
			p.cfg.KubeconfigPath(), p.cfg.BindAddress)
		if err := f.Start(p.bg); err != nil {
			return nil, "", fmt.Errorf("tunnel to %s: %w", b.Name, err)
		}
		p.mu.Lock()
		p.tunnels[b.Name] = f
		p.mu.Unlock()
		addrs[i] = f.HostAddr()
	}
	return addrs, components.ManagedKafkaVersion, nil
}

// Remove deletes the brokers, their Services and volumes.
func (p *managedKafkaProvisioner) Remove(ctx context.Context, spec managedkafka.Spec) error {
	var objects []string
	for i := 0; i < managedkafka.Brokers; i++ {
		n := spec.BrokerName(i)
		p.mu.Lock()
		f := p.tunnels[n]
		delete(p.tunnels, n)
		p.mu.Unlock()
		if f != nil {
			_ = f.Stop(ctx)
		}
		objects = append(objects, "deployment/"+n, "service/"+n, "persistentvolumeclaim/"+n+"-data")
	}
	if !p.waitCluster(ctx) {
		return ctx.Err()
	}
	_, err := p.installer.Kubectl(ctx, append(append([]string{"-n", p.cfg.Cluster.Namespace, "delete"}, objects...),
		"--ignore-not-found", "--wait=false")...)
	return err
}

// tidy removes the brokers no cluster keeps: every one, in ephemeral mode,
// whose clusters went with the last run.
func (p *managedKafkaProvisioner) tidy(ctx context.Context, keep []string) {
	out, err := p.installer.Kubectl(ctx, "-n", p.cfg.Cluster.Namespace, "get", "deployments",
		"-l", "cloudburrow.dev/instance="+p.cfg.Name, "-o", "name")
	if err != nil {
		return
	}
	kept := map[string]bool{}
	for _, k := range keep {
		kept[k] = true
	}
	var objects []string
	for _, line := range strings.Fields(out) {
		name := strings.TrimPrefix(line, "deployment.apps/")
		if strings.HasPrefix(name, managedkafka.ServerPrefix) && !kept[name] {
			objects = append(objects, "deployment/"+name, "service/"+name, "persistentvolumeclaim/"+name+"-data")
		}
	}
	if len(objects) > 0 {
		_, _ = p.installer.Kubectl(ctx, append(append([]string{"-n", p.cfg.Cluster.Namespace, "delete"}, objects...),
			"--ignore-not-found", "--wait=false")...)
	}
}

func (p *managedKafkaProvisioner) stopTunnels(ctx context.Context) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for name, f := range p.tunnels {
		_ = f.Stop(ctx)
		delete(p.tunnels, name)
	}
}
