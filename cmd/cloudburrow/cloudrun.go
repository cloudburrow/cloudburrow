package main

import (
	"context"
	"errors"
	"fmt"
	"github.com/cloudburrow/cloudburrow/internal/apienable"
	"github.com/cloudburrow/cloudburrow/internal/netfwd"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"time"

	runadapter "github.com/cloudburrow/cloudburrow/internal/adapter/run"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/grafeas"
	"github.com/cloudburrow/cloudburrow/internal/k8s"
	"github.com/cloudburrow/cloudburrow/internal/lifecycle"
	"github.com/cloudburrow/cloudburrow/internal/metadata"
	"github.com/cloudburrow/cloudburrow/internal/pubsubfront"
	"github.com/cloudburrow/cloudburrow/internal/registry"
	"github.com/cloudburrow/cloudburrow/internal/telemetry"
	grpctransport "github.com/cloudburrow/cloudburrow/internal/transport/grpc"
	"github.com/cloudburrow/cloudburrow/internal/transport/rest"
	"google.golang.org/grpc"
)

// runService serves the Cloud Run v2 API by translating to Knative.
//
// Like Cloud Tasks it runs in the CLI process, because the adapter is ours
// even though the execution engine is the cluster's.
type runService struct {
	// tokens mints the instance's ID tokens whatever the services:
	// a Secure Source Manager webhook's service account authentication
	// (#2071) needs no Pub/Sub, as the events' tokens do.
	tokens runadapter.IDTokenMinter
	// stepMetadata is where a build step reaches the metadata server
	// (#1854), IP:port, or "": set once cloudburrow-host is known.
	stepMetadata func() string
	// tracing, when on, spans calls (#313).
	tracing *telemetry.Tracing
	// calls reports each completed API call to the admin event log.
	calls grpctransport.Observer
	// interpose run inside the call observer, in order: the request log
	// (#314), then fault injection (#306), so the log sees injected faults.
	interpose []grpc.UnaryServerInterceptor
	// wrapJSON wraps the JSON API (IAM enforcement, #1879); nil is none.
	wrapJSON func(http.Handler) http.Handler
	// jsonNames name a refused JSON call's guarded method (#3413,
	// secretGuarded), given to the server when it is built.
	jsonNames []func(*http.Request) (service, method string)
	// apiGate refuses calls in a project where the API is disabled
	// (#1914); nil refuses none.
	apiGate apienable.Decider
	// requests reports each JSON request to the admin event log (#591).
	requests func(rest.Request)
	cfg      config.Config
	server   *grpctransport.Server
	// stopCPU ends the adapter's CPU-target scaling (#1789) and its
	// instance shutdown watch (#2945).
	stopCPU context.CancelFunc
	// watchCtx is the adapter's background lifetime, which stopCPU ends:
	// runWatchers starts the cluster watchers under it.
	watchCtx context.Context
	// storage is the Cloud Storage tunnel SubmitBuild reads its source
	// through (#1268); nil without Cloud Storage.
	storage func() *netfwd.Forwarder
	// secrets resolves secretKeyRef environment variables. It is nil when
	// Secret Manager is not enabled, and the adapter then refuses a
	// reference rather than dropping it.
	secrets runadapter.SecretResolver
	// buildSecretManager and buildKMS read a Cloud Build build's
	// availableSecrets and secrets (#1407); nil when not enabled.
	buildSecretManager runadapter.SecretAccessor
	buildKMS           runadapter.KMSDecrypter
	// env is what every revision and job task is given (#576), resolved
	// per request: the adapter starts before the CLI-hosted services are
	// published to the cluster, so their addresses are not known at Start.
	env runadapter.Environment
	// cloudSQL serves Cloud SQL volumes (#1346); nil refuses them.
	cloudSQL runadapter.CloudSQL
	// vpc checks VPC access against Compute Engine and Serverless VPC
	// Access (#2140); nil without compute.
	vpc runadapter.VPC
	// traceRelay is where Cloud Storage FUSE mounters reach Cloud Trace at
	// Google's names (#2620); nil without Cloud Trace.
	traceRelay runadapter.TraceRelay
	// nodeUnmount clears a replaced Cloud Storage FUSE mounter's dead
	// mount from the kind node (#2620).
	nodeUnmount runadapter.NodeUnmount
	// mounterImage is the storage image, for the init container of a
	// Cloud Storage FUSE mounter (#3452).
	mounterImage runadapter.MounterImage
	// nodeRuntime reads and ends a stopping revision pod's containers on
	// its kind node, 10 s after its drain (#2955).
	nodeRuntime *runadapter.NodeRuntime
	// events serves functions' event triggers (#1414); nil without
	// Pub/Sub, which refuses them.
	events *eventsConfig
	// adapter is the started adapter, which the metadata server asks for a
	// workload's account (#1388); nil before Start.
	adapter atomic.Pointer[runadapter.Server]
	// functions is the started Cloud Functions server, whose functions a
	// project's reset deletes with their event triggers (#1540).
	functions atomic.Pointer[runadapter.FunctionsServer]
	// containerAnalysis is the Container Analysis server, whose notes'
	// and occurrences' policies IAM enforcement reads (#1879).
	containerAnalysis atomic.Pointer[grafeas.Server]
}

// metadataAccount is the metadata server's AccountResolver: the account a
// workload's metadata host stands for, once the adapter has started.
func (r *runService) metadataAccount(label string) (string, bool) {
	if r == nil {
		return "", false
	}
	a := r.adapter.Load()
	if a == nil {
		return "", false
	}
	return a.MetadataAccount(label)
}

// useVPC checks VPC access against v (#2140).
func (r *runService) useVPC(v runadapter.VPC) {
	if r == nil || v == nil {
		return
	}
	r.vpc = v
}

// useTraceRelay gives Cloud Storage FUSE mounters Cloud Trace's relay for
// Google's names (#2620).
func (r *runService) useTraceRelay(f runadapter.TraceRelay) {
	if r == nil {
		return
	}
	r.traceRelay = f
}

// useNodeUnmount lets a Cloud Storage FUSE mounter's pod be replaced, its
// dead mount cleared from the node (#2620).
func (r *runService) useNodeUnmount(f runadapter.NodeUnmount) {
	if r == nil {
		return
	}
	r.nodeUnmount = f
}

// useCloudSQL enables Cloud SQL volumes.
func (r *runService) useCloudSQL(f runadapter.CloudSQL) {
	if r == nil {
		return
	}
	r.cloudSQL = f
}

// useEnvironment sets the environment revisions and job tasks are given.
func (r *runService) useEnvironment(env runadapter.Environment) {
	if r == nil {
		return
	}
	r.env = env
}

// useSecrets attaches the Secret Manager resolver.
//
// The two services are wired together in the CLI rather than importing each
// other, so neither depends on the other's implementation.
func (r *runService) useSecrets(res runadapter.SecretResolver) {
	if r == nil {
		return
	}
	r.secrets = res
}

// newRunService returns the Cloud Run adapter, or nil when not enabled.
func newRunService(cfg config.Config) *runService {
	for _, s := range cfg.EnabledServices() {
		if s == config.ServiceRun {
			return &runService{cfg: cfg}
		}
	}
	return nil
}

func (r *runService) register(coord *lifecycle.Coordinator) {
	if r == nil {
		return
	}
	coord.Register(r)
}

// useNodeRuntime lets a drained Cloud Run instance be killed 10 s after its
// SIGTERM, as Google's are, rather than at the end of Knative's grace
// (#2955).
func (r *runService) useNodeRuntime(n *runadapter.NodeRuntime) {
	if r == nil {
		return
	}
	r.nodeRuntime = n
}

func (r *runService) Name() string { return "run" }

// registerWatchers registers the component that starts the adapter's
// cluster watchers. up registers it after Knative is ready (#3253): the
// adapter itself starts before the cluster exists, and watchers started
// with it failed their first passes on a fresh start (no cluster, then no
// Knative Service type) and logged warnings a clean start must not have.
func (r *runService) registerWatchers(coord *lifecycle.Coordinator) {
	if r == nil {
		return
	}
	coord.Register(runWatchers{r: r})
}

// runWatchers starts Cloud Run's CPU utilization driver, on
// metrics-server's signal (#1789, #1800), and its instance shutdown watch
// (#2945, #2955). Both run until the run service stops; a failure they
// meet from here on is a real one and is still warned of, once.
type runWatchers struct{ r *runService }

func (runWatchers) Name() string { return "run-watchers" }

func (w runWatchers) Start(context.Context) error {
	a := w.r.adapter.Load()
	if a == nil || w.r.watchCtx == nil {
		return nil
	}
	a.StartCPUScaling(w.r.watchCtx)
	a.StartInstanceShutdown(w.r.watchCtx)
	return nil
}

// Stop does nothing: the run service's Stop ends the watchers.
func (runWatchers) Stop(context.Context) error { return nil }

// Addr returns the host address the Cloud Run API listens on.
func (r *runService) Addr() string {
	if r == nil || r.server == nil {
		return ""
	}
	return r.server.Addr()
}

// Start binds the adapter. Resources are acquired here rather than in the
// constructor so failures unwind through the coordinator.
func (r *runService) Start(ctx context.Context) error {
	kn := &runadapter.Knative{Kube: k8s.New(r.cfg.KubeconfigPath(), "", runadapter.WorkloadNamespace)}
	adapter := runadapter.NewServer(kn, r.cfg.Name, time.Duration(r.cfg.ReadyTimeout))
	adapter.CollectVolumesInTheBackground()
	// A container image that names no registry runs from the nodes' own
	// store, loaded there from the host's Docker as it is deployed (#3297).
	adapter = adapter.WithImageLoader(newNodeImageLoader(r.cfg))
	// The adapter's background work lives as long as the adapter, not
	// this call. Its cluster watchers (the CPU driver and the instance
	// shutdown watch) start later, once Knative is ready (runWatchers).
	cpuCtx, stopCPU := context.WithCancel(context.WithoutCancel(ctx))
	r.stopCPU = stopCPU
	r.watchCtx = cpuCtx
	// Cloud Run's 10 s from SIGTERM to SIGKILL for a revision's drained
	// instances (#2945, #2955), for as long, read and ended on the node.
	if r.nodeRuntime != nil {
		adapter = adapter.WithNodeRuntime(r.nodeRuntime)
	}
	if r.secrets != nil {
		adapter = adapter.WithSecrets(r.secrets)
	}
	if r.env != nil {
		adapter = adapter.WithEnvironment(r.env)
	}
	if r.cloudSQL != nil {
		adapter = adapter.WithCloudSQL(r.cloudSQL)
	}
	if r.vpc != nil {
		adapter = adapter.WithVPC(r.vpc)
	}
	if r.traceRelay != nil {
		adapter = adapter.WithTraceRelay(r.traceRelay)
	}
	if r.nodeUnmount != nil {
		adapter = adapter.WithNodeUnmount(r.nodeUnmount)
	}
	if r.mounterImage != nil {
		adapter = adapter.WithMounterImage(r.mounterImage)
	}
	adapter = adapter.WithIAMEnforced(r.cfg.IAMEnforced())
	r.adapter.Store(adapter)
	// Artifact Registry's Docker registry (#1383): content-addressed in
	// the instance's state directory, so pushed images and the
	// repositories that hold them survive a restart.
	regStore, err := registry.Open(filepath.Join(r.cfg.InstanceDir(), "artifactregistry"))
	if err != nil {
		return fmt.Errorf("open the Artifact Registry store: %w", err)
	}
	runadapter.UseRegistry(regStore)
	// Container Analysis (#1912): notes and occurrences beside the
	// registry, and the scanning of pushed images with the OSV-Scanner
	// and database `cloudburrow prefetch` keeps in the cache.
	caSrv, err := openContainerAnalysis(r.cfg)
	if err != nil {
		return err
	}
	r.containerAnalysis.Store(caSrv)
	go runadapter.RunContinuousAnalysis(cpuCtx, time.Hour)
	// Cleanup policies run in the background, about daily (#1897), for as
	// long as the adapter.
	runadapter.StartCleanupPolicies(cpuCtx, time.Duration(r.cfg.ArtifactRegistryCleanupInterval))
	// Secure Source Manager's repositories (#1521), bare git directories
	// beside it.
	if err := runadapter.UseSourceManagerRoot(filepath.Join(r.cfg.InstanceDir(), "securesourcemanager")); err != nil {
		return fmt.Errorf("open the Secure Source Manager store: %w", err)
	}

	addr := net.JoinHostPort(r.cfg.BindAddress, strconv.Itoa(r.cfg.Endpoints.Run))
	r.server = grpctransport.New(addr)
	// The port speaks TLS too, for the clients that send a credential to
	// an https URL alone: gcloud's git credential helper and the go
	// command (#3435).
	localCA, err := loadLocalTLS(r.cfg)
	if err != nil {
		return fmt.Errorf("the Run port's certificates: %w", err)
	}
	r.server.WrapListener(serveTLSToo(localCA))
	for _, fn := range r.jsonNames {
		r.server.NameJSON(fn)
	}
	r.server.Gate(r.apiGate, "run.googleapis.com")
	// Every call needs a credential the instance issued (#3413), but for
	// the paths Google serves without one or that answer their own
	// challenge (the registry's, signed upload URLs, webhooks).
	r.server.Authenticate("", runadapter.OpenPath, nil)
	// The push endpoints of Cloud Build's and Eventarc's subscriptions
	// take the OIDC token the instance's Pub/Sub sends (#3413): an ID
	// token the instance signed, for the endpoint.
	if c, ok := r.tokens.(*metadata.Credentials); ok && c != nil {
		runadapter.UsePushTokenVerifier(func(tok string) (string, bool) {
			_, aud, ok := c.IDTokenClaims(tok, time.Now())
			return aud, ok
		})
	}
	r.server.Observe(r.calls)
	if r.tracing != nil {
		r.server.ServerOptions(r.tracing.ServerOptions()...)
	}
	for _, i := range r.interpose {
		r.server.Interpose(i)
	}
	// The Operations service must be registered too: the official SDK polls a
	// create through google.longrunning.Operations, and without it every
	// deployment appears to hang.
	ops := runadapter.NewOperationsServer(adapter)
	// Builds (#1268) reads its source from this instance's Cloud Storage,
	// so without storage SubmitBuild says so rather than going unserved.
	var fetch runadapter.SourceFetcher
	if serviceEnabled(r.cfg, config.ServiceStorage) {
		sf := storageSourceFetcher{cfg: r.cfg, client: &http.Client{Timeout: 10 * time.Minute}}
		if r.storage != nil {
			sf.addr = func() string {
				if f := r.storage(); f != nil {
					return f.HostAddr()
				}
				return ""
			}
		}
		fetch = sf
		// ExportArtifact writes a version's files there (#1449).
		runadapter.UseExportWriter(sf)
		// ImportAptArtifacts and ImportYumArtifacts read from there (#1531).
		runadapter.UseImportReader(sf)
	}
	// Arbitrary steps run only with --cloudbuild-host-steps, from loopback (#1382).
	builder := newLocalImageBuilder(r.cfg)
	builder.metadataHost = func() string {
		if r.stepMetadata == nil {
			return ""
		}
		return r.stepMetadata()
	}
	builds := adapter.Builds(fetch, builder).AllowHostSteps(r.cfg.CloudBuildHostSteps)
	builds = builds.WithBuildSecrets(r.buildSecretManager, r.buildKMS)
	// Pub/Sub triggers subscribe on the instance's Pub/Sub (#1506).
	if r.events != nil {
		builds = builds.WithTriggerEvents(r.events.transport, func() string {
			if r.events.pushBase == nil {
				return ""
			}
			return r.events.pushBase()
		})
	}
	register := func(g grpc.ServiceRegistrar) {
		adapter.Register(g)
		adapter.Revisions().Register(g)
		// Jobs and Executions (#582) share the adapter's operations, and
		// Tasks (#1223) reads the executions' pods; Builds (#1268) builds
		// source locally. WorkerPools (#1300) and Instances (#1299) run
		// as Deployments.
		adapter.Jobs().Register(g)
		adapter.WorkerPools().Register(g)
		adapter.Instances().Register(g)
		adapter.Executions().Register(g)
		adapter.Tasks().Register(g)
		builds.Register(g)
		// SourceUpload (#1958): the archive `gcloud beta run deploy
		// --source` uploads through the Cloud Run API.
		builds.SourceUpload().Register(g)
		ops.Register(g)
	}
	// Artifact Registry's repositories and Cloud Build's builds (#1347),
	// which `gcloud run deploy --source` calls, on the same port: gRPC
	// beside Cloud Run's, JSON at their own v1 paths.
	sourceDeploy := func(g grpc.ServiceRegistrar) {
		adapter.ArtifactRegistry().Register(g)
		builds.CloudBuild().Register(g)
		ops.Register(g)
	}
	if r.cfg.Endpoints.Console != 0 {
		runadapter.BuildLogURLBase = "http://" + net.JoinHostPort(r.cfg.BindAddress, strconv.Itoa(r.cfg.Endpoints.Console))
	}
	// One port for gRPC and JSON, as run.googleapis.com (#591): the same
	// servers, transcoded, for REST clients and Terraform's provider.
	// The v1 (Knative-shaped) API gcloud run calls (#1293), on the same
	// port and over the same adapter.
	// Cloud Functions v2 (#1377): a function is a SubmitBuild buildpacks
	// build and a Cloud Run service, on the same port, with its source
	// upload and download URLs.
	functions := adapter.Functions(builds, func() string { return hostURL(r.server.Addr()) })
	ingress := ""
	if r.cfg.Endpoints.Ingress != 0 {
		host := r.cfg.BindAddress
		if host == "" || host == "0.0.0.0" || host == "::" {
			host = "127.0.0.1"
		}
		ingress = net.JoinHostPort(host, strconv.Itoa(r.cfg.Endpoints.Ingress))
	}
	// Cloud Functions v1's call (#1428) reaches a function through the
	// ingress, as a delivery does.
	var tokens runadapter.IDTokenMinter
	if r.events != nil {
		tokens = r.events.tokens
	}
	functions.WithIngress(ingress, tokens)
	r.functions.Store(functions)
	// A pipeline's Protobuf payload formats (#1947) read their schema as
	// a Pub/Sub schema is read.
	runadapter.UseEventarcProtoSchemas(pubsubfront.ParseProtoSchema)
	if r.events != nil {
		functions.WithEvents(runadapter.Events{Transport: r.events.transport, Tokens: r.events.tokens,
			PushBase: r.events.pushBase, Ingress: ingress, GKE: r.events.gke, Workflows: r.events.workflows})
	}
	// The Docker Registry HTTP API v2 at /v2/ (#1383), before the JSON
	// APIs: no Google API's path starts with v2/ on this port but Cloud
	// Run's own, /v2/projects/..., which the registry passes on.
	// Secure Source Manager (#1521): its JSON API under /securesourcemanager/v1/
	// (its v1 paths are Artifact Registry's), and its repositories' git URLs,
	// whose pushes run the triggers file's builds.
	ssm := adapter.SecureSourceManager(func() string { return hostURL(r.server.Addr()) })
	// A webhook's service account authentication (#2071) sends ID tokens
	// signed by the instance's own key.
	ssm.WithTokens(r.tokens)
	// Developer Connect (#1546): connections to that Secure Source Manager
	// and links to its repositories, under /developerconnect/v1/.
	devConnect := adapter.DeveloperConnect()
	cloudBuild := builds.CloudBuild()
	var jsonAPI http.Handler = runadapter.RegistryHandlerOr(runadapter.SourceManagerHandlerOr(ssm, cloudBuild,
		func(g grpc.ServiceRegistrar) { ssm.Register(g); ops.Register(g) },
		// An account connector's oauth start URI and the OAuth redirect
		// URI (#2105), beside its JSON API.
		devConnect.OAuthHandlerOr(runadapter.DeveloperConnectHandlerOr(func(g grpc.ServiceRegistrar) { devConnect.Register(g); ops.Register(g) },
			// Eventarc (#1877) under /eventarc/v1/: its trigger paths are
			// Cloud Build's.
			runadapter.EventarcHandlerOr(func(g grpc.ServiceRegistrar) { functions.Eventarc().Register(g); ops.Register(g) },
				// The Eventarc Publishing API (#1947) under
				// /eventarcpublishing/v1/: its bus paths are Eventarc's.
				runadapter.EventarcPublishingHandlerOr(functions.EventarcPublisher(),
					functions.FunctionsHandler(runadapter.SourceDeployHandler(sourceDeploy,
						adapter.V1Handler(runadapter.NewRESTHandler(register))))))))))
	// Cloud Build repositories, 2nd gen (#2197): connections and linked
	// repositories at Google's /v2/ paths, beside Cloud Run v2's, whose
	// operations they share.
	repoManager := builds.RepositoryManager()
	jsonAPI = runadapter.CloudBuildV2HandlerOr(func(g grpc.ServiceRegistrar) { repoManager.Register(g) }, jsonAPI)
	// Artifact Registry's own prefix (#1578): its Locations mixin, whose
	// /v1/ path is Cloud Run v1's, and its other calls through the above.
	jsonAPI = runadapter.ArtifactRegistryHandlerOr(jsonAPI)
	// UploadSource's media path, /upload/v2/{parent}:uploadSource (#1958).
	jsonAPI = builds.SourceUpload().Handler(jsonAPI)
	// Container Analysis's JSON under /containeranalysis/ (#1912): its v1
	// paths, /v1/projects/{p}/occurrences and /notes, are beside Cloud
	// Run v1's and Artifact Registry's.
	jsonAPI = containerAnalysisHandlerOr(caSrv, jsonAPI)
	if r.wrapJSON != nil {
		jsonAPI = r.wrapJSON(jsonAPI)
	}
	if r.requests != nil {
		jsonAPI = rest.Observe(jsonAPI, r.requests)
	}
	r.server.ServeHTTP(jsonAPI)
	if err := r.server.Register(func(g *grpc.Server) {
		register(g)
		adapter.ArtifactRegistry().Register(g)
		caSrv.Register(g)
		builds.CloudBuild().Register(g)
		ssm.Register(g)
		devConnect.Register(g)
		repoManager.Register(g)
		functions.Register(g)
		// Eventarc (#1877), on the functions' event transport.
		functions.Eventarc().Register(g)
		functions.EventarcPublisher().Register(g)
	}); err != nil {
		return err
	}
	// The gcsfuse pods, PersistentVolumes and claims no workload uses,
	// counted from the cluster: whatever was deleted while the instance was
	// down, or before they were collected at all (#1476). Then the Cloud
	// Storage FUSE mounters an older version made, whose gcsfuse would
	// reach Google's Cloud Trace (#2620). Never on the start's path.
	startVolumeUpkeep(r.cfg.KubeconfigPath(), adapter)
	return r.server.Start(ctx)
}

// volumeUpkeeper is the adapter's start-time volume work.
type volumeUpkeeper interface {
	CollectVolumes(ctx context.Context) (int, error)
	RefreshGCSFuse(ctx context.Context) (int, error)
}

// volumeUpkeepKubeconfigWait bounds how long startVolumeUpkeep waits for
// the cluster's kubeconfig, which a first up writes only once kind has
// made the cluster, after the adapter starts.
var volumeUpkeepKubeconfigWait = 10 * time.Minute

// startVolumeUpkeep runs the adapter's start-time volume work in the
// background and returns at once: neither the collection nor the
// replacement of older Cloud Storage FUSE mounters (which can wait minutes
// for the cluster's API and Cloud Trace's relay) may delay the instance's
// readiness (#2620). It waits for the kubeconfig by its file, without a
// kubectl per second while kind makes the cluster.
func startVolumeUpkeep(kubeconfig string, u volumeUpkeeper) {
	go func() {
		deadline := time.Now().Add(volumeUpkeepKubeconfigWait)
		for {
			if _, err := os.Stat(kubeconfig); err == nil || time.Now().After(deadline) {
				break
			}
			time.Sleep(time.Second)
		}
		cctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		// The API server may still be starting, or be restarted by `up`
		// under this (#3450); RefreshGCSFuse asks again by itself.
		if _, err := u.CollectVolumes(k8s.UntilAnswered(cctx)); err != nil {
			slog.Warn("Cloud Run could not remove unused volume objects", "err", err)
		}
		rctx, rcancel := context.WithTimeout(context.Background(), 8*time.Minute)
		defer rcancel()
		if n, err := u.RefreshGCSFuse(rctx); err != nil {
			slog.Warn("Cloud Run could not replace Cloud Storage FUSE pods of an older spec", "err", err)
		} else if n > 0 {
			slog.Info("Cloud Run replaced Cloud Storage FUSE pods of an older spec", "pods", n)
		}
	}()
}

// runVolumesResetter is Cloud Run's part of a reset (#1476): every gcsfuse
// pod, PersistentVolume and claim that no service, job, worker pool or
// instance uses. A full reset leaves Cloud Run's workloads. A project's
// reset (#1540), as at a purge, first deletes the project's services,
// jobs, worker pools, instances and functions, and forgets its Cloud Build
// state, as Google drops them with a deleted project. The volume objects
// are shared across projects by bucket or export, so a project's reset
// then removes the same unused ones a full reset does.
type runVolumesResetter struct{ svc *runService }

func (r *runVolumesResetter) Name() string { return "run" }

func (r *runVolumesResetter) Reset(ctx context.Context) error { return r.ResetProject(ctx, "") }

func (r *runVolumesResetter) ResetProject(ctx context.Context, project string) error {
	a := r.svc.adapter.Load()
	if a == nil {
		return nil
	}
	var errs []error
	if project != "" {
		errs = append(errs, a.ResetProject(ctx, project, r.svc.functions.Load()))
		runadapter.ResetContainerAnalysisProject(project)
	}
	_, err := a.CollectVolumes(ctx)
	return errors.Join(append(errs, err)...)
}

func (r *runService) Stop(ctx context.Context) error {
	if r.stopCPU != nil {
		r.stopCPU()
	}
	if r.server == nil {
		return nil
	}
	return r.server.Stop(ctx)
}
