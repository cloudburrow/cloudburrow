package config

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/hostguard"
)

// EnvPrefix is the prefix for every CloudBurrow environment variable.
const EnvPrefix = "CLOUDBURROW_"

// MSSQLEULAURL is Microsoft's End-User Licensing Agreement for the SQL
// Server container image, as its ACCEPT_EULA variable links it.
const MSSQLEULAURL = "https://go.microsoft.com/fwlink/?LinkId=746388"

// DefaultFileName is the configuration file looked for in the working
// directory when no path is given.
const DefaultFileName = "cloudburrow.json"

// Options controls Load's inputs. Every external dependency is injectable so
// that tests never touch process globals or the real environment.
type Options struct {
	// Args are command-line arguments excluding the program and subcommand name.
	Args []string
	// Getenv looks up an environment variable. Nil means os.Getenv.
	Getenv func(string) string
	// WorkDir is the directory searched for DefaultFileName. Empty means the
	// process working directory.
	WorkDir string
	// Output receives flag parsing errors and usage. Nil means io.Discard.
	Output io.Writer
}

func (o Options) getenv(key string) string {
	if o.Getenv == nil {
		return os.Getenv(key)
	}
	return o.Getenv(key)
}

// Load resolves configuration using one documented precedence:
//
//	flags  >  environment  >  file  >  defaults
//
// The configuration file itself is located by the same rule: the --config flag,
// then CLOUDBURROW_CONFIG, then ./cloudburrow.json when it exists.
//
// Load validates the result, so a returned Config is always usable. A
// *ValidationError lists every problem at once.
func Load(opts Options) (Config, error) {
	// Flags are parsed first because --config decides which file to read, but
	// they are *applied* last so that they outrank every other source. fs.Visit
	// reports only the flags actually present on the command line, which is what
	// makes "unset flag does not override the environment" work.
	fs, raw := newFlagSet(opts.Output)
	if err := fs.Parse(opts.Args); err != nil {
		return Config{}, err
	}
	if extra := fs.Args(); len(extra) > 0 {
		return Config{}, fmt.Errorf("unexpected argument %q", extra[0])
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })

	cfg := Default()

	path, explicit := configFilePath(opts, raw, set)
	var data []byte
	if path != "" {
		var err error
		if data, err = readFile(path, explicit); err != nil {
			return Config{}, err
		}
	}

	// The port base moves the defaults, so it is resolved — by the same
	// precedence as everything else — before any source's own ports are
	// applied on top. That is what keeps an explicit port where it was put.
	base, err := resolvePortBase(data, opts.getenv, raw, set)
	if err != nil {
		return Config{}, err
	}
	// An out-of-range base is left for Validate to name; moving the defaults
	// by it would only add a list of endpoints the user never set.
	if base >= MinPortBase && base <= MaxPortBase() {
		cfg.Endpoints = cfg.Endpoints.withPortBase(base)
	}

	// File.
	var fileKeys map[string]json.RawMessage
	if data != nil {
		keys, err := applyFile(&cfg, path, explicit, data)
		if err != nil {
			return Config{}, err
		}
		fileKeys = keys
		cfg.Source.File, _ = filepath.Abs(path)
		cfg.Source.Discovered = !explicit
		if cfg.AlloyDB.AcceptOmniTerms {
			cfg.Source.OmniTerms = "file"
		}
		if cfg.AlloyDB.AcceptOracleInstantClientTerms {
			cfg.Source.OracleTerms = "file"
		}
	}

	// Environment.
	if err := applyEnv(&cfg, opts.getenv); err != nil {
		return Config{}, err
	}

	// Flags.
	applyFlags(&cfg, raw, set)
	cfg.PortBase = base

	// Normalise before validating so that error messages name the path the
	// process will actually use.
	if cfg.StateDir != "" {
		if abs, err := filepath.Abs(cfg.StateDir); err == nil {
			cfg.StateDir = abs
		}
	}
	// Absolute, so a detached `up` whose working directory is the same
	// still finds it, and so status and logs name one path.
	if cfg.HooksDir != "" {
		if abs, err := filepath.Abs(cfg.HooksDir); err == nil {
			cfg.HooksDir = abs
		}
	}
	// The signed-URL certificates the same way, so `up` reads the files the
	// developer named wherever it was started from (#577).
	for email, path := range cfg.Storage.SigningCerts {
		if abs, err := filepath.Abs(path); err == nil {
			cfg.Storage.SigningCerts[email] = abs
		}
	}
	// The allowed origins in the form a browser sends them (#677); one that
	// is not an origin is left for Validate to name.
	for i, o := range cfg.Storage.CORSAllowOrigins {
		if norm, err := hostguard.ParseOrigin(o); err == nil {
			cfg.Storage.CORSAllowOrigins[i] = norm
		}
	}
	if cfg.SeedFile != "" {
		if abs, err := filepath.Abs(cfg.SeedFile); err == nil {
			cfg.SeedFile = abs
		}
	}
	if cfg.Cluster.Kubeconfig != "" {
		if abs, err := filepath.Abs(cfg.Cluster.Kubeconfig); err == nil {
			cfg.Cluster.Kubeconfig = abs
		}
	}

	// Provenance for the trust gate (#598). A setting the developer named,
	// by flag, environment or a file they pointed at, is their choice; one
	// that came from a discovered ./cloudburrow.json, or a default resolved
	// against the working directory, is the repository's.
	namedInFile := func(key string) bool {
		_, ok := fileKeys[key]
		return ok && explicit
	}
	cfg.Source.HooksDirNamed = set["hooks-dir"] || opts.getenv(EnvPrefix+"HOOKS_DIR") != "" || namedInFile("hooksDir")
	_, stateDirInFile := fileKeys["stateDir"]
	cfg.Source.StateDirSet = set["state-dir"] || opts.getenv(EnvPrefix+"STATE_DIR") != "" || stateDirInFile
	if set["state-dir"] || opts.getenv(EnvPrefix+"STATE_DIR") != "" || namedInFile("stateDir") {
		cfg.Source.TrustDir = cfg.StateDir
	} else if d := defaultStateDir(); filepath.IsAbs(d) {
		cfg.Source.TrustDir = d
	}

	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// rawFlags holds flag values before precedence is applied.
type rawFlags struct {
	configPath       string
	name             string
	project          string
	bindAddress      string
	cloudsqlConn     string
	alloydbConn      string
	portRange        string
	computeTarget    string
	allowRemote      bool
	cbHostSteps      bool
	allowUnconfined  bool
	localImagePulls  bool
	acceptMSSQLEULA  bool
	acceptOmniTerms  bool
	acceptTimesFM    bool
	acceptTabFM      bool
	tabfmVersion     string
	acceptOracle     bool
	adbKeyCheck      time.Duration
	adbVolumeMiB     int
	appEngineURL     string
	emulatorHeapMiB  int
	bigQueryHeapMiB  int
	portBase         int
	control          int
	storage          int
	pubsub           int
	tasks            int
	run              int
	ingress          int
	secrets          int
	kms              int
	resourceManager  int
	scheduler        int
	logging          int
	sqladmin         int
	backupdr         int
	privateca        int
	gke              int
	analyticsHub     int
	dataLineage      int
	monitoring       int
	trace            int
	compute          int
	storageBatch     int
	storageInsights  int
	storageTransfer  int
	dataTransfer     int
	firebaseRules    int
	workflows        int
	parameterManager int
	cloudDNS         int
	serviceDirectory int
	dataform         int
	dataproc         int
	appHub           int
	alloyDB          int
	filestore        int
	dataflow         int
	dataMigration    int
	datastream       int
	workstations     int
	managedKafka     int
	managedKafkaBkr  int
	managedKafkaMTLS int
	onnx             int
	tfconvert        int
	spark            int
	firestore        int
	datastore        int
	bigtable         int
	spanner          int
	spannerREST      int
	firestoreMongoDB int
	bigquery         int
	bigqueryStorage  int
	memorystore      int
	memorystoreAdmin int
	serviceUsage     int
	apiKeys          int
	cloudsqlMySQL    int
	cloudsql         int
	metadata         int
	consolePort      int
	localAIPort      int
	localAIModel     string
	localAIModelID   string
	localAIImage     string
	localAIAliases   string
	localAIEmbed     bool
	localAIAccel     string
	modelGardenProxy string
	provider         string
	nodeImage        string
	namespace        string
	kubeconfig       string
	mode             string
	stateDir         string
	hooksDir         string
	seedFile         string
	hookTimeout      time.Duration
	hookEnv          string
	services         string
	shutdownTimeout  time.Duration
	readyTimeout     time.Duration
	arCleanup        time.Duration
	logLevel         string
	iamEnforcement   string
	corsOrigins      listFlag
}

// listFlag is a flag that may be repeated, each value also comma-separated;
// the values accumulate in order.
type listFlag []string

func (f *listFlag) String() string { return strings.Join(*f, ",") }

func (f *listFlag) Set(v string) error {
	*f = append(*f, splitList(v)...)
	return nil
}

func newFlagSet(out io.Writer) (*flag.FlagSet, *rawFlags) {
	if out == nil {
		out = io.Discard
	}
	r := &rawFlags{}
	fs := flag.NewFlagSet("up", flag.ContinueOnError)
	fs.SetOutput(out)

	fs.StringVar(&r.configPath, "config", "", "path to a JSON configuration file")
	fs.StringVar(&r.name, "name", "", "instance name; scopes the cluster, namespace and every owned resource")
	fs.StringVar(&r.project, "project", "", "default project ID (default: the instance name when it is a valid project ID, otherwise derived from it)")
	fs.StringVar(&r.bindAddress, "bind-address", "", "IP address to publish host endpoints on")
	fs.StringVar(&r.computeTarget, "compute", "", "where the instance's Docker (its kind cluster and every container) runs: empty for this machine, or ssh://[user@]host[:port] for a remote Linux host reached over SSH (docs/remote-compute.md)")
	fs.StringVar(&r.cloudsqlConn, "cloudsql-connector", "", "host:port the Cloud SQL connectors' TLS listener binds; they dial port 3307, so a second instance takes another loopback address (default: bind address, port 3307)")
	fs.StringVar(&r.alloydbConn, "alloydb-connector", "", "host:port the AlloyDB connectors' TLS listener binds; they dial port 5433, so a second instance takes another loopback address (default: bind address, port 5433; with --port-base, base+85 when free, else a port of the range; with --port-range, a port from it)")
	fs.BoolVar(&r.allowRemote, "allow-remote", false, "permit binding a non-loopback address (unsafe)")
	fs.StringVar(&r.portRange, "port-range", "", "LO-HI: every port the instance chooses itself (each --port-* set to 0, the local mail sink, the tunnels' and helpers' internal ports, the kind node's API server) comes from this range, and every fixed port must lie in it (default: with --port-base, base to base+999, leaving out the layouts of instances 100, 200, ... ports above; without, the OS chooses)")
	fs.IntVar(&r.portBase, "port-base", 0, "move every fixed default port so the layout starts here (control here, ingress +80, console +90); explicit --port-* flags still win (0 = the defaults, from 9000)")
	fs.IntVar(&r.control, "port-control", 0, "control port for health, readiness and admin (0 = OS-assigned)")
	fs.IntVar(&r.storage, "port-storage", 0, "Cloud Storage host port (0 = OS-assigned)")
	fs.IntVar(&r.pubsub, "port-pubsub", 0, "Pub/Sub host port (0 = OS-assigned)")
	fs.IntVar(&r.tasks, "port-tasks", 0, "Cloud Tasks host port (0 = OS-assigned)")
	fs.IntVar(&r.run, "port-run", 0, "Cloud Run host port (0 = OS-assigned)")
	fs.IntVar(&r.secrets, "port-secrets", 0, "Secret Manager host port (0 = OS-assigned)")
	fs.IntVar(&r.kms, "port-kms", 0, "Cloud KMS host port (0 = OS-assigned; default 9018)")
	fs.IntVar(&r.resourceManager, "port-resourcemanager", 0, "Resource Manager v3 Projects API host port (0 = OS-assigned; default 9007)")
	fs.IntVar(&r.scheduler, "port-scheduler", 0, "Cloud Scheduler host port (0 = OS-assigned; default 9008)")
	fs.IntVar(&r.logging, "port-logging", 0, "Cloud Logging host port (0 = OS-assigned; default 9009)")
	fs.IntVar(&r.sqladmin, "port-sqladmin", 0, "Cloud SQL Admin API host port (0 = OS-assigned; default 9020)")
	fs.IntVar(&r.backupdr, "port-backupdr", 0, "Backup and DR Service API host port (0 = OS-assigned; default 9024)")
	fs.IntVar(&r.privateca, "port-privateca", 0, "Certificate Authority Service API host port (0 = OS-assigned; default 9028)")
	fs.IntVar(&r.storageBatch, "port-storagebatchoperations", 0, "Storage Batch Operations API (storagebatchoperations.googleapis.com) host port (0 = OS-assigned; default 9035)")
	fs.IntVar(&r.storageInsights, "port-storageinsights", 0, "Storage Insights API (storageinsights.googleapis.com) host port (0 = OS-assigned; default 9036)")
	fs.IntVar(&r.storageTransfer, "port-storagetransfer", 0, "Storage Transfer Service API (storagetransfer.googleapis.com) host port (0 = OS-assigned; default 9037)")
	fs.IntVar(&r.gke, "port-gke", 0, "Kubernetes Engine API host port (0 = OS-assigned; default 9030)")
	fs.IntVar(&r.analyticsHub, "port-analyticshub", 0, "BigQuery sharing (Analytics Hub) API host port (0 = OS-assigned; default 9042)")
	fs.IntVar(&r.dataLineage, "port-datalineage", 0, "Data Lineage API (datalineage.googleapis.com) host port, gRPC and JSON, with bigquery (0 = OS-assigned; default 9081)")
	fs.IntVar(&r.monitoring, "port-monitoring", 0, "Cloud Monitoring API host port (0 = OS-assigned; default 9033)")
	fs.IntVar(&r.trace, "port-trace", 0, "Cloud Trace API and OTLP trace ingestion host port (0 = OS-assigned; default 9052)")
	fs.IntVar(&r.compute, "port-compute", 0, "Compute Engine API (VPC networking) host port (0 = OS-assigned; default 9031)")
	fs.IntVar(&r.dataTransfer, "port-datatransfer", 0, "BigQuery Data Transfer Service host port (0 = OS-assigned; default 9034)")
	fs.IntVar(&r.firebaseRules, "port-firebaserules", 0, "Firebase Rules API host port, served with Firestore (0 = OS-assigned; default 9043)")
	fs.IntVar(&r.workflows, "port-workflows", 0, "Workflows and Workflow Executions API host port (0 = OS-assigned; default 9038)")
	fs.IntVar(&r.parameterManager, "port-parametermanager", 0, "Parameter Manager API host port (0 = OS-assigned; default 9047)")
	fs.IntVar(&r.serviceDirectory, "port-servicedirectory", 0, "Service Directory API (servicedirectory.googleapis.com) host port, gRPC and JSON, with compute (0 = OS-assigned; default 9079)")
	fs.IntVar(&r.cloudDNS, "port-clouddns", 0, "Cloud DNS's DNS server host port, UDP and TCP, with compute (0 = OS-assigned; default 9077)")
	fs.IntVar(&r.dataform, "port-dataform", 0, "Dataform API host port (0 = OS-assigned; default 9058)")
	fs.IntVar(&r.dataproc, "port-dataproc", 0, "Dataproc API (Serverless for Apache Spark) host port (0 = OS-assigned; default 9066)")
	fs.IntVar(&r.appHub, "port-apphub", 0, "App Hub API host port (0 = OS-assigned; default 9048)")
	fs.IntVar(&r.alloyDB, "port-alloydb", 0, "AlloyDB for PostgreSQL API host port (0 = OS-assigned; default 9063)")
	fs.IntVar(&r.filestore, "port-filestore", 0, "Filestore API host port (0 = OS-assigned; default 9071)")
	fs.IntVar(&r.dataflow, "port-dataflow", 0, "Dataflow API host port (0 = OS-assigned; default 9074)")
	fs.IntVar(&r.dataMigration, "port-datamigration", 0, "Database Migration Service API host port (0 = OS-assigned; default 9076)")
	fs.IntVar(&r.datastream, "port-datastream", 0, "Datastream API host port (0 = OS-assigned; default 9082)")
	fs.IntVar(&r.workstations, "port-workstations", 0, "Cloud Workstations API and workstations' gateway host port (0 = OS-assigned; default 9083)")
	fs.IntVar(&r.managedKafka, "port-managedkafka", 0, "Managed Service for Apache Kafka API host port (0 = OS-assigned; default 9078)")
	fs.IntVar(&r.managedKafkaBkr, "port-managedkafka-broker", 0, "Managed Service for Apache Kafka clusters' SASL_SSL listener host port (0 = OS-assigned; default 9092)")
	fs.IntVar(&r.managedKafkaMTLS, "port-managedkafka-mtls", 0, "Managed Service for Apache Kafka clusters' mTLS listener host port (0 = OS-assigned; default 9093)")
	fs.IntVar(&r.onnx, "port-onnx", 0, "ONNX runner host port, for BigQuery ML's imported ONNX models in the onnx build (0 = OS-assigned; default 9025)")
	fs.IntVar(&r.spark, "port-spark", 0, "Spark procedure runner host port, for BigQuery's stored procedures for Apache Spark (0 = OS-assigned; default 9049)")
	fs.IntVar(&r.tfconvert, "port-tfconvert", 0, "TensorFlow SavedModel converter host port, for BigQuery ML's imported TENSORFLOW models (0 = OS-assigned; default 9027)")
	fs.IntVar(&r.firestore, "port-firestore", 0, "Firestore emulator host port (0 = OS-assigned; default 9010)")
	fs.IntVar(&r.datastore, "port-datastore", 0, "Datastore emulator host port (0 = OS-assigned; default 9011)")
	fs.IntVar(&r.bigtable, "port-bigtable", 0, "Bigtable emulator host port (0 = OS-assigned; default 9012)")
	fs.IntVar(&r.spanner, "port-spanner", 0, "Spanner emulator host port (0 = OS-assigned; default 9013)")
	fs.IntVar(&r.firestoreMongoDB, "port-firestore-mongodb", 0, "Firestore with MongoDB compatibility host port, the MongoDB wire protocol (0 = OS-assigned; default 9026)")
	fs.IntVar(&r.spannerREST, "port-spanner-rest", 0, "Spanner emulator REST API host port, which Terraform uses (0 = OS-assigned; default 9022)")
	fs.IntVar(&r.bigquery, "port-bigquery", 0, "BigQuery emulator REST host port (0 = OS-assigned; default 9014)")
	fs.IntVar(&r.bigqueryStorage, "port-bigquery-storage", 0, "BigQuery Storage Read API gRPC host port (0 = OS-assigned; default 9015)")
	fs.IntVar(&r.memorystore, "port-memorystore", 0, "Memorystore (Valkey, RESP) host port (0 = OS-assigned; default 9016)")
	fs.IntVar(&r.serviceUsage, "port-serviceusage", 0, "Service Usage API (serviceusage.googleapis.com) host port (0 = OS-assigned; default 9023)")
	fs.IntVar(&r.apiKeys, "port-apikeys", 0, "API Keys API (apikeys.googleapis.com) host port (0 = OS-assigned; default 9029)")
	fs.IntVar(&r.memorystoreAdmin, "port-memorystore-admin", 0, "Memorystore admin API (redis.googleapis.com) host port (0 = OS-assigned; default 9021)")
	fs.IntVar(&r.cloudsqlMySQL, "port-cloudsql-mysql", 0, "Cloud SQL for MySQL host port (0 = OS-assigned; default 9017)")
	fs.IntVar(&r.cloudsql, "port-cloudsql", 0, "Cloud SQL for PostgreSQL host port (0 = OS-assigned; default 9019)")
	fs.IntVar(&r.ingress, "port-ingress", 0, "host port for the cluster ingress gateway (0 = OS-assigned; fixed at cluster creation)")
	fs.IntVar(&r.consolePort, "port-console", 0, "host port for the web console (0 = OS-assigned)")
	fs.IntVar(&r.metadata, "port-metadata", 0, "host port for the local metadata server (0 = OS-assigned)")
	fs.IntVar(&r.localAIPort, "port-localai", 0, "host port for the local generation endpoint (0 = OS-assigned; requires -local-ai-model)")
	fs.StringVar(&r.localAIModel, "local-ai-model", "", "host path to a .litertlm model; enables the local generation endpoint")
	fs.StringVar(&r.localAIModelID, "local-ai-model-id", "", "model ID clients must request (default: the catalogue entry for the artifact)")
	fs.StringVar(&r.localAIImage, "local-ai-image", "", "local AI runtime image (default: the image published with this release; for a dev build, the one make litert-lm builds)")
	fs.BoolVar(&r.localAIEmbed, "local-ai-embeddings", false, "serve text-embedding :predict for embeddinggemma-300m-onnx-community, a community ONNX conversion that is NOT an official Google artifact (needs a -tags onnx build)")
	fs.StringVar(&r.localAIAccel, "local-ai-accelerator", "", "where Model Garden deployments with no machine spec and Gemini generation (-local-ai-model) run: metal (the Apple GPU, as host processes) or cpu (the cluster, and the runtime container); default metal on macOS on Apple silicon, cpu elsewhere")
	fs.StringVar(&r.modelGardenProxy, "model-garden-proxy", "", "an http://HOST:PORT HTTPS proxy for the pods of Model Garden deployments on the instance's cluster alone (their HTTPS_PROXY), which download their runtime and model weights from PyPI, PyTorch and Hugging Face")
	fs.StringVar(&r.localAIAliases, "local-ai-alias", "", "comma-separated model IDs that resolve to the configured model (explicit substitution)")
	fs.StringVar(&r.provider, "cluster-provider", "", "cluster provider (only kind is supported)")
	fs.StringVar(&r.nodeImage, "node-image", "", "pinned kind node image, which fixes the Kubernetes version")
	fs.StringVar(&r.namespace, "namespace", "", "namespace for CloudBurrow-managed workloads")
	fs.StringVar(&r.kubeconfig, "kubeconfig", "", "explicit kubeconfig path (never the developer default)")
	fs.StringVar(&r.mode, "mode", "", "state mode: ephemeral or persistent")
	fs.StringVar(&r.stateDir, "state-dir", "", "host directory for the generated kubeconfig and other artifacts")
	fs.StringVar(&r.hooksDir, "hooks-dir", "", "directory of ready.d and shutdown.d hook scripts (default .cloudburrow/hooks)")
	fs.StringVar(&r.seedFile, "seed-file", "", "seed document (the /admin/seed body) applied when up starts")
	fs.DurationVar(&r.hookTimeout, "hook-timeout", 0, "time limit for each hook script (default 5m)")
	fs.StringVar(&r.hookEnv, "hook-env", "", "comma-separated variables of this environment passed to hooks beyond PATH, HOME, LANG, TMPDIR and the like")
	fs.StringVar(&r.services, "services", "", servicesUsage())
	fs.DurationVar(&r.shutdownTimeout, "shutdown-timeout", 0, "bounded time to drain on shutdown")
	fs.DurationVar(&r.readyTimeout, "ready-timeout", 0, "bounded time to wait for cluster components to become ready")
	fs.DurationVar(&r.arCleanup, "artifact-registry-cleanup-interval", 0, "how often Artifact Registry's cleanup policies run (default 24h, about daily as Google's)")
	fs.StringVar(&r.logLevel, "log-level", "", "log level: trace, debug, info, warn, error")
	fs.StringVar(&r.iamEnforcement, "iam-enforcement", "", "IAM enforcement: off (policies are stored, never checked) or on (mapped API methods check the caller's permissions, as on Google) (default off)")
	fs.BoolVar(&r.acceptMSSQLEULA, "accept-mssql-eula", false, "accept Microsoft's End-User Licensing Agreement for SQL Server ("+MSSQLEULAURL+") yourself, for the Cloud SQL for SQL Server instances this instance creates: their servers run Microsoft's SQL Server image, which starts only once it is accepted; who accepted and when is recorded on each instance (also CLOUDBURROW_ACCEPT_MSSQL_EULA=Y)")
	fs.DurationVar(&r.adbKeyCheck, "alloydb-key-check-interval", 0, "how often AlloyDB clusters' customer-managed keys are checked (default 5m, about as often as Google's); shorter only for tests")
	fs.IntVar(&r.adbVolumeMiB, "alloydb-volume-initial-mib", 0, "the first size, in MiB, of the encrypted volume of an AlloyDB server whose cluster has a customer-managed key; it grows on its own as it fills (default 10240); smaller only for tests")
	fs.BoolVar(&r.acceptTimesFM, "accept-timesfm-noncommercial-terms", false, "accept the TimesFM Non-Commercial License v1.0 ("+TimesFMTermsURL+") yourself, "+
		"which forbids production and commercial use: the instance then downloads google/timesfm-3.0-pytorch at its pinned revision and hashes "+
		"and serves BigQuery's AI.FORECAST and AI.DETECT_ANOMALIES with model => 'TimesFM 3.0' and multivariate AI.FORECAST; who accepted "+
		"and when is recorded (also CLOUDBURROW_ACCEPT_TIMESFM_NONCOMMERCIAL_TERMS=Y)")
	fs.BoolVar(&r.acceptTabFM, "accept-tabfm-noncommercial-terms", false, "accept the TabFM Non-Commercial License v1.0 ("+TabFMTermsURL+") yourself, "+
		"which forbids production and commercial use: the instance then downloads google/tabfm-1.1.0-pytorch (CLOUDBURROW_TABFM_VERSION=1.0.0: "+
		"-1.0.0-pytorch) at its pinned revision and hashes and serves BigQuery's AI.EVALUATE TabFM form; who accepted and when is recorded "+
		"(also CLOUDBURROW_ACCEPT_TABFM_NONCOMMERCIAL_TERMS=Y)")
	fs.StringVar(&r.tabfmVersion, "tabfm-version", "", "the TabFM checkpoint BigQuery's AI.EVALUATE TabFM form runs on once its licence is accepted: 1.1.0 (default) or 1.0.0 (also CLOUDBURROW_TABFM_VERSION)")
	fs.BoolVar(&r.acceptOmniTerms, "accept-alloydb-omni-terms", false, "accept Google's AlloyDB Omni licence terms ("+OmniTermsURL+") yourself, for the AlloyDB clusters this instance creates: their instances then run Google's AlloyDB Omni image instead of PostgreSQL; who accepted and when is recorded with each cluster (also CLOUDBURROW_ACCEPT_ALLOYDB_OMNI_TERMS=Y)")
	fs.BoolVar(&r.acceptOracle, "accept-oracle-instant-client-terms", false, "accept Oracle's licence terms for Oracle Instant Client ("+OracleInstantClientTermsURL+") yourself, for the AlloyDB clusters this instance creates: their PostgreSQL servers then run an image that downloads Instant Client and builds oracle_fdw 1.2 with it; who accepted and when is recorded with each cluster (also CLOUDBURROW_ACCEPT_ORACLE_INSTANT_CLIENT_TERMS=Y)")
	fs.BoolVar(&r.cbHostSteps, "cloudbuild-host-steps", false, "let Cloud Build run steps other than docker build, docker push and pack, for builds submitted from this machine's loopback only; each runs as a container with the host's Docker socket, which gives it control of the host (unsafe)")
	fs.BoolVar(&r.localImagePulls, "local-image-pulls", false, "pull every image the kind nodes need from the instance's image mirror (the offline cache) alone, never from a registry outside this machine: a pull of an image the cache lacks fails at once and is logged UNPREFETCHED (implied by up --offline; also CLOUDBURROW_LOCAL_IMAGE_PULLS=true)")
	fs.BoolVar(&r.allowUnconfined, "allow-unconfined-containers", false, "let the Dataproc DOCKER optional component run each node's Docker daemon with seccomp, AppArmor and the /proc and /sys masks unconfined, which weakens the isolation between those containers and this machine (unsafe; also CLOUDBURROW_ALLOW_UNCONFINED_CONTAINERS=true)")
	fs.StringVar(&r.appEngineURL, "appengine-url", "", "base URL of a local HTTP server standing in for the App Engine app, such as http://localhost:8080: Cloud Tasks and Cloud Scheduler deliver App Engine targets there (default: none, and every App Engine attempt fails 404)")
	fs.IntVar(&r.emulatorHeapMiB, "emulator-heap-mib", 0, fmt.Sprintf("maximum Java heap, in MiB, of the Pub/Sub, Firestore and Datastore emulators, which also sizes their containers' memory limit; 0 = unbounded (default %d)", DefaultEmulatorHeapMiB))
	fs.IntVar(&r.bigQueryHeapMiB, "bigquery-heap-mib", 0, fmt.Sprintf("GOMEMLIMIT, in MiB, of the BigQuery emulator, which also sizes its container's memory request; a soft limit, past which it collects more often; 0 = none (default %d)", DefaultBigQueryHeapMiB))
	fs.Var(&r.corsOrigins, "cors-allow-origin", "web origin (scheme://host[:port]) whose browser requests Cloud Storage and every other listener answer, beyond loopback ones; repeatable or comma-separated (default: loopback origins only)")

	return fs, r
}

// configFilePath resolves which file to read and whether it was requested
// explicitly. An explicitly requested file that is missing is an error; the
// conventional ./cloudburrow.json is silently skipped when absent.
func configFilePath(opts Options, raw *rawFlags, set map[string]bool) (path string, explicit bool) {
	if set["config"] && raw.configPath != "" {
		return raw.configPath, true
	}
	if v := opts.getenv(EnvPrefix + "CONFIG"); v != "" {
		return v, true
	}
	candidate := filepath.Join(opts.WorkDir, DefaultFileName)
	if _, err := os.Stat(candidate); err == nil {
		return candidate, false
	}
	return "", false
}

// readFile reads the configuration file. A conventional file that has gone
// missing yields nil data and no error.
func readFile(path string, explicit bool) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) && !explicit {
			return nil, nil
		}
		return nil, fmt.Errorf("read config file %s: %w", path, err)
	}
	return data, nil
}

// resolvePortBase returns the port base: the --port-base flag, then
// CLOUDBURROW_PORT_BASE, then the file's portBase, then 0.
func resolvePortBase(data []byte, getenv func(string) string, raw *rawFlags, set map[string]bool) (int, error) {
	if set["port-base"] {
		return raw.portBase, nil
	}
	if v := getenv(EnvPrefix + "PORT_BASE"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return 0, fmt.Errorf("%sPORT_BASE: must be an integer (got %q)", EnvPrefix, v)
		}
		return n, nil
	}
	if data != nil {
		// Lenient: only portBase is wanted here. A malformed file is
		// reported by applyFile's strict decode.
		var f struct {
			PortBase int `json:"portBase"`
		}
		_ = json.Unmarshal(data, &f)
		return f.PortBase, nil
	}
	return 0, nil
}

// applyFile decodes the file's data onto cfg and returns the top-level keys
// it set, refusing exposure a discovered file may not set.
func applyFile(cfg *Config, path string, explicit bool, data []byte) (map[string]json.RawMessage, error) {
	// Decode onto the defaults so that absent keys keep their default value
	// rather than becoming zero.
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(cfg); err != nil {
		return nil, fmt.Errorf("parse config file %s: %w", path, err)
	}
	keys := map[string]json.RawMessage{}
	if err := json.Unmarshal(data, &keys); err != nil {
		return nil, fmt.Errorf("parse config file %s: %w", path, err)
	}
	if err := refuseFileExposure(cfg, path, explicit, keys); err != nil {
		return nil, err
	}
	return keys, nil
}

// refuseFileExposure keeps the decision to expose the emulator to the
// network with the developer (#598). A cloned repository's cloudburrow.json
// is read by `up` without being named, so were it able to set allowRemote
// and a non-loopback bindAddress, running `up` in that checkout would put an
// unauthenticated emulator on the LAN on the developer's behalf. So no file
// confirms allowRemote, and a discovered file cannot name a non-loopback
// address at all; a file the developer named with --config may, but
// Validate still wants --allow-remote or CLOUDBURROW_ALLOW_REMOTE for it.
func refuseFileExposure(cfg *Config, path string, explicit bool, keys map[string]json.RawMessage) error {
	if _, ok := keys["allowRemote"]; ok && cfg.AllowRemote {
		return fmt.Errorf("config file %s sets allowRemote, which a file cannot do: exposing the emulator "+
			"to the network is confirmed only by --allow-remote or %sALLOW_REMOTE=true; remove the key", path, EnvPrefix)
	}
	if !explicit && len(cfg.Storage.CORSAllowOrigins) > 0 {
		return fmt.Errorf("config file %s, found in the working directory, sets storage.corsAllowOrigins; "+
			"a discovered file cannot let other web sites call the emulator (#677): pass --cors-allow-origin "+
			"(or %sCORS_ALLOW_ORIGIN, or name the file with --config), and remove the key", path, EnvPrefix)
	}
	if !explicit && cfg.AlloyDB.AcceptOmniTerms {
		return fmt.Errorf("config file %s, found in the working directory, sets alloydb.acceptOmniTerms; "+
			"a discovered file cannot accept Google's AlloyDB Omni licence terms (%s) on your behalf (#2207): pass "+
			"--accept-alloydb-omni-terms (or %sACCEPT_ALLOYDB_OMNI_TERMS=Y, or name the file with --config), and remove the key", path, OmniTermsURL, EnvPrefix)
	}
	if !explicit && cfg.AlloyDB.AcceptOracleInstantClientTerms {
		return fmt.Errorf("config file %s, found in the working directory, sets alloydb.acceptOracleInstantClientTerms; "+
			"a discovered file cannot accept Oracle's licence terms for Oracle Instant Client (%s) on your behalf (#2316): pass "+
			"--accept-oracle-instant-client-terms (or %sACCEPT_ORACLE_INSTANT_CLIENT_TERMS=Y, or name the file with --config), and remove the key", path, OracleInstantClientTermsURL, EnvPrefix)
	}
	if !explicit && cfg.CloudBuildHostSteps {
		return fmt.Errorf("config file %s, found in the working directory, sets cloudbuildHostSteps; "+
			"a discovered file cannot let builds run containers with the host's Docker socket (#1382): pass "+
			"--cloudbuild-host-steps (or %sCLOUDBUILD_HOST_STEPS=true, or name the file with --config), and remove the key", path, EnvPrefix)
	}
	if !explicit && cfg.AllowUnconfinedContainers {
		return fmt.Errorf("config file %s, found in the working directory, sets allowUnconfinedContainers; "+
			"a discovered file cannot let containers run with seccomp, AppArmor and the /proc and /sys masks unconfined (#2162): pass "+
			"--allow-unconfined-containers (or %sALLOW_UNCONFINED_CONTAINERS=true, or name the file with --config), and remove the key", path, EnvPrefix)
	}
	if !explicit && cfg.Compute != "" {
		return fmt.Errorf("config file %s, found in the working directory, sets compute; "+
			"a discovered file cannot send the instance's Docker, and the reverse forwards to this machine's endpoints, "+
			"to another host (#2209): pass --compute (or %sCOMPUTE, or name the file with --config), and remove the key", path, EnvPrefix)
	}
	if _, ok := keys["bindAddress"]; ok && !explicit {
		if ip := net.ParseIP(cfg.BindAddress); ip != nil && !ip.IsLoopback() {
			return fmt.Errorf("config file %s, found in the working directory, sets bindAddress %q, a non-loopback address; "+
				"a discovered file cannot choose one: pass --bind-address with --allow-remote "+
				"(or %sBIND_ADDRESS with %sALLOW_REMOTE=true), and remove the key", path, cfg.BindAddress, EnvPrefix, EnvPrefix)
		}
	}
	return nil
}

func applyEnv(cfg *Config, getenv func(string) string) error {
	str := func(key string, dst *string) {
		if v := getenv(EnvPrefix + key); v != "" {
			*dst = v
		}
	}
	intVar := func(key string, dst *int) error {
		v := getenv(EnvPrefix + key)
		if v == "" {
			return nil
		}
		n, err := strconv.Atoi(v)
		if err != nil {
			return fmt.Errorf("%s%s: must be an integer (got %q)", EnvPrefix, key, v)
		}
		*dst = n
		return nil
	}

	str("NAME", &cfg.Name)
	str("PROJECT", &cfg.Project)
	str("BIND_ADDRESS", &cfg.BindAddress)
	str("CLOUDSQL_CONNECTOR", &cfg.CloudSQLConnector)
	str("ALLOYDB_CONNECTOR", &cfg.AlloyDBConnector)
	str("PORT_RANGE", &cfg.PortRange)
	str("COMPUTE", &cfg.Compute)

	if v := getenv(EnvPrefix + "ALLOW_REMOTE"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("%sALLOW_REMOTE: must be a boolean (got %q)", EnvPrefix, v)
		}
		cfg.AllowRemote = b
	}

	for _, p := range []struct {
		key string
		dst *int
	}{
		{"PORT_CONTROL", &cfg.Endpoints.Control},
		{"PORT_STORAGE", &cfg.Endpoints.Storage},
		{"PORT_PUBSUB", &cfg.Endpoints.PubSub},
		{"PORT_TASKS", &cfg.Endpoints.Tasks},
		{"PORT_RUN", &cfg.Endpoints.Run},
		{"PORT_SECRETS", &cfg.Endpoints.Secrets},
		{"PORT_KMS", &cfg.Endpoints.KMS},
		{"PORT_RESOURCEMANAGER", &cfg.Endpoints.ResourceManager},
		{"PORT_SCHEDULER", &cfg.Endpoints.Scheduler},
		{"PORT_LOGGING", &cfg.Endpoints.Logging},
		{"PORT_SQLADMIN", &cfg.Endpoints.SQLAdmin},
		{"PORT_BACKUPDR", &cfg.Endpoints.BackupDR},
		{"PORT_PRIVATECA", &cfg.Endpoints.PrivateCA},
		{"PORT_GKE", &cfg.Endpoints.GKE},
		{"PORT_ANALYTICSHUB", &cfg.Endpoints.AnalyticsHub},
		{"PORT_DATALINEAGE", &cfg.Endpoints.DataLineage},
		{"PORT_MONITORING", &cfg.Endpoints.Monitoring},
		{"PORT_TRACE", &cfg.Endpoints.Trace},
		{"PORT_COMPUTE", &cfg.Endpoints.Compute},
		{"PORT_STORAGEBATCHOPERATIONS", &cfg.Endpoints.StorageBatchOperations},
		{"PORT_STORAGEINSIGHTS", &cfg.Endpoints.StorageInsights},
		{"PORT_STORAGETRANSFER", &cfg.Endpoints.StorageTransfer},
		{"PORT_DATATRANSFER", &cfg.Endpoints.DataTransfer},
		{"PORT_FIREBASERULES", &cfg.Endpoints.FirebaseRules},
		{"PORT_WORKFLOWS", &cfg.Endpoints.Workflows},
		{"PORT_PARAMETERMANAGER", &cfg.Endpoints.ParameterManager},
		{"PORT_CLOUDDNS", &cfg.Endpoints.CloudDNS},
		{"PORT_SERVICEDIRECTORY", &cfg.Endpoints.ServiceDirectory},
		{"PORT_DATAFORM", &cfg.Endpoints.Dataform},
		{"PORT_DATAPROC", &cfg.Endpoints.Dataproc},
		{"PORT_APPHUB", &cfg.Endpoints.AppHub},
		{"PORT_ALLOYDB", &cfg.Endpoints.AlloyDB},
		{"PORT_FILESTORE", &cfg.Endpoints.Filestore},
		{"PORT_DATAFLOW", &cfg.Endpoints.Dataflow},
		{"PORT_DATAMIGRATION", &cfg.Endpoints.DataMigration},
		{"PORT_DATASTREAM", &cfg.Endpoints.Datastream},
		{"PORT_WORKSTATIONS", &cfg.Endpoints.Workstations},
		{"PORT_MANAGEDKAFKA", &cfg.Endpoints.ManagedKafka},
		{"PORT_MANAGEDKAFKA_BROKER", &cfg.Endpoints.ManagedKafkaBroker},
		{"PORT_MANAGEDKAFKA_MTLS", &cfg.Endpoints.ManagedKafkaMTLS},
		{"PORT_ONNX", &cfg.Endpoints.ONNX},
		{"PORT_TFCONVERT", &cfg.Endpoints.TFConvert},
		{"PORT_SPARK", &cfg.Endpoints.Spark},
		{"PORT_FIRESTORE", &cfg.Endpoints.Firestore},
		{"PORT_DATASTORE", &cfg.Endpoints.Datastore},
		{"PORT_BIGTABLE", &cfg.Endpoints.Bigtable},
		{"PORT_SPANNER", &cfg.Endpoints.Spanner},
		{"PORT_SPANNER_REST", &cfg.Endpoints.SpannerREST},
		{"PORT_FIRESTORE_MONGODB", &cfg.Endpoints.FirestoreMongoDB},
		{"PORT_BIGQUERY", &cfg.Endpoints.BigQuery},
		{"PORT_BIGQUERY_STORAGE", &cfg.Endpoints.BigQueryStorage},
		{"PORT_MEMORYSTORE", &cfg.Endpoints.Memorystore},
		{"PORT_MEMORYSTORE_ADMIN", &cfg.Endpoints.MemorystoreAdmin},
		{"PORT_SERVICEUSAGE", &cfg.Endpoints.ServiceUsage},
		{"PORT_APIKEYS", &cfg.Endpoints.APIKeys},
		{"PORT_CLOUDSQL_MYSQL", &cfg.Endpoints.CloudSQLMySQL},
		{"PORT_CLOUDSQL", &cfg.Endpoints.CloudSQL},
		{"PORT_INGRESS", &cfg.Endpoints.Ingress},
		{"PORT_METADATA", &cfg.Endpoints.Metadata},
		{"PORT_CONSOLE", &cfg.Endpoints.Console},
	} {
		if err := intVar(p.key, p.dst); err != nil {
			return err
		}
	}

	if v := getenv(EnvPrefix + "MODE"); v != "" {
		cfg.Mode = Mode(v)
	}
	if v := getenv(EnvPrefix + "STORAGE_BACKEND"); v != "" {
		cfg.Storage.Backend = v // refused by Validate (#519)
	}
	str("CLUSTER_PROVIDER", &cfg.Cluster.Provider)
	str("NODE_IMAGE", &cfg.Cluster.NodeImage)
	str("NAMESPACE", &cfg.Cluster.Namespace)
	str("KUBECONFIG_PATH", &cfg.Cluster.Kubeconfig)
	str("STATE_DIR", &cfg.StateDir)
	str("HOOKS_DIR", &cfg.HooksDir)
	str("SEED_FILE", &cfg.SeedFile)
	if v := getenv(EnvPrefix + "HOOK_ENV"); v != "" {
		cfg.HookEnv = splitList(v)
	}
	if v := getenv(EnvPrefix + "HOOK_TIMEOUT"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return fmt.Errorf("%sHOOK_TIMEOUT: must be a duration such as 2m (got %q)", EnvPrefix, v)
		}
		cfg.HookTimeout = Duration(d)
	}

	if v := getenv(EnvPrefix + "SERVICES"); v != "" {
		cfg.Services = parseServices(v)
	}

	if v := getenv(EnvPrefix + "SHUTDOWN_TIMEOUT"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return fmt.Errorf("%sSHUTDOWN_TIMEOUT: must be a duration such as 15s (got %q)", EnvPrefix, v)
		}
		cfg.ShutdownTimeout = Duration(d)
	}

	if v := getenv(EnvPrefix + "READY_TIMEOUT"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return fmt.Errorf("%sREADY_TIMEOUT: must be a duration such as 5m (got %q)", EnvPrefix, v)
		}
		cfg.ReadyTimeout = Duration(d)
	}

	str("LOG_LEVEL", &cfg.LogLevel)
	str("IAM_ENFORCEMENT", &cfg.IAMEnforcement)
	str("APPENGINE_URL", &cfg.AppEngineURL)
	if v := getenv(EnvPrefix + "EMULATOR_HEAP_MIB"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return fmt.Errorf("%sEMULATOR_HEAP_MIB: must be an integer number of MiB, such as 512 (got %q)", EnvPrefix, v)
		}
		cfg.EmulatorHeapMiB = n
	}
	if v := getenv(EnvPrefix + "BIGQUERY_HEAP_MIB"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return fmt.Errorf("%sBIGQUERY_HEAP_MIB: must be an integer number of MiB, such as 512 (got %q)", EnvPrefix, v)
		}
		cfg.BigQueryHeapMiB = n
	}
	if v := getenv(EnvPrefix + "ARTIFACT_REGISTRY_CLEANUP_INTERVAL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < 0 {
			return fmt.Errorf("%sARTIFACT_REGISTRY_CLEANUP_INTERVAL: must be a duration such as 24h (got %q)", EnvPrefix, v)
		}
		cfg.ArtifactRegistryCleanupInterval = Duration(d)
	}
	if v := getenv(EnvPrefix + "ALLOYDB_KEY_CHECK_INTERVAL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < 0 {
			return fmt.Errorf("%sALLOYDB_KEY_CHECK_INTERVAL: must be a duration such as 5m (got %q)", EnvPrefix, v)
		}
		cfg.AlloyDB.KeyCheckInterval = Duration(d)
	}
	if v := getenv(EnvPrefix + "ALLOYDB_VOLUME_INITIAL_MIB"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return fmt.Errorf("%sALLOYDB_VOLUME_INITIAL_MIB: must be a number of MiB such as 10240 (got %q)", EnvPrefix, v)
		}
		cfg.AlloyDB.VolumeInitialMiB = n
	}
	// Microsoft's licence (#1916): exactly Y, as the image's own
	// ACCEPT_EULA=Y, so nothing vaguer reads as an acceptance.
	if v := getenv(EnvPrefix + "ACCEPT_MSSQL_EULA"); v != "" {
		if v != "Y" {
			return fmt.Errorf("%sACCEPT_MSSQL_EULA: must be Y, which accepts Microsoft's SQL Server licence (%s) (got %q)", EnvPrefix, MSSQLEULAURL, v)
		}
		cfg.AcceptMSSQLEULA, cfg.Source.MSSQLEULA = true, "env"
	}
	// BigQuery's non-commercial models (#2295): exactly Y, as Microsoft's.
	for _, m := range []struct {
		name, licence, url string
		accept             *bool
		source             *string
	}{
		{"TIMESFM", "the TimesFM Non-Commercial License v1.0", TimesFMTermsURL, &cfg.AcceptTimesFMTerms, &cfg.Source.TimesFMTerms},
		{"TABFM", "the TabFM Non-Commercial License v1.0", TabFMTermsURL, &cfg.AcceptTabFMTerms, &cfg.Source.TabFMTerms},
	} {
		if v := getenv(EnvPrefix + "ACCEPT_" + m.name + "_NONCOMMERCIAL_TERMS"); v != "" {
			if v != "Y" {
				return fmt.Errorf("%sACCEPT_%s_NONCOMMERCIAL_TERMS: must be Y, which accepts %s (%s), which forbids production and commercial use (got %q)",
					EnvPrefix, m.name, m.licence, m.url, v)
			}
			*m.accept, *m.source = true, "env"
		}
	}
	if v := getenv(EnvPrefix + "TABFM_VERSION"); v != "" {
		if v != "1.0.0" && v != "1.1.0" {
			return fmt.Errorf("%sTABFM_VERSION: must be 1.0.0 or 1.1.0, the TabFM checkpoints published (got %q)", EnvPrefix, v)
		}
		cfg.TabFMVersion = v
	}
	// Google's AlloyDB Omni terms (#2207): exactly Y, as Microsoft's.
	if v := getenv(EnvPrefix + "ACCEPT_ALLOYDB_OMNI_TERMS"); v != "" {
		if v != "Y" {
			return fmt.Errorf("%sACCEPT_ALLOYDB_OMNI_TERMS: must be Y, which accepts Google's AlloyDB Omni licence terms (%s) (got %q)", EnvPrefix, OmniTermsURL, v)
		}
		cfg.AlloyDB.AcceptOmniTerms, cfg.Source.OmniTerms = true, "env"
	}
	// Oracle's Instant Client terms (#2316): exactly Y, as Google's.
	if v := getenv(EnvPrefix + "ACCEPT_ORACLE_INSTANT_CLIENT_TERMS"); v != "" {
		if v != "Y" {
			return fmt.Errorf("%sACCEPT_ORACLE_INSTANT_CLIENT_TERMS: must be Y, which accepts Oracle's licence terms for Oracle Instant Client (%s) (got %q)", EnvPrefix, OracleInstantClientTermsURL, v)
		}
		cfg.AlloyDB.AcceptOracleInstantClientTerms, cfg.Source.OracleTerms = true, "env"
	}
	if v := getenv(EnvPrefix + "CLOUDBUILD_HOST_STEPS"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("%sCLOUDBUILD_HOST_STEPS: must be a boolean (got %q)", EnvPrefix, v)
		}
		cfg.CloudBuildHostSteps = b
	}
	if v := getenv(EnvPrefix + "ALLOW_UNCONFINED_CONTAINERS"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("%sALLOW_UNCONFINED_CONTAINERS: must be a boolean (got %q)", EnvPrefix, v)
		}
		cfg.AllowUnconfinedContainers = b
	}
	if v := getenv(EnvPrefix + "LOCAL_IMAGE_PULLS"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("%sLOCAL_IMAGE_PULLS: must be a boolean (got %q)", EnvPrefix, v)
		}
		cfg.LocalImagePulls = b
	}
	if v := getenv(EnvPrefix + "CORS_ALLOW_ORIGIN"); v != "" {
		cfg.Storage.CORSAllowOrigins = splitList(v)
	}
	return nil
}

func applyFlags(cfg *Config, raw *rawFlags, set map[string]bool) {
	if set["name"] {
		cfg.Name = raw.name
	}
	if set["project"] {
		cfg.Project = raw.project
	}
	if set["bind-address"] {
		cfg.BindAddress = raw.bindAddress
	}
	if set["allow-remote"] {
		cfg.AllowRemote = raw.allowRemote
	}
	if set["cloudsql-connector"] {
		cfg.CloudSQLConnector = raw.cloudsqlConn
	}
	if set["alloydb-connector"] {
		cfg.AlloyDBConnector = raw.alloydbConn
	}
	if set["port-range"] {
		cfg.PortRange = raw.portRange
	}
	if set["compute"] {
		cfg.Compute = raw.computeTarget
	}
	for _, p := range []struct {
		name string
		src  int
		dst  *int
	}{
		{"port-control", raw.control, &cfg.Endpoints.Control},
		{"port-storage", raw.storage, &cfg.Endpoints.Storage},
		{"port-pubsub", raw.pubsub, &cfg.Endpoints.PubSub},
		{"port-tasks", raw.tasks, &cfg.Endpoints.Tasks},
		{"port-run", raw.run, &cfg.Endpoints.Run},
		{"port-secrets", raw.secrets, &cfg.Endpoints.Secrets},
		{"port-kms", raw.kms, &cfg.Endpoints.KMS},
		{"port-resourcemanager", raw.resourceManager, &cfg.Endpoints.ResourceManager},
		{"port-scheduler", raw.scheduler, &cfg.Endpoints.Scheduler},
		{"port-logging", raw.logging, &cfg.Endpoints.Logging},
		{"port-sqladmin", raw.sqladmin, &cfg.Endpoints.SQLAdmin},
		{"port-backupdr", raw.backupdr, &cfg.Endpoints.BackupDR},
		{"port-privateca", raw.privateca, &cfg.Endpoints.PrivateCA},
		{"port-gke", raw.gke, &cfg.Endpoints.GKE},
		{"port-analyticshub", raw.analyticsHub, &cfg.Endpoints.AnalyticsHub},
		{"port-datalineage", raw.dataLineage, &cfg.Endpoints.DataLineage},
		{"port-monitoring", raw.monitoring, &cfg.Endpoints.Monitoring},
		{"port-trace", raw.trace, &cfg.Endpoints.Trace},
		{"port-compute", raw.compute, &cfg.Endpoints.Compute},
		{"port-storagebatchoperations", raw.storageBatch, &cfg.Endpoints.StorageBatchOperations},
		{"port-storageinsights", raw.storageInsights, &cfg.Endpoints.StorageInsights},
		{"port-storagetransfer", raw.storageTransfer, &cfg.Endpoints.StorageTransfer},
		{"port-datatransfer", raw.dataTransfer, &cfg.Endpoints.DataTransfer},
		{"port-firebaserules", raw.firebaseRules, &cfg.Endpoints.FirebaseRules},
		{"port-workflows", raw.workflows, &cfg.Endpoints.Workflows},
		{"port-parametermanager", raw.parameterManager, &cfg.Endpoints.ParameterManager},
		{"port-clouddns", raw.cloudDNS, &cfg.Endpoints.CloudDNS},
		{"port-servicedirectory", raw.serviceDirectory, &cfg.Endpoints.ServiceDirectory},
		{"port-dataform", raw.dataform, &cfg.Endpoints.Dataform},
		{"port-dataproc", raw.dataproc, &cfg.Endpoints.Dataproc},
		{"port-apphub", raw.appHub, &cfg.Endpoints.AppHub},
		{"port-alloydb", raw.alloyDB, &cfg.Endpoints.AlloyDB},
		{"port-filestore", raw.filestore, &cfg.Endpoints.Filestore},
		{"port-dataflow", raw.dataflow, &cfg.Endpoints.Dataflow},
		{"port-datamigration", raw.dataMigration, &cfg.Endpoints.DataMigration},
		{"port-datastream", raw.datastream, &cfg.Endpoints.Datastream},
		{"port-workstations", raw.workstations, &cfg.Endpoints.Workstations},
		{"port-managedkafka", raw.managedKafka, &cfg.Endpoints.ManagedKafka},
		{"port-managedkafka-broker", raw.managedKafkaBkr, &cfg.Endpoints.ManagedKafkaBroker},
		{"port-managedkafka-mtls", raw.managedKafkaMTLS, &cfg.Endpoints.ManagedKafkaMTLS},
		{"port-onnx", raw.onnx, &cfg.Endpoints.ONNX},
		{"port-tfconvert", raw.tfconvert, &cfg.Endpoints.TFConvert},
		{"port-spark", raw.spark, &cfg.Endpoints.Spark},
		{"port-firestore", raw.firestore, &cfg.Endpoints.Firestore},
		{"port-datastore", raw.datastore, &cfg.Endpoints.Datastore},
		{"port-bigtable", raw.bigtable, &cfg.Endpoints.Bigtable},
		{"port-spanner", raw.spanner, &cfg.Endpoints.Spanner},
		{"port-spanner-rest", raw.spannerREST, &cfg.Endpoints.SpannerREST},
		{"port-firestore-mongodb", raw.firestoreMongoDB, &cfg.Endpoints.FirestoreMongoDB},
		{"port-bigquery", raw.bigquery, &cfg.Endpoints.BigQuery},
		{"port-bigquery-storage", raw.bigqueryStorage, &cfg.Endpoints.BigQueryStorage},
		{"port-memorystore", raw.memorystore, &cfg.Endpoints.Memorystore},
		{"port-memorystore-admin", raw.memorystoreAdmin, &cfg.Endpoints.MemorystoreAdmin},
		{"port-serviceusage", raw.serviceUsage, &cfg.Endpoints.ServiceUsage},
		{"port-apikeys", raw.apiKeys, &cfg.Endpoints.APIKeys},
		{"port-cloudsql-mysql", raw.cloudsqlMySQL, &cfg.Endpoints.CloudSQLMySQL},
		{"port-cloudsql", raw.cloudsql, &cfg.Endpoints.CloudSQL},
		{"port-ingress", raw.ingress, &cfg.Endpoints.Ingress},
		{"port-metadata", raw.metadata, &cfg.Endpoints.Metadata},
		{"port-console", raw.consolePort, &cfg.Endpoints.Console},
		{"port-localai", raw.localAIPort, &cfg.Endpoints.LocalAI},
	} {
		if set[p.name] {
			*p.dst = p.src
		}
	}
	if set["local-ai-model"] {
		cfg.LocalAI.ModelPath = raw.localAIModel
	}
	if set["local-ai-model-id"] {
		cfg.LocalAI.ModelID = raw.localAIModelID
	}
	if set["local-ai-image"] {
		cfg.LocalAI.Image = raw.localAIImage
	}
	if set["local-ai-embeddings"] {
		cfg.LocalAI.Embeddings = raw.localAIEmbed
	}
	if set["local-ai-accelerator"] {
		cfg.LocalAI.Accelerator = raw.localAIAccel
	}
	if set["model-garden-proxy"] {
		cfg.LocalAI.ModelGardenProxy = raw.modelGardenProxy
	}
	if set["local-ai-alias"] {
		cfg.LocalAI.Aliases = splitList(raw.localAIAliases)
	}
	if set["mode"] {
		cfg.Mode = Mode(raw.mode)
	}
	if set["cluster-provider"] {
		cfg.Cluster.Provider = raw.provider
	}
	if set["node-image"] {
		cfg.Cluster.NodeImage = raw.nodeImage
	}
	if set["namespace"] {
		cfg.Cluster.Namespace = raw.namespace
	}
	if set["kubeconfig"] {
		cfg.Cluster.Kubeconfig = raw.kubeconfig
	}
	if set["state-dir"] {
		cfg.StateDir = raw.stateDir
	}
	if set["hooks-dir"] {
		cfg.HooksDir = raw.hooksDir
	}
	if set["seed-file"] {
		cfg.SeedFile = raw.seedFile
	}
	if set["hook-timeout"] {
		cfg.HookTimeout = Duration(raw.hookTimeout)
	}
	if set["hook-env"] {
		cfg.HookEnv = splitList(raw.hookEnv)
	}
	if set["services"] {
		cfg.Services = parseServices(raw.services)
	}
	if set["shutdown-timeout"] {
		cfg.ShutdownTimeout = Duration(raw.shutdownTimeout)
	}
	if set["ready-timeout"] {
		cfg.ReadyTimeout = Duration(raw.readyTimeout)
	}
	if set["log-level"] {
		cfg.LogLevel = raw.logLevel
	}
	if set["iam-enforcement"] {
		cfg.IAMEnforcement = raw.iamEnforcement
	}
	if set["artifact-registry-cleanup-interval"] {
		cfg.ArtifactRegistryCleanupInterval = Duration(raw.arCleanup)
	}
	if set["cloudbuild-host-steps"] {
		cfg.CloudBuildHostSteps = raw.cbHostSteps
	}
	if set["local-image-pulls"] {
		cfg.LocalImagePulls = raw.localImagePulls
	}
	if set["allow-unconfined-containers"] {
		cfg.AllowUnconfinedContainers = raw.allowUnconfined
	}
	if set["alloydb-key-check-interval"] {
		cfg.AlloyDB.KeyCheckInterval = Duration(raw.adbKeyCheck)
	}
	if set["alloydb-volume-initial-mib"] {
		cfg.AlloyDB.VolumeInitialMiB = raw.adbVolumeMiB
	}
	if set["accept-alloydb-omni-terms"] {
		cfg.AlloyDB.AcceptOmniTerms = raw.acceptOmniTerms
		cfg.Source.OmniTerms = ""
		if raw.acceptOmniTerms {
			cfg.Source.OmniTerms = "flag"
		}
	}
	if set["tabfm-version"] {
		cfg.TabFMVersion = raw.tabfmVersion
	}
	if set["accept-timesfm-noncommercial-terms"] {
		cfg.AcceptTimesFMTerms, cfg.Source.TimesFMTerms = raw.acceptTimesFM, ""
		if raw.acceptTimesFM {
			cfg.Source.TimesFMTerms = "flag"
		}
	}
	if set["accept-tabfm-noncommercial-terms"] {
		cfg.AcceptTabFMTerms, cfg.Source.TabFMTerms = raw.acceptTabFM, ""
		if raw.acceptTabFM {
			cfg.Source.TabFMTerms = "flag"
		}
	}
	if set["accept-oracle-instant-client-terms"] {
		cfg.AlloyDB.AcceptOracleInstantClientTerms = raw.acceptOracle
		cfg.Source.OracleTerms = ""
		if raw.acceptOracle {
			cfg.Source.OracleTerms = "flag"
		}
	}
	if set["accept-mssql-eula"] {
		cfg.AcceptMSSQLEULA = raw.acceptMSSQLEULA
		cfg.Source.MSSQLEULA = ""
		if raw.acceptMSSQLEULA {
			cfg.Source.MSSQLEULA = "flag"
		}
	}
	if set["appengine-url"] {
		cfg.AppEngineURL = raw.appEngineURL
	}
	if set["emulator-heap-mib"] {
		cfg.EmulatorHeapMiB = raw.emulatorHeapMiB
	}
	if set["bigquery-heap-mib"] {
		cfg.BigQueryHeapMiB = raw.bigQueryHeapMiB
	}
	if set["cors-allow-origin"] {
		cfg.Storage.CORSAllowOrigins = append([]string(nil), raw.corsOrigins...)
	}
}

// parseServices splits a comma-separated list. Unknown names are preserved so
// that Validate can report them by name rather than silently dropping them.
func parseServices(v string) []Service {
	var out []Service
	for _, part := range strings.Split(v, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		out = append(out, Service(strings.ToLower(part)))
	}
	if out == nil {
		// An explicitly empty list is not the same as "unset"; keep it
		// non-nil so it does not silently fall back to "all services".
		return []Service{}
	}
	return out
}

// Usage writes the flag documentation for `cloudburrow up`.
func Usage(w io.Writer) {
	fs, _ := newFlagSet(w)
	fs.PrintDefaults()
}

// splitList splits a comma-separated flag value, dropping blanks.
func splitList(v string) []string {
	var out []string
	for _, part := range strings.Split(v, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

// servicesUsage names the default services and the opt-in ones, from the
// same lists EnabledServices uses, so the help cannot drift from them (#708).
func servicesUsage() string {
	names := func(ss []Service) string {
		out := make([]string, len(ss))
		for i, s := range ss {
			out[i] = string(s)
		}
		return strings.Join(out, ",")
	}
	return "comma-separated services to start (default " + names(AllServices()) +
		"; opt-in: " + names(OptionalServices()) + ")"
}
