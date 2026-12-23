package main

import (
	"bytes"
	"context"
	"fmt"
	"hash/fnv"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	"github.com/jackc/pgx/v5"
	"google.golang.org/genproto/googleapis/api/monitoredres"
	ltype "google.golang.org/genproto/googleapis/logging/type"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/cmek"
	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/dockergc"
	"github.com/cloudburrow/cloudburrow/internal/hostdocker"
	"github.com/cloudburrow/cloudburrow/internal/images"
	"github.com/cloudburrow/cloudburrow/internal/lifecycle"
	"github.com/cloudburrow/cloudburrow/internal/metadata"
	"github.com/cloudburrow/cloudburrow/internal/netfwd"
	"github.com/cloudburrow/cloudburrow/internal/portrange"
	"github.com/cloudburrow/cloudburrow/internal/service/alloydb"
	"github.com/cloudburrow/cloudburrow/internal/service/logging"
	"github.com/cloudburrow/cloudburrow/internal/service/resourcemanager"
	"github.com/cloudburrow/cloudburrow/internal/service/sqladmin"
	"github.com/cloudburrow/cloudburrow/internal/telemetry"
	grpctransport "github.com/cloudburrow/cloudburrow/internal/transport/grpc"
	"github.com/cloudburrow/cloudburrow/internal/transport/rest"
)

// alloyDBService serves AlloyDB for PostgreSQL (#2191) in the CLI process,
// gRPC and JSON on one port, its instances PostgreSQL servers in the
// cluster (alloyDBEngine), and the connectors' server-side proxy on
// config.AlloyDBConnectorAddr (<bind address>:5433 by default).
type alloyDBService struct {
	cfg       config.Config
	logw      io.Writer
	tracing   *telemetry.Tracing
	calls     grpctransport.Observer
	interpose []grpc.UnaryServerInterceptor
	requests  func(rest.Request)
	// creds mints the instance's access tokens, which an AUTO_IAM
	// connection's token must be one of; nil checks none.
	creds *metadata.Credentials
	// storage is the address of the instance's Cloud Storage, for
	// ExportCluster and ImportCluster; nil serves neither.
	storage func() string
	// backupDR resolves the Backup and DR backups and data sources a
	// cluster is restored from (#1524); nil without backupdr.
	backupDR alloydb.BackupDR
	// logging is the instance's Cloud Logging, which the servers' log
	// lines are written to (#2253); nil, or nil from it, writes none.
	logging func() *logging.Server
	// registry is the projects' IAM policies, whose audit configs enable
	// the pgAudit records' Data Access entries (#2278); nil enables none.
	registry func() *resourcemanager.Registry
	// localAI is the local Agent Platform endpoint's address, which the
	// model gateway answers Vertex AI's models from (#2285); nil, or ""
	// from it, serves none. secrets is the instance's Secret Manager, for
	// secret_manager authentication; nil refuses it.
	localAI func() string
	secrets *secretsService
	// bigquery is the instance's BigQuery's base URL (http://host:port),
	// which bigquery_fdw's scans query through the model gateway (#2317);
	// nil, or "" from it, when BigQuery is not served.
	bigquery func() string
	// mlServer is the model gateway (#2285), at mlAddr.
	mlServer *http.Server
	mlAddr   string
	// omniRelay is the AlloyDB Omni engine's model relay (#2290), and host
	// the cluster-host publication, whose Service gives the relay its
	// cluster IP; nil without one. relayMu guards omniRelay, which an
	// Omni server's start serves again when it is not serving (#2681),
	// and relayStopped, set by Stop.
	omniRelay    *alloydb.OmniRelay
	relayMu      sync.Mutex
	relayStopped bool
	host         func() *clusterHost
	// keys is Cloud KMS for customer-managed keys (#2313); nil without kms.
	keys *cmek.Keys
	// networks are Compute Engine's networks, whose private services
	// access ranges the instances' private IPs are taken from (#2448);
	// nil without compute.
	networks func() alloydb.Networks

	server *grpctransport.Server
	api    *alloydb.Server
	// rest is the JSON API, in process, for Backup and DR's console
	// pages (#1524); nil until started.
	rest      http.Handler
	engine    *alloyDBEngine
	connector *alloydb.Connector
	tlsFront  *alloyDBTLSFront
	stop      chan struct{}
}

func newAlloyDBService(cfg config.Config, logw io.Writer) *alloyDBService {
	if !alloyDBEnabled(cfg) {
		return nil
	}
	return &alloyDBService{cfg: cfg, logw: logw}
}

// alloyDBEnabled is whether `up` binds the AlloyDB port.
func alloyDBEnabled(cfg config.Config) bool {
	return serviceEnabled(cfg, config.ServiceAlloyDB) && cfg.Endpoints.AlloyDB >= 0
}

func (s *alloyDBService) register(coord *lifecycle.Coordinator) {
	if s != nil {
		coord.Register(s)
	}
}

func (s *alloyDBService) Name() string { return "alloydb" }

// API is the server, available after Start.
func (s *alloyDBService) API() *alloydb.Server {
	if s == nil {
		return nil
	}
	return s.api
}

// REST is the JSON API in process, nil until started.
func (s *alloyDBService) REST() http.Handler {
	if s == nil {
		return nil
	}
	return s.rest
}

// Addr is the bound address.
func (s *alloyDBService) Addr() string {
	if s == nil || s.server == nil {
		return ""
	}
	return s.server.Addr()
}

// ConnectorAddr is the server-side proxy's address, "" when it is not
// serving.
func (s *alloyDBService) ConnectorAddr() string {
	if s == nil {
		return ""
	}
	return s.connector.Addr()
}

func (s *alloyDBService) logf(format string, args ...any) {
	if s.logw != nil {
		fmt.Fprintf(s.logw, "cloudburrow: "+format+"\n", args...)
	}
}

func (s *alloyDBService) Start(ctx context.Context) error {
	state := ""
	persistent := s.cfg.Mode == config.ModePersistent
	if persistent {
		state = filepath.Join(s.cfg.InstanceDir(), "alloydb.json")
	}
	s.engine = newAlloyDBEngine(s.cfg, s.logw)
	// What a server without outbound public IP still reaches on this
	// machine (#2573): its published ports.
	s.engine.publishedPorts = func() []int {
		if s.host == nil {
			return nil
		}
		return s.host().PublishedPorts()
	}
	opts := alloydb.Options{Engine: s.engine, BackupsDir: filepath.Join(s.cfg.InstanceDir(), "alloydb-backups"),
		ConnectorHost: s.cfg.BindAddress, Logf: s.logf,
		AdminUser: components.AlloyDBAdminUser, AdminPassword: postgresAdminPassword(s.cfg),
		// Google's interval unless the instance was started with a shorter
		// one (--alloydb-key-check-interval, #2313).
		KeyCheckEvery: time.Duration(s.cfg.AlloyDB.KeyCheckInterval), Networks: s.networks}
	if net.ParseIP(s.cfg.BindAddress) == nil || net.ParseIP(s.cfg.BindAddress).IsUnspecified() {
		opts.ConnectorHost = "127.0.0.1"
	}
	// --alloydb-connector's host (#2386), such as a second loopback
	// address, is the one GetConnectionInfo reports.
	if h, _, err := net.SplitHostPort(s.cfg.AlloyDBConnectorAddr()); err == nil && net.ParseIP(h) != nil && !net.ParseIP(h).IsUnspecified() {
		opts.ConnectorHost = h
	}
	if s.storage != nil {
		opts.Transfers = alloyDBTransfers{e: s.engine}
		opts.Objects = alloyDBObjects{f: storageSourceFetcher{cfg: s.cfg, client: &http.Client{Timeout: 10 * time.Minute}, addr: s.storage}}
	}
	if s.creds != nil {
		creds := s.creds
		opts.IAMToken = func(token string) (string, bool) {
			h := metadata.TokenHash(token)
			for _, t := range creds.LiveTokens(time.Now()) {
				if t.Hash == h {
					return t.Email, true
				}
			}
			return "", false
		}
	}
	opts.InstanceAddresses = alloydb.DefaultInstanceAddresses()
	if v := strings.TrimSpace(os.Getenv("CLOUDBURROW_ALLOYDB_INSTANCE_ADDRESSES")); v != "" {
		// The addresses instances take, in order: on macOS those an
		// administrator aliased onto lo0 (docs/alloydb.md).
		opts.InstanceAddresses = strings.Split(v, ",")
	}
	if v := strings.TrimSpace(os.Getenv("CLOUDBURROW_ALLOYDB_INSTANCE_PORTS")); v != "" {
		// The ports instances with no address of their own take for
		// their 5432 and 6432 (#2386, docs/alloydb.md), as low-high.
		ports, err := alloyDBInstancePorts(v)
		if err != nil {
			s.logf("AlloyDB: CLOUDBURROW_ALLOYDB_INSTANCE_PORTS: %v; the system picks the instances' ports", err)
		}
		opts.InstancePorts = ports
	}
	api, err := alloydb.NewServer(state, filepath.Join(s.cfg.InstanceDir(), "alloydb-ca.json"), opts)
	if err != nil {
		return err
	}
	if s.backupDR != nil {
		// Backup and DR backups and data sources restored (#1524).
		api.SetBackupDR(s.backupDR)
	}
	if s.keys != nil {
		api.SetKeys(s.keys)
	}
	s.api = api
	// Google's AlloyDB Omni terms (#2207), when the user accepted them for
	// every new cluster; recorded for `status`.
	terms := omniTermsOf(s.cfg, time.Now().UTC().Format(time.RFC3339))
	api.AcceptOmniTerms(terms)
	if err := recordOmniTerms(s.cfg, terms); err != nil {
		s.logf("AlloyDB: recording the AlloyDB Omni terms' acceptance: %v", err)
	}
	// Oracle Instant Client's terms (#2316), when the user accepted them
	// for every new cluster: those clusters' servers get oracle_fdw.
	oracle := oracleTermsOf(s.cfg, time.Now().UTC().Format(time.RFC3339))
	api.AcceptOracleTerms(oracle)
	if err := recordOracleTerms(s.cfg, oracle); err != nil {
		s.logf("AlloyDB: recording the Oracle Instant Client terms' acceptance: %v", err)
	}
	if oracle != nil {
		s.logf("AlloyDB: new clusters' PostgreSQL servers get oracle_fdw %s, built with Oracle Instant Client downloaded under its terms (%s), accepted by %s via %s",
			components.AlloyDBOracleFDWVersion, alloydb.OracleTermsURL, oracle.AcceptedBy, oracle.Via)
	}
	if terms != nil {
		// AlloyDB's default version, POSTGRES_18, has no Omni image
		// (#2291): a cluster that names no version runs PostgreSQL 18.
		s.logf("AlloyDB: new clusters of POSTGRES_15, 16 and 17 run AlloyDB Omni, its terms (%s) accepted by %s via %s; "+
			"clusters of POSTGRES_14 and 18, AlloyDB's default when a request names no version, run PostgreSQL",
			alloydb.OmniTermsURL, terms.AcceptedBy, terms.Via)
	}
	s.server = grpctransport.New(net.JoinHostPort(s.cfg.BindAddress, strconv.Itoa(s.cfg.Endpoints.AlloyDB)))
	s.server.Observe(s.calls)
	if s.tracing != nil {
		s.server.ServerOptions(s.tracing.ServerOptions()...)
	}
	for _, i := range s.interpose {
		s.server.Interpose(i)
	}
	var jsonAPI http.Handler = alloydb.NewRESTHandler(api)
	s.rest = jsonAPI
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
	s.connector = s.serveConnector(api, opts.ConnectorHost)
	recordAlloyDBConnector(s.cfg, s.ConnectorAddr())
	if front, err := serveAlloyDBTLS(s.cfg, api, opts.ConnectorHost, s.server.Addr()); err != nil {
		s.logf("AlloyDB: the admin API's TLS endpoint: %v", err)
	} else {
		s.tlsFront = front
		s.logf("AlloyDB: the admin API over TLS is at %s (its CA: %s)", front.Addr(), alloyDBCAFile(s.cfg))
	}
	// AlloyDB AI's model gateway (#2285), before any server starts.
	if err := s.serveML(api); err != nil {
		s.logf("AlloyDB: the model gateway: %v; google_ml_integration is not available", err)
	}
	// The Omni engine's model relay (#2290), before any server starts.
	if err := s.serveOmniRelay(api); err != nil {
		s.logf("AlloyDB: the AlloyDB Omni model relay: %v; an Omni server's start serves it again, and fails without it", err)
	}
	s.wireOmniML(api)
	// The servers of the instances kept (a persistent instance's), and
	// the removal of those that are not; then the automated backups.
	s.stop = make(chan struct{})
	go func() {
		bg := context.Background()
		if err := s.engine.Prune(bg, api.Servers()); err != nil {
			s.logf("AlloyDB: pruning servers: %v", err)
		}
		// The encrypted volumes no server keeps: a deletion interrupted,
		// or a cluster deleted with its servers' volumes open (#2519).
		// Before Resume: a stale mapping of a kept server's name would be
		// mounted in place of its volume.
		if gone, err := s.engine.sweepVolumes(bg, api.Servers); err != nil {
			s.logf("AlloyDB: releasing the encrypted volumes no server keeps: %v", err)
		} else if len(gone) > 0 {
			s.logf("AlloyDB: released the encrypted volumes no server keeps: %s", strings.Join(gone, ", "))
		}
		api.Resume(bg)
	}()
	go func() {
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		for {
			select {
			case <-s.stop:
				return
			case now := <-t.C:
				api.RunAutomatedBackups(now)
			}
		}
	}()
	// Query insights' per-execution readings and the servers' logs in
	// Cloud Logging (#2253).
	if s.logging != nil {
		api.SetLogSink(alloyDBLogWriter(s.logging))
		// pgAudit's records as Data Access audit logs (#2278).
		api.SetAuditSink(alloyDBAuditWriter(s.logging, s.registry))
	}
	go api.RunTelemetry(s.stop)
	// Read pool autoscaling (#2278), on the pools' CPU and connections.
	api.SetAutoscaleSignals((&alloyDBAutoscaleSignals{cfg: s.cfg, api: s.API}).read)
	go api.RunAutoscaler(s.stop)
	// The customer-managed keys, checked as Google checks them (#2313).
	go api.RunKeyChecks(s.stop)
	return nil
}

// serveConnector starts the connectors' listener (#2191) on host.
//
// The connectors dial port 5433, a constant in each, at the address
// GetConnectionInfo reports. --alloydb-connector names the listener's
// address outright (#2376). Without it, an instance with a port range
// takes a port from the range, the one it had before when it is still
// free (it is recorded); one without listens on 5433, and when another
// instance holds that, on a free port. A port other than 5433 is
// recorded for `env` as CLOUDBURROW_ALLOYDB_CONNECTOR_ENDPOINT: an
// application beside this instance then redirects the connectors' dial
// with WithDialFunc, as the Cloud SQL connectors' does (#1364).
func (s *alloyDBService) serveConnector(api *alloydb.Server, host string) *alloydb.Connector {
	if a := s.cfg.AlloyDBConnector; a != "" {
		c, err := api.ServeConnector(a)
		if err != nil {
			s.logf("AlloyDB connectors: cannot listen on %s (--alloydb-connector) (%v); the API serves without them", a, err)
			return nil
		}
		return c
	}
	if _, ok := s.cfg.ListenerRange(); ok {
		prev := 0
		if h, p, err := net.SplitHostPort(recordedAlloyDBConnector(s.cfg)); err == nil && h == host {
			prev, _ = strconv.Atoi(p)
		}
		// With --port-base alone, the layout's place for it, base+85
		// (#2386), which `env` reports before anything is recorded.
		if _, p, err := net.SplitHostPort(s.cfg.AlloyDBConnectorAddr()); prev == 0 && s.cfg.PortRange == "" && err == nil {
			prev, _ = strconv.Atoi(p)
		}
		ln, err := portrange.ListenKept(host, prev)
		if err != nil {
			s.logf("AlloyDB connectors: %v; the API serves without them", err)
			return nil
		}
		return api.ServeConnectorOn(ln)
	}
	addr := net.JoinHostPort(host, strconv.Itoa(alloydb.ConnectorPort))
	c, err := api.ServeConnector(addr)
	if err != nil {
		moved := net.JoinHostPort(host, "0")
		if c, err = api.ServeConnector(moved); err != nil {
			s.logf("AlloyDB connectors: cannot listen on %s (%v); the API serves without them", addr, err)
			return nil
		}
		s.logf("AlloyDB connectors: port %d is taken; listening on %s", alloydb.ConnectorPort, c.Addr())
	}
	return c
}

// alloyDBLogWriter writes the servers' log lines to Cloud Logging as
// alloydb.googleapis.com/postgres.log on their instance's
// alloydb.googleapis.com/Instance (the names Google's Database Migration
// Service logging page filters on), through its own WriteLogEntries, so
// exclusions and sinks apply. UNVERIFIED: the entry's payload; Google
// publishes no AlloyDB postgres.log entry, and this is a textPayload in
// Cloud SQL for PostgreSQL's log_line_prefix. Docs re-read 2026-11-25,
// still unanswered ("The PostgreSQL database logs", no payload format):
// https://docs.cloud.google.com/logging/docs/api/platform-logs.
//
// The collector hands it its lines a batch at a time, and they go in as
// few writes as Cloud Logging's request limits allow (#2810: a write a
// line held a burst of short lines to about 80,000 a second), each with
// partial_success, so an entry the API refuses keeps none of the others
// out, as one write each did.
func alloyDBLogWriter(api func() *logging.Server) func([]alloydb.LogLine) {
	return func(lines []alloydb.LogLine) {
		srv := api()
		if srv == nil {
			return
		}
		var batch []*loggingpb.LogEntry
		size := 0
		flush := func() {
			if len(batch) == 0 {
				return
			}
			req := &loggingpb.WriteLogEntriesRequest{Entries: batch, PartialSuccess: true}
			if _, err := srv.WriteLogEntries(context.Background(), req); err != nil {
				log.Printf("alloydb: writing %d server log lines: %v", len(batch), err)
			}
			batch, size = nil, 0
		}
		for _, l := range lines {
			e := alloyDBLogEntry(l)
			n := proto.Size(e) + 8 // the entry's own tag and length
			if len(batch) >= alloyDBLogBatchEntries || size+n > alloyDBLogBatchBytes {
				flush()
			}
			batch = append(batch, e)
			size += n
		}
		flush()
	}
}

// The most entries, and bytes, in one of alloyDBLogWriter's writes: the
// Logging client libraries' default bundle (1,000 entries), and well
// within Cloud Logging's 10 MB request (logging.MaxRequestBytes).
const (
	alloyDBLogBatchEntries = 1000
	alloyDBLogBatchBytes   = logging.MaxRequestBytes - 1<<20
)

// alloyDBLogEntry is a server log line's postgres.log entry.
func alloyDBLogEntry(l alloydb.LogLine) *loggingpb.LogEntry {
	sev := ltype.LogSeverity(ltype.LogSeverity_value[l.Severity])
	labels := map[string]string{}
	for _, k := range []string{"process_id", "session_id", "session_line_num", "sql_state_code", "command_tag", "application_name", "backend_type"} {
		if v := l.Fields[k]; v != "" {
			labels[k] = v
		}
	}
	h := fnv.New64a()
	fmt.Fprint(h, l.Instance, l.Fields["session_id"], l.Fields["session_line_num"], l.At.UnixNano())
	e := &loggingpb.LogEntry{
		LogName: "projects/" + l.Project + "/logs/alloydb.googleapis.com%2Fpostgres.log",
		Resource: &monitoredres.MonitoredResource{Type: "alloydb.googleapis.com/Instance", Labels: map[string]string{
			"resource_container": l.Project, "location": l.Location, "cluster_id": l.Cluster, "instance_id": l.InstanceID}},
		Payload:   &loggingpb.LogEntry_TextPayload{TextPayload: l.Text},
		Timestamp: timestamppb.New(l.At), Severity: sev, Labels: labels, InsertId: fmt.Sprintf("%016x", h.Sum64()),
	}
	// A line over Cloud Logging's 256 KiB entry (auto_explain's plan of
	// a statement in a 1 MB extension script) is truncated to fit, as
	// Google's agents truncate an over-limit text entry (#2659).
	logging.FitEntry(e)
	return e
}

func (s *alloyDBService) Stop(ctx context.Context) error {
	if s.stop != nil {
		close(s.stop)
		s.stop = nil
	}
	_ = s.connector.Close()
	s.tlsFront.Close()
	if s.mlServer != nil {
		_ = s.mlServer.Close()
		s.mlServer, s.mlAddr = nil, ""
	}
	s.relayMu.Lock()
	if s.omniRelay != nil {
		_ = s.omniRelay.Close()
		s.omniRelay = nil
	}
	s.relayStopped = true
	s.relayMu.Unlock()
	if s.engine != nil {
		s.engine.Close()
	}
	if s.server == nil {
		return nil
	}
	return s.server.Stop(ctx)
}

// alloyDBEngine runs AlloyDB's instances (#2191) in the cluster, as
// sqlProvisioner runs Cloud SQL's: each is a Deployment of the Cloud SQL
// for PostgreSQL image of the cluster's major version, with a volume and a
// host tunnel; a read pool is a streaming replica of its primary
// (components.CloudSQLReplicaBackend). Backups and point-in-time recovery
// are Cloud SQL's (sqlDumper).
type alloyDBEngine struct {
	cfg  config.Config
	inst *components.Installer
	logw io.Writer
	dump *sqlDumper

	mu   sync.Mutex
	fwds map[string]*netfwd.Forwarder
	up   map[string]bool
	// pools are the managed connection poolers' tunnels, by server and
	// then by port, while their server pools connections.
	pools map[string]map[int]*netfwd.Forwarder
	// pgaudit are the pgAudit images built (#2278), by database version;
	// buildPgAudit builds one (nil: alloyDBPgAuditImage, or with prebuilt
	// the one in Docker, #3331); prebuiltImage is nil when a tag is in
	// this machine's Docker (nil: alloyDBPrebuilt).
	pgaudit       map[string]string
	pgauditMu     sync.Mutex
	buildPgAudit  func(ctx context.Context, version string) (string, error)
	prebuiltImage func(ctx context.Context, tag string) error
	// ml are the google_ml_integration images built (#2285), by version
	// (alloyDBMLKey); buildML builds one (nil: alloyDBMLImage, or with
	// prebuilt the one in Docker, #3335); pgauditMu guards them. A build
	// that fails is not remembered: the next start tries again.
	// mlGateway is the model gateway's URL the servers are given.
	ml        map[string]string
	buildML   func(ctx context.Context, version, base string) (string, error)
	mlGateway string
	// mlKey makes (or reads) a server's service account key, which the
	// Omni model relay takes (#2290), and removeKey forgets it; omniML is
	// an Omni server's ML agent's settings. nil without the relay.
	mlKey     func(server, project string) ([]byte, error)
	removeKey func(server string)
	omniML    func(ctx context.Context, spec alloydb.ServerSpec) (components.AlloyDBOmniML, error)
	// ext are the extensions images built (#2302), by version, and
	// extFailed the versions whose build failed; buildExt builds one
	// (nil: alloyDBExtImage); extMu guards them.
	ext       map[string]string
	extFailed map[string]bool
	extMu     sync.Mutex
	buildExt  func(ctx context.Context, version string) (string, error)
	// prebuilt: AlloyDB's server images are used only as they are in
	// Docker, never built, and a version's that are not there fail its
	// servers' start (alloyDBPrebuiltEnv, #2621).
	prebuilt bool
	// buildPostGIS builds a version's PostGIS image over its extensions
	// image (#2310; nil: alloyDBPostGISImage) and buildPLV8RDKit its plv8
	// and rdkit image over that (#2315; nil: alloyDBPLV8RDKitImage);
	// loadImage loads the last of them built into the cluster, which ext
	// then holds (nil: alloyDBLoad).
	buildPostGIS   func(ctx context.Context, version, base string) (string, error)
	buildPLV8RDKit func(ctx context.Context, version, base string) (string, error)
	loadImage      func(ctx context.Context, tag string) error
	// oracle are the oracle_fdw images built (#2316), by the image each is
	// built over, oracleImages those images, and oracleFailed the bases
	// whose build failed; buildOracle runs the build that downloads Oracle
	// Instant Client (nil: alloyDBBuild), only for a server whose cluster
	// records the user's acceptance of its terms; oracleMu guards them.
	oracle       map[string]string
	oracleImages map[string]bool
	oracleFailed map[string]bool
	oracleMu     sync.Mutex
	buildOracle  func(ctx context.Context, tag string, args []string, dockerfile string) error
	// growers stop the watches that grow the open encrypted volumes, by
	// server (#2313).
	growers map[string]func()
	// volMu orders the opening of encrypted volumes and sweepVolumes, and
	// opened are the servers whose volumes this run opened (#2519): a
	// volume opened meanwhile is never swept.
	volMu  sync.Mutex
	opened map[string]bool
	// publishedPorts are this machine's ports published to the cluster,
	// which a server without outbound public IP still reaches (#2573,
	// alloydboutbound.go; nil: none); kindNet the kind network's IPv4
	// subnet and gateway, read once by inspectKindNetwork (nil: docker
	// network inspect); egressMu guards them.
	publishedPorts     func() []int
	inspectKindNetwork func(ctx context.Context) (string, error)
	kindNet            *[2]string
	egressMu           sync.Mutex
	// procs are where the servers' containers run, by server, which
	// StreamServerFiles reads their log from (#2810, alloydblogfile.go);
	// mu guards them. runNode runs docker for it and startNode starts
	// docker (nil: the docker CLI), and podsOf lists a server's pods as
	// JSON (nil: kubectl).
	procs     map[string]serverProc
	runNode   func(ctx context.Context, stdout, stderr *bytes.Buffer, args ...string) error
	startNode func(args ...string) (*nodeProc, error)
	podsOf    func(ctx context.Context, server string) (string, error)
}

func newAlloyDBEngine(cfg config.Config, logw io.Writer) *alloyDBEngine {
	e := &alloyDBEngine{cfg: cfg, logw: logw,
		inst: &components.Installer{Kubeconfig: cfg.KubeconfigPath(), Namespace: cfg.Cluster.Namespace, Instance: cfg.Name},
		fwds: map[string]*netfwd.Forwarder{}, up: map[string]bool{}, pools: map[string]map[int]*netfwd.Forwarder{},
		growers: map[string]func(){}, opened: map[string]bool{}, prebuilt: alloyDBPrebuiltFromEnv()}
	// sqlDumper names a created instance's server sqlinst-<name>; an
	// AlloyDB server's Deployment is its name alone.
	e.dump = &sqlDumper{cfg: cfg, exec: func(d string) func(context.Context, io.Reader, io.Writer, ...string) error {
		return nodeExec(cfg, strings.TrimPrefix(d, components.SQLInstancePrefix))
	}}
	return e
}

var _ alloydb.Engine = (*alloyDBEngine)(nil)

func (e *alloyDBEngine) logf(format string, args ...any) {
	if e.logw != nil {
		fmt.Fprintf(e.logw, "cloudburrow: "+format+"\n", args...)
	}
}

// target is server's dump target; sqlServerOf leaves a name it does not
// know as it is.
func (e *alloyDBEngine) target(server string) sqladmin.DumpTarget {
	return sqladmin.DumpTarget{Instance: server, Created: true}
}

// backend is spec's Deployment.
func (e *alloyDBEngine) backend(spec alloydb.ServerSpec) components.Backend {
	var flags []components.SQLInstanceFlag
	for _, k := range sortedFlagNames(spec.Flags) {
		flags = append(flags, components.SQLInstanceFlag{Name: k, Value: spec.Flags[k]})
	}
	if _, ok := spec.Flags["max_wal_senders"]; !ok {
		// Every read pool node streams from the primary (#2277): a
		// cluster's 20 nodes, its secondaries and a node's base backup
		// need more WAL senders than PostgreSQL's 10. A replica keeps at
		// least its primary's (alloydb.floorFlags), so every server has it.
		flags = append(flags, components.SQLInstanceFlag{Name: "max_wal_senders", Value: alloyDBWALSenders})
	}
	b := components.CloudSQLInstanceBackend(spec.Server, spec.Version, true, "", flags)
	b.Name = spec.Server
	if spec.Omni.Accepted() {
		// Google's AlloyDB Omni image (#2207), only for a cluster whose
		// record says who accepted its terms; a version Google publishes
		// none of (POSTGRES_14) stays PostgreSQL, as the API decides too.
		b, _ = components.AlloyDBOmniBackend(b, spec.Version, flags)
	}
	// AlloyDB's extensions (#2302): the PostgreSQL engine's server runs
	// its version's extensions image, which pgAudit's and
	// google_ml_integration's are built over.
	b = e.withExt(b, spec, flags)
	if components.AlloyDBPgAuditSet(flags) {
		// pgAudit (#2278): Omni's image has it; PostgreSQL's server runs
		// the image ensurePgAudit built with it.
		if spec.Omni.Accepted() && b.Image != components.CloudSQLVersionImages[spec.Version] && !strings.HasPrefix(b.Image, images.LocalPrefix) {
			b = components.WithAlloyDBPgAudit(b, "")
		} else if img := e.pgauditImage(spec.Version); img != "" {
			b = components.WithAlloyDBPgAudit(b, img)
		}
	}
	// google_ml_integration (#2285), over pgAudit's image when it runs that.
	b = e.withML(b, spec)
	// oracle_fdw (#2316), over whichever of those it runs, only under the
	// user's acceptance of Oracle Instant Client's terms.
	b = e.withOracleFDW(b, spec)
	if spec.PITR {
		if len(b.Args) == 0 {
			b.Args = []string{"postgres"}
		}
		b.Args = append(append([]string{}, b.Args...), pgPITRArgs()...)
	}
	// The server's csvlog, pg_stat_statements and auto_explain, which
	// Query insights' per-execution readings and System insights' Log
	// errors come from (#2253, alloydb.TelemetryArgs), on either engine:
	// an Omni server's preloads keep Omni's own first (AlloyDBOmniBackend).
	b.Args = alloydb.TelemetryArgs(b.Args)
	// Its primary's pg_stat_replication names the server (#2261): its WAL
	// receiver streams as its cluster_name, its base backup as its name.
	b.Args = alloydb.StandbyArgs(b.Args, spec.Server)
	if spec.ActivityQuerySize > 0 {
		// Advanced query insights' query length (#2353): the Active
		// queries view's texts are pg_stat_activity's.
		b.Args = append(b.Args, "-c", fmt.Sprintf("track_activity_query_size=%d", spec.ActivityQuerySize))
	}
	if spec.ReplicaOf != "" {
		b = components.CloudSQLReplicaBackend(b, false, components.SQLReplicaSource{Host: spec.ReplicaOf, Epoch: int(spec.Epoch),
			AppName: spec.Server})
	}
	if spec.Pooler != nil {
		// Managed connection pooling: PgBouncer beside the server, as
		// Cloud SQL's (#2141), with the connectors' pool beside it.
		b.Sidecars = append(b.Sidecars, components.AlloyDBPoolers(spec.Pooler)...)
	}
	// Every TCP sign-in is checked by password (#2208); CloudBurrow signs
	// in as its management role. The initial user's password is set by
	// the API (setupPrimary).
	return components.WithPostgresAuth(b, components.AlloyDBAdminUser, postgresAdminPassword(e.cfg), "", "")
}

// pgauditImage is the pgAudit image built for version, "" before one is.
func (e *alloyDBEngine) pgauditImage(version string) string {
	e.pgauditMu.Lock()
	defer e.pgauditMu.Unlock()
	return e.pgaudit[version]
}

// ensurePgAudit builds and loads the pgAudit image of spec's version
// when it sets the alloydb.enable_pgaudit flag (components.AlloyDBPgAuditSet)
// and runs PostgreSQL (#2278): built once per version, from the version's
// pinned image and pgAudit release (components.AlloyDBPgAuditBuild).
//
// With e.prebuilt (alloyDBPrebuiltEnv) it is never built: the image must
// be in this machine's Docker already, as CI's AlloyDB parts load it from
// the alloydb-images job's artifacts (tools/alloydbimages), so a part
// never fetches Alpine's packages and pgAudit's source at test time
// (#3331: main run 50855942941's alloydbmetrics 7/8 failed both pgAudit
// tests when apk add found no packages). A failure fails the server's
// start, and the operation that started it, with a status that says
// what failed: FailedPrecondition for an image not loaded, Unavailable
// for a build that failed (its packages or source not fetched), which a
// retry builds again; never a bare "internal error".
func (e *alloyDBEngine) ensurePgAudit(ctx context.Context, spec alloydb.ServerSpec) error {
	if _, set := spec.Flags["alloydb.enable_pgaudit"]; !set {
		return nil
	}
	if spec.Omni.Accepted() && components.AlloyDBOmniImage(spec.Version) != "" {
		return nil
	}
	e.pgauditMu.Lock()
	defer e.pgauditMu.Unlock()
	if e.pgaudit[spec.Version] != "" {
		return nil
	}
	build := e.buildPgAudit
	if build == nil {
		build = func(ctx context.Context, version string) (string, error) {
			if e.prebuilt {
				return e.pgauditPrebuilt(ctx, version)
			}
			return alloyDBPgAuditImage(ctx, e.cfg, version, e.baseImage(version))
		}
	}
	img, err := build(ctx, spec.Version)
	if err != nil {
		if e.prebuilt {
			return apierror.FailedPrecondition("alloydb.enable_pgaudit: the pgAudit image of %s: %v", spec.Version, err)
		}
		return &apierror.Error{Code: codes.Unavailable, Reason: "backendError",
			Message: fmt.Sprintf("alloydb.enable_pgaudit: the pgAudit image of %s could not be built: %v", spec.Version, err)}
	}
	if e.pgaudit == nil {
		e.pgaudit = map[string]string{}
	}
	e.pgaudit[spec.Version] = img
	return nil
}

// pgauditPrebuilt is version's pgAudit image over the image its servers
// run (e.baseImage), as tools/alloydbimages builds it, when it is in this
// machine's Docker, loaded into the cluster; an image not there is an
// error naming alloyDBPrebuiltEnv, never a build (#3331).
func (e *alloyDBEngine) pgauditPrebuilt(ctx context.Context, version string) (string, error) {
	tag, _, _, ok := components.AlloyDBPgAuditBuildFrom(version, e.baseImage(version))
	if !ok {
		return "", fmt.Errorf("no pgAudit release for %s", version)
	}
	there := e.prebuiltImage
	if there == nil {
		there = func(ctx context.Context, tag string) error { return alloyDBPrebuilt(ctx, e.cfg, tag) }
	}
	if err := there(ctx, tag); err != nil {
		return "", err
	}
	load := e.loadImage
	if load == nil {
		load = func(ctx context.Context, tag string) error { return alloyDBLoad(ctx, e.cfg, tag) }
	}
	if err := load(ctx, tag); err != nil {
		return "", fmt.Errorf("loading %s into the cluster: %w", tag, err)
	}
	return tag, nil
}

// alloyDBPgAuditImage builds version's pgAudit image over base (the
// version's image or its extensions image) for the cluster's nodes'
// architecture, labelled for the instance (whose stop or delete
// removes it, #2152), unless it is built, and loads it into the cluster.
func alloyDBPgAuditImage(ctx context.Context, cfg config.Config, version, base string) (string, error) {
	tag, _, args, ok := components.AlloyDBPgAuditBuildFrom(version, base)
	if !ok {
		return "", fmt.Errorf("no pgAudit release for %s", version)
	}
	loader := &images.Loader{ClusterName: cfg.ClusterName(), Runner: images.ExecRunner{}}
	// The instance references the image, built or not, so another
	// instance's stop keeps it while this one uses it (#2597).
	if err := dockergc.Reference(ctx, vmDocker, cfg.Name, tag); err != nil {
		arch, err := loader.NodeArchitecture(ctx, cfg.KubeconfigPath())
		if err != nil {
			return "", fmt.Errorf("the cluster's node architecture: %w", err)
		}
		build := append(append([]string{"build", "--platform", "linux/" + arch}, dockergc.LabelArgs(cfg.Name)...), "-t", tag)
		for _, a := range args {
			build = append(build, "--build-arg", a)
		}
		cmd := hostdocker.CommandContext(ctx, "docker", append(build, "-")...)
		cmd.Stdin = strings.NewReader(components.PgAuditDockerfile)
		if out, err := cmd.CombinedOutput(); err != nil {
			return "", fmt.Errorf("docker build: %v\n%s", err, tailLines(string(out), 25))
		}
		if err := dockergc.Reference(ctx, vmDocker, cfg.Name, tag); err != nil {
			return "", err
		}
	}
	if err := loader.Load(ctx, tag, cfg.KubeconfigPath()); err != nil {
		return "", err
	}
	return tag, nil
}

// alloyDBWALSenders is every server's max_wal_senders unless its flags
// set one.
const alloyDBWALSenders = "32"

func sortedFlagNames(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

func (e *alloyDBEngine) forwarder(server string) *netfwd.Forwarder {
	e.mu.Lock()
	defer e.mu.Unlock()
	if f := e.fwds[server]; f != nil {
		return f
	}
	f := netfwd.New(netfwd.Target{Name: server, Namespace: e.inst.Namespace, ServicePort: components.CloudSQLPort,
		Label: server}, e.cfg.KubeconfigPath(), e.cfg.BindAddress)
	f.Logf = e.logf
	e.fwds[server] = f
	return f
}

func (e *alloyDBEngine) Addr(server string) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if f := e.fwds[server]; f != nil && e.up[server] {
		return f.HostAddr()
	}
	return ""
}

func (e *alloyDBEngine) rollout(ctx context.Context, server string) error {
	_, err := e.inst.Kubectl(ctx, "-n", e.inst.Namespace, "rollout", "status", "deployment/"+server, "--watch=true", "--timeout=280s")
	if err != nil {
		logs, _ := e.inst.Kubectl(ctx, "-n", e.inst.Namespace, "logs", "deployment/"+server, "--tail=5")
		return fmt.Errorf("the server %s did not become ready: %w %s", server, err, strings.TrimSpace(logs))
	}
	return nil
}

// serves waits until server's PostgreSQL answers through its tunnel.
func (e *alloyDBEngine) serves(ctx context.Context, server string) error {
	deadline := time.Now().Add(3 * time.Minute)
	for {
		addr := e.Addr(server)
		if addr != "" {
			c, err := pgx.Connect(ctx, (&url.URL{Scheme: "postgres", User: url.UserPassword(components.AlloyDBAdminUser, postgresAdminPassword(e.cfg)),
				Host: addr, Path: "/postgres", RawQuery: "sslmode=disable&connect_timeout=5"}).String())
			if err == nil {
				err = c.Ping(ctx)
				_ = c.Close(ctx)
				if err == nil {
					return nil
				}
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("the server %s does not answer through its tunnel: %w", server, err)
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func (e *alloyDBEngine) psql(ctx context.Context, server, script string) (string, error) {
	var out strings.Builder
	err := nodeExec(e.cfg, server)(ctx, strings.NewReader(script), &out,
		"psql", "-v", "ON_ERROR_STOP=1", "-X", "-qtA", "-U", "postgres", "-d", "postgres")
	if err != nil {
		return "", fmt.Errorf("%s: %w %s", server, err, strings.TrimSpace(out.String()))
	}
	return strings.TrimSpace(out.String()), nil
}

func (e *alloyDBEngine) Start(ctx context.Context, spec alloydb.ServerSpec) error {
	if err := e.ensureExt(ctx, spec); err != nil {
		return err
	}
	if err := e.ensurePgAudit(ctx, spec); err != nil {
		return err
	}
	if e.mlGateway != "" {
		if err := e.ensureML(ctx, spec); err != nil {
			return err
		}
	}
	e.ensureOracleFDW(ctx, spec)
	// A server of a cluster with a customer-managed key runs on its
	// encrypted volume, opened on the node first (#2313).
	mnt, err := e.openVolume(ctx, spec)
	if err != nil {
		return err
	}
	b := e.backend(spec)
	b.HostDataPath = mnt
	// Every server has a key the Omni model relay takes, so a node's
	// calls are told apart; an Omni server's ML agent is given it (#2290).
	if e.mlKey != nil {
		if _, err := e.mlKey(spec.Server, spec.Project); err != nil {
			e.logf("AlloyDB: %s's service account key: %v", spec.Server, err)
		}
	}
	if b, err = e.withOmniML(ctx, b, spec); err != nil {
		e.logf("AlloyDB: %v", err)
		return err
	}
	// Its own connections' egress, before its pod runs (#2573).
	if err := e.SetOutbound(ctx, spec.Server, spec.OutboundPublicIP); err != nil {
		return fmt.Errorf("the egress of %s: %w", spec.Server, err)
	}
	if err := e.inst.Apply(ctx, b.Manifest(e.inst.Namespace, e.inst.Instance)); err != nil {
		return err
	}
	if _, err := e.inst.Kubectl(ctx, "-n", e.inst.Namespace, "scale", "deployment/"+spec.Server, "--replicas=1"); err != nil {
		return err
	}
	if err := e.rollout(ctx, spec.Server); err != nil {
		return err
	}
	if spec.ReplicaOf == "" {
		// A read pool's server takes a base backup of the primary and
		// streams from it, as a Cloud SQL replica's does: the replication
		// role, its pg_hba.conf line, and the WAL kept for it.
		if _, err := e.psql(ctx, spec.Server, pgStandbySource+pgKeepWAL(spec.Version)); err != nil {
			return fmt.Errorf("prepare %s for its read pools: %w", spec.Server, err)
		}
		const line = "host replication " + components.SQLReplicaUser + " all trust"
		const add = `hba=$(psql -U postgres -XtAc 'SHOW hba_file') && { grep -qxF '` + line + `' "$hba" || ` +
			`{ echo '` + line + `' >> "$hba" && psql -U postgres -XtAc 'SELECT pg_reload_conf()'; }; }`
		var o strings.Builder
		if err := nodeExec(e.cfg, spec.Server)(ctx, nil, &o, "sh", "-c", add); err != nil {
			return fmt.Errorf("let read pools connect to %s: %w %s", spec.Server, err, o.String())
		}
	}
	f := e.forwarder(spec.Server)
	e.mu.Lock()
	started := e.up[spec.Server]
	e.mu.Unlock()
	if !started {
		if err := f.Start(ctx); err != nil {
			return fmt.Errorf("the tunnel of %s: %w", spec.Server, err)
		}
		e.mu.Lock()
		e.up[spec.Server] = true
		e.mu.Unlock()
		e.logf("AlloyDB server %s (port %d) is at %s", spec.Server, components.CloudSQLPort, f.HostAddr())
	}
	if err := e.serves(ctx, spec.Server); err != nil {
		return err
	}
	return e.syncPoolers(ctx, spec)
}

// syncPoolers starts the tunnels of spec's poolers when it pools
// connections, and stops them when it does not.
func (e *alloyDBEngine) syncPoolers(ctx context.Context, spec alloydb.ServerSpec) error {
	if spec.Pooler == nil {
		e.stopPoolers(ctx, spec.Server)
		return nil
	}
	for _, port := range []int{components.AlloyDBPoolerPort, components.AlloyDBConnectorPoolerPort} {
		e.mu.Lock()
		f := e.pools[spec.Server][port]
		e.mu.Unlock()
		if f != nil {
			continue
		}
		f = netfwd.New(netfwd.Target{Name: spec.Server, Namespace: e.inst.Namespace, ServicePort: port,
			Label: fmt.Sprintf("alloydb-pooler-%s-%d", spec.Server, port)}, e.cfg.KubeconfigPath(), e.cfg.BindAddress)
		f.Logf = e.logf
		if err := f.Start(ctx); err != nil {
			return fmt.Errorf("the tunnel of %s's connection pooler: %w", spec.Server, err)
		}
		e.mu.Lock()
		if e.pools[spec.Server] == nil {
			e.pools[spec.Server] = map[int]*netfwd.Forwarder{}
		}
		e.pools[spec.Server][port] = f
		e.mu.Unlock()
		e.logf("AlloyDB server %s pools connections: its pooler (port %d) is at %s", spec.Server, port, f.HostAddr())
	}
	return nil
}

func (e *alloyDBEngine) stopPoolers(ctx context.Context, server string) {
	e.mu.Lock()
	fs := e.pools[server]
	delete(e.pools, server)
	e.mu.Unlock()
	for _, f := range fs {
		_ = f.Stop(ctx)
	}
}

func (e *alloyDBEngine) PoolerAddr(server string, connectors bool) string {
	port := components.AlloyDBPoolerPort
	if connectors {
		port = components.AlloyDBConnectorPoolerPort
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if f := e.pools[server][port]; f != nil {
		return f.HostAddr()
	}
	return ""
}

// Promote ends server's recovery, and waits until it takes writes.
func (e *alloyDBEngine) Promote(ctx context.Context, server string) error {
	// The block promotes only a server still in recovery, so it is run
	// again when kubectl exec fails to start it: a pod's exec can fail
	// once ("OCI runtime exec failed ... broken pipe") while the node is
	// busy.
	var err error
	for attempt := 0; attempt < 5; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return fmt.Errorf("promote %s: %w", server, err)
			case <-time.After(3 * time.Second):
			}
		}
		if _, err = e.psql(ctx, server, `DO $$BEGIN
  IF pg_is_in_recovery() THEN
    PERFORM pg_promote(true, 120);
  END IF;
END$$;
SELECT pg_is_in_recovery();`); err == nil {
			return nil
		}
	}
	return fmt.Errorf("promote %s: %w", server, err)
}

func (e *alloyDBEngine) stopTunnel(ctx context.Context, server string) {
	e.mu.Lock()
	f := e.fwds[server]
	delete(e.fwds, server)
	delete(e.up, server)
	e.mu.Unlock()
	if f != nil {
		_ = f.Stop(ctx)
	}
	e.stopPoolers(ctx, server)
}

func (e *alloyDBEngine) Stop(ctx context.Context, server string) error {
	e.stopTunnel(ctx, server)
	if _, err := e.inst.Kubectl(ctx, "-n", e.inst.Namespace, "scale", "deployment/"+server, "--replicas=0"); err != nil {
		return err
	}
	if _, err := e.inst.Kubectl(ctx, "-n", e.inst.Namespace, "wait", "--for=delete", "pod", "-l", "app="+server,
		"--timeout=120s"); err != nil && !strings.Contains(err.Error(), "no matching resources") {
		return err
	}
	// An encrypted volume is closed once no pod has it (#2313).
	return e.closeVolume(ctx, server)
}

func (e *alloyDBEngine) Restart(ctx context.Context, server string) error {
	if _, err := e.inst.Kubectl(ctx, "-n", e.inst.Namespace, "rollout", "restart", "deployment/"+server); err != nil {
		return err
	}
	if err := e.rollout(ctx, server); err != nil {
		return err
	}
	return e.serves(ctx, server)
}

func (e *alloyDBEngine) Remove(ctx context.Context, server string) error {
	// Each step that takes longer than alloyDBSlowStep is logged, so a
	// slow delete says where its time went (#2810: a DeleteCluster that
	// ran on for more than 190 s after its pod was deleted, with nothing
	// in the diagnostics to say why).
	step := time.Now()
	slow := func(what string) {
		if d := time.Since(step); d >= alloyDBSlowStep {
			e.logf("AlloyDB server %s: removing it: %s took %s", server, what, d.Round(time.Second))
		}
		step = time.Now()
	}
	e.stopTunnel(ctx, server)
	slow("stopping its tunnels")
	_, err := e.inst.Kubectl(ctx, "-n", e.inst.Namespace, "delete", "deployment/"+server, "service/"+server,
		"persistentvolumeclaim/"+server+"-data", "networkpolicy/"+alloyDBOutboundPolicyName(server), "--ignore-not-found", "--wait=true")
	slow("deleting its deployment, service, volume claim and network policy")
	if err != nil {
		return err
	}
	// The deployment's pods go first: then its encrypted volume, if it has
	// one, is closed and its image deleted (#2313).
	if _, err := e.inst.Kubectl(ctx, "-n", e.inst.Namespace, "wait", "--for=delete", "pod", "-l", "app="+server,
		"--timeout=120s"); err != nil && !strings.Contains(err.Error(), "no matching resources") {
		slow("waiting for its pods to go")
		return err
	}
	slow("waiting for its pods to go")
	if e.removeKey != nil {
		e.removeKey(server)
	}
	err = e.deleteVolume(ctx, server)
	slow("deleting its encrypted volume")
	return err
}

// alloyDBSlowStep is how long a step of removing a server takes before
// Remove logs it.
const alloyDBSlowStep = 10 * time.Second

// Prune removes the AlloyDB servers that keep names none of.
func (e *alloyDBEngine) Prune(ctx context.Context, keep []string) error {
	out, err := e.inst.Kubectl(ctx, "-n", e.inst.Namespace, "get", "deployments", "-l", "cloudburrow.dev/owned=true", "-o", "name")
	if err != nil {
		return err
	}
	kept := map[string]bool{}
	for _, k := range keep {
		kept[k] = true
	}
	for _, line := range strings.Fields(out) {
		_, n, _ := strings.Cut(line, "/")
		if strings.HasPrefix(n, "alloydb-") && !kept[n] {
			e.logf("removing AlloyDB server %s, which this run does not keep", n)
			_ = e.Remove(ctx, n)
		}
	}
	return nil
}

func (e *alloyDBEngine) Dump(ctx context.Context, server, dir string) error {
	return e.dump.Dump(ctx, e.target(server), dir)
}

func (e *alloyDBEngine) Load(ctx context.Context, server, dir string) error {
	return e.dump.Load(ctx, e.target(server), dir)
}

func (e *alloyDBEngine) PITRBase(ctx context.Context, server string) error {
	return e.dump.PITRBase(ctx, e.target(server))
}

func (e *alloyDBEngine) RecoverTo(ctx context.Context, server string, at time.Time, dir string) error {
	return e.dump.pgRecoverToDir(ctx, e.target(server), at, dir)
}

// Close stops every tunnel; the servers stay, with the cluster.
func (e *alloyDBEngine) Close() {
	e.mu.Lock()
	fs := e.fwds
	pools := e.pools
	e.fwds, e.up, e.pools = map[string]*netfwd.Forwarder{}, map[string]bool{}, map[string]map[int]*netfwd.Forwarder{}
	e.mu.Unlock()
	for _, f := range fs {
		_ = f.Stop(context.Background())
	}
	for _, m := range pools {
		for _, f := range m {
			_ = f.Stop(context.Background())
		}
	}
}

// alloyDBInstancePorts are the ports of a range low-high (#2386).
func alloyDBInstancePorts(v string) ([]int, error) {
	lo, hi, ok := strings.Cut(strings.TrimSpace(v), "-")
	a, errA := strconv.Atoi(strings.TrimSpace(lo))
	b, errB := strconv.Atoi(strings.TrimSpace(hi))
	if !ok || errA != nil || errB != nil || a < 1 || b > 65535 || a > b {
		return nil, fmt.Errorf("%q is not a range of ports low-high", v)
	}
	out := make([]int, 0, b-a+1)
	for p := a; p <= b; p++ {
		out = append(out, p)
	}
	return out, nil
}
