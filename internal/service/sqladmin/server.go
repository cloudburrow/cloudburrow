// Package sqladmin serves the Cloud SQL Admin API (sqladmin v1 and v1beta4,
// #1301) over the PostgreSQL and MySQL servers CloudBurrow runs.
//
// Google publishes no Cloud SQL emulator, so there is nothing to wrap: each
// running server is described as one Cloud SQL instance, and the databases
// and users methods run CREATE, ALTER and DROP in that server, so what they
// report is what the server holds. Nothing here keeps its own copy of a
// database or a user.
//
// What cannot be faithful is refused with 501 and says why: creating,
// patching, restarting or deleting an instance (that would mean starting or
// stopping a server). IAM database authentication is in iamauth.go. The connector path
// (connectSettings, generateEphemeralCert and the TLS listener on 3307) is
// in connector.go (#1330).
package sqladmin

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/apiauth"
	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/hostguard"
	"github.com/cloudburrow/cloudburrow/internal/portrange"
	"github.com/cloudburrow/cloudburrow/internal/sysparams"
)

// Region is the region every instance reports. CloudBurrow has no regions;
// one constant keeps connection names stable.
const Region = "us-central1"

// Database is one database, as an engine reports it.
type Database struct {
	Name, Charset, Collation string
}

// User is one user, as an engine reports it. Host is MySQL's; PostgreSQL's
// is empty, as Cloud SQL's is.
type User struct {
	Name, Host string
	// Type is the Admin API's user type, "" for BUILT_IN; IAMEmail is an
	// IAM user's full email, which MySQL's user name drops (#1944).
	Type, IAMEmail string
	// IAMStatus is a CLOUD_IAM_GROUP's iamStatus (#1524), ACTIVE or
	// INACTIVE; "" for every other type.
	IAMStatus string
	// Policy is the user's own password policy and its status (#2009),
	// nil for none or where the engine serves none.
	Policy *UserPolicy
}

// Engine is one running server.
type Engine interface {
	// Instance is the instance's name in the API.
	Instance() string
	// DatabaseVersion is the Cloud SQL enum, such as POSTGRES_17.
	DatabaseVersion() string
	// InstalledVersion is the server's own version as Cloud SQL spells
	// databaseInstalledVersion, such as POSTGRES_17_11, read from the server.
	InstalledVersion(ctx context.Context) (string, error)
	// Addr is the host address the server is reached at, empty when its
	// tunnel is not up.
	Addr() string
	ListDatabases(ctx context.Context) ([]Database, error)
	CreateDatabase(ctx context.Context, d Database) error
	UpdateDatabase(ctx context.Context, d Database) error
	DeleteDatabase(ctx context.Context, name string) error
	ListUsers(ctx context.Context) ([]User, error)
	CreateUser(ctx context.Context, u User, password string) error
	UpdateUser(ctx context.Context, u User, password string) error
	DeleteUser(ctx context.Context, u User) error
}

// apiError is an error with the HTTP status and Google status it answers.
type apiError struct {
	code   int
	status string
	msg    string
}

func (e *apiError) Error() string { return e.msg }

// HTTPStatus is the HTTP status the error answers, for the services that
// call this one (Backup and DR's job logs, #1924).
func (e *apiError) HTTPStatus() int { return e.code }

// GoogleStatus is the error's Google status, such as NOT_FOUND.
func (e *apiError) GoogleStatus() string { return e.status }

// Errorf is an error the server answers with code and the matching status.
func Errorf(code int, format string, args ...any) error {
	st := map[int]string{
		http.StatusBadRequest: "INVALID_ARGUMENT", http.StatusNotFound: "NOT_FOUND",
		http.StatusConflict: "ALREADY_EXISTS", http.StatusNotImplemented: "UNIMPLEMENTED",
		http.StatusPreconditionFailed: "FAILED_PRECONDITION", http.StatusServiceUnavailable: "UNAVAILABLE",
		http.StatusUnauthorized: "UNAUTHENTICATED", http.StatusForbidden: "PERMISSION_DENIED",
	}[code]
	if st == "" {
		st = "UNKNOWN"
	}
	return &apiError{code: code, status: st, msg: fmt.Sprintf(format, args...)}
}

// Server is the Admin API's HTTP server.
type Server struct {
	addr    string
	engines []Engine

	// enforced is the servers of the instances with connectorEnforcement
	// REQUIRED (connectorenforcement.go), refreshed with every save, which
	// the tunnels' gates read without the instances' lock.
	enforced sync.Map
	// epMu guards epLast, the private endpoints last read (privateip.go).
	epMu   sync.Mutex
	epLast endpoints

	// notify is the maintenance notifications (#2441, maintenancenotify.go).
	notify notifier

	mu  sync.Mutex
	ops map[string]map[string]any // by operation name
	// opOrder is creation order, for operations.list.
	opOrder []string
	// opHooks run when finish ends their operation (#1924).
	opHooks map[string]func(error)

	srv *http.Server
	ln  net.Listener
	// conn is the connector path, nil unless EnableConnector was called.
	conn *connector
	// iam is IAM database authentication (#1944, iamauth.go).
	iam iamAuth
	// domainRecords looks up the domains connectors name instances by
	// (#2350, domainname.go).
	domainRecords atomic.Pointer[DomainRecords]
	// mssqlEULA is the acceptance of Microsoft's SQL Server licence `up`
	// was given for every SQL Server instance (#1916), nil for none;
	// guarded by emu.
	mssqlEULA *EULAAcceptance
	// mslog runs SQL Server instances' transaction log chains (#1916).
	mslog msLogs
	// networks are the Compute Engine networks private IP settings are
	// checked against (vpc.go, #1936), nil for none; guarded by emu.
	networks func() Networks
	// autoConn makes Private Service Connect's automatic endpoints
	// (autoconnect.go, #2141), nil for none; guarded by emu.
	autoConn AutoConnector
	// apiEnabled reports whether an API is enabled in a project (Service
	// Usage), for DNS automation's status (#2348), nil for always; guarded
	// by emu.
	apiEnabled func(project, api string) bool
	// tags binds DatabaseInstance.tags through Resource Manager (tags.go,
	// #1524), nil for none; guarded by emu.
	tags func() TagBinder
	// writes are the created instances, nil unless EnableInstanceWrites
	// was called; emu guards them.
	emu    sync.RWMutex
	writes *instances
	// backups are the backup runs, nil unless EnableBackups was called.
	backups *backupStore
	// backupdr resolves Backup and DR names (#1433), nil unless
	// SetBackupDR was called; emu guards it.
	backupdr BackupDR
	// transfers are imports and exports, nil unless EnableTransfers was
	// called (#1380).
	transfers *transfers
	// certs are the instances' client certificates (sslCerts, #1380).
	certs *sslCertStore
	// secrets reads executeSql's passwordSecretVersion (#1462), nil
	// unless SetSecretAccessor was called; emu guards it.
	secrets SecretAccessor
	// kms is Cloud KMS, for diskEncryptionConfiguration (#1538), nil unless
	// UseKMS was called; emu guards it.
	kms KeyService
	// privateca is Certificate Authority Service, for
	// CUSTOMER_MANAGED_CAS_CA (#1834), nil unless
	// UseCertificateAuthorityService was called; emu guards it.
	privateca CertificateAuthorityService
	stopAuto  chan struct{}
	// stopMaint stops maintenanceLoop (#1524).
	stopMaint chan struct{}
	// bg is the server's background work (background.go), which Stop
	// cancels and waits for.
	bg background
	// provClosed is set once Stop has closed the provisioner.
	provClosed bool
	// advances are the retention clock's Advances (#1330), oldest first.
	clockMu  sync.Mutex
	advances []clockAdvance
	// Observe, if set, is called once per request with the method name and
	// the answer's status.
	Observe func(method string, code int)
	// servers are the instances whose server in the cluster has another
	// name than theirs (Spec.Server, #1614), by instance name.
	servers sync.Map
	// poolTurns are the read pools' read endpoints' turns among their
	// nodes, by instance (readpool.go, #1524).
	poolTurns sync.Map
	// asMu guards nodeCPU and cpuLast, the read pool autoscaler's CPU
	// readings by node server, unhealthy, the repairer's counts, and
	// auditSink.
	asMu    sync.Mutex
	nodeCPU NodeCPU
	cpuLast map[string]cpuSample
	// unhealthy counts, by read pool node server, the repairer's readings
	// in a row that found the node down or its replication broken (#2345).
	unhealthy map[string]int
	// auditSink receives the system event audit log entries (#2345).
	auditSink func(AuditEvent)
	// bgs are the blue-green deployments (#1614); emu guards them.
	bgs map[string]*blueGreen
	// Wrap, when set before Start, wraps the API's handler: the gate
	// refusing calls in a project where the API is disabled (#1914).
	Wrap func(http.Handler) http.Handler
	// Enforce, when set before Start, wraps the API's handler inside Wrap:
	// IAM enforcement (#1879).
	Enforce func(http.Handler) http.Handler
}

// ServerOf is the name of instance name's server in the cluster: its own
// name, unless a blue-green switchover moved it to another server.
func (s *Server) ServerOf(name string) string {
	if v, ok := s.servers.Load(name); ok {
		return v.(string)
	}
	return name
}

// noteServer records spec's server name for ServerOf.
func (s *Server) noteServer(spec Spec) {
	if spec.Server != "" && spec.Server != spec.Name {
		s.servers.Store(spec.Name, spec.Server)
	} else {
		s.servers.Delete(spec.Name)
	}
}

// NewServer serves engines at addr once started.
func NewServer(addr string, engines ...Engine) *Server {
	return &Server{addr: addr, engines: engines, ops: map[string]map[string]any{}}
}

func (s *Server) Name() string { return "sqladmin" }

// Start binds the listener and serves in the background.
func (s *Server) Start(context.Context) error {
	ln, err := portrange.Listen("tcp", s.addr)
	if err != nil {
		return fmt.Errorf("sqladmin: listen on %s: %w", s.addr, err)
	}
	s.ln = ln
	if s.conn != nil {
		s.conn.start(s)
	}
	if s.writes != nil {
		s.restore()
	}
	if s.backups != nil {
		stop := make(chan struct{})
		s.stopAuto = stop
		s.goBackground(func() { s.automate(stop) })
		s.goBackground(func() { s.msLogLoop(stop) })
	}
	if s.writes != nil {
		stop := make(chan struct{})
		s.stopMaint = stop
		s.goBackground(func() { s.maintenanceLoop(stop) })
		s.goBackground(func() { s.autoscaleLoop(stop) })
		s.goBackground(func() { s.repairLoop(stop) })
	}
	// Loopback-only, but a rebound or cross-site page reaches
	// loopback too (#676, #1586).
	var h http.Handler = s
	if s.Enforce != nil {
		h = s.Enforce(h)
	}
	if s.Wrap != nil {
		h = s.Wrap(h)
	}
	srv := &http.Server{Handler: hostguard.Wrap(apiauth.Wrap(sysparams.Wrap(h, sysparams.Options{}), apiauth.Options{Service: "sqladmin.googleapis.com"})), ReadHeaderTimeout: 10 * time.Second}
	s.srv = srv
	go func() { _ = srv.Serve(ln) }()
	return nil
}

// Stop shuts the server down: the API's listener, once its requests are
// answered, the connector's, the background loops, and every operation
// still running, which is cancelled and waited for, until ctx is done.
// It stops what the Enable calls set up whether or not Start was called
// (a test serves the server with httptest), and a second Stop does
// nothing more. A stopped server writes nothing more to its directories.
func (s *Server) Stop(ctx context.Context) error {
	var err error
	if s.srv != nil {
		err = s.srv.Shutdown(ctx)
		s.srv = nil
	}
	if s.conn != nil {
		s.conn.stop()
	}
	if s.stopAuto != nil {
		close(s.stopAuto)
		s.stopAuto = nil
	}
	if s.stopMaint != nil {
		close(s.stopMaint)
		s.stopMaint = nil
	}
	if berr := s.stopBackground(ctx); err == nil {
		err = berr
	}
	// The provisioner's tunnels go last: the operations above used them.
	s.emu.RLock()
	w := s.writes
	s.emu.RUnlock()
	if w != nil && !s.provClosed {
		s.provClosed = true
		if c, ok := w.prov.(interface{ Close() }); ok {
			c.Close()
		}
	}
	return err
}

// Addr is the bound address, empty before Start.
func (s *Server) Addr() string {
	if s.ln == nil {
		return ""
	}
	return s.ln.Addr().String()
}

// engine is the server named name: one `up` runs, or a created
// instance's.
func (s *Server) engine(name string) Engine {
	s.emu.RLock()
	defer s.emu.RUnlock()
	return s.engineLocked(name)
}

func (s *Server) engineLocked(name string) Engine {
	for _, e := range s.engines {
		if e.Instance() == name {
			return e
		}
	}
	if s.writes != nil {
		if c := s.writes.byName[name]; c != nil {
			return c.engine
		}
	}
	return nil
}

// createdNamed is the created instance named name in project, nil when
// there is none.
func (s *Server) createdNamed(project, name string) *created {
	s.emu.RLock()
	defer s.emu.RUnlock()
	if s.writes == nil {
		return nil
	}
	if c := s.writes.byName[name]; c != nil && c.spec.Project == project {
		return c
	}
	return nil
}

// ServeHTTP routes /v1/... and /sql/v1beta4/..., which differ only in prefix.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	r, err := gunzipBody(r)
	if err != nil {
		s.fail(w, "", err)
		return
	}
	path := r.URL.Path
	if path == ClockPath || strings.HasPrefix(path, MaintenanceControlPrefix) {
		var out any
		var err error
		if path == ClockPath {
			out, err = s.serveClock(r)
		} else {
			out, err = s.serveMaintenanceControl(r)
		}
		if err != nil {
			s.fail(w, "", err)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=UTF-8")
		_ = json.NewEncoder(w).Encode(out)
		return
	}
	var prefix string
	switch {
	case strings.HasPrefix(path, "/v1/"):
		prefix = "/v1/"
	case strings.HasPrefix(path, "/sql/v1beta4/"):
		prefix = "/sql/v1beta4/"
	default:
		s.fail(w, "", Errorf(http.StatusNotFound, "%s is not a Cloud SQL Admin API path", path))
		return
	}
	base := "http://" + r.Host + prefix
	parts := strings.Split(strings.Trim(strings.TrimPrefix(path, prefix), "/"), "/")
	method, out, err := s.route(r, base, parts)
	if err != nil {
		s.fail(w, method, err)
		return
	}
	if s.Observe != nil {
		s.Observe(method, http.StatusOK)
	}
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	_ = json.NewEncoder(w).Encode(out)
}

func (s *Server) fail(w http.ResponseWriter, method string, err error) {
	var ae *apiError
	if !errors.As(err, &ae) {
		ae = &apiError{code: http.StatusBadRequest, status: "FAILED_PRECONDITION", msg: err.Error()}
	}
	if s.Observe != nil {
		s.Observe(method, ae.code)
	}
	if ae.code == http.StatusNotImplemented && method != "" && !apierror.NamesMethod(ae.msg, discoveryID(method)) {
		// Every 501 names its method, by its discovery ID (#2623).
		method = discoveryID(method)
		named := *ae
		named.msg = method + ": " + ae.msg
		ae = &named
	}
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	w.WriteHeader(ae.code)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
		"code": ae.code, "message": ae.msg, "status": ae.status,
		"errors": []map[string]any{{"domain": "global", "reason": strings.ToLower(ae.status), "message": ae.msg}},
	}})
}

// discoveryID is method as the discovery document spells it, whose IDs'
// verbs are not all lower camel case (sql.instances.ListEntraIdCertificates).
func discoveryID(method string) string {
	for _, m := range Methods {
		if strings.EqualFold(m.ID, method) {
			return m.ID
		}
	}
	return method
}

func unimplemented(what, why string) error {
	return Errorf(http.StatusNotImplemented, "CloudBurrow does not implement %s: %s", what, why)
}

const instanceWhy = "this server was started without instance writes (docs/cloudsql.md)"

// The reasons the instance methods CloudBurrow cannot serve faithfully are
// refused (#1462): each names what is missing.
const (
	sqlServerFeatureWhy = "it is a SQL Server feature that CloudBurrow's SQL Server instances (#1916) do not have: " +
		"they run Microsoft's container image with SQL authentication only"
)

// verbWhy is why an instance method other than restart is not served.
func verbWhy(verb string) string {
	switch verb {
	case "acquireSsrsLease", "releaseSsrsLease":
		return "SQL Server Reporting Services leases: " + sqlServerFeatureWhy
	case "listEntraIdCertificates", "addEntraIdCertificate", "rotateEntraIdCertificate":
		return "Microsoft Entra ID authentication: " + sqlServerFeatureWhy
	}
	return "beneath an instance only databases, users, backupRuns, connectSettings, restart, restoreBackup and clone are served; " +
		"see docs/cloudsql.md for what is served"
}

func (s *Server) route(r *http.Request, base string, p []string) (string, any, error) {
	if len(p) == 1 && p[0] == "flags" && r.Method == http.MethodGet {
		out, err := listFlags(r.URL.Query().Get("databaseVersion"))
		return "sql.flags.list", out, err
	}
	if len(p) == 3 && p[0] == "projects" && p[2] == "tiers" && r.Method == http.MethodGet {
		return "sql.tiers.list", listTiers(), nil
	}
	if len(p) == 2 && p[0] == "projects" && strings.HasSuffix(p[1], ":pointInTimeRestore") &&
		strings.TrimSuffix(p[1], ":pointInTimeRestore") != "" && r.Method == http.MethodPost {
		out, err := s.pointInTimeRestore(r, base, strings.TrimSuffix(p[1], ":pointInTimeRestore"))
		return "sql.instances.pointInTimeRestore", out, err
	}
	if len(p) == 4 && p[0] == "locations" && p[2] == "dns" && strings.HasSuffix(p[3], ":resolveConnectSettings") {
		if r.Method != http.MethodGet {
			return "sql.connect.resolve", nil, Errorf(http.StatusNotFound, "method %s is not served on resolveConnectSettings", r.Method)
		}
		out, err := s.resolveConnectSettings(r, p[1], strings.TrimSuffix(p[3], ":resolveConnectSettings"))
		return "sql.connect.resolve", out, err
	}
	if len(p) >= 5 && p[0] == "projects" && p[2] == "locations" && p[4] == "blueGreenDeployments" {
		return s.blueGreenDeployments(r, base, p)
	}
	if len(p) < 2 || p[0] != "projects" || p[1] == "" || strings.Contains(p[1], ":") || len(p) == 2 {
		// flags and locations.
		return "", nil, unimplemented(r.URL.Path, "only instances, databases, users and operations are served")
	}
	project := p[1]
	rest := p[2:]
	ctx := r.Context()
	switch rest[0] {
	case "operations":
		switch {
		case len(rest) == 1 && r.Method == http.MethodGet:
			return "sql.operations.list", s.listOperations(project, r.URL.Query().Get("instance")), nil
		case len(rest) == 2 && r.Method == http.MethodGet:
			op, err := s.operation(project, rest[1])
			return "sql.operations.get", op, err
		case len(rest) == 3 && rest[2] == "cancel" && r.Method == http.MethodPost:
			out, err := s.cancelOperation(project, rest[1])
			return "sql.operations.cancel", out, err
		}
		return "sql.operations", nil, Errorf(http.StatusNotFound, "%s is not a Cloud SQL Admin API path", r.URL.Path)
	case "backups":
		return s.projectBackups(r, base, project, rest[1:])
	case "instances":
	default:
		return "", nil, unimplemented("projects/"+project+"/"+rest[0], "only instances, databases, users and operations are served")
	}
	if len(rest) == 1 {
		switch r.Method {
		case http.MethodGet:
			out, err := s.listInstances(ctx, base, project)
			return "sql.instances.list", out, err
		case http.MethodPost:
			out, err := s.insertInstance(r, base, project)
			return "sql.instances.insert", out, err
		}
		return "sql.instances", nil, Errorf(http.StatusNotFound, "method %s is not served on instances", r.Method)
	}
	name, verb, _ := strings.Cut(rest[1], ":")
	if rep := s.sourceNamed(project, name); rep != nil {
		return s.sourceRoute(r, base, project, rep, rest, verb)
	}
	e := s.engine(name)
	c := s.createdNamed(project, name)
	if c == nil && e != nil && s.writes != nil {
		s.emu.RLock()
		if s.writes.byName[name] != nil {
			e = nil // another project's
		}
		s.emu.RUnlock()
	}
	if e == nil && len(rest) == 3 && rest[2] == "restoreBackup" && r.Method == http.MethodPost {
		// A restore to a new instance (#1922): a backup by name makes it.
		out, err := s.restoreToNewInstance(r, base, project, name)
		return "sql.instances.restoreBackup", out, err
	}
	if e == nil {
		return "sql.instances.get", nil, Errorf(http.StatusNotFound, "The Cloud SQL instance does not exist. "+
			"CloudBurrow's instances are %s.", s.instanceNames())
	}
	if err := s.stoppedRefusal(c, r.Method, rest, verb); err != nil {
		return "sql.instances", nil, err
	}
	if err := s.poolRefusal(c, r.Method, rest, verb); err != nil {
		return "sql.instances", nil, err
	}
	if err := s.primaryBusyRefusal(c, r.Method, rest, verb); err != nil {
		return "sql.instances", nil, err
	}
	if verb == "generateEphemeralCert" {
		if r.Method != http.MethodPost {
			return "sql.connect.generateEphemeral", nil, Errorf(http.StatusNotFound, "method %s is not served on generateEphemeralCert", r.Method)
		}
		out, err := s.generateEphemeralCert(r, project, e)
		return "sql.connect.generateEphemeral", out, err
	}
	if len(rest) == 3 && r.Method == http.MethodPost && (rest[2] == "restoreBackup" || rest[2] == "clone" ||
		rest[2] == "promoteReplica" || rest[2] == "stopReplica" || rest[2] == "startReplica" || rest[2] == "failover" ||
		rest[2] == "demoteMaster" || rest[2] == "demote" || rest[2] == "switchover") {
		verb = rest[2]
	}
	if len(rest) == 3 && rest[2] == "getLatestRecoveryTime" && r.Method == http.MethodGet {
		out, err := s.latestRecoveryTime(project, e)
		return "sql.projects.instances.getLatestRecoveryTime", out, err
	}
	switch verb {
	case "promoteReplica", "stopReplica", "startReplica":
		if r.Method != http.MethodPost {
			break
		}
		out, err := s.replicaVerb(base, project, name, verb)
		return "sql.instances." + verb, out, err
	case "demoteMaster", "demote":
		if r.Method != http.MethodPost {
			break
		}
		out, err := s.demoteInstance(r, base, project, name, verb)
		return "sql.instances." + verb, out, err
	case "switchover":
		out, err := s.switchover(r, base, project, name)
		return "sql.instances.switchover", out, err
	case "failover":
		out, err := s.failover(r, base, project, name)
		return "sql.instances.failover", out, err
	case "restoreBackup":
		out, err := s.restoreBackup(r, base, project, e)
		return "sql.instances.restoreBackup", out, err
	case "clone":
		out, err := s.cloneInstance(r, base, project, e)
		return "sql.instances.clone", out, err
	}
	if verb != "" {
		return "sql.instances." + verb, nil, unimplemented("instances."+verb, verbWhy(verb))
	}
	if len(rest) == 2 {
		switch r.Method {
		case http.MethodGet:
			if c != nil {
				out, err := s.createdJSON(ctx, base, c)
				return "sql.instances.get", out, err
			}
			out, err := s.instance(ctx, base, project, e)
			return "sql.instances.get", out, err
		case http.MethodPatch:
			out, err := s.patchInstance(r, base, project, name, false)
			return "sql.instances.patch", out, err
		case http.MethodPut:
			out, err := s.patchInstance(r, base, project, name, true)
			return "sql.instances.update", out, err
		case http.MethodDelete:
			out, err := s.deleteInstance(r, base, project, name)
			return "sql.instances.delete", out, err
		}
		return "sql.instances", nil, Errorf(http.StatusNotFound, "method %s is not served on an instance", r.Method)
	}
	switch rest[2] {
	case "databases":
		return s.databases(r, base, project, e, rest[3:])
	case "users":
		return s.users(r, base, project, e, rest[3:])
	case "backupRuns":
		return s.backupRuns(r, base, project, e, rest[3:])
	case "sslCerts":
		return s.sslCerts(r, base, project, e, rest[3:])
	case "listServerCertificates":
		if len(rest) == 3 && r.Method == http.MethodGet {
			out, err := s.listServerCertificates(project, e)
			return "sql.instances.ListServerCertificates", out, err
		}
	case "addServerCertificate":
		if len(rest) == 3 && r.Method == http.MethodPost {
			out, err := s.addServerCertificate(base, project, e)
			return "sql.instances.addServerCertificate", out, err
		}
	case "rotateServerCertificate":
		if len(rest) == 3 && r.Method == http.MethodPost {
			out, err := s.rotateServerCertificate(r, base, project, e)
			return "sql.instances.RotateServerCertificate", out, err
		}
	case "listServerCas":
		if len(rest) == 3 && r.Method == http.MethodGet {
			out, err := s.listServerCas(project, e)
			return "sql.instances.listServerCas", out, err
		}
	case "addServerCa":
		if len(rest) == 3 && r.Method == http.MethodPost {
			out, err := s.addServerCa(base, project, e)
			return "sql.instances.addServerCa", out, err
		}
	case "rotateServerCa":
		if len(rest) == 3 && r.Method == http.MethodPost {
			out, err := s.rotateServerCa(r, base, project, e)
			return "sql.instances.rotateServerCa", out, err
		}
	case "createEphemeral":
		if len(rest) == 3 && r.Method == http.MethodPost {
			out, err := s.generateEphemeralCert(r, project, e)
			if m, ok := out.(map[string]any); ok && err == nil {
				out = m["ephemeralCert"]
			}
			return "sql.sslCerts.createEphemeral", out, err
		}
	case "resetSslConfig":
		if len(rest) == 3 && r.Method == http.MethodPost {
			out, err := s.resetSslConfig(base, project, e)
			return "sql.instances.resetSslConfig", out, err
		}
	case "export":
		if len(rest) == 3 && r.Method == http.MethodPost {
			out, err := s.exportInstance(r, base, project, e)
			return "sql.instances.export", out, err
		}
	case "import":
		if len(rest) == 3 && r.Method == http.MethodPost {
			out, err := s.importInstance(r, base, project, e)
			return "sql.instances.import", out, err
		}
	case "connectSettings":
		if len(rest) != 3 || r.Method != http.MethodGet {
			return "sql.connect.get", nil, Errorf(http.StatusNotFound, "%s is not a Cloud SQL Admin API path", r.URL.Path)
		}
		out, err := s.connectSettings(r, project, e)
		return "sql.connect.get", out, err
	case "executeSql":
		if len(rest) == 3 && r.Method == http.MethodPost {
			out, err := s.executeSQL(r, project, e)
			return "sql.instances.executeSql", out, err
		}
	case "reencrypt":
		if len(rest) == 3 && r.Method == http.MethodPost {
			out, err := s.reencrypt(r, base, project, e)
			return "sql.instances.reencrypt", out, err
		}
	case "truncateLog":
		if len(rest) == 3 && r.Method == http.MethodPost {
			out, err := s.truncateLog(r, base, project, e)
			return "sql.instances.truncateLog", out, err
		}
	case "preCheckMajorVersionUpgrade":
		if len(rest) == 3 && r.Method == http.MethodPost {
			out, err := s.preCheckMajorVersionUpgrade(r, base, project, e)
			return "sql.instances.preCheckMajorVersionUpgrade", out, err
		}
	case "restart":
		if len(rest) == 3 && r.Method == http.MethodPost {
			out, err := s.restartInstance(base, project, name)
			return "sql.instances.restart", out, err
		}
	case "verifyExternalSyncSettings":
		if len(rest) == 3 && r.Method == http.MethodPost {
			out, err := s.verifyExternalSyncSettings(r, project, name)
			return "sql.projects.instances.verifyExternalSyncSettings", out, err
		}
	case "startExternalSync":
		if len(rest) == 3 && r.Method == http.MethodPost {
			out, err := s.startExternalSync(r, base, project, name)
			return "sql.projects.instances.startExternalSync", out, err
		}
	case "getDiskShrinkConfig":
		if len(rest) == 3 && r.Method == http.MethodGet {
			out, err := s.getDiskShrinkConfig(ctx, project, name)
			return "sql.projects.instances.getDiskShrinkConfig", out, err
		}
	case "performDiskShrink":
		if len(rest) == 3 && r.Method == http.MethodPost {
			out, err := s.performDiskShrink(r, base, project, name)
			return "sql.projects.instances.performDiskShrink", out, err
		}
	case "rescheduleMaintenance":
		if len(rest) == 3 && r.Method == http.MethodPost {
			out, err := s.rescheduleMaintenance(r, base, project, name)
			return "sql.projects.instances.rescheduleMaintenance", out, err
		}
	case "resetReplicaSize":
		if len(rest) == 3 && r.Method == http.MethodPost {
			out, err := s.resetReplicaSize(r, base, project, name)
			return "sql.projects.instances.resetReplicaSize", out, err
		}
	}
	return "sql.instances." + rest[2], nil, unimplemented("instances/{instance}/"+rest[2], verbWhy(rest[2]))
}

func (s *Server) instanceNames() string {
	var n []string
	for _, e := range s.engines {
		n = append(n, e.Instance())
	}
	if s.writes != nil {
		n = append(n, "the ones created with instances.insert")
	}
	if len(n) == 0 {
		return "none"
	}
	return strings.Join(n, " and ")
}

func (s *Server) listInstances(ctx context.Context, base, project string) (any, error) {
	items := []any{}
	for _, e := range s.engines {
		in, err := s.instance(ctx, base, project, e)
		if err != nil {
			return nil, err
		}
		items = append(items, in)
	}
	var cs []*created
	s.emu.RLock()
	if s.writes != nil {
		for _, c := range s.writes.byName {
			if c.spec.Project == project {
				cs = append(cs, c)
			}
		}
	}
	s.emu.RUnlock()
	var reps []*SourceRep
	s.emu.RLock()
	if s.writes != nil {
		for _, r := range s.writes.sources {
			if r.Project == project {
				reps = append(reps, r)
			}
		}
	}
	s.emu.RUnlock()
	sort.Slice(cs, func(i, j int) bool { return cs[i].spec.Name < cs[j].spec.Name })
	sort.Slice(reps, func(i, j int) bool { return reps[i].Name < reps[j].Name })
	for _, c := range cs {
		in, err := s.createdJSON(ctx, base, c)
		if err != nil {
			return nil, err
		}
		items = append(items, in)
	}
	for _, r := range reps {
		items = append(items, s.sourceJSON(base, r))
	}
	return map[string]any{"kind": "sql#instancesList", "items": items}, nil
}

func (s *Server) instance(ctx context.Context, base, project string, e Engine) (map[string]any, error) {
	state := "RUNNABLE"
	installed, err := e.InstalledVersion(ctx)
	if err != nil {
		// The server is not answering: Cloud SQL's word for an instance that
		// is not serving is UNKNOWN_STATE, not an error from the API.
		state = "UNKNOWN_STATE"
	}
	host := "127.0.0.1"
	if h, _, err := net.SplitHostPort(e.Addr()); err == nil && h != "" {
		host = h
	}
	in := map[string]any{
		"kind":                       "sql#instance",
		"name":                       e.Instance(),
		"project":                    project,
		"connectionName":             project + ":" + Region + ":" + e.Instance(),
		"databaseVersion":            e.DatabaseVersion(),
		"state":                      state,
		"region":                     Region,
		"gceZone":                    Region + "-a",
		"backendType":                "SECOND_GEN",
		"instanceType":               "CLOUD_SQL_INSTANCE",
		"selfLink":                   base + "projects/" + project + "/instances/" + e.Instance(),
		"serviceAccountEmailAddress": InstanceServiceAccount(project, e.Instance()),
		"ipAddresses":                []any{map[string]any{"type": "PRIMARY", "ipAddress": host}},
		"settings": map[string]any{
			"kind":             "sql#settings",
			"tier":             "db-custom-1-3840",
			"activationPolicy": "ALWAYS",
			"availabilityType": "ZONAL",
			"pricingPlan":      "PER_USE",
			"settingsVersion":  "1",
			"ipConfiguration":  map[string]any{"ipv4Enabled": true},
			"backupConfiguration": map[string]any{
				"kind": "sql#backupConfiguration", "enabled": false,
			},
		},
	}
	if installed != "" {
		in["databaseInstalledVersion"] = installed
		// The release of the image the server runs (#2416); a created
		// instance's own is set by createdJSON.
		if mv := upMaintenanceVersion(e.DatabaseVersion(), installed); mv != "" {
			in["maintenanceVersion"] = mv
		}
	}
	s.emu.RLock()
	rs := s.replicaNamesLocked(project, e.Instance())
	s.emu.RUnlock()
	if len(rs) > 0 {
		in["replicaNames"] = rs
	}
	return in, nil
}

func (s *Server) databases(r *http.Request, base, project string, e Engine, rest []string) (string, any, error) {
	ctx := r.Context()
	if len(rest) == 0 {
		switch r.Method {
		case http.MethodGet:
			dbs, err := e.ListDatabases(ctx)
			if err != nil {
				return "sql.databases.list", nil, err
			}
			items := []any{}
			for _, d := range dbs {
				items = append(items, databaseJSON(base, project, e, d))
			}
			return "sql.databases.list", map[string]any{"kind": "sql#databasesList", "items": items}, nil
		case http.MethodPost:
			var d struct{ Name, Charset, Collation string }
			if err := readChecked(r, "database", databaseFields, &d); err != nil {
				return "sql.databases.insert", nil, err
			}
			if d.Name == "" {
				return "sql.databases.insert", nil, Errorf(http.StatusBadRequest, "Missing parameter: name.")
			}
			if err := e.CreateDatabase(ctx, Database{Name: d.Name, Charset: d.Charset, Collation: d.Collation}); err != nil {
				return "sql.databases.insert", nil, err
			}
			return "sql.databases.insert", s.done(base, project, e, "CREATE_DATABASE", d.Name), nil
		}
		return "sql.databases", nil, Errorf(http.StatusNotFound, "method %s is not served on databases", r.Method)
	}
	name := rest[0]
	find := func() (Database, error) {
		dbs, err := e.ListDatabases(ctx)
		if err != nil {
			return Database{}, err
		}
		for _, d := range dbs {
			if d.Name == name {
				return d, nil
			}
		}
		return Database{}, Errorf(http.StatusNotFound, "Not Found: database %s does not exist in instance %s.", name, e.Instance())
	}
	switch r.Method {
	case http.MethodGet:
		d, err := find()
		if err != nil {
			return "sql.databases.get", nil, err
		}
		return "sql.databases.get", databaseJSON(base, project, e, d), nil
	case http.MethodPatch, http.MethodPut:
		method := "sql.databases.patch"
		if r.Method == http.MethodPut {
			method = "sql.databases.update"
		}
		cur, err := find()
		if err != nil {
			return method, nil, err
		}
		var d struct{ Name, Charset, Collation string }
		if err := readChecked(r, "database", databaseFields, &d); err != nil {
			return method, nil, err
		}
		if d.Name != "" && d.Name != name {
			return method, nil, Errorf(http.StatusBadRequest, "a database cannot be renamed: the body names %s, the path %s", d.Name, name)
		}
		next := cur
		if d.Charset != "" {
			next.Charset = d.Charset
		}
		if d.Collation != "" {
			next.Collation = d.Collation
		}
		if next != cur {
			if err := e.UpdateDatabase(ctx, next); err != nil {
				return method, nil, err
			}
		}
		return method, s.done(base, project, e, "UPDATE_DATABASE", name), nil
	case http.MethodDelete:
		if _, err := find(); err != nil {
			return "sql.databases.delete", nil, err
		}
		if err := e.DeleteDatabase(ctx, name); err != nil {
			return "sql.databases.delete", nil, err
		}
		return "sql.databases.delete", s.done(base, project, e, "DELETE_DATABASE", name), nil
	}
	return "sql.databases", nil, Errorf(http.StatusNotFound, "method %s is not served on a database", r.Method)
}

func databaseJSON(base, project string, e Engine, d Database) map[string]any {
	return map[string]any{
		"kind": "sql#database", "name": d.Name, "charset": d.Charset, "collation": d.Collation,
		"instance": e.Instance(), "project": project,
		"selfLink": base + "projects/" + project + "/instances/" + e.Instance() + "/databases/" + d.Name,
	}
}

func (s *Server) users(r *http.Request, base, project string, e Engine, rest []string) (string, any, error) {
	ctx := r.Context()
	q := r.URL.Query()
	find := func(name, host string) (User, error) {
		us, err := e.ListUsers(ctx)
		if err != nil {
			return User{}, err
		}
		for _, u := range us {
			if u.Name == name && (u.Host == host || (host == "" && u.Host == "%")) {
				return u, nil
			}
		}
		// An IAM user is named by its email too (#1944), and an IAM
		// group by its email, whatever its MySQL host (#1524).
		for _, u := range us {
			if u.IAMEmail != "" && strings.EqualFold(u.IAMEmail, name) && (host == "" || host == u.Host || u.Type == TypeIAMGroup) {
				return u, nil
			}
		}
		for _, u := range us {
			if groupNamed(u, name) && (host == "" || host == u.Host) {
				return u, nil
			}
		}
		return User{}, Errorf(http.StatusNotFound, "Not Found: user %s does not exist in instance %s.", name, e.Instance())
	}
	if r.Method == http.MethodGet {
		// Group members' accounts follow Cloud Identity (#1524).
		if err := s.syncGroupMembers(ctx, project, e); err != nil {
			return "sql.users.list", nil, err
		}
	}
	if len(rest) == 1 && r.Method == http.MethodGet {
		u, err := find(rest[0], q.Get("host"))
		if err != nil {
			return "sql.users.get", nil, err
		}
		us, err := withPolicies(ctx, e, []User{u})
		if err != nil {
			return "sql.users.get", nil, err
		}
		us = s.withGroupStatus(us)
		return "sql.users.get", userJSON(project, e, us[0]), nil
	}
	if len(rest) != 0 {
		return "sql.users", nil, Errorf(http.StatusNotFound, "%s is not a Cloud SQL Admin API path", r.URL.Path)
	}
	switch r.Method {
	case http.MethodGet:
		us, err := e.ListUsers(ctx)
		if err == nil {
			us, err = withPolicies(ctx, e, us)
		}
		if err != nil {
			return "sql.users.list", nil, err
		}
		us = s.withGroupStatus(us)
		items := []any{}
		for _, u := range us {
			items = append(items, userJSON(project, e, u))
		}
		return "sql.users.list", map[string]any{"kind": "sql#usersList", "items": items}, nil
	case http.MethodPost:
		var u struct {
			Name, Host, Password, Type, IamEmail, DualPasswordType string
			PasswordPolicy                                         *userPolicyIn
			DatabaseRoles                                          []string
		}
		if err := readChecked(r, "user", userFields, &u); err != nil {
			return "sql.users.insert", nil, err
		}

		if u.DualPasswordType == dualRetain {
			return "sql.users.insert", nil, Errorf(http.StatusBadRequest, "Invalid request: a new user has no current password to retain (dualPasswordType DUAL_PASSWORD).")
		}
		if u.IamEmail != "" && ((u.Type != TypeIAMUser && u.Type != TypeIAMServiceAccount) || !strings.EqualFold(u.IamEmail, u.Name)) {
			return "sql.users.insert", nil, Errorf(http.StatusBadRequest, "Invalid request: iamEmail is an IAM user's email, which its name gives; it is not set on its own.")
		}
		if u.Name == "" {
			return "sql.users.insert", nil, Errorf(http.StatusBadRequest, "Missing parameter: name.")
		}
		if u.Type == TypeIAMUser || u.Type == TypeIAMServiceAccount || u.Type == TypeIAMGroup {
			// An IAM user's or group's roles are granted once it is made
			// (dbroles.go, #1524).
			var re roleEngine
			if len(u.DatabaseRoles) > 0 {
				var err error
				if re, err = checkRoleRequest(e, u.DatabaseRoles, u.PasswordPolicy != nil); err != nil {
					return "sql.users.insert", nil, err
				}
				if err := re.CheckRoles(ctx, u.DatabaseRoles); err != nil {
					return "sql.users.insert", nil, err
				}
			}
			var op any
			var err error
			if u.Type == TypeIAMGroup {
				op, err = s.insertIAMGroup(ctx, base, project, e, u.Name, u.Host, u.Password)
			} else {
				op, err = s.insertIAMUser(ctx, base, project, e, u.Type, u.Name, u.Host, u.Password)
			}
			if err == nil && re != nil {
				var made User
				if made, err = find(u.Name, u.Host); err == nil {
					err = re.GrantRoles(ctx, made, u.DatabaseRoles, false)
				}
			}
			return "sql.users.insert", op, err
		}
		if isGroupMemberType(u.Type) {
			return "sql.users.insert", nil, Errorf(http.StatusBadRequest, "Invalid request: a %s user is created by Cloud SQL at the group member's "+
				"first sign-in to the instance; add its group as a CLOUD_IAM_GROUP user.", u.Type)
		}
		if u.Type != "" && u.Type != TypeBuiltIn {
			return "sql.users.insert", nil, unimplemented("users of type "+u.Type,
				"BUILT_IN, CLOUD_IAM_USER, CLOUD_IAM_SERVICE_ACCOUNT and CLOUD_IAM_GROUP users are served")
		}
		var re roleEngine
		if len(u.DatabaseRoles) > 0 {
			var err error
			if re, err = checkRoleRequest(e, u.DatabaseRoles, u.PasswordPolicy != nil); err != nil {
				return "sql.users.insert", nil, err
			}
		}
		var expiration int64
		if u.PasswordPolicy != nil {
			var err error
			if expiration, err = checkUserPolicy(e, u.PasswordPolicy); err != nil {
				return "sql.users.insert", nil, err
			}
		}
		if err := s.checkPassword(project, e.Instance(), u.Name, u.Host, u.Password, false); err != nil {
			return "sql.users.insert", nil, err
		}
		if re != nil {
			if err := re.CreateUserWithRoles(ctx, User{Name: u.Name, Host: u.Host}, u.Password, u.DatabaseRoles); err != nil {
				return "sql.users.insert", nil, err
			}
		} else if err := e.CreateUser(ctx, User{Name: u.Name, Host: u.Host}, u.Password); err != nil {
			return "sql.users.insert", nil, err
		}
		if u.PasswordPolicy != nil {
			p := UserPolicy{}.apply(u.PasswordPolicy, expiration)
			if err := e.(policyEngine).SetUserPolicy(ctx, User{Name: u.Name, Host: u.Host}, p); err != nil {
				return "sql.users.insert", nil, err
			}
		}
		s.notePassword(project, e.Instance(), u.Name, u.Host, u.Password)
		return "sql.users.insert", s.done(base, project, e, "CREATE_USER", u.Name), nil
	case http.MethodPut:
		var u struct {
			Name, Host, Password, DualPasswordType string
			PasswordPolicy                         *userPolicyIn
		}
		if err := readChecked(r, "user", userFields, &u); err != nil {
			return "sql.users.update", nil, err
		}
		name, host := q.Get("name"), q.Get("host")
		if name == "" {
			name, host = u.Name, u.Host
		}
		cur, err := find(name, host)
		if err != nil {
			return "sql.users.update", nil, err
		}
		// databaseRoles[] and revokeExistingRoles are query parameters;
		// the body's databaseRoles is ignored, as the reference says
		// (dbroles.go, #1524).
		roles, revokeRoles := q["databaseRoles"], strings.EqualFold(q.Get("revokeExistingRoles"), "true")
		if len(roles) == 1 && roles[0] == "" {
			roles = nil
		}
		if len(roles) > 0 || revokeRoles {
			if isGroupMemberType(cur.Type) {
				return "sql.users.update", nil, Errorf(http.StatusBadRequest, "Invalid request: %s is a %s, whose roles are its IAM groups'; "+
					"assign the roles to the group.", cur.Name, cur.Type)
			}
			re, err := checkRoleRequest(e, roles, u.PasswordPolicy != nil)
			if err != nil {
				return "sql.users.update", nil, err
			}
			if err := re.GrantRoles(ctx, cur, roles, revokeRoles); err != nil {
				return "sql.users.update", nil, err
			}
			if u.Password == "" && u.DualPasswordType == "" {
				return "sql.users.update", s.done(base, project, e, "UPDATE_USER", name), nil
			}
		}
		if cur.Type == TypeIAMUser || cur.Type == TypeIAMServiceAccount || cur.Type == TypeIAMGroup || isGroupMemberType(cur.Type) {
			// An IAM user signs in with an access token, never a password.
			if u.Password != "" {
				return "sql.users.update", nil, Errorf(http.StatusBadRequest, "Invalid request: %s is an IAM user, which has no password.", cur.Name)
			}
			return "sql.users.update", s.done(base, project, e, "UPDATE_USER", name), nil
		}
		var expiration int64
		if u.PasswordPolicy != nil {
			if expiration, err = checkUserPolicy(e, u.PasswordPolicy); err != nil {
				return "sql.users.update", nil, err
			}
		}
		if err := checkDual(e, u.DualPasswordType, u.Password); err != nil {
			return "sql.users.update", nil, err
		}
		dual := u.DualPasswordType == dualRetain || u.DualPasswordType == dualNone
		if err := s.checkPassword(project, e.Instance(), cur.Name, cur.Host, u.Password, true); err != nil {
			return "sql.users.update", nil, err
		}
		switch {
		case dual:
			// Retain current password, or discard the retained one (#2009).
			if err := e.(policyEngine).ChangeDualPassword(ctx, cur, u.Password, u.DualPasswordType); err != nil {
				return "sql.users.update", nil, err
			}
		case u.Password != "" || u.PasswordPolicy == nil:
			if err := e.UpdateUser(ctx, cur, u.Password); err != nil {
				return "sql.users.update", nil, err
			}
		}
		if u.PasswordPolicy != nil {
			// The policy sent over the user's own; setting it unlocks the
			// user, as the Users page's Unlock does.
			pe := e.(policyEngine)
			ps, err := pe.UserPolicies(ctx)
			if err != nil {
				return "sql.users.update", nil, err
			}
			p := ps[passwordKey(cur.Name, cur.Host)].apply(u.PasswordPolicy, expiration)
			if err := pe.SetUserPolicy(ctx, cur, p); err != nil {
				return "sql.users.update", nil, err
			}
		}
		if pe, ok := e.(policyEngine); ok && u.Password != "" {
			if err := pe.PasswordChanged(ctx, cur); err != nil {
				return "sql.users.update", nil, err
			}
		}
		s.notePassword(project, e.Instance(), cur.Name, cur.Host, u.Password)
		return "sql.users.update", s.done(base, project, e, "UPDATE_USER", name), nil
	case http.MethodDelete:
		cur, err := find(q.Get("name"), q.Get("host"))
		if err != nil {
			return "sql.users.delete", nil, err
		}
		switch {
		case cur.Type == TypeIAMGroup:
			if err := s.deleteIAMGroup(ctx, project, e, cur); err != nil {
				return "sql.users.delete", nil, err
			}
		case isGroupMemberType(cur.Type):
			// "You can't manually remove an IAM group user from a Cloud
			// SQL instance by using gcloud CLI" (add-manage-iam-users).
			return "sql.users.delete", nil, Errorf(http.StatusBadRequest, "Invalid request: %s is a %s, which Cloud SQL removes when it leaves "+
				"the instance's IAM groups in Cloud Identity; it is not deleted through the API.", cur.Name, cur.Type)
		default:
			if err := e.DeleteUser(ctx, cur); err != nil {
				return "sql.users.delete", nil, err
			}
		}
		s.forgetPasswords(project, e.Instance(), cur.Name, cur.Host)
		return "sql.users.delete", s.done(base, project, e, "DELETE_USER", cur.Name), nil
	}
	return "sql.users", nil, Errorf(http.StatusNotFound, "method %s is not served on users", r.Method)
}

func userJSON(project string, e Engine, u User) map[string]any {
	typ := u.Type
	if typ == "" {
		typ = TypeBuiltIn
	}
	m := map[string]any{"kind": "sql#user", "name": u.Name, "instance": e.Instance(), "project": project,
		"type": typ}
	if u.Host != "" {
		m["host"] = u.Host
	}
	if u.IAMEmail != "" {
		m["iamEmail"] = u.IAMEmail
	}
	if u.IAMStatus != "" {
		m["iamStatus"] = u.IAMStatus
	}
	if u.Policy != nil {
		if pp := u.Policy.json(); len(pp) > 0 {
			m["passwordPolicy"] = pp
		}
		if u.Policy.DualPassword {
			m["dualPasswordType"] = dualRetain
		}
	}
	return m
}

// maxInflatedBody bounds a gzip request body once inflated.
const maxInflatedBody = 64 << 20

// gunzipBody inflates a request body sent with Content-Encoding: gzip, as
// Google's front ends accept it: google-http-client (the Cloud SQL Java
// connector and socket factory, #2358) gzips the bodies it POSTs.
func gunzipBody(r *http.Request) (*http.Request, error) {
	if r.Body == nil || !strings.EqualFold(strings.TrimSpace(r.Header.Get("Content-Encoding")), "gzip") {
		return r, nil
	}
	zr, err := gzip.NewReader(r.Body)
	if err != nil {
		return r, Errorf(http.StatusBadRequest, "Invalid request: the body is not valid gzip: %v", err)
	}
	b, err := io.ReadAll(io.LimitReader(zr, maxInflatedBody+1))
	_ = zr.Close()
	if err != nil || len(b) > maxInflatedBody {
		return r, Errorf(http.StatusBadRequest, "Invalid request: the body is not valid gzip or is too large")
	}
	r2 := r.Clone(r.Context())
	r2.Header.Del("Content-Encoding")
	r2.Body = io.NopCloser(bytes.NewReader(b))
	r2.ContentLength = int64(len(b))
	return r2, nil
}

func decode(r *http.Request, v any) error {
	if r.Body == nil {
		return nil
	}
	if err := json.NewDecoder(r.Body).Decode(v); err != nil && !errors.Is(err, io.EOF) {
		return Errorf(http.StatusBadRequest, "Invalid JSON payload received: %v", err)
	}
	return nil
}

// done records an operation that has already finished: every method here
// runs its statement before it answers, so the operation is DONE when it is
// returned, and operations.get answers the same thing afterwards.
func (s *Server) done(base, project string, e Engine, opType, target string) map[string]any {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	id := hex.EncodeToString(b)
	id = id[:8] + "-" + id[8:12] + "-" + id[12:16] + "-" + id[16:20] + "-" + id[20:]
	now := time.Now().UTC().Format(time.RFC3339Nano)
	op := map[string]any{
		"kind": "sql#operation", "name": id, "operationType": opType, "status": "DONE",
		"targetId": e.Instance(), "targetProject": project,
		"targetLink": base + "projects/" + project + "/instances/" + e.Instance(),
		"selfLink":   base + "projects/" + project + "/operations/" + id,
		"insertTime": now, "startTime": now, "endTime": now, "user": "cloudburrow@localhost",
	}
	s.mu.Lock()
	s.ops[id] = op
	s.opOrder = append(s.opOrder, id)
	s.mu.Unlock()
	return op
}

func (s *Server) operation(project, name string) (map[string]any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	op, ok := s.ops[name]
	if !ok || op["targetProject"] != project {
		return nil, Errorf(http.StatusNotFound, "The Cloud SQL operation %s does not exist in project %s.", name, project)
	}
	return copyOp(op), nil
}

func (s *Server) listOperations(project, instance string) any {
	s.mu.Lock()
	defer s.mu.Unlock()
	items := []any{}
	// Newest first, as Cloud SQL lists them.
	for i := len(s.opOrder) - 1; i >= 0; i-- {
		op := s.ops[s.opOrder[i]]
		if op["targetProject"] != project || (instance != "" && op["targetId"] != instance) {
			continue
		}
		items = append(items, copyOp(op))
	}
	return map[string]any{"kind": "sql#operationsList", "items": items}
}
