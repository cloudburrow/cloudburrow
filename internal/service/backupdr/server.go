// Package backupdr serves the Backup and DR Service API v1
// (backupdr.googleapis.com, #1433) as far as Cloud SQL's integration uses
// it: backup vaults, backup plans with their rules, backup plan
// associations of a Cloud SQL instance, the data sources they make in the
// plan's vault, and the backups taken of them.
//
// A backup is a real one: a Cloud SQL backup run of the instance (#1330,
// #1380), its databases dumped with the engine's own tools and kept by the
// Cloud SQL Admin API marked as this service's, so it outlives the instance
// as a vault's backup does. Cloud SQL restores it (instances.restoreBackup
// with backupdrBackup), and instances.pointInTimeRestore recovers the data
// source's instance to a time through instances.clone's path; both resolve
// the names here through Resolver.
//
// Compute Engine instances and disks are protected through the instance's
// Compute Engine API (#2075, compute.go), and backups.restore restores
// them to a new VM or disk. AlloyDB clusters and Filestore instances are
// protected through their services (#1524, workloads.go), which restore
// them. Regional disks, which Compute Engine here does not serve, are
// refused with that reason.
//
// Every mutation is a long-running operation (google.longrunning), answered
// done or running as the work is, and operations.get answers it
// afterwards. docs/backupdr.md is the user's guide.
package backupdr

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/apiauth"
	"github.com/cloudburrow/cloudburrow/internal/hostguard"
	"github.com/cloudburrow/cloudburrow/internal/portrange"
	"github.com/cloudburrow/cloudburrow/internal/sysparams"
)

// CloudSQLResourceType is the resourceType of a Cloud SQL instance.
const CloudSQLResourceType = "sqladmin.googleapis.com/Instance"

// Instance is what the service records of a Cloud SQL instance.
type Instance struct {
	DatabaseVersion string
	Tier            string
	CreateTime      string
	Region          string
	// BackupEnabled is the instance's own automated backups (#1501).
	BackupEnabled bool
}

// InstanceLister is a CloudSQL that can list a project's instances, for
// resourceBackupConfigs.list (#1501).
type InstanceLister interface {
	Instances(project string) []string
}

// Run is a backup run's state, as Cloud SQL reports it.
type Run struct {
	Status  string // RUNNING, SUCCESSFUL or FAILED
	Error   string
	EndTime string
	// SizeBytes is the size of the run's dump: what the backup stores
	// (#1921).
	SizeBytes int64
}

// CloudSQL is the Cloud SQL Admin API this service backs up.
type CloudSQL interface {
	// Instance is project's instance, if it is served.
	Instance(project, instance string) (Instance, bool)
	// Backup starts a backup of the instance and returns its run's ID and
	// a channel closed when it is taken.
	Backup(project, instance, description string) (string, <-chan struct{}, error)
	// Run is a backup run's state.
	Run(id string) (Run, bool)
	// DeleteRun deletes a backup run.
	DeleteRun(id string) error
}

// apiError is an error with its HTTP status and Google status.
type apiError struct {
	code   int
	status string
	msg    string
}

func (e *apiError) Error() string { return e.msg }

// statusError is another service's error that carries its HTTP and Google
// statuses: Cloud SQL's, when a backup it takes is refused.
type statusError interface {
	error
	HTTPStatus() int
	GoogleStatus() string
}

// asAPIError is err as an apiError: its own, another service's with its
// statuses, or INTERNAL.
func asAPIError(err error) *apiError {
	var ae *apiError
	if errors.As(err, &ae) {
		return ae
	}
	var se statusError
	if errors.As(err, &se) {
		return &apiError{code: se.HTTPStatus(), status: se.GoogleStatus(), msg: se.Error()}
	}
	return &apiError{code: http.StatusInternalServerError, status: "INTERNAL", msg: err.Error()}
}

func errorf(code int, status, format string, args ...any) error {
	return &apiError{code: code, status: status, msg: fmt.Sprintf(format, args...)}
}

func invalid(format string, args ...any) error {
	return errorf(http.StatusBadRequest, "INVALID_ARGUMENT", format, args...)
}

func notFound(format string, args ...any) error {
	return errorf(http.StatusNotFound, "NOT_FOUND", format, args...)
}

func precondition(format string, args ...any) error {
	return errorf(http.StatusBadRequest, "FAILED_PRECONDITION", format, args...)
}

func unimplemented(what, why string) error {
	return errorf(http.StatusNotImplemented, "UNIMPLEMENTED", "%s is not implemented in CloudBurrow: %s", what, why)
}

// Server serves the API over HTTP.
type Server struct {
	addr  string
	sql   CloudSQL
	state string // the records' file; "" keeps them in memory

	mu   sync.Mutex
	st   state
	ops  map[string]map[string]any
	stop chan struct{}

	srv *http.Server
	ln  net.Listener
	// Observe, if set, is called once per request with the method name and
	// the answer's HTTP status.
	Observe func(method string, code int)
	// clock is what now reads, swappable by tests through setNow while an
	// operation's goroutine (a backup finishing) reads it.
	clock atomic.Pointer[func() time.Time]
	// kms is Cloud KMS, for a vault's encryptionConfig (#1501); nil when
	// it is not enabled. mu guards it.
	kms KeyService
	// hierarchy is Resource Manager's folders and organization, for their
	// resourceBackupConfigs.fetch (#1536); nil refuses it. mu guards it.
	hierarchy Hierarchy
	// Wrap, when set before Start, wraps the API's handler: the gate
	// refusing calls in a project where the API is disabled (#1914).
	Wrap func(http.Handler) http.Handler
	// jobLog writes a job's log entry to Cloud Logging (#1924); nil when
	// it is not served. mu guards it.
	jobLog func(JobLog)
	// compute is the Compute Engine API (#2075), nil until it is served.
	// mu guards it.
	compute func() Compute
	hdPerf  HyperdiskPerf
	// workloads are AlloyDB's and Filestore's (#1524), by resource type.
	workloads map[string]func() Workload
	// liens is Resource Manager's liens (#2501, liens.go), nil when none
	// is given; lienPlace are the projects a backup inside its enforced
	// retention was just taken in. mu guards both.
	liens     Liens
	lienPlace map[string]bool
}

// state is every record, as it is kept.
type state struct {
	Vaults       map[string]*vault       `json:"vaults"`
	Plans        map[string]*plan        `json:"plans"`
	Associations map[string]*association `json:"associations"`
	DataSources  map[string]*dataSource  `json:"dataSources"`
	Backups      map[string]*backup      `json:"backups"`
	// Trials are by location name (#1536).
	Trials map[string]*trial `json:"trials,omitempty"`
	// Jobs are the last 14 days' jobs, by jobId (#1924).
	Jobs map[string]*Job `json:"jobs,omitempty"`
	// ComputeRuns are the Compute Engine backups' runs (#2075), by run ID.
	ComputeRuns map[string]*computeRun `json:"computeRuns,omitempty"`
	// WorkloadRuns are the AlloyDB and Filestore backups' runs (#1524).
	WorkloadRuns map[string]*workloadRun `json:"workloadRuns,omitempty"`
	// ManagementServers are by name (#1524); Policies are their IAM
	// policies, by the management server's name.
	ManagementServers map[string]*managementServer `json:"managementServers,omitempty"`
	Policies          map[string]map[string]any    `json:"policies,omitempty"`
	// Liens are the projects this service placed its lien on (#2501).
	Liens map[string]bool `json:"liens,omitempty"`
}

type vault struct {
	Name, Description, CreateTime, UpdateTime, UID, MinRetention, AccessRestriction string
	Labels                                                                          map[string]string
	// KMSKey is encryptionConfig.kmsKeyName (#1501); WrappedKey the
	// vault's data key, wrapped by it.
	KMSKey     string `json:",omitempty"`
	WrappedKey []byte `json:",omitempty"`
	// EffectiveTime is the retention lock's date (#1921): from then on
	// the minimum enforced retention can only be increased, and the lock
	// cannot be removed. Inheritance is backupRetentionInheritance, set
	// at creation only.
	EffectiveTime string `json:",omitempty"`
	Inheritance   string `json:",omitempty"`
}

type rule struct {
	RuleID          string         `json:"ruleId"`
	RetentionDays   int64          `json:"backupRetentionDays"`
	Schedule        map[string]any `json:"standardSchedule"`
	lastBackupState string
}

type plan struct {
	Name, Description, Vault, ResourceType, CreateTime, UpdateTime string
	LogRetentionDays                                               int64
	// MaxOnDemandDays is maxCustomOnDemandRetentionDays (#1923).
	MaxOnDemandDays int64 `json:",omitempty"`
	Rules           []rule
	Labels          map[string]string
	// Revision is the current revision's number: v0 at creation, one
	// more per patch. Revisions are every revision's snapshot, oldest
	// first.
	Revision  int
	Revisions []planRevision `json:",omitempty"`
}

// planRevision is one revision of a plan: the plan as it was.
type planRevision struct {
	ID, CreateTime string
	Snapshot       map[string]any
}

type association struct {
	Name, Plan, Resource, ResourceType, DataSource, CreateTime, UpdateTime string
	// LastBackup is by rule ID: the last backup's state and time.
	LastBackup map[string]lastBackup
	// Props are an AlloyDB or Filestore association's properties (#1524).
	Props map[string]any `json:",omitempty"`
}

type lastBackup struct {
	State, Time, Error string
}

type dataSource struct {
	Name, Project, Instance, Association, CreateTime, UpdateTime string
	Info                                                         Instance
	Labels                                                       map[string]string `json:",omitempty"`
	// Kind is the protected resource's type for a Compute Engine instance
	// or disk (#2075), "" for a Cloud SQL instance; Zone is its zone and
	// Props its dataSourceGcpResource properties, as last backed up.
	Kind  string         `json:",omitempty"`
	Zone  string         `json:",omitempty"`
	Props map[string]any `json:",omitempty"`
	// Upserted is a data source dataSources.patch with allowMissing made
	// (#2413): it protects no resource.
	Upserted bool `json:",omitempty"`
}

type backup struct {
	Name, DataSource, RunID, RuleID, Plan, CreateTime, ExpireTime, Description string
	Labels                                                                     map[string]string
	// Revision is the plan revision the backup was taken under, "" for v0.
	// EnforcedEnd is enforcedRetentionEndTime when a patch set it apart
	// from ExpireTime; UpdateTime is the last patch's.
	Revision, EnforcedEnd, UpdateTime string `json:",omitempty"`
}

// NewServer serves at addr once started, backing up through sql. With a
// state file the records are kept there and survive a restart.
func NewServer(addr string, sql CloudSQL, stateFile string) *Server {
	s := &Server{addr: addr, sql: sql, state: stateFile, ops: map[string]map[string]any{}}
	s.setNow(time.Now)
	s.st = state{Vaults: map[string]*vault{}, Plans: map[string]*plan{}, Associations: map[string]*association{},
		DataSources: map[string]*dataSource{}, Backups: map[string]*backup{}}
	if stateFile != "" {
		if b, err := os.ReadFile(stateFile); err == nil {
			_ = json.Unmarshal(b, &s.st)
		}
	}
	return s
}

func (s *Server) Name() string { return "backupdr" }

// Start binds the listener, serves in the background and takes each
// rule's scheduled backups.
func (s *Server) Start(context.Context) error {
	ln, err := portrange.Listen("tcp", s.addr)
	if err != nil {
		return fmt.Errorf("backupdr: listen on %s: %w", s.addr, err)
	}
	s.ln = ln
	// Loopback-only, but a rebound or cross-site page reaches
	// loopback too (#676, #1586).
	var h http.Handler = s
	if s.Wrap != nil {
		h = s.Wrap(h)
	}
	s.srv = &http.Server{Handler: hostguard.Wrap(apiauth.Wrap(sysparams.Wrap(h, sysparams.Options{}), apiauth.Options{Service: "backupdr.googleapis.com"})), ReadHeaderTimeout: 10 * time.Second}
	s.stop = make(chan struct{})
	go func() { _ = s.srv.Serve(ln) }()
	go s.schedule(s.stop)
	return nil
}

// Stop shuts the server down.
func (s *Server) Stop(ctx context.Context) error {
	if s.srv == nil {
		return nil
	}
	close(s.stop)
	return s.srv.Shutdown(ctx)
}

// Addr is the bound address, empty before Start.
func (s *Server) Addr() string {
	if s == nil || s.ln == nil {
		return ""
	}
	return s.ln.Addr().String()
}

// saveLocked writes the records, with s.mu held.
func (s *Server) saveLocked() error {
	if s.state == "" {
		return nil
	}
	b, err := json.MarshalIndent(s.st, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.state), 0o700); err != nil {
		return err
	}
	tmp := s.state + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.state)
}

// ServeHTTP routes /v1/....
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/agm/") {
		s.serveAGM(w, r)
		return
	}
	method, out, err := s.route(r)
	// A backup taken, deleted or patched, or a vault deleted, places or
	// lifts its project's lien (#2501).
	s.syncLiens()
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
	ae := asAPIError(err)
	if s.Observe != nil {
		s.Observe(method, ae.code)
	}
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	w.WriteHeader(ae.code)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
		"code": ae.code, "message": ae.msg, "status": ae.status,
	}})
}

var idRE = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,61}[a-z0-9])?$`)

func checkID(field, id string) error {
	if id == "" {
		return invalid("%s is required.", field)
	}
	if !idRE.MatchString(id) {
		return invalid("%s %q must be 1 to 63 lowercase letters, digits and hyphens, start with a letter and not end with a hyphen.", field, id)
	}
	return nil
}

// param is a query parameter, by its JSON name or its proto field name
// (backupPlanId or backup_plan_id): gRPC transcoding accepts both, and the
// Terraform provider sends the second.
func param(r *http.Request, name string) string {
	q := r.URL.Query()
	if v := q.Get(name); v != "" {
		return v
	}
	var b strings.Builder
	for _, c := range name {
		if c >= 'A' && c <= 'Z' {
			b.WriteByte('_')
			c += 'a' - 'A'
		}
		b.WriteRune(c)
	}
	return q.Get(b.String())
}

func decode(r *http.Request, v any) error {
	b, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return err
	}
	if len(strings.TrimSpace(string(b))) == 0 {
		return nil
	}
	if err := json.Unmarshal(b, v); err != nil {
		return invalid("Invalid JSON payload received. %v", err)
	}
	return nil
}

// now is the server's clock.
func (s *Server) now() time.Time { return (*s.clock.Load())() }

// setNow replaces the clock; safe while operations are in flight.
func (s *Server) setNow(f func() time.Time) { s.clock.Store(&f) }

func (s *Server) stamp() string { return s.now().UTC().Format(time.RFC3339Nano) }

func newID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// route dispatches a request: v1/projects/{p}/locations/{l}/... with a
// custom verb after a colon in the last segment.
func (s *Server) route(r *http.Request) (string, any, error) {
	path, ok := strings.CutPrefix(r.URL.Path, "/v1/")
	if !ok {
		return "", nil, notFound("%s is not a Backup and DR API v1 path", r.URL.Path)
	}
	verb := ""
	if i := strings.LastIndex(path, ":"); i > strings.LastIndex(path, "/") {
		path, verb = path[:i], path[i+1:]
	}
	p := strings.Split(strings.TrimSuffix(path, "/"), "/")
	if len(p) == 5 && (p[0] == "folders" || p[0] == "organizations") && p[2] == "locations" && p[4] == "resourceBackupConfigs" && verb == "fetch" {
		method := "backupdr." + p[0] + ".locations.resourceBackupConfigs.fetch"
		if r.Method != http.MethodGet {
			return method, nil, errorf(http.StatusMethodNotAllowed, "INVALID_ARGUMENT", "%s is GET", method)
		}
		projects, err := s.projectsUnder(p[0], p[1])
		if err != nil {
			return method, nil, err
		}
		out, err := s.fetchResourceBackupConfigs(r, strings.Join(p[:4], "/"), projects, p[3], true)
		return method, out, err
	}
	if len(p) < 2 || p[0] != "projects" || p[1] == "" {
		return "", nil, notFound("%s is not a Backup and DR API v1 path", r.URL.Path)
	}
	if len(p) == 3 && p[2] == "locations" && r.Method == http.MethodGet {
		return "backupdr.projects.locations.list", s.listLocations(p[1]), nil
	}
	if len(p) < 4 || p[2] != "locations" || p[3] == "" {
		return "", nil, notFound("%s is not a Backup and DR API v1 path", r.URL.Path)
	}
	loc := strings.Join(p[:4], "/")
	if len(p) == 4 && verb == "" && r.Method == http.MethodGet {
		return "backupdr.projects.locations.get", locationJSON(p[1], p[3]), nil
	}
	rest := p[4:]
	if len(rest) == 1 && rest[0] == "resourceBackupConfigs" && r.Method == http.MethodGet && (verb == "" || verb == "fetch") {
		out, err := s.fetchResourceBackupConfigs(r, loc, []string{p[1]}, p[3], verb == "fetch")
		if verb == "fetch" {
			return "backupdr.projects.locations.resourceBackupConfigs.fetch", out, err
		}
		return "backupdr.projects.locations.resourceBackupConfigs.list", out, err
	}
	if len(rest) == 1 && rest[0] == "managementServers" && verb == "msComplianceMetadata" && r.Method == http.MethodPost {
		out, err := s.msComplianceMetadata(r)
		return "backupdr.projects.locations.managementServers.msComplianceMetadata", out, err
	}
	if len(rest) == 1 && rest[0] == "trial" {
		switch {
		case verb == "" && r.Method == http.MethodGet:
			out, err := s.getTrial(loc, p[3])
			return "backupdr.projects.locations.getTrial", out, err
		case verb == "subscribe" && r.Method == http.MethodPost:
			out, err := s.subscribeTrial(r, loc, p[3])
			return "backupdr.projects.locations.trial.subscribe", out, err
		case verb == "end" && r.Method == http.MethodPost:
			out, err := s.endTrial(r, loc, p[3])
			return "backupdr.projects.locations.trial.end", out, err
		}
	}
	if len(rest) == 0 {
		return "", nil, unimplemented("projects.locations."+verb, otherWhy)
	}
	if rest[0] == "managementServers" && len(rest) <= 2 {
		return s.managementServers(r, p[1], p[3], rest, verb)
	}
	if len(rest) == 1 && rest[0] == "serviceConfig" && verb == "initialize" && r.Method == http.MethodPost {
		out, err := s.initializeService(r, p[1], p[3])
		return "backupdr.projects.locations.serviceConfig.initialize", out, err
	}
	if m, why := refused(rest, verb); why != "" {
		return m, nil, unimplemented(strings.TrimPrefix(m, "backupdr.projects.locations."), why)
	}
	get, list, post, del := r.Method == http.MethodGet, r.Method == http.MethodGet, r.Method == http.MethodPost, r.Method == http.MethodDelete
	patch := r.Method == http.MethodPatch
	switch rest[0] {
	case "operations":
		switch {
		case len(rest) == 1 && list:
			return "backupdr.projects.locations.operations.list", s.listOperations(loc), nil
		case len(rest) == 2 && get && verb == "":
			out, err := s.operation(loc + "/operations/" + rest[1])
			return "backupdr.projects.locations.operations.get", out, err
		case len(rest) == 2 && post && verb == "cancel":
			out, err := s.cancelOperation(loc + "/operations/" + rest[1])
			return "backupdr.projects.locations.operations.cancel", out, err
		case len(rest) == 2 && del && verb == "":
			out, err := s.deleteOperation(loc + "/operations/" + rest[1])
			return "backupdr.projects.locations.operations.delete", out, err
		}
	case "dataSourceReferences":
		switch {
		case len(rest) == 1 && list && verb == "":
			return "backupdr.projects.locations.dataSourceReferences.list", s.listReferences(loc), nil
		case len(rest) == 1 && get && verb == "fetchForResourceType":
			out, err := s.fetchReferences(r, loc)
			return "backupdr.projects.locations.dataSourceReferences.fetchForResourceType", out, err
		case len(rest) == 2 && get && verb == "":
			out, err := s.getReference(loc + "/dataSourceReferences/" + rest[1])
			return "backupdr.projects.locations.dataSourceReferences.get", out, err
		}
	case "backupVaults":
		switch {
		case len(rest) == 1 && list && verb == "":
			return "backupdr.projects.locations.backupVaults.list", s.listVaults(loc), nil
		case len(rest) == 1 && get && verb == "fetchUsable":
			return "backupdr.projects.locations.backupVaults.fetchUsable", s.listVaults(loc), nil
		case len(rest) == 2 && patch && verb == "":
			out, err := s.patchVault(r, loc+"/backupVaults/"+rest[1])
			return "backupdr.projects.locations.backupVaults.patch", out, err
		case len(rest) == 2 && post && verb == "testIamPermissions":
			out, err := s.testVaultPermissions(r, loc+"/backupVaults/"+rest[1])
			return "backupdr.projects.locations.backupVaults.testIamPermissions", out, err
		case len(rest) == 4 && rest[2] == "dataSources" && patch && verb == "":
			out, err := s.patchDataSource(r, strings.Join(p, "/"))
			return "backupdr.projects.locations.backupVaults.dataSources.patch", out, err
		case len(rest) == 5 && rest[2] == "dataSources" && rest[4] == "backups" && get && verb == "fetchForResourceType":
			out, err := s.fetchBackups(r, strings.Join(p[:len(p)-1], "/"))
			return "backupdr.projects.locations.backupVaults.dataSources.backups.fetchForResourceType", out, err
		case len(rest) == 6 && rest[2] == "dataSources" && rest[4] == "backups" && patch && verb == "":
			out, err := s.patchBackup(r, strings.Join(p, "/"))
			return "backupdr.projects.locations.backupVaults.dataSources.backups.patch", out, err
		case len(rest) == 1 && post && verb == "":
			out, err := s.createVault(r, loc)
			return "backupdr.projects.locations.backupVaults.create", out, err
		case len(rest) == 2 && get && verb == "":
			out, err := s.getVault(loc + "/backupVaults/" + rest[1])
			return "backupdr.projects.locations.backupVaults.get", out, err
		case len(rest) == 2 && del && verb == "":
			out, err := s.deleteVault(r, loc+"/backupVaults/"+rest[1])
			return "backupdr.projects.locations.backupVaults.delete", out, err
		case len(rest) == 3 && rest[2] == "dataSources" && list && verb == "":
			out, err := s.listDataSources(loc + "/backupVaults/" + rest[1])
			return "backupdr.projects.locations.backupVaults.dataSources.list", out, err
		case len(rest) == 4 && rest[2] == "dataSources" && get && verb == "":
			out, err := s.getDataSource(strings.Join(p, "/"))
			return "backupdr.projects.locations.backupVaults.dataSources.get", out, err
		case len(rest) == 5 && rest[2] == "dataSources" && rest[4] == "backups" && list && verb == "":
			out, err := s.listBackups(strings.Join(p[:len(p)-1], "/"))
			return "backupdr.projects.locations.backupVaults.dataSources.backups.list", out, err
		case len(rest) == 6 && rest[2] == "dataSources" && rest[4] == "backups" && get && verb == "":
			out, err := s.getBackup(strings.Join(p, "/"))
			return "backupdr.projects.locations.backupVaults.dataSources.backups.get", out, err
		case len(rest) == 6 && rest[2] == "dataSources" && rest[4] == "backups" && del && verb == "":
			out, err := s.deleteBackup(strings.Join(p, "/"))
			return "backupdr.projects.locations.backupVaults.dataSources.backups.delete", out, err
		case len(rest) == 6 && rest[2] == "dataSources" && rest[4] == "backups" && post && verb == "restore":
			out, err := s.restoreBackup(r, strings.Join(p, "/"))
			return "backupdr.projects.locations.backupVaults.dataSources.backups.restore", out, err
		}
	case "backupPlans":
		switch {
		case len(rest) == 1 && list && verb == "":
			return "backupdr.projects.locations.backupPlans.list", s.listPlans(loc), nil
		case len(rest) == 1 && post && verb == "":
			out, err := s.createPlan(r, loc)
			return "backupdr.projects.locations.backupPlans.create", out, err
		case len(rest) == 2 && get && verb == "":
			out, err := s.getPlan(loc + "/backupPlans/" + rest[1])
			return "backupdr.projects.locations.backupPlans.get", out, err
		case len(rest) == 2 && del && verb == "":
			out, err := s.deletePlan(loc + "/backupPlans/" + rest[1])
			return "backupdr.projects.locations.backupPlans.delete", out, err
		case len(rest) == 2 && patch && verb == "":
			out, err := s.patchPlan(r, loc+"/backupPlans/"+rest[1])
			return "backupdr.projects.locations.backupPlans.patch", out, err
		case len(rest) == 3 && rest[2] == "revisions" && list && verb == "":
			out, err := s.listRevisions(loc + "/backupPlans/" + rest[1])
			return "backupdr.projects.locations.backupPlans.revisions.list", out, err
		case len(rest) == 4 && rest[2] == "revisions" && get && verb == "":
			out, err := s.getRevision(loc+"/backupPlans/"+rest[1], rest[3])
			return "backupdr.projects.locations.backupPlans.revisions.get", out, err
		}
	case "backupPlanAssociations":
		switch {
		case len(rest) == 1 && list && verb == "":
			return "backupdr.projects.locations.backupPlanAssociations.list", s.listAssociations(loc), nil
		case len(rest) == 1 && post && verb == "":
			out, err := s.createAssociation(r, loc)
			return "backupdr.projects.locations.backupPlanAssociations.create", out, err
		case len(rest) == 1 && get && verb == "fetchForResourceType":
			out, err := s.fetchAssociations(r, loc)
			return "backupdr.projects.locations.backupPlanAssociations.fetchForResourceType", out, err
		case len(rest) == 2 && patch && verb == "":
			out, err := s.patchAssociation(r, loc+"/backupPlanAssociations/"+rest[1])
			return "backupdr.projects.locations.backupPlanAssociations.patch", out, err
		case len(rest) == 2 && get && verb == "":
			out, err := s.getAssociation(loc + "/backupPlanAssociations/" + rest[1])
			return "backupdr.projects.locations.backupPlanAssociations.get", out, err
		case len(rest) == 2 && del && verb == "":
			out, err := s.deleteAssociation(loc + "/backupPlanAssociations/" + rest[1])
			return "backupdr.projects.locations.backupPlanAssociations.delete", out, err
		case len(rest) == 2 && post && verb == "triggerBackup":
			out, err := s.triggerBackup(r, loc+"/backupPlanAssociations/"+rest[1])
			return "backupdr.projects.locations.backupPlanAssociations.triggerBackup", out, err
		}
	}
	what := strings.Join(rest, "/")
	if verb != "" {
		what += ":" + verb
	}
	return "backupdr." + rest[0], nil, unimplemented(r.Method+" "+what, otherWhy)
}

// refused is the method a path names and why it is refused, when it is
// one CloudBurrow cannot serve faithfully; why is "" otherwise.
func refused(rest []string, verb string) (string, string) {
	const pre = "backupdr.projects.locations."
	switch {
	case len(rest) == 4 && rest[0] == "backupVaults" && rest[2] == "dataSources":
		switch verb {
		case "initiateBackup", "finalizeBackup", "abandonBackup", "fetchAccessToken", "setInternalStatus", "remove":
			return pre + "backupVaults.dataSources." + verb, applianceWhy
		}
	}
	return "", ""
}

// otherWhy is why a method outside Cloud SQL's and Compute Engine's
// integrations is refused.
const otherWhy = "CloudBurrow serves the Backup and DR Service for Cloud SQL instances and Compute Engine VMs and disks (#2075): " +
	"backup vaults, backup plans, backup plan associations, data sources, backups and operations (docs/backupdr.md); " +
	"backup appliances and the other workload types are not served"

func locationJSON(project, loc string) map[string]any {
	return map[string]any{"name": "projects/" + project + "/locations/" + loc, "locationId": loc, "displayName": loc}
}

// Locations are the regions the service lists, then the multi-regions a
// backup vault can be in (#1921): Google's backup vaults are in a region or
// in the asia, eu or us multi-region, and Cloud SQL instances can be backed
// up to a multi-region vault whose regions share their prefix
// (https://docs.cloud.google.com/backup-disaster-recovery/docs/concepts/backup-vault).
var Locations = append(append([]string{}, Regions...), "us", "eu", "asia")

// Regions are the regions among Locations.
var Regions = []string{"us-central1", "us-east1", "us-west1", "europe-west1", "asia-east1"}

// MultiRegions are the multi-region locations, by the prefix of the
// regions they span.
var MultiRegions = map[string]string{"us": "us-", "eu": "europe-", "asia": "asia-"}

// IsMultiRegion is whether loc is a multi-region.
func IsMultiRegion(loc string) bool { _, ok := MultiRegions[loc]; return ok }

// vaultServes is whether a vault in vaultLoc can hold the backups of a
// plan in planLoc: the same region, or the multi-region spanning it.
func vaultServes(vaultLoc, planLoc string) bool {
	if vaultLoc == planLoc {
		return true
	}
	pre, ok := MultiRegions[vaultLoc]
	return ok && strings.HasPrefix(planLoc, pre)
}

func (s *Server) listLocations(project string) any {
	out := []any{}
	for _, l := range Locations {
		out = append(out, locationJSON(project, l))
	}
	return map[string]any{"locations": out}
}

// --- operations -------------------------------------------------------

func (s *Server) newOp(loc, verb, target string) (string, map[string]any) {
	name := loc + "/operations/operation-" + strconv.FormatInt(s.now().UnixNano(), 10) + "-" + newID()[:12]
	now := s.stamp()
	op := map[string]any{"name": name, "done": false, "metadata": map[string]any{
		"@type": "type.googleapis.com/google.cloud.backupdr.v1.OperationMetadata", "createTime": now,
		"target": target, "verb": verb, "apiVersion": "v1", "requestedCancellation": false}}
	return name, op
}

// opDone records an operation finished with resp (a resource, or nil for
// google.protobuf.Empty) or err.
func (s *Server) opDone(loc, verb, target string, resp map[string]any, typ string, err error) map[string]any {
	name, op := s.newOp(loc, verb, target)
	s.finishOp(op, resp, typ, err)
	s.mu.Lock()
	s.ops[name] = op
	cp := copyMap(op)
	s.mu.Unlock()
	return cp
}

func (s *Server) finishOp(op map[string]any, resp map[string]any, typ string, err error) {
	op["done"] = true
	op["metadata"].(map[string]any)["endTime"] = s.stamp()
	if err != nil {
		op["error"] = map[string]any{"code": grpcCode(asAPIError(err).code), "message": err.Error()}
		return
	}
	if resp == nil {
		resp = map[string]any{}
		typ = "google.protobuf.Empty"
	}
	r := copyMap(resp)
	r["@type"] = "type.googleapis.com/" + typ
	op["response"] = r
}

func grpcCode(httpCode int) int {
	switch httpCode {
	case http.StatusBadRequest:
		return 3
	case http.StatusNotFound:
		return 5
	case http.StatusConflict:
		return 6
	case http.StatusNotImplemented:
		return 12
	case http.StatusPreconditionFailed:
		return 9
	case http.StatusForbidden:
		return 7
	case http.StatusUnauthorized:
		return 16
	case http.StatusServiceUnavailable:
		return 14
	}
	return 13
}

func copyMap(m map[string]any) map[string]any {
	b, _ := json.Marshal(m)
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	return out
}

func (s *Server) operation(name string) (any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	op, ok := s.ops[name]
	if !ok {
		return nil, notFound("Operation %s does not exist.", name)
	}
	return copyMap(op), nil
}

func (s *Server) listOperations(loc string) any {
	s.mu.Lock()
	defer s.mu.Unlock()
	var names []string
	for n := range s.ops {
		if strings.HasPrefix(n, loc+"/") {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	out := []any{}
	for _, n := range names {
		out = append(out, copyMap(s.ops[n]))
	}
	return map[string]any{"operations": out}
}

// --- vaults -----------------------------------------------------------

func (s *Server) vaultJSON(v *vault) map[string]any {
	count := 0
	for _, b := range s.st.Backups {
		if strings.HasPrefix(b.Name, v.Name+"/") {
			count++
		}
	}
	deletable := true
	for _, d := range s.st.DataSources {
		if strings.HasPrefix(d.Name, v.Name+"/") {
			deletable = false
		}
	}
	out := map[string]any{"name": v.Name, "createTime": v.CreateTime, "updateTime": v.UpdateTime,
		"state": "ACTIVE", "uid": v.UID, "deletable": deletable, "backupCount": strconv.Itoa(count),
		"backupMinimumEnforcedRetentionDuration": v.MinRetention, "etag": strconv.Quote(v.UpdateTime),
		"serviceAccount":    "service-backupdr@cloudburrow.iam.gserviceaccount.com",
		"accessRestriction": v.AccessRestriction, "totalStoredBytes": strconv.FormatInt(s.storedBytes(v.Name+"/"), 10)}
	if v.EffectiveTime != "" {
		out["effectiveTime"] = v.EffectiveTime
	}
	if v.Inheritance != "" {
		out["backupRetentionInheritance"] = v.Inheritance
	}
	if v.Description != "" {
		out["description"] = v.Description
	}
	if len(v.Labels) > 0 {
		out["labels"] = v.Labels
	}
	if v.KMSKey != "" {
		out["encryptionConfig"] = map[string]any{"kmsKeyName": v.KMSKey}
	}
	return out
}

func (s *Server) createVault(r *http.Request, loc string) (any, error) {
	id := param(r, "backupVaultId")
	if err := checkID("backupVaultId", id); err != nil {
		return nil, err
	}
	var body struct {
		Description       string            `json:"description"`
		Labels            map[string]string `json:"labels"`
		MinRetention      string            `json:"backupMinimumEnforcedRetentionDuration"`
		AccessRestriction string            `json:"accessRestriction"`
		EncryptionConfig  json.RawMessage   `json:"encryptionConfig"`
		EffectiveTime     string            `json:"effectiveTime"`
		Inheritance       string            `json:"backupRetentionInheritance"`
	}
	if err := decode(r, &body); err != nil {
		return nil, err
	}
	if body.MinRetention == "" {
		return nil, invalid("backupVault.backupMinimumEnforcedRetentionDuration is required.")
	}
	if err := checkMinRetention(body.MinRetention); err != nil {
		return nil, err
	}
	if body.EffectiveTime != "" {
		t, err := s.checkLockTime(body.EffectiveTime)
		if err != nil {
			return nil, err
		}
		body.EffectiveTime = t
	}
	switch body.Inheritance {
	case "", "BACKUP_RETENTION_INHERITANCE_UNSPECIFIED":
		body.Inheritance = "INHERIT_VAULT_RETENTION"
	case "INHERIT_VAULT_RETENTION", "MATCH_BACKUP_EXPIRE_TIME":
	default:
		return nil, invalid("backupVault.backupRetentionInheritance %q is not one of INHERIT_VAULT_RETENTION, MATCH_BACKUP_EXPIRE_TIME.", body.Inheritance)
	}
	switch body.AccessRestriction {
	case "":
		body.AccessRestriction = "WITHIN_ORGANIZATION"
	case "WITHIN_PROJECT", "WITHIN_ORGANIZATION", "UNRESTRICTED", "WITHIN_ORG_BUT_UNRESTRICTED_FOR_BA":
	default:
		return nil, invalid("backupVault.accessRestriction %q is not one of WITHIN_PROJECT, WITHIN_ORGANIZATION, UNRESTRICTED.", body.AccessRestriction)
	}
	name := loc + "/backupVaults/" + id
	s.mu.Lock()
	exists := s.st.Vaults[name] != nil
	s.mu.Unlock()
	if exists {
		return nil, errorf(http.StatusConflict, "ALREADY_EXISTS", "Backup vault %s already exists.", name)
	}
	key, wrapped, err := s.vaultKey(r.Context(), loc, body.EncryptionConfig)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	if s.st.Vaults[name] != nil {
		s.mu.Unlock()
		return nil, errorf(http.StatusConflict, "ALREADY_EXISTS", "Backup vault %s already exists.", name)
	}
	now := s.stamp()
	v := &vault{Name: name, Description: body.Description, Labels: body.Labels, CreateTime: now, UpdateTime: now,
		UID: newID(), MinRetention: body.MinRetention, AccessRestriction: body.AccessRestriction, KMSKey: key, WrappedKey: wrapped,
		EffectiveTime: body.EffectiveTime, Inheritance: body.Inheritance}
	s.st.Vaults[name] = v
	err = s.saveLocked()
	out := s.vaultJSON(v)
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return s.opDone(loc, "create", name, out, "google.cloud.backupdr.v1.BackupVault", nil), nil
}

func (s *Server) getVault(name string) (any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := s.st.Vaults[name]
	if v == nil {
		return nil, notFound("Backup vault %s does not exist.", name)
	}
	return s.vaultJSON(v), nil
}

func (s *Server) listVaults(loc string) any {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []any{}
	for _, n := range sortedKeys(s.st.Vaults) {
		if under(n, loc, "/backupVaults/") {
			out = append(out, s.vaultJSON(s.st.Vaults[n]))
		}
	}
	return map[string]any{"backupVaults": out}
}

// under is whether name is a direct child of kind ("/backupVaults/") under
// parent, whose segments may be "-" for every one.
func under(name, parent, kind string) bool {
	pre, id, ok := strings.Cut(name, kind)
	return ok && id != "" && !strings.Contains(id, "/") && match(parent, pre)
}

// match is whether name has pattern's segments, "-" matching any.
func match(pattern, name string) bool {
	p, n := strings.Split(pattern, "/"), strings.Split(name, "/")
	if len(p) != len(n) {
		return false
	}
	for i := range p {
		if p[i] != n[i] && p[i] != "-" {
			return false
		}
	}
	return true
}

func (s *Server) deleteVault(r *http.Request, name string) (any, error) {
	force := param(r, "force") == "true"
	// ignoreInactiveDatasources lets a vault go with the data sources no
	// association protects any more, and their backups.
	inactive := param(r, "ignoreInactiveDatasources") == "true"
	loc := name[:strings.Index(name, "/backupVaults/")]
	s.mu.Lock()
	v := s.st.Vaults[name]
	if v == nil {
		s.mu.Unlock()
		if param(r, "allowMissing") == "true" {
			return s.opDone(loc, "delete", name, nil, "", nil), nil
		}
		return nil, notFound("Backup vault %s does not exist.", name)
	}
	for _, p := range s.st.Plans {
		if p.Vault == name && param(r, "ignoreBackupPlanReferences") != "true" {
			s.mu.Unlock()
			return nil, precondition("Backup vault %s is used by backup plan %s; delete the plan first.", name, p.Name)
		}
	}
	// "You cannot delete a backup vault until all contained backups meet
	// their enforced retention and are expired or manually deleted"
	// (https://docs.cloud.google.com/backup-disaster-recovery/docs/cloud-console/backup-vault-create,
	// #2498): force deletes data sources, never a backup still inside its
	// enforced retention. UNVERIFIED wording (re-read 2026-12-03, the page
	// and the backupVaults.delete reference quote no error).
	for _, bn := range sortedKeys(s.st.Backups) {
		b := s.st.Backups[bn]
		if !strings.HasPrefix(bn, name+"/") {
			continue
		}
		if end, err := time.Parse(time.RFC3339Nano, b.enforcedEnd()); err == nil && s.now().Before(end) {
			s.mu.Unlock()
			return nil, precondition("Backup vault %s cannot be deleted: backup %s is inside its enforced retention until %s.", name, bn, b.enforcedEnd())
		}
	}
	var runs []string
	for n, d := range s.st.DataSources {
		if !strings.HasPrefix(n, name+"/") {
			continue
		}
		if !force && !(inactive && s.st.Associations[d.Association] == nil) {
			s.mu.Unlock()
			return nil, precondition("Backup vault %s holds data source %s; delete its backups, or pass force=true.", name, d.Name)
		}
		for bn, b := range s.st.Backups {
			if b.DataSource == n {
				runs = append(runs, b.RunID)
				delete(s.st.Backups, bn)
			}
		}
		delete(s.st.DataSources, n)
	}
	delete(s.st.Vaults, name)
	err := s.saveLocked()
	s.mu.Unlock()
	for _, id := range runs {
		_ = s.deleteRun(id)
	}
	if err != nil {
		return nil, err
	}
	return s.opDone(loc, "delete", name, nil, "", nil), nil
}

func sortedKeys[T any](m map[string]T) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// parseDuration parses a google.protobuf.Duration's JSON ("86400s").
func parseDuration(s string) (time.Duration, error) {
	if !strings.HasSuffix(s, "s") {
		return 0, errors.New("no unit")
	}
	f, err := strconv.ParseFloat(strings.TrimSuffix(s, "s"), 64)
	if err != nil {
		return 0, err
	}
	return time.Duration(f * float64(time.Second)), nil
}

// maxMinRetention is the longest minimum enforced retention: 99 years
// (https://docs.cloud.google.com/backup-disaster-recovery/docs/cloud-console/backup-vault-create).
const maxMinRetention = 99 * 365 * 24 * time.Hour

func checkMinRetention(v string) error {
	d, err := parseDuration(v)
	switch {
	case err != nil || d < 0:
		return invalid("backupVault.backupMinimumEnforcedRetentionDuration %q is not a duration such as \"100000s\".", v)
	case d > maxMinRetention:
		return invalid("backupVault.backupMinimumEnforcedRetentionDuration %q is longer than 99 years, the maximum.", v)
	}
	return nil
}

// checkLockTime checks a retention lock's effectiveTime: an RFC 3339 time
// in the future. It returns it in UTC.
func (s *Server) checkLockTime(v string) (string, error) {
	t, err := time.Parse(time.RFC3339Nano, v)
	if err != nil {
		return "", invalid("backupVault.effectiveTime %q is not an RFC 3339 time.", v)
	}
	if !t.After(s.now()) {
		return "", invalid("backupVault.effectiveTime %s must be in the future.", v)
	}
	return t.UTC().Format(time.RFC3339Nano), nil
}

// locked is whether the vault's retention lock has taken effect.
func (s *Server) locked(v *vault) bool {
	if v.EffectiveTime == "" {
		return false
	}
	t, err := time.Parse(time.RFC3339Nano, v.EffectiveTime)
	return err == nil && !t.After(s.now())
}

// minRetentionDays is the vault's minimum enforced retention in whole
// days, rounded up.
func (v *vault) minRetentionDays() int64 {
	d, _ := parseDuration(v.MinRetention)
	return int64((d + 24*time.Hour - 1) / (24 * time.Hour))
}

// storedBytes is the size of the successful backups named under prefix
// (a vault's or a data source's name and "/"), with s.mu held.
func (s *Server) storedBytes(prefix string) int64 {
	var n int64
	for _, b := range s.st.Backups {
		if strings.HasPrefix(b.Name, prefix) {
			if r, ok := s.runLocked(b.RunID); ok && r.Status == "SUCCESSFUL" {
				n += r.SizeBytes
			}
		}
	}
	return n
}
