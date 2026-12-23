package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/cloudburrow/cloudburrow/internal/authplatform"
	"github.com/cloudburrow/cloudburrow/internal/service/apikeys"
	"github.com/cloudburrow/cloudburrow/internal/service/backupdr"
	"github.com/cloudburrow/cloudburrow/internal/service/billing"
	"github.com/cloudburrow/cloudburrow/internal/service/cloudquotas"
	"github.com/cloudburrow/cloudburrow/internal/service/dataplex"
	"github.com/cloudburrow/cloudburrow/internal/service/dlp"
	"github.com/cloudburrow/cloudburrow/internal/service/firebaserules"
	"github.com/cloudburrow/cloudburrow/internal/service/resourcemanager"
	"github.com/cloudburrow/cloudburrow/internal/service/serviceusage"
	"github.com/cloudburrow/cloudburrow/internal/service/siteverification"
	"github.com/cloudburrow/cloudburrow/internal/service/sqladmin"
	"github.com/cloudburrow/cloudburrow/internal/service/vertexai"
	"github.com/cloudburrow/cloudburrow/internal/store"
	"github.com/cloudburrow/cloudburrow/internal/version"
	"net/http"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/cloudburrow/cloudburrow/internal/admin"
	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/lifecycle"
	"github.com/cloudburrow/cloudburrow/internal/netfwd"
	"github.com/cloudburrow/cloudburrow/internal/resource"
	"github.com/cloudburrow/cloudburrow/internal/service/tasks"
)

// adminDeps are what the resetters reach through. Each is resolved when a reset
// runs, not when the routes are mounted, so a service that starts after the
// admin API is still covered.
type adminDeps struct {
	tasks     *tasksService
	secrets   *secretsService
	kms       *kmsService
	scheduler *schedulerService
	logging   *loggingService
	// run is Cloud Run, for its unused volume objects' reset (#1476), and
	// a project's workloads (#1540).
	run *runService
	// memorystore is the Memorystore admin API, for its created instances'
	// reset (#1540).
	memorystore *memorystoreAdminService
	// mysql is Cloud SQL for MySQL's credentials, for its resetter.
	mysql      components.MySQLCredentials
	forwarders []*netfwd.Forwarder
	// projects lists the registered projects; it is read at reset time because
	// the registry is opened after the admin routes are mounted.
	projects func() []string
	// projectStore is the registry's store, for state snapshots; read at
	// snapshot time for the same reason.
	projectStore func() store.Store
	// registry is the project registry, for its IAM policies' reset (#1368);
	// read at reset time for the same reason.
	registry func() *resourcemanager.Registry
	// serviceUsage is the Service Usage API, for its per-project API
	// states' reset (#1537); read at reset time for the same reason.
	serviceUsage func() *serviceusage.Server
	// apiKeys is the API Keys API (#1915), for its per-project keys'
	// reset; read at reset time for the same reason.
	apiKeys func() *apikeys.Server
	// cloudQuotas and siteVerify are the Cloud Quotas and Site
	// Verification APIs (#2030).
	cloudQuotas func() *cloudquotas.Server
	siteVerify  func() *siteverification.Server
	// dataplex is Dataplex Universal Catalog's API (#3041).
	dataplex func() *dataplex.Server
	// billing is Cloud Billing and the Budget API (#2109).
	billing func() *billing.Server
	// dlp is Sensitive Data Protection's DLP API (#2571).
	dlp func() *dlp.Server
	// authPlatform is Google Auth Platform's apps and clients (#2030).
	authPlatform func() *authplatform.Store
	// storageJobs is the Cloud Storage companion APIs (#1957), for their
	// per-project reset; read at reset time.
	storageJobs func() *storageJobs
	// sqlAdmin and backupDR are the Cloud SQL Admin API and Backup and
	// DR, for their per-project resets (#1541, #1542); built after the
	// routes are mounted, so read at reset time.
	sqlAdmin func() *sqladmin.Server
	// vertexAI is Agent Platform (Vertex AI), nil-returning until the
	// local endpoint is built or without one (#2401).
	vertexAI func() *vertexai.Server
	backupDR func() *backupdr.Server
	// privateCA is Certificate Authority Service (#1834), nil unless enabled.
	privateCA *privateCAService
	// analyticsHub is BigQuery sharing (#1960), nil without BigQuery.
	analyticsHub *analyticsHubSvc
	// dataLineage is the Data Lineage API (#2783), nil without BigQuery.
	dataLineage *dataLineageSvc
	// workflows is Workflows (#1986), nil unless enabled.
	workflows *workflowsService
	// parameterManager is Parameter Manager (#2054), nil unless enabled.
	parameterManager *parameterManagerService
	// dataform is Dataform (#2105), nil unless enabled.
	dataform *dataformService
	// dataproc is the Dataproc API's serverless surface (#2156), nil
	// unless enabled.
	dataproc *dataprocService
	// appHub is App Hub (#2110), nil unless enabled.
	appHub *appHubService
	// alloyDB is AlloyDB for PostgreSQL (#2191), nil unless enabled.
	alloyDB *alloyDBService
	// filestore is Filestore (#2192), nil unless enabled.
	filestore *filestoreService
	// dataflow is Dataflow (#2215), nil unless enabled.
	dataflow *dataflowService
	// dataMigration is Database Migration Service (#2252), nil unless
	// enabled.
	dataMigration *dataMigrationService
	// datastream is Datastream (#3040), nil unless enabled.
	datastream *datastreamService
	// workstations is Cloud Workstations (#3374), nil unless enabled.
	workstations *workstationsService
	// managedKafka is Managed Service for Apache Kafka (#2358), nil unless
	// enabled.
	managedKafka *managedKafkaService
	// trace is Cloud Trace (#2118), nil unless enabled.
	trace *traceService
	// gke is the Kubernetes Engine API (#1913), nil unless enabled.
	gke *gkeService
	// monitoring is Cloud Monitoring (#1939), nil unless enabled.
	monitoring *monitoringService
	// compute is the Compute Engine API (#1936), nil unless enabled.
	compute *computeService
	// dataTransfer is the BigQuery Data Transfer Service (#1948).
	dataTransfer *dataTransferSvc
	// firebaseRules is the Firebase Rules API (#2048), nil-returning
	// unless Firestore is enabled.
	firebaseRules func() *firebaserules.Server
}

// mountAdmin attaches the admin API to the control server.
//
// The control server is loopback-only whatever the bind address, which is what
// makes it safe to expose reset at all: an application pod can reach the
// service APIs it needs and cannot reach the endpoint that wipes state.
//
// token is the instance's admin token (#553), required on every route; it is
// set here, where the routes are mounted, so a caller cannot mount them open.
func mountAdmin(control *lifecycle.ControlServer, rec *admin.Recorder, cfg config.Config, d adminDeps, token string) *admin.API {
	api := admin.NewAPI(rec)
	api.RequireToken(token)
	// Registration order is reset order. Storage goes before Pub/Sub so its
	// notification configurations are gone before topics are removed; see
	// storageResetter.
	if d.tasks != nil {
		api.RegisterResetter(&tasksResetter{svc: d.tasks})
		api.RegisterSeeder(&tasksSeeder{svc: d.tasks})
	}
	if f := forwarderFor(d.forwarders, "storage"); f != nil {
		// The storage server clears its own state, per project too (#510).
		api.RegisterResetter(&builtinStorageResetter{tunnel: f})
		api.RegisterSeeder(&storageSeeder{project: cfg.DefaultProject(), addr: f.HostAddr})
	}
	if f := forwarderFor(d.forwarders, "pubsub"); f != nil {
		api.RegisterResetter(&pubsubResetter{tunnel: f, projects: func() []string {
			return knownProjects(cfg.DefaultProject(), d.projects)
		}})
		api.RegisterSeeder(&pubsubSeeder{tunnel: f})
	}
	// What the Spanner, Bigtable and Firestore fronts keep (#1514), and,
	// per project, the emulators' data too (#1540).
	for _, svc := range []config.Service{config.ServiceSpanner, config.ServiceBigtable, config.ServiceFirestore} {
		if f := forwarderFor(d.forwarders, string(svc)); f != nil {
			api.RegisterResetter(&frontStateResetter{name: string(svc), tunnel: f})
		}
	}
	if f := forwarderFor(d.forwarders, string(config.ServiceDatastore)); f != nil {
		// A project's entities, through the Datastore API (#1540).
		api.RegisterResetter(&datastoreResetter{tunnel: f, projects: func() []string {
			return knownProjects(cfg.DefaultProject(), d.projects)
		}})
	}
	if f := forwarderFor(d.forwarders, string(config.ServiceCloudSQLMySQL)); f != nil {
		api.RegisterResetter(&mysqlResetter{tunnel: f, creds: d.mysql})
	}
	if d.scheduler != nil {
		api.RegisterResetter(&schedulerResetter{svc: d.scheduler})
		api.RegisterSeeder(&schedulerSeeder{svc: d.scheduler})
	}
	if d.logging != nil {
		api.RegisterResetter(&loggingResetter{svc: d.logging})
	}
	if d.kms != nil {
		api.RegisterResetter(&kmsResetter{svc: d.kms})
	}
	if d.secrets != nil {
		api.RegisterResetter(&secretsResetter{svc: d.secrets})
		api.RegisterSeeder(&secretsSeeder{svc: d.secrets})
	}
	if d.run != nil {
		// The volume objects no Cloud Run workload uses (#1476).
		api.RegisterResetter(&runVolumesResetter{svc: d.run})
	}
	// A project's datasets (#1540), through the front.
	if f := forwarderFor(d.forwarders, "bigquery"); f != nil {
		api.RegisterResetter(&bigqueryResetter{tunnel: func() *netfwd.Forwarder { return f }, projects: func() []string {
			return knownProjects(cfg.DefaultProject(), d.projects)
		}})
	}
	if d.memorystore != nil {
		// The instances CreateInstance made (#1540).
		api.RegisterResetter(&memorystoreResetter{svc: d.memorystore, projects: func() []string {
			return knownProjects(cfg.DefaultProject(), d.projects)
		}})
	}
	if d.registry != nil {
		// Project, folder and organization IAM policies (#1368), stored as
		// every other service's are, so a reset clears them as it clears
		// those; the projects themselves are a registry and stay.
		api.RegisterResetter(&projectIAMResetter{registry: d.registry})
	}
	if d.serviceUsage != nil {
		// Which APIs each project disabled, and the operations that did it
		// (#1537), kept in the registry's store.
		api.RegisterResetter(&serviceUsageResetter{srv: d.serviceUsage})
	}
	if d.storageJobs != nil {
		// Batch jobs, report configurations, transfer jobs (#1957).
		api.RegisterResetter(&storageJobsResetter{jobs: d.storageJobs})
	}
	if d.apiKeys != nil {
		// Each project's API keys (#1915), kept in the registry's store.
		api.RegisterResetter(&apiKeysResetter{srv: d.apiKeys})
	}
	if d.cloudQuotas != nil {
		api.RegisterResetter(&cloudQuotasResetter{srv: d.cloudQuotas}, &siteVerificationResetter{srv: d.siteVerify},
			&authPlatformResetter{store: d.authPlatform})
	}
	if d.dataplex != nil {
		// Each project's lakes, zones, assets, entities and partitions
		// (#3041).
		api.RegisterResetter(&dataplexResetter{srv: d.dataplex})
	}
	if d.billing != nil {
		api.RegisterResetter(&billingResetter{srv: d.billing})
	}
	if d.dlp != nil {
		// Each project's DLP templates (#2571).
		api.RegisterResetter(&dlpResetter{srv: d.dlp})
	}
	if d.firebaseRules != nil && firebaseRulesEnabled(cfg) {
		// Each project's rulesets and releases (#2048).
		api.RegisterResetter(&firebaseRulesResetter{srv: d.firebaseRules})
	}
	if d.run != nil {
		// Repositories and projects' settings (#1543), served beside Cloud Run.
		api.RegisterResetter(artifactRegistryResetter{})
	}
	if d.dataTransfer != nil {
		api.RegisterResetter(&dataTransferResetter{svc: d.dataTransfer})
	}
	if d.gke != nil {
		api.RegisterResetter(&gkeResetter{svc: d.gke})
	}
	if d.compute != nil {
		api.RegisterResetter(&computeResetter{svc: d.compute})
	}
	if d.privateCA != nil {
		api.RegisterResetter(&privateCAResetter{svc: d.privateCA})
	}
	if d.analyticsHub != nil {
		api.RegisterResetter(&analyticsHubResetter{svc: d.analyticsHub})
	}
	if d.dataLineage != nil {
		api.RegisterResetter(&dataLineageResetter{svc: d.dataLineage})
	}
	if d.workflows != nil {
		api.RegisterResetter(&workflowsResetter{svc: d.workflows})
	}
	if d.parameterManager != nil {
		api.RegisterResetter(&parameterManagerResetter{svc: d.parameterManager})
	}
	if d.dataform != nil {
		api.RegisterResetter(&dataformResetter{svc: d.dataform})
	}
	if d.dataproc != nil {
		api.RegisterResetter(&dataprocResetter{svc: d.dataproc})
	}
	// Database Migration before AlloyDB and the Admin API: a job's
	// destination it makes is theirs to remove (#2401).
	if d.dataMigration != nil {
		api.RegisterResetter(&dataMigrationResetter{svc: d.dataMigration})
	}
	if d.datastream != nil {
		api.RegisterResetter(&datastreamResetter{svc: d.datastream})
	}
	if d.workstations != nil {
		api.RegisterResetter(&workstationsResetter{svc: d.workstations})
	}
	if d.alloyDB != nil {
		api.RegisterResetter(&alloyDBResetter{svc: d.alloyDB})
	}
	if d.appHub != nil {
		api.RegisterResetter(&appHubResetter{svc: d.appHub})
	}
	if d.filestore != nil {
		api.RegisterResetter(&filestoreResetter{svc: d.filestore})
	}
	if d.dataflow != nil {
		api.RegisterResetter(&dataflowResetter{svc: d.dataflow})
	}
	if d.managedKafka != nil {
		api.RegisterResetter(&managedKafkaResetter{svc: d.managedKafka})
	}
	if d.trace != nil {
		api.RegisterResetter(&traceResetter{svc: d.trace})
	}
	if d.monitoring != nil {
		api.RegisterResetter(&monitoringResetter{svc: d.monitoring})
	}
	if d.vertexAI != nil {
		// Endpoints' deployed models, Workbench instances and Colab
		// Enterprise runtimes (#2401).
		api.RegisterResetter(&vertexAIResetter{srv: d.vertexAI})
	}
	// Backup and DR before the Admin API it takes its backups through.
	if d.backupDR != nil && backupDREnabled(cfg) {
		api.RegisterResetter(&backupDRResetter{srv: d.backupDR})
	}
	if d.sqlAdmin != nil && sqlAdminEnabled(cfg) {
		api.RegisterResetter(&sqlAdminResetter{srv: d.sqlAdmin})
	}

	// State snapshots (#289): the services whose state is theirs to keep,
	// and, for every other enabled service, the reason it is left out.
	api.SetStateProducer(version.Get().Version, cfg.Name)
	if d.tasks != nil {
		api.RegisterSnapshotter(&kvSnapshotter{name: "tasks", db: func() store.Store { return d.tasks.db }})
	}
	if d.scheduler != nil {
		// Jobs live in the store as queues do (#600). The runner re-reads
		// them on every tick, so a loaded job keeps its state and saved next
		// run; one whose next run passed in the meantime fires on the next
		// tick, once, as after a restart.
		api.RegisterSnapshotter(&kvSnapshotter{name: "scheduler", db: func() store.Store { return d.scheduler.db }})
	}
	if d.secrets != nil {
		api.RegisterSnapshotter(&kvSnapshotter{name: "secretmanager", secret: true, db: func() store.Store { return d.secrets.db }})
	}
	if d.projectStore != nil {
		api.RegisterSnapshotter(&kvSnapshotter{name: "projects", db: d.projectStore})
	}
	if f := forwarderFor(d.forwarders, "storage"); f != nil {
		api.RegisterSnapshotter(&builtinStorageSnapshotter{tunnel: f, project: cfg.DefaultProject()})
	}
	if f := forwarderFor(d.forwarders, "pubsub"); f != nil {
		// Resources and expiration clocks, not messages (#880).
		api.RegisterSnapshotter(&pubsubSnapshotter{tunnel: f, projects: func() []string {
			return knownProjects(cfg.DefaultProject(), d.projects)
		}})
	}
	for _, s := range cfg.EnabledServices() {
		switch s {
		case config.ServiceTasks, config.ServiceSecrets, config.ServiceStorage, config.ServiceScheduler, config.ServicePubSub:
		case config.ServiceCloudSQL:
			// pg_dump and pg_restore in the server's pod (#311).
			api.RegisterSnapshotter(newPostgresSnapshotter(cfg))
		default:
			api.RegisterNotCaptured(string(s), notCapturedReasons(s))
		}
	}
	// Every enabled service, so GET /admin/faults lists why a rule for each
	// one without an interceptor is refused (#800).
	for _, s := range cfg.EnabledServices() {
		api.Faults().Enabled(string(s))
	}
	control.Mount(func(mux *http.ServeMux) { api.Routes(mux) })
	if d.compute != nil {
		// The on-premises sites Cloud VPN reaches (#2383, onprem.go).
		svc := d.compute
		control.Mount(func(mux *http.ServeMux) { onPremRoutes(mux, api.Authorized, svc) })
	}
	return api
}

// purgeTimeout bounds the per-project resets a purge runs: a Pub/Sub or
// Storage reset goes through a tunnel that may be gone.
const purgeTimeout = 2 * time.Minute

// wirePurge makes a project's purge delete its state in every service that
// can reset one project (#1537), as Google drops a purged project's
// resources, and serves POST /admin/purge from the registry. The registry
// purges its own state; "resourcemanager" is skipped here for that reason.
func wirePurge(api *admin.API, reg *resourcemanager.Registry) {
	reg.OnPurge(func(project string) error {
		ctx, cancel := context.WithTimeout(context.Background(), purgeTimeout)
		defer cancel()
		var errs []error
		for name, err := range api.PurgeProject(ctx, project, "resourcemanager") {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
		}
		return errors.Join(errs...)
	})
	api.SetPurger(func(_ context.Context, project string) error { return reg.Purge(project) })
}

// adminHandler is the admin API's routes on a mux of their own, with its
// token check, for the console's fault screen to call in process (#800).
func adminHandler(api *admin.API) http.Handler {
	mux := http.NewServeMux()
	api.Routes(mux)
	return mux
}

// tasksResetter clears Cloud Tasks state.
type tasksResetter struct{ svc *tasksService }

func (t *tasksResetter) Name() string { return "tasks" }

// Reset deletes every queue, which removes its tasks with it.
//
// Queues are deleted rather than purged so nothing survives that a later run
// could inherit. The dispatcher observes the deletion through the store, so no
// separate cancellation is needed: a deleted task is simply never due.
func (t *tasksResetter) Reset(context.Context) error { return t.deleteQueues("") }

// ResetProject deletes one project's queues. A queue's name begins with its
// project, so this is exact.
func (t *tasksResetter) ResetProject(_ context.Context, project string) error {
	return t.deleteQueues("projects/" + project + "/")
}

func (t *tasksResetter) deleteQueues(prefix string) error {
	st := t.svc.Store()
	if st == nil {
		return nil
	}
	queues, err := st.AllQueues()
	if err != nil {
		return err
	}
	for _, q := range queues {
		if !strings.HasPrefix(q.Name, prefix) {
			continue
		}
		if err := st.DeleteQueue(q.Name); err != nil {
			return fmt.Errorf("delete queue %s: %w", q.Name, err)
		}
	}
	// And the project's CMEK configs and batch-create deduplication
	// records (#1537), which name their project as queues do.
	if db := t.svc.db; db != nil {
		for _, kind := range []string{"tasks/cmek/", "tasks/batches/"} {
			keys, err := db.List(kind + prefix)
			if err != nil {
				return err
			}
			for _, k := range keys {
				if err := db.Delete(k); err != nil {
					return fmt.Errorf("delete %s: %w", k, err)
				}
			}
		}
	}
	return nil
}

// tasksSeeder creates queues from a seed document.
type tasksSeeder struct{ svc *tasksService }

func (t *tasksSeeder) Name() string { return "tasks" }

type tasksSeedSpec struct {
	IfNotExists bool `json:"ifNotExists"`
	// Queues are full resource names, or queue objects (queueSeed).
	Queues []queueSeed `json:"queues"`
}

// queueSeed is one seeded queue: its full resource name as a string, or an
// object in the REST API's field names with the queue's
// appEngineRoutingOverride (#1447), which CreateQueue takes. Its host is
// output only, computed from the routing, so it is not taken.
type queueSeed struct {
	Name                     string                `json:"name"`
	AppEngineRoutingOverride *appEngineRoutingSeed `json:"appEngineRoutingOverride,omitempty"`
}

// appEngineRoutingSeed is an AppEngineRouting without its output-only host,
// for a queue's override and a Scheduler job's App Engine target.
type appEngineRoutingSeed struct {
	Service  string `json:"service,omitempty"`
	Version  string `json:"version,omitempty"`
	Instance string `json:"instance,omitempty"`
}

func (q *queueSeed) UnmarshalJSON(b []byte) error {
	if t := bytes.TrimSpace(b); len(t) > 0 && t[0] == '"' {
		return json.Unmarshal(b, &q.Name)
	}
	type plain queueSeed
	var v plain
	if err := strictDecode(b, &v); err != nil {
		return err
	}
	*q = queueSeed(v)
	return nil
}

// routing is the queue's override as the store holds it, nil when unset or
// empty, as CreateQueue stores an empty override.
func (q queueSeed) routing() *tasks.AppEngineRouting {
	r := q.AppEngineRoutingOverride
	if r == nil || (r.Service == "" && r.Version == "" && r.Instance == "") {
		return nil
	}
	return &tasks.AppEngineRouting{Service: r.Service, Version: r.Version, Instance: r.Instance}
}

func (t *tasksSeeder) Validate(spec json.RawMessage) error {
	var s tasksSeedSpec
	if err := strictDecode(spec, &s); err != nil {
		return err
	}
	seen := map[string]bool{}
	for i, q := range s.Queues {
		name := q.Name
		// The store's own parser, so validation cannot disagree with creation.
		// The parser's reason is kept: "projects/p/..." has the right shape,
		// and only the reason says that "p" is too short to be a project ID.
		n, err := resource.Parse(name)
		if err != nil {
			return fmt.Errorf("queues[%d] %q is not projects/{project}/locations/{location}/queues/{queue}: %v", i, name, err)
		}
		if n.Collection != "queues" {
			return fmt.Errorf("queues[%d] %q is not projects/{project}/locations/{location}/queues/{queue}", i, name)
		}
		if seen[name] {
			return fmt.Errorf("queues[%d] %q appears twice", i, name)
		}
		seen[name] = true
	}
	return nil
}

func (t *tasksSeeder) Seed(_ context.Context, spec json.RawMessage) error {
	var s tasksSeedSpec
	if err := strictDecode(spec, &s); err != nil {
		return apierror.InvalidArgument("parse tasks seed: %v", err)
	}
	st := t.svc.Store()
	if st == nil {
		return fmt.Errorf("Cloud Tasks is not running")
	}
	for _, q := range s.Queues {
		name := q.Name
		_, err := st.CreateQueue(tasks.Queue{Name: name, AppEngineRouting: q.routing()})
		if status.Code(err) == codes.AlreadyExists {
			if s.IfNotExists {
				continue
			}
			return apierror.AlreadyExists("queue %s already exists; set ifNotExists to skip it", name)
		}
		if err != nil {
			return fmt.Errorf("create queue %s: %w", name, err)
		}
	}
	return nil
}

// forwarderFor returns the tunnel for a service, or nil when it is not enabled.
func forwarderFor(fwds []*netfwd.Forwarder, service string) *netfwd.Forwarder {
	for _, f := range fwds {
		if f.Name() == "forward:"+service {
			return f
		}
	}
	return nil
}
