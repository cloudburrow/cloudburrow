package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	"google.golang.org/genproto/googleapis/api/monitoredres"
	ltype "google.golang.org/genproto/googleapis/logging/type"
	"google.golang.org/grpc"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/beamrun"
	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/iameval"
	"github.com/cloudburrow/cloudburrow/internal/lifecycle"
	"github.com/cloudburrow/cloudburrow/internal/metadata"
	"github.com/cloudburrow/cloudburrow/internal/service/compute"
	"github.com/cloudburrow/cloudburrow/internal/service/managedkafka"
	"github.com/cloudburrow/cloudburrow/internal/service/sqladmin"
	"github.com/cloudburrow/cloudburrow/internal/telemetry"
	grpctransport "github.com/cloudburrow/cloudburrow/internal/transport/grpc"
	"github.com/cloudburrow/cloudburrow/internal/transport/rest"
)

// managedKafkaService serves Managed Service for Apache Kafka (#2358) in
// the CLI process: the API, gRPC and JSON on one port, and the clusters'
// SASL_SSL front on another. Each cluster's three brokers run in the
// instance's cluster, reached through a tunnel each.
type managedKafkaService struct {
	cfg config.Config
	// clusterSettled is closed once up's cluster component has started
	// (cluster.Component.Settled); set by up.
	clusterSettled <-chan struct{}
	tracing        *telemetry.Tracing
	calls          grpctransport.Observer
	interpose      []grpc.UnaryServerInterceptor
	requests       func(rest.Request)
	// wrapJSON wraps the JSON API (IAM enforcement); nil is none.
	wrapJSON func(http.Handler) http.Handler
	// jsonNames name a refused JSON call's guarded method (#3413,
	// secretGuarded), given to the server when it is built.
	jsonNames []func(*http.Request) (service, method string)
	// registryCheck checks the schema registry's JSON calls as interpose
	// checks gRPC's (IAM enforcement); nil is none.
	registryCheck grpc.UnaryServerInterceptor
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
	// host is the cluster-host publisher (nil without one): pods reach
	// the front, the Google API relay and the metadata server through it.
	host func() *clusterHost
	// backend is the host address of the instance's pubsub, storage or
	// bigquery, which Managed Kafka Connect's workers reach.
	backend func(service string) string
	// sqladmin is the Cloud SQL Admin API's server (nil, or answering nil,
	// without it): the PostgreSQL sources' Cloud SQL (#2358 round 4).
	sqladmin func() *sqladmin.Server
	// secrets reads a Connect cluster's secret versions; nil refuses them.
	secrets managedkafka.SecretLookup
	// kms is Cloud KMS, for customer-managed keys, and privateca
	// Certificate Authority Service, for mTLS's CA pools (#2358 round 3);
	// nil without them.
	kms       *kmsService
	privateca *privateCAService
	// platformLog writes the clusters' logs to Cloud Logging; nil without
	// it.
	platformLog func(ctx context.Context, e *loggingpb.LogEntry) error

	// server is the API's server, an atomic as the Google API relay's
	// connections read its address (#2680).
	server atomic.Pointer[grpctransport.Server]
	api    *managedkafka.Server
	front  *managedkafka.Front
	relay  *managedkafka.APIRelay
	prov   *managedKafkaProvisioner
	cancel context.CancelFunc
	// net are the clusters' addresses in their subnets (managedkafkanet.go).
	net *kafkaNet
}

func newManagedKafkaService(cfg config.Config) *managedKafkaService {
	if !managedKafkaEnabled(cfg) {
		return nil
	}
	return &managedKafkaService{cfg: cfg, net: newKafkaNet(managedKafkaNetPath(cfg.InstanceDir(), cfg.Mode == config.ModePersistent))}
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
	if s == nil || s.server.Load() == nil {
		return ""
	}
	return s.server.Load().Addr()
}

// MTLSAddr is the front's mTLS listener's bound address.
func (s *managedKafkaService) MTLSAddr() string {
	if s == nil || s.front == nil {
		return ""
	}
	return s.front.MTLSAddr()
}

// writeLog writes a cluster's platform log entry (the mTLS trust store's,
// #2358 round 3) to the instance's Cloud Logging, on the cluster's
// monitored resource, managedkafka.googleapis.com/Cluster. The log's name
// is UNVERIFIED: Google names the messages, not the log (docs
// re-read 2026-12-02: https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/troubleshooting/troubleshoot-mTLS).
func (s *managedKafkaService) writeLog(cluster, severity, message string) {
	if s.platformLog == nil {
		return
	}
	p := strings.Split(cluster, "/")
	if len(p) != 6 {
		return
	}
	sev := ltype.LogSeverity_INFO
	switch severity {
	case "ERROR":
		sev = ltype.LogSeverity_ERROR
	case "WARNING":
		sev = ltype.LogSeverity_WARNING
	}
	e := &loggingpb.LogEntry{
		LogName:  "projects/" + p[1] + "/logs/" + url.PathEscape("managedkafka.googleapis.com/mtls"),
		Resource: &monitoredres.MonitoredResource{Type: "managedkafka.googleapis.com/Cluster", Labels: map[string]string{"resource_container": p[1], "location": p[3], "cluster_id": p[5]}},
		Severity: sev,
		Payload:  &loggingpb.LogEntry_TextPayload{TextPayload: message},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = s.platformLog(ctx, e)
}

// RelayAddr is the Google API relay's bound address.
func (s *managedKafkaService) RelayAddr() string {
	if s == nil || s.relay == nil {
		return ""
	}
	return s.relay.Addr()
}

// BrokersAddr is the front's bound address.
func (s *managedKafkaService) BrokersAddr() string {
	if s == nil || s.front == nil {
		return ""
	}
	return s.front.Addr()
}

// dataflowServices are the clusters' endpoints on network as a Dataflow
// job's private services (dataflowprivate.go); nil before Start.
func (s *managedKafkaService) dataflowServices(network string) []beamrun.PrivateService {
	if s == nil || s.front == nil {
		return nil
	}
	return s.net.dataflowServices(network, s.front.Addr(), s.front.MTLSAddr(), s.front.CAPEM())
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
	s.prov.settled = s.clusterSettled
	s.prov.host = s.host
	managedkafka.InternalNamespace = s.cfg.Cluster.Namespace
	// A public cluster's external address is the front's (#2358 round 4).
	managedkafka.External = managedKafkaExternal(s.cfg)
	opts := managedkafka.Options{Provisioner: s.prov, ConnectProvisioner: s.prov, Secrets: s.secrets, State: state,
		Logf: s.logf, Log: s.writeLog}
	if s.sqladmin != nil {
		opts.SQLPrivateHosts = s.sqlPrivateHosts
	}
	if s.kms != nil {
		keys := cmekKeys(s.kms, s.enforcer)
		opts.Keys = &keys
	}
	if s.privateca != nil {
		cas := memorystoreCAS{sqlAdminCAS{svc: s.privateca}}
		opts.CAPools = func(ctx context.Context, pool string) ([]string, error) {
			chains, err := cas.CACerts(ctx, pool)
			if err != nil {
				return nil, err
			}
			var out []string
			for _, c := range chains {
				out = append(out, managedkafka.PEMCerts(c)...)
			}
			return out, nil
		}
	}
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
		opts.SubnetRange = func(subnet string) (string, bool) {
			api := s.compute()
			if api == nil {
				return "", false
			}
			p := strings.Split(subnet, "/")
			if len(p) != 6 {
				return "", false
			}
			for _, si := range api.ListSubnetworks(p[1]) {
				if si.Name == subnet {
					return si.IPCIDRRange, si.IPCIDRRange != ""
				}
			}
			return "", false
		}
	}
	api, err := managedkafka.NewServer(opts)
	if err != nil {
		return err
	}
	s.api = api
	front, err := managedkafka.NewFront(api, net.JoinHostPort(s.cfg.BindAddress, strconv.Itoa(s.cfg.Endpoints.ManagedKafkaBroker)),
		managedkafka.FrontOptions{Dir: s.cfg.InstanceDir(), Authorize: s.authorize, AuthorizeKey: s.authorizeKey, Logf: s.logf})
	if err != nil {
		return fmt.Errorf("the Managed Service for Apache Kafka brokers' listener: %w", err)
	}
	s.front = front
	if s.cfg.Endpoints.ManagedKafkaMTLS >= 0 {
		if err := front.ListenMTLS(net.JoinHostPort(s.cfg.BindAddress, strconv.Itoa(s.cfg.Endpoints.ManagedKafkaMTLS))); err != nil {
			_ = front.Close()
			return fmt.Errorf("the Managed Service for Apache Kafka brokers' mTLS listener: %w", err)
		}
	}
	s.prov.caPEM = string(front.CAPEM())
	backend := s.backend
	if backend == nil {
		backend = func(string) string { return "" }
	}
	if s.sqladmin != nil {
		// The Cloud SQL Admin API is served in process, not forwarded.
		forwarded := backend
		backend = func(service string) string {
			if service == "sqladmin" {
				if srv := s.sqladmin(); srv != nil {
					return srv.Addr()
				}
				return ""
			}
			return forwarded(service)
		}
	}
	// Managed Kafka's own API (its schema registries, a converter's
	// schema.registry.url) is served in process too (#2680).
	inProcess := backend
	backend = func(service string) string {
		if service == "managedkafka" {
			srv := s.server.Load()
			if srv == nil || srv.Addr() == "" {
				return ""
			}
			return dialable(srv.Addr())
		}
		return inProcess(service)
	}
	relay, err := managedkafka.NewAPIRelay(front, net.JoinHostPort(s.cfg.BindAddress, "0"), backend)
	if err != nil {
		_ = front.Close()
		return fmt.Errorf("the Managed Kafka Connect Google API relay: %w", err)
	}
	s.relay = relay
	api.Restore()
	if s.compute != nil {
		go s.netLoop(bg)
	}
	go func() {
		if s.prov.waitCluster(bg) {
			s.prov.tidy(bg, append(api.Servers(), api.ConnectServers()...))
			// And the disks of brokers no cluster keeps (#2497).
			gone, err := s.prov.sweepDisks(bg, api.Servers)
			switch {
			case s.logf == nil:
			case err != nil:
				s.logf("managedkafka: removing the disks no cluster keeps: %v", err)
			case len(gone) > 0:
				s.logf("managedkafka: removed the disks no cluster keeps: %s", strings.Join(gone, ", "))
			}
		}
	}()
	srv := grpctransport.New(net.JoinHostPort(s.cfg.BindAddress, strconv.Itoa(s.cfg.Endpoints.ManagedKafka)))
	for _, fn := range s.jsonNames {
		srv.NameJSON(fn)
	}
	s.server.Store(srv)
	srv.Observe(s.calls)
	if s.tracing != nil {
		srv.ServerOptions(s.tracing.ServerOptions()...)
	}
	for _, i := range s.interpose {
		srv.Interpose(i)
	}
	var checks []grpc.UnaryServerInterceptor
	if s.registryCheck != nil {
		checks = append(checks, s.registryCheck)
	}
	var jsonAPI http.Handler = managedkafka.NewRESTHandler(api, checks...)
	if s.wrapJSON != nil {
		jsonAPI = s.wrapJSON(jsonAPI)
	}
	if s.requests != nil {
		jsonAPI = rest.Observe(jsonAPI, s.requests)
	}
	srv.ServeHTTP(jsonAPI)
	if err := srv.Register(func(g *grpc.Server) { api.Register(g) }); err != nil {
		return err
	}
	return srv.Start(ctx)
}

// authorize checks a client's access token at the front: one this
// instance minted, unexpired, whose principal, with
// --iam-enforcement=on, holds managedkafka.clusters.connect on the
// cluster (roles/managedkafka.client grants it). It answers when the
// token expires, which ends the session.
func (s *managedKafkaService) authorize(ctx context.Context, cluster, token string) (string, time.Time, error) {
	if s.creds == nil {
		return "", time.Time{}, errors.New("this instance has no credentials to check the access token against")
	}
	now := time.Now()
	email, ok := s.creds.TokenAccount(token, now)
	if !ok {
		return "", time.Time{}, errors.New("the access token is not valid or has expired")
	}
	expires, _ := s.creds.TokenExpiry(token, now)
	if err := s.enforcer.Authorize(ctx, iameval.ManagedKafka, token, "managedkafka.clusters.connect", cluster); err != nil {
		return "", time.Time{}, fmt.Errorf("%s does not have managedkafka.clusters.connect on %s", email, cluster)
	}
	return email, expires, nil
}

// authorizeKey checks a service account key given as PLAIN's password: a
// live key of a live account this instance issued (never a real one),
// whose account, with --iam-enforcement=on, holds
// managedkafka.clusters.connect on the cluster.
func (s *managedKafkaService) authorizeKey(ctx context.Context, cluster string, keyJSON []byte) (string, error) {
	if s.creds == nil {
		return "", errors.New("this instance has no credentials to check the key against")
	}
	// The IAM check takes a token: one for the key's account, as Google's
	// brokers exchange the key for one (the owner's for the ADC fixture's
	// key, #3402).
	tok, email, ok := s.creds.MintAccessTokenForKeyFile(keyJSON, time.Minute, time.Now())
	if !ok {
		return "", errors.New("the service account key is not a live key this instance issued")
	}
	if err := s.enforcer.Authorize(ctx, iameval.ManagedKafka, tok, "managedkafka.clusters.connect", cluster); err != nil {
		return "", fmt.Errorf("%s does not have managedkafka.clusters.connect on %s", email, cluster)
	}
	return email, nil
}

func (s *managedKafkaService) Stop(ctx context.Context) error {
	var err error
	if srv := s.server.Load(); srv != nil {
		err = srv.Stop(ctx)
	}
	if s.relay != nil {
		_ = s.relay.Close()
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

// sqlPrivateHosts are the Cloud SQL instances with a private IP on
// network: each IP and the instance's server's Service in the cluster,
// which a Connect worker reaches it at, as a VM on the network reaches
// the private IP (#2358 round 4).
func (s *managedKafkaService) sqlPrivateHosts(network string) map[string]string {
	srv := s.sqladmin()
	if srv == nil {
		return nil
	}
	out := map[string]string{}
	for _, ep := range srv.PrivateEndpoints() {
		if ep.Network == network && ep.IP != "" && ep.Server != "" {
			out[ep.IP] = components.SQLInstancePrefix + ep.Server + "." + s.cfg.Cluster.Namespace + ".svc.cluster.local"
		}
	}
	return out
}

// sqlDNSReady reports whether pods resolve Cloud SQL instances' DNS names
// to the connector (cloudSQLDNSRule), which the provisioner adds with the
// first cluster.
func (s *managedKafkaService) sqlDNSReady() bool {
	return s != nil && s.prov != nil && s.prov.dnsReady()
}

// metadataAccount is the service agent a Connect worker's metadata host
// stands for (managedKafkaProvisioner.metadataAccount).
func (s *managedKafkaService) metadataAccount(label string) (string, bool) {
	if s == nil || s.prov == nil {
		return "", false
	}
	return s.prov.metadataAccount(label)
}

// netLoop keeps the clusters' endpoint addresses in their subnets every
// 2 seconds (managedkafkanet.go).
func (s *managedKafkaService) netLoop(ctx context.Context) {
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		if api := s.compute(); api != nil {
			s.net.reconcile(s.api, api)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// kafkaNetwork is the endpoints, nil before Start.
func (s *managedKafkaService) kafkaNetwork() *kafkaNet {
	if s == nil {
		return nil
	}
	return s.net
}

// managedKafkaExternal is a public cluster's external address: the
// front's bind address, or 127.0.0.1 for an unspecified one.
func managedKafkaExternal(cfg config.Config) string {
	if ip := net.ParseIP(cfg.BindAddress); ip == nil || ip.IsUnspecified() {
		return "127.0.0.1"
	}
	return cfg.BindAddress
}

// useIAMEnforcementManagedKafka checks Managed Service for Apache Kafka's
// callers (#2358): its clients' connections at the front, and since round
// 6 each method's permission (iameval.ManagedKafka) over gRPC and JSON.
// The schema registry's JSON API is checked by its transcoder, whose
// "**" bindings the JSON matcher does not take as the transcoder does.
func useIAMEnforcementManagedKafka(e *iameval.Enforcer, s *managedKafkaService) {
	if s == nil || e == nil {
		return
	}
	s.enforcer = e
	check := e.Interceptor(iameval.ManagedKafka)
	s.interpose = append(s.interpose, check)
	s.registryCheck = check
	m := rest.NewMatcher([]string{"google.cloud.managedkafka.v1.ManagedKafka", "google.cloud.managedkafka.v1.ManagedKafkaConnect"},
		managedkafka.Mixins())
	s.wrapJSON = func(next http.Handler) http.Handler { return e.HTTP(iameval.ManagedKafka, m, next) }
}
