package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/hostdocker"
	"github.com/cloudburrow/cloudburrow/internal/iameval"
	"github.com/cloudburrow/cloudburrow/internal/lifecycle"
	"github.com/cloudburrow/cloudburrow/internal/netfwd"
	"github.com/cloudburrow/cloudburrow/internal/service/alloydb"
	"github.com/cloudburrow/cloudburrow/internal/service/compute"
	"github.com/cloudburrow/cloudburrow/internal/service/datastream"
	"github.com/cloudburrow/cloudburrow/internal/service/secrets"
	"github.com/cloudburrow/cloudburrow/internal/service/sqladmin"
	"github.com/cloudburrow/cloudburrow/internal/telemetry"
	grpctransport "github.com/cloudburrow/cloudburrow/internal/transport/grpc"
	"github.com/cloudburrow/cloudburrow/internal/transport/rest"
)

// datastreamService serves Datastream (#3040) in the CLI process, gRPC
// and JSON on one port. Its streams' engines run here too: they reach a
// source from the host (the instance's Cloud SQL and AlloyDB private IPs
// through their host tunnels) and write the instance's Cloud Storage and
// BigQuery through theirs.
type datastreamService struct {
	cfg       config.Config
	tracing   *telemetry.Tracing
	calls     grpctransport.Observer
	interpose []grpc.UnaryServerInterceptor
	requests  func(rest.Request)
	wrapJSON  func(http.Handler) http.Handler
	// jsonNames name a refused JSON call's guarded method (#3413,
	// secretGuarded), given to the server when it is built.
	jsonNames []func(*http.Request) (service, method string)

	// sql is the Cloud SQL Admin API, nil without Cloud SQL; alloy
	// AlloyDB's, nil without it; compute Compute Engine's (its networks),
	// nil without it; secrets Secret Manager, nil without it.
	sql     *sqladmin.Server
	alloy   func() *alloydb.Server
	compute func() *compute.Server
	secrets *secretsService
	// storage, bigquery and bigqueryStorage are the destinations' tunnels.
	storage, bigquery, bigqueryStorage func() *netfwd.Forwarder

	server *grpctransport.Server
	api    *datastream.Server
}

func newDatastreamService(cfg config.Config) *datastreamService {
	if !datastreamEnabled(cfg) {
		return nil
	}
	return &datastreamService{cfg: cfg}
}

// datastreamEnabled is whether `up` binds the Datastream port.
func datastreamEnabled(cfg config.Config) bool {
	return serviceEnabled(cfg, config.ServiceDatastream) && cfg.Endpoints.Datastream >= 0
}

func (s *datastreamService) register(coord *lifecycle.Coordinator) {
	if s != nil {
		coord.Register(s)
	}
}

func (s *datastreamService) Name() string { return "datastream" }

// API is the server, available after Start.
func (s *datastreamService) API() *datastream.Server {
	if s == nil {
		return nil
	}
	return s.api
}

// Addr is the bound address.
func (s *datastreamService) Addr() string {
	if s == nil || s.server == nil {
		return ""
	}
	return s.server.Addr()
}

func (s *datastreamService) Start(ctx context.Context) error {
	state := ""
	if s.cfg.Mode == config.ModePersistent {
		state = filepath.Join(s.cfg.InstanceDir(), "datastream.json")
	}
	opts := datastream.Options{Dial: s.dial, StaticIPs: s.staticIPs}
	if s.storage != nil {
		opts.Storage = dsStorage{fwd: s.storage, client: &http.Client{Timeout: 2 * time.Minute}}
	}
	if s.bigquery != nil && s.bigqueryStorage != nil {
		opts.BigQuery = &dsBigQuery{rest: s.bigquery, write: s.bigqueryStorage}
	}
	if s.compute != nil {
		get := s.compute
		opts.Network = func(_ context.Context, network string) error {
			c := get()
			if c == nil {
				return errors.New("Compute Engine has not started")
			}
			parts := strings.Split(network, "/")
			if len(parts) != 5 || !c.HasNetwork(network, parts[1]) {
				return fmt.Errorf("the network %s does not exist", network)
			}
			return nil
		}
	}
	if s.secrets != nil {
		sec := s.secrets
		opts.Secret = func(ctx context.Context, version string) (string, error) {
			// Not for a caller without a credential this instance issued
			// (#3393).
			if err := refuseUncredentialedRead(ctx); err != nil {
				return "", err
			}
			st := sec.Store()
			if st == nil {
				return "", errors.New("Secret Manager has not started")
			}
			project, id, v, err := secrets.ParseVersionName(version)
			if err != nil {
				return "", err
			}
			out, err := st.AccessVersion(project, id, v)
			if err != nil {
				return "", err
			}
			return string(out.Payload), nil
		}
	}
	api, err := datastream.NewServer(state, opts)
	if err != nil {
		return err
	}
	s.api = api
	s.server = grpctransport.New(net.JoinHostPort(s.cfg.BindAddress, strconv.Itoa(s.cfg.Endpoints.Datastream)))
	for _, fn := range s.jsonNames {
		s.server.NameJSON(fn)
	}
	s.server.Observe(s.calls)
	if s.tracing != nil {
		s.server.ServerOptions(s.tracing.ServerOptions()...)
	}
	for _, i := range s.interpose {
		s.server.Interpose(i)
	}
	var jsonAPI http.Handler = datastream.NewRESTHandler(api)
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
	if err := s.server.Start(ctx); err != nil {
		return err
	}
	// Running streams start again once the port is up.
	api.Resume()
	return nil
}

func (s *datastreamService) Stop(ctx context.Context) error {
	var errs []error
	if s.server != nil {
		errs = append(errs, s.server.Stop(ctx))
	}
	if s.api != nil {
		s.api.Close()
	}
	return errors.Join(errs...)
}

// dial connects to a source as a stream does. Through a private
// connection, an address that is a Cloud SQL instance's or an AlloyDB
// instance's private IP on the connection's VPC network is that server's
// host tunnel (Google's Datastream reaches Cloud SQL's private IP only
// through a proxy in the peered network, which CloudBurrow does not ask
// for); any other address is dialled from the host, as a public IP
// allowlisted for Datastream's static IPs is.
func (s *datastreamService) dial(ctx context.Context, project, location, private, host string, port int) (net.Conn, error) {
	d := &net.Dialer{Timeout: 20 * time.Second}
	if private != "" {
		network := ""
		if s.api != nil {
			network = s.api.PrivateConnectionNetwork(private)
		}
		if s.sql != nil {
			for _, ep := range s.sql.PrivateEndpoints() {
				if ep.IP != host || (network != "" && ep.Network != network) {
					continue
				}
				addr := ep.HostAddr
				if ep.PoolerPort != 0 && port == ep.PoolerPort && ep.PoolerHostAddr != "" {
					addr = ep.PoolerHostAddr
				}
				if addr != "" {
					return d.DialContext(ctx, "tcp", addr)
				}
			}
		}
		if s.alloy != nil {
			if api := s.alloy(); api != nil {
				for _, ep := range api.PrivateEndpoints() {
					if ep.IP != host || (network != "" && ep.Network != network) {
						continue
					}
					addr := ep.Direct
					switch port {
					case 6432:
						addr = ep.Pooler
					case 5433:
						addr = ep.Connector
					}
					if addr != "" {
						return d.DialContext(ctx, "tcp", addr)
					}
				}
			}
		}
	}
	return d.DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
}

// staticIPs are the addresses a stream's connections leave from: the
// host's, as the instance's cluster sees it.
func (s *datastreamService) staticIPs() []string {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := hostdocker.CommandContext(ctx, "docker", "network", "inspect", "-f", "{{range .IPAM.Config}}{{.Gateway}} {{end}}", "kind").Output()
	if err != nil {
		return nil
	}
	var ips []string
	for _, f := range strings.Fields(string(out)) {
		if ip := net.ParseIP(f); ip != nil && ip.To4() != nil {
			ips = append(ips, f)
		}
	}
	return ips
}

// datastreamResetter forgets the records and stops the streams.
type datastreamResetter struct{ svc *datastreamService }

func (r *datastreamResetter) Name() string { return "datastream" }

func (r *datastreamResetter) Reset(ctx context.Context) error { return r.ResetProject(ctx, "") }

func (r *datastreamResetter) ResetProject(_ context.Context, project string) error {
	api := r.svc.API()
	if api == nil {
		return errors.New("the Datastream API has not started")
	}
	return api.ResetProject(project)
}

// useIAMEnforcementDatastream checks Datastream's callers (#3040): each
// method's documented permission (iameval.Datastream), over gRPC and
// JSON, on the project's policy.
func useIAMEnforcementDatastream(e *iameval.Enforcer, s *datastreamService) {
	if s == nil || e == nil {
		return
	}
	s.interpose = append(s.interpose, e.Interceptor(iameval.Datastream))
	s.wrapJSON = jsonEnforcer(e, iameval.Datastream, datastream.Mixins())
}

// dsStorage is datastream.Storage over the instance's Cloud Storage JSON
// API, as any client reaches it.
type dsStorage struct {
	fwd    func() *netfwd.Forwarder
	client *http.Client
}

func (s dsStorage) base() (string, error) {
	f := s.fwd()
	if f == nil || f.HostAddr() == "" {
		return "", errors.New("Cloud Storage has not started on this instance")
	}
	return hostURL(f.HostAddr()), nil
}

func (s dsStorage) Bucket(ctx context.Context, bucket string) error {
	base, err := s.base()
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/storage/v1/b/"+url.PathEscape(bucket), nil)
	if err != nil {
		return err
	}
	resp, err := s.client.Do(withOwner(req))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	_, msg, _, _ := apierror.DecodeJSON(io.LimitReader(resp.Body, 1<<16))
	if msg == "" {
		msg = resp.Status
	}
	return errors.New(msg)
}

func (s dsStorage) Write(ctx context.Context, bucket, object, contentType string, data []byte) error {
	base, err := s.base()
	if err != nil {
		return err
	}
	u := base + "/upload/storage/v1/b/" + url.PathEscape(bucket) + "/o?uploadType=media&name=" + url.QueryEscape(object)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", contentType)
	resp, err := s.client.Do(withOwner(req))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	_, msg, _, _ := apierror.DecodeJSON(io.LimitReader(resp.Body, 1<<16))
	if msg == "" {
		msg = resp.Status
	}
	return errors.New(msg)
}
