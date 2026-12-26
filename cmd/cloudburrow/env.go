package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/firestoreadmin"
	"github.com/cloudburrow/cloudburrow/internal/metadata"
	"github.com/cloudburrow/cloudburrow/internal/netfwd"
	"github.com/cloudburrow/cloudburrow/internal/unserved"
)

// runEnv prints the environment that points Google tooling at this instance.
//
// It is a separate command rather than part of `up` because `up` runs in the
// foreground: its output cannot be evaluated by a shell. `eval "$(cloudburrow
// env)"` is the whole point.
func runEnv(_ context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("env", flag.ContinueOnError)
	fs.SetOutput(stderr)
	format := fs.String("format", "shell", "output format: shell, plain (the docker --env-file format), json, terraform, docker-compose "+
		"or kubernetes (a container's env: list of in-cluster addresses)")
	offline := fs.Bool("offline", false, "print the configured endpoints of an instance that is not running")

	// The remaining arguments are the ordinary configuration flags, so `env`
	// reports the endpoints of the instance the developer actually started.
	rest, err := splitEnvArgs(fs, args)
	if err != nil {
		return errUsage
	}
	cfg, err := config.Load(config.Options{Args: rest, Output: stderr})
	if err != nil {
		return err
	}

	// The in-cluster addresses of the CLI-hosted services are the ones a
	// running `up` published to the cluster; configuration cannot say
	// whether it did, or at what, so --offline is refused rather than
	// guessed at.
	if *format == "kubernetes" && *offline {
		return fmt.Errorf("--format kubernetes prints the in-cluster addresses the running instance published, " +
			"which configuration alone cannot know; start it with `cloudburrow up` and run this without --offline")
	}

	// Only a running instance's endpoints are printed unless --offline asks
	// for the configuration's. The configured ports are the defaults unless
	// something moved them, so for a name nobody started they are another
	// instance's: `eval "$(cloudburrow env --name typo)"` pointed clients at
	// whatever instance held 9000-9090, and a test that expected no endpoints
	// wrote to the developer's running one (#630). Checked before anything is
	// created, so a refused name leaves no state directory behind.
	info, live := running(cfg)
	if !live && !*offline {
		return fmt.Errorf("instance %q is not running, so it has no endpoints to print; "+
			"start it with `cloudburrow up --name %s`, or pass --offline to print the ports "+
			"it is configured to use", cfg.Name, cfg.Name)
	}
	cfg = servedConfig(cfg, info, live)

	if *format == "kubernetes" {
		writeKubernetesEnv(stdout, cfg.Name, kubernetesEnvVars(cfg, info, cfg.DefaultProject()))
		return nil
	}

	cfg, vars, err := exportedEnv(cfg, info, live)
	if err != nil {
		return err
	}
	// On stderr, so `eval "$(cloudburrow env)"` shows it instead of evaluating
	// it, and so a script reading stdout still gets only the variables.
	for _, w := range unexportableWarnings(cfg) {
		fmt.Fprintf(stderr, "cloudburrow env: %s\n", w)
	}
	if err := writeEnvFormat(stdout, *format, cfg, envOutputVars(*format, cfg, vars)); err != nil {
		fmt.Fprintf(stderr, "unknown format %q; use shell, json, plain, terraform, docker-compose or kubernetes\n", *format)
		return errUsage
	}
	return nil
}

// envOutputVars is what `env --format format` prints for vars. The
// local-only guard (#1977): in the formats a shell, a docker --env-file or
// the GitHub action applies, every gcloud override this instance does not
// serve is refused locally, appended after vars, so a gcloud command for any
// other API fails here instead of calling googleapis.com. Pod env stays
// without them (see gcloudRefusalVars). The console's Connect page takes its
// Refusals from this too, so it lists exactly what `env --format json` adds.
func envOutputVars(format string, cfg config.Config, vars []envVar) []envVar {
	if format == "shell" || format == "plain" || format == "json" {
		return append(slices.Clip(vars), gcloudRefusalVars(cfg, vars)...)
	}
	return vars
}

// servedConfig is cfg with the services a running instance serves. They are
// the ones it serves, not the ones these flags select: `env --name x` with no
// --services would otherwise export every default service, and those the
// instance never started would name another instance's default ports (#652).
//
// The running instance's settings replace the flags' too (#2335): its mode,
// bind address, IAM enforcement, --allow-unconfined-containers and whether
// it accepted the SQL Server licence, the AlloyDB Omni terms and Oracle
// Instant Client's (#2316). A runtime
// file written before they were recorded keeps the flags' values, apart
// from the IAM enforcement (#1879) and unconfined containers (#2162) it
// recorded on their own; an up older than #2162 could not allow unconfined
// containers, so the absent field's false is right for it too.
func servedConfig(cfg config.Config, info runtimeInfo, live bool) config.Config {
	if !live {
		return cfg
	}
	if len(info.Services) > 0 {
		cfg.Services = info.Services
	}
	if s := info.Settings; s != nil {
		if s.Mode != "" {
			cfg.Mode = s.Mode
		}
		if s.BindAddress != "" {
			cfg.BindAddress = s.BindAddress
		}
		if s.IAMEnforcement != "" {
			cfg.IAMEnforcement = s.IAMEnforcement
		}
		cfg.AllowUnconfinedContainers = s.AllowUnconfinedContainers
		cfg.AcceptMSSQLEULA = s.AcceptMSSQLEULA
		cfg.AlloyDB.AcceptOmniTerms = s.AcceptAlloyDBOmniTerms
		cfg.AcceptTimesFMTerms = s.AcceptTimesFMTerms
		cfg.AcceptTabFMTerms = s.AcceptTabFMTerms
		cfg.AlloyDB.AcceptOracleInstantClientTerms = s.AcceptOracleInstantClientTerms
		// #2454: the local AI endpoint the instance serves, whatever this
		// command's own --local-ai-* flags say.
		cfg.LocalAI.ModelPath = s.LocalAIModelPath
		cfg.LocalAI.Embeddings = s.LocalAIEmbeddings
		return cfg
	}
	if info.IAMEnforcement != "" {
		cfg.IAMEnforcement = info.IAMEnforcement
	}
	cfg.AllowUnconfinedContainers = info.AllowUnconfinedContainers
	return cfg
}

// exportedEnv is what `env` exports for an instance whose configuration is
// cfg: the credentials fixture, the ports a running `up` recorded (info, when
// live) in place of the configured ones, and the variables. It returns the
// configuration with those ports. The console's Connect page (#802) calls it
// too, so the page and the command cannot export different things.
func exportedEnv(cfg config.Config, info runtimeInfo, live bool) (config.Config, []envVar, error) {
	// The same project `up` uses, from the same function. `env` used to take a
	// --project of its own and otherwise fall back to the raw instance name, so
	// the two commands agreed only when nobody passed the flag and the name was a
	// valid project ID. --project is now a shared configuration flag, read by
	// both.
	proj := cfg.DefaultProject()

	// The connector address `up` recorded, unless --cloudsql-connector was
	// passed here too (#1571).
	cfg = withRecordedCloudSQLConnector(cfg)

	// A running instance knows the ports it actually bound, including any
	// that were OS-assigned, which configuration alone cannot. They are
	// applied before the fixture is written: its token_uri is the metadata
	// port, and `env` without the instance's --port-base rewrote it with the
	// default one (#1304: TestOfficialAuthLibraryUsesTheLocalFixture on an
	// instance at another port base).
	if live {
		cfg = withLivePorts(cfg, info.Endpoints)
	}
	creds, err := metadata.LoadOrCreate(cfg.InstanceDir(), proj, tokenURI(cfg))
	if err != nil {
		return cfg, nil, err
	}
	adcPath, err := creds.WriteADC(cfg.InstanceDir())
	if err != nil {
		return cfg, nil, err
	}

	vars := envVars(cfg, proj, adcPath)
	// gcloud sends a credential this instance issued (#3413): every API
	// here answers one without a credential with Google's 401. It is
	// gcloud-setup's authorized_user, refreshed at CLOUDSDK_AUTH_TOKEN_HOST
	// (this instance), not the service_account fixture: with a service
	// account loaded, gcloud 593.0.0's google-auth looks up its Regional
	// Access Boundary at iamcredentials.googleapis.com, which nothing
	// redirects or turns off (#2040, #2303).
	gcloudCred, err := creds.WriteGcloudCredential(cfg.InstanceDir())
	if err != nil {
		return cfg, nil, err
	}
	vars = append(vars, envVar{"CLOUDSDK_AUTH_CREDENTIAL_FILE_OVERRIDE", gcloudCred,
		"read by gcloud: the instance's own account, refreshed at this instance's token endpoint"})
	// bq, given gcloud's credential, ignores the BigQuery override and
	// would send it to bigquery.googleapis.com (#3441): its flags file
	// names this instance (bigqueryrc.go).
	rc, err := writeBigqueryRC(cfg, proj)
	if err != nil {
		return cfg, nil, err
	}
	vars = append(vars, envVar{"BIGQUERYRC", rc,
		"read by bq: --api and --project_id of this instance, so plain bq stays on this machine"})
	if live && info.DockerHost != "" {
		// Remote compute (#2209): the developer's docker and kind (a `kind
		// load`, a `docker ps`) reach the instance's Docker on the host
		// through the running up's connection, as CloudBurrow's own do.
		vars = append(vars, envVar{"DOCKER_HOST", info.DockerHost,
			"the instance's Docker on " + info.Compute + ", through the running up's SSH connection"})
	}
	return cfg, vars, nil
}

// gcloudOverridePrefix heads the variable gcloud reads each
// api_endpoint_overrides property from.
const gcloudOverridePrefix = "CLOUDSDK_API_ENDPOINT_OVERRIDES_"

// gcloudRefusalComment is the comment of every refusal gcloudRefusalVars
// returns.
const gcloudRefusalComment = "not served by this instance: refused locally, so gcloud never calls Google for it (#1977)"

// gcloudRefusalVars is, for every api_endpoint_overrides property of the
// pinned gcloud that vars does not already set, the override pointing it at
// this instance's refusal (internal/unserved, on the Resource Manager
// port), sorted by name. A property left unset sends that API's commands to
// googleapis.com (#1977: 168 of gcloud 586.0.0's 200 were).
//
// They are added only to `env`'s shell, plain and json output and to hook
// environments, where gcloud may run. Pod env (podenv) does not get them:
// the console terminal's pod reads its own overrides, and a container
// spec of 170 refusals is noise. The console's Connect page lists them
// apart (console.Connect.Refusals), and its formats, which name the
// variables a developer reads, say that `env` adds them.
func gcloudRefusalVars(cfg config.Config, vars []envVar) []envVar {
	set := map[string]bool{}
	for _, v := range vars {
		set[v.Name] = true
	}
	base := refusalBase(cfg)
	var out []envVar
	for _, p := range unserved.GcloudOverrides() {
		name := gcloudOverridePrefix + strings.ToUpper(p)
		if !set[name] {
			out = append(out, envVar{name, unserved.URL(base, p), gcloudRefusalComment})
		}
	}
	return out
}

// unexportableWarnings says, for each enabled emulator whose port `env`
// cannot know, which variable is left out and why.
func unexportableWarnings(cfg config.Config) []string {
	var out []string
	for _, s := range unexportableEmulators(cfg) {
		name := netfwd.EnvVarFor(string(s))
		if s == config.ServiceBigQuery {
			name = "CLOUDBURROW_BIGQUERY_ENDPOINT"
		}
		if s == config.ServiceMemorystore {
			name = "REDIS_PORT"
		}
		if s == config.ServiceCloudSQLMySQL {
			name = "MYSQL_PORT"
		}
		if s == config.ServiceCloudSQL {
			name = "PGPORT"
		}
		out = append(out, fmt.Sprintf("%s is enabled with an OS-assigned port, which only "+
			"`up` knows; %s is not exported, so its clients would reach real Google. "+
			"Set --port-%s to a fixed port.", s, name, s))
	}
	return out
}

// envFormats are the formats writeEnvFormat renders, in the order `env
// --help` names them. kubernetes is the other one, written from the
// in-cluster addresses by writeKubernetesEnv.
var envFormats = []string{"shell", "plain", "json", "terraform", "docker-compose"}

// errUnknownFormat is writeEnvFormat's answer to a format it does not render.
var errUnknownFormat = errors.New("unknown env format")

// writeEnvFormat writes vars, exported for cfg, in one of envFormats.
func writeEnvFormat(w io.Writer, format string, cfg config.Config, vars []envVar) error {
	switch format {
	case "shell":
		writeShell(w, vars)
	case "plain":
		writePlain(w, vars)
	case "json":
		writeEnvJSON(w, vars)
	case "terraform":
		writeTerraformEnv(w, cfg, vars)
	case "docker-compose":
		writeCompose(w, cfg, vars)
	default:
		return errUnknownFormat
	}
	return nil
}

// splitEnvArgs lets `env` take both its own flags and the shared
// configuration flags, in any order.
//
// The two sets are parsed by different flag sets — the shared one belongs to
// internal/config — so the arguments have to be separated first. Anything not
// recognised here is passed through, which keeps `env` accepting every flag
// `up` does without restating the list.
func splitEnvArgs(fs *flag.FlagSet, args []string) ([]string, error) {
	// true: the flag takes a value, so a bare `--format shell` consumes the
	// next argument too. false: a boolean, which never does; `--offline=false`
	// still parses, since the value is joined.
	own := map[string]bool{"format": true, "offline": false}

	var mine, rest []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		name, isFlag := strings.CutPrefix(a, "-")
		if !isFlag {
			rest = append(rest, a)
			continue
		}
		name = strings.TrimPrefix(name, "-")
		name, _, joined := strings.Cut(name, "=")
		takesValue, ok := own[name]
		if !ok {
			rest = append(rest, a)
			continue
		}
		mine = append(mine, a)
		if takesValue && !joined && i+1 < len(args) {
			i++
			mine = append(mine, args[i])
		}
	}
	if err := fs.Parse(mine); err != nil {
		return nil, err
	}
	return rest, nil
}

func tokenURI(cfg config.Config) string {
	return fmt.Sprintf("http://%s/token",
		net.JoinHostPort(cfg.BindAddress, fmt.Sprint(cfg.Endpoints.Metadata)))
}

// envVar is one exported variable and why it is there.
type envVar struct {
	Name    string
	Value   string
	Comment string
}

func envVars(cfg config.Config, project, adcPath string) []envVar {
	host := cfg.BindAddress
	addr := func(port int) string { return net.JoinHostPort(host, fmt.Sprint(port)) }

	vars := []envVar{
		{"GOOGLE_APPLICATION_CREDENTIALS", adcPath,
			"a locally generated fixture; it authorises nothing"},
		{"GOOGLE_CLOUD_PROJECT", project,
			"the project every local resource lives under"},
		{"GCE_METADATA_HOST", addr(cfg.Endpoints.Metadata),
			"points Google's metadata lookups at this instance, not 169.254.169.254"},
		// No Google name is resolved off the machine (#2038). gcloud reads
		// the metadata server at GCE_METADATA_ROOT, never GCE_METADATA_HOST
		// (gce_read.py), and its default is metadata.google.internal; every
		// gcloud request's User-Agent asks gce_cache whether it is on GCE
		// unless metrics/environment is set (metrics.py), whatever
		// core/check_gce_metadata says. Python's google-auth and Node's
		// gcp-metadata ping GCE_METADATA_IP (default 169.254.169.254).
		{"GCE_METADATA_ROOT", addr(cfg.Endpoints.Metadata),
			"read by gcloud and older libraries for the metadata server: this instance, so metadata.google.internal is never looked up"},
		{"GCE_METADATA_IP", addr(cfg.Endpoints.Metadata),
			"read by Python's google-auth and Node's gcp-metadata for their metadata ping: this instance, not 169.254.169.254"},
		{"CLOUDSDK_METRICS_ENVIRONMENT", "cloudburrow",
			"read by gcloud: names its environment, so it never probes metadata.google.internal to find out"},
		{"CLOUDSDK_CORE_CHECK_GCE_METADATA", "false",
			"read by gcloud: takes no account or project from a metadata server"},
		{"CLOUDSDK_CORE_DISABLE_USAGE_REPORTING", "true",
			"read by gcloud: sends no usage statistics to Google"},
		{"CLOUDSDK_COMPONENT_MANAGER_DISABLE_UPDATE_CHECK", "true",
			"read by gcloud: does not ask Google for component updates"},
		// The auth libraries' own Regional Access Boundary lookup (#1981),
		// at iamcredentials.googleapis.com/v1/.../allowedLocations, a URL
		// built from the constant googleapis.com that no endpoint setting
		// moves. Python's google-auth 2.63.0 and later look up only when
		// this variable is truthy (_regional_access_boundary_utils.py
		// is_regional_access_boundary_lookup_enabled); 2.55.0 to 2.62.2
		// look up for every service account in the default universe, the
		// fixture included, with no switch, so those versions need an
		// upgrade (docs/security.md). Exported as false so a truthy value
		// elsewhere in the developer's environment cannot turn it on.
		{"GOOGLE_SDK_EXPERIMENTAL_PYTHON_REGIONAL_ACCESS_BOUNDARY_LOOKUP_ENABLED", "false",
			"read by Python's google-auth 2.63.0 and later: no Regional Access Boundary lookup at Google's IAM Credentials host"},
		// The older switch: Go's cloud.google.com/go/auth looks up only when
		// it is "true" or "1" (internal/regionalaccessboundary IsEnabled),
		// as did Python's google-auth up to 2.54.0. Node's
		// google-auth-library and Java's have no lookup.
		{"GOOGLE_AUTH_TRUST_BOUNDARY_ENABLED", "false",
			"read by Go's cloud.google.com/go/auth (and Python's google-auth up to 2.54.0): no Regional Access Boundary lookup at Google"},
		{"CLOUDSDK_API_ENDPOINT_OVERRIDES_IAMCREDENTIALS", "http://" + addr(cfg.Endpoints.Metadata) + "/",
			"read by gcloud for --impersonate-service-account (docs/credentials.md)"},
		// gcloud refreshes a credential_file_override service account at
		// auth/token_host, never at the file's token_uri, and that defaults
		// to oauth2.googleapis.com; a user account refreshes there too, or at
		// auth/mtls_token_host under client certificates. Both name this
		// instance's token endpoint, as gcloud-setup's configuration does
		// (#1975), so no refresh leaves the machine.
		{"CLOUDSDK_AUTH_TOKEN_HOST", tokenURI(cfg),
			"read by gcloud: every credential refresh goes to this instance, not Google's token endpoint"},
		{"CLOUDSDK_AUTH_MTLS_TOKEN_HOST", tokenURI(cfg),
			"read by gcloud under client certificates: refreshes go to this instance"},
		{"CLOUDSDK_CORE_PROJECT", project,
			"gcloud's project"},
	}
	if h := gitCredentialHosts(cfg); h != "" {
		vars = append(vars, envVar{"CLOUDSDK_CORE_CREDENTIALED_HOSTED_REPO_DOMAINS", h,
			"read by gcloud's git credential helper: it answers for this instance's Secure Source Manager too (docs/credentials.md)"})
	}
	// Storage and Pub/Sub only when this instance serves them. They were
	// exported unconditionally, so for an instance without them the
	// variables named the default ports, which another instance may hold
	// (#652). A client of a service that is not emulated here gets no
	// variable and fails against Google with the fixture credentials, which
	// authorise nothing, rather than silently using someone else's data.
	if serviceEnabled(cfg, config.ServiceStorage) {
		vars = append(vars,
			envVar{"STORAGE_EMULATOR_HOST", "http://" + addr(cfg.Endpoints.Storage),
				"read by the official Cloud Storage clients"},
			// The gRPC API (#1321) is the same port, as h2c; the Go client's
			// NewGRPCClient reads this variable, bare host:port.
			envVar{"STORAGE_EMULATOR_HOST_GRPC", addr(cfg.Endpoints.Storage),
				"read by the Go client's gRPC transport (storage.NewGRPCClient)"},
			envVar{"CLOUDSDK_API_ENDPOINT_OVERRIDES_STORAGE", "http://" + addr(cfg.Endpoints.Storage) + "/storage/v1/",
				"gcloud storage"})
	}
	if serviceEnabled(cfg, config.ServicePubSub) {
		vars = append(vars,
			envVar{"PUBSUB_EMULATOR_HOST", addr(cfg.Endpoints.PubSub),
				"read by the official Pub/Sub clients"},
			envVar{"CLOUDSDK_API_ENDPOINT_OVERRIDES_PUBSUB", "http://" + addr(cfg.Endpoints.PubSub) + "/",
				"gcloud pubsub"})
	}

	// The opt-in emulators, for the services actually enabled. Without these,
	// `eval "$(cloudburrow env)"` left a Firestore or Spanner client pointed at
	// real Google for exactly the services the developer had asked to emulate.
	// The variable names and value shapes come from netfwd's table, the one `up`
	// prints its endpoints from, so the two cannot disagree.
	for _, s := range cfg.EnabledServices() {
		name := netfwd.EnvVarFor(string(s))
		port := cfg.Endpoints.OptionalPort(s)
		// An OS-assigned port (0) is known only to the running `up`, so it is
		// left out here and reported by unexportableEmulators instead. Exporting
		// an empty value would be the worst option: most clients read an empty
		// variable as unset and fall back to real Google.
		if name == "" || !s.IsOptional() || port == 0 {
			continue
		}
		vars = append(vars, envVar{name, netfwd.EnvValueFor(string(s), addr(port)),
			"read by the official " + string(s) + " clients"})
		// Firestore with MongoDB compatibility (#1703): the MongoDB wire
		// protocol of the Enterprise edition databases, a second port of
		// Firestore's front. MongoDB drivers take it in a connection
		// string, which the console's database page shows.
		if s == config.ServiceFirestore && cfg.Endpoints.FirestoreMongoDB != 0 {
			vars = append(vars, envVar{"CLOUDBURROW_FIRESTORE_MONGODB_ENDPOINT", addr(cfg.Endpoints.FirestoreMongoDB),
				"Firestore with MongoDB compatibility; read by no client library: put it in a mongodb:// connection string"})
			// It serves TLS only, as Google's does (#1738), with a
			// certificate of the instance's own CA: tlsCAFile.
			vars = append(vars, envVar{"CLOUDBURROW_FIRESTORE_MONGODB_CA_FILE", filepath.Join(cfg.InstanceDir(), firestoreadmin.MongoCAFile),
				"Firestore with MongoDB compatibility's CA certificate; put it in the connection string as tlsCAFile"})
		}
		// Spanner's client libraries export built-in metrics to Cloud
		// Monitoring (monitoring.googleapis.com), whatever endpoint they
		// dial, unless this is "true": read by the Go (spanner v1.96.1
		// client.go), Java (SpannerOptions, 6.128.0), Python (spanner_v1
		// client.py, 3.71.0) and Node (index.js configureMetrics_, 9.1.1)
		// clients. SPANNER_EMULATOR_HOST also stops them, but only in a
		// client that reads it; one given an endpoint of its own does not.
		if s == config.ServiceSpanner {
			vars = append(vars, envVar{"SPANNER_DISABLE_BUILTIN_METRICS", "true",
				"read by the official Spanner clients: keeps their built-in metrics from exporting to Google's Cloud Monitoring"})
		}
		// Spanner's REST API, a second port of the same emulator (#1331):
		// the Terraform provider's instance and database admin calls use
		// it, as spanner_custom_endpoint. The client libraries do not.
		if s == config.ServiceSpanner && cfg.Endpoints.SpannerREST != 0 {
			vars = append(vars, envVar{"CLOUDBURROW_SPANNER_REST_ENDPOINT", "http://" + addr(cfg.Endpoints.SpannerREST),
				"Spanner's REST API; read by no client library: the Terraform provider's spanner_custom_endpoint"})
		}
	}

	// Cloud Tasks and Secret Manager have no emulator variable in any official
	// client either. These are for code that builds its own channel: every
	// language's client needs an explicit endpoint and a plaintext transport
	// for them (docs/credentials.md shows how, per language).
	for _, e := range []struct {
		s    config.Service
		port int
	}{
		{config.ServiceTasks, cfg.Endpoints.Tasks},
		{config.ServiceSecrets, cfg.Endpoints.Secrets},
		{config.ServiceKMS, cfg.Endpoints.KMS},
		{config.ServiceScheduler, cfg.Endpoints.Scheduler},
		{config.ServiceLogging, cfg.Endpoints.Logging},
		// Cloud Run v2 (#707): the adapter's gRPC and JSON port, so code that
		// deploys or lists services need not hard-code it.
		{config.ServiceRun, cfg.Endpoints.Run},
	} {
		if serviceEnabled(cfg, e.s) && e.port != 0 {
			vars = append(vars, envVar{cliEndpointVar(string(e.s)), addr(e.port),
				"gRPC, plaintext; read by no client library: give it to a channel in code"})
		}
	}
	// The Memorystore admin API (#1302), not the RESP port: named here, not
	// by cliEndpointVar, whose "memorystore" pods would read as the RESP
	// address.
	if serviceEnabled(cfg, config.ServiceMemorystore) && cfg.Endpoints.MemorystoreAdmin > 0 {
		vars = append(vars, envVar{"CLOUDBURROW_MEMORYSTORE_ENDPOINT", addr(cfg.Endpoints.MemorystoreAdmin),
			"Memorystore admin API (google.cloud.redis.v1), gRPC plaintext and JSON; read by no client library"})
	}
	// gcloud kms (#426), gcloud secrets and gcloud tasks (#590, #591), gcloud
	// scheduler and gcloud logging (#591), which go through each service's
	// JSON API on its gRPC port. The CLOUDSDK_API_ENDPOINT_OVERRIDES_* policy:
	// an override is exported only for a tool a compat test drives through
	// it. Those are the families gcloud-setup writes (gcloudVerified: storage
	// and pubsub above, these five, Resource Manager below), and BigQuery's,
	// for bq rather than gcloud (below). IAM Credentials' (above) is the one
	// exception, exported with its measured failure in its comment.
	if serviceEnabled(cfg, config.ServiceKMS) && cfg.Endpoints.KMS != 0 {
		vars = append(vars, envVar{"CLOUDSDK_API_ENDPOINT_OVERRIDES_CLOUDKMS", "http://" + addr(cfg.Endpoints.KMS) + "/", "gcloud kms"})
	}
	if serviceEnabled(cfg, config.ServiceSecrets) && cfg.Endpoints.Secrets != 0 {
		vars = append(vars, envVar{"CLOUDSDK_API_ENDPOINT_OVERRIDES_SECRETMANAGER", "http://" + addr(cfg.Endpoints.Secrets) + "/",
			"gcloud secrets"})
	}
	if serviceEnabled(cfg, config.ServiceTasks) && cfg.Endpoints.Tasks != 0 {
		vars = append(vars, envVar{"CLOUDSDK_API_ENDPOINT_OVERRIDES_CLOUDTASKS", "http://" + addr(cfg.Endpoints.Tasks) + "/",
			"gcloud tasks"})
	}
	if serviceEnabled(cfg, config.ServiceScheduler) && cfg.Endpoints.Scheduler != 0 {
		vars = append(vars, envVar{"CLOUDSDK_API_ENDPOINT_OVERRIDES_CLOUDSCHEDULER", "http://" + addr(cfg.Endpoints.Scheduler) + "/",
			"gcloud scheduler; pass --location"})
	}
	if serviceEnabled(cfg, config.ServiceLogging) && cfg.Endpoints.Logging != 0 {
		vars = append(vars, envVar{"CLOUDSDK_API_ENDPOINT_OVERRIDES_LOGGING", "http://" + addr(cfg.Endpoints.Logging) + "/",
			"gcloud logging"})
	}

	// BigQuery has no emulator variable in any official client library, so
	// what is exported is for code to read, and says so. The Go and Python
	// clients, which the compat suites use, need the endpoint passed in client
	// options. Other languages' clients are untested.
	// CLOUDSDK_API_ENDPOINT_OVERRIDES_BIGQUERY is for bq, the Cloud SDK's
	// BigQuery CLI (#696), and only with --nouse_google_auth and an
	// --oauth_access_token, the instance's own (#3413): without the first bq
	// reads no gcloud property. TestBqThroughTheExportedOverride drives it.
	// Plain bq takes its endpoint from BIGQUERYRC instead (#3441,
	// bigqueryrc.go; TestBqPlainThroughTheExportedEnvironment).
	// gcloud-setup does not write it. No gcloud command is tested through it.
	if serviceEnabled(cfg, config.ServiceBigQuery) && cfg.Endpoints.BigQuery != 0 {
		rest := "http://" + addr(cfg.Endpoints.BigQuery)
		vars = append(vars,
			envVar{"CLOUDSDK_API_ENDPOINT_OVERRIDES_BIGQUERY", rest + "/",
				"read by bq, given --nouse_google_auth --oauth_access_token=\"$(gcloud auth print-access-token)\" after gcloud-setup; client libraries ignore it"},
			envVar{"CLOUDBURROW_BIGQUERY_ENDPOINT", rest,
				"read by no client library: pass it to option.WithEndpoint, with this instance's project"})
		if cfg.Endpoints.BigQueryStorage != 0 {
			vars = append(vars, envVar{"CLOUDBURROW_BIGQUERY_STORAGE_ENDPOINT", addr(cfg.Endpoints.BigQueryStorage),
				"the Storage Read API (gRPC); read by no client library"})
		}
	}

	// Memorystore: the two variables Redis clients and their examples read
	// by convention. No Google library reads them — there is no Memorystore
	// data-plane client, applications use an ordinary Redis client.
	if serviceEnabled(cfg, config.ServiceMemorystore) && cfg.Endpoints.Memorystore != 0 {
		vars = append(vars,
			envVar{"REDIS_HOST", host, "Memorystore: a real Valkey server; not the Memorystore admin API"},
			envVar{"REDIS_PORT", fmt.Sprint(cfg.Endpoints.Memorystore), "Memorystore RESP port"})
	}

	// Cloud SQL for MySQL: the variables MySQL clients and their examples read
	// by convention, with the instance's generated password. No Google
	// library reads them; an application uses an ordinary MySQL driver.
	if serviceEnabled(cfg, config.ServiceCloudSQLMySQL) && cfg.Endpoints.CloudSQLMySQL != 0 {
		if creds, err := loadOrCreateMySQLCredentials(cfg); err == nil {
			vars = append(vars,
				envVar{"MYSQL_HOST", host, "Cloud SQL for MySQL: a local MySQL; not the Cloud SQL Admin API"},
				envVar{"MYSQL_PORT", fmt.Sprint(cfg.Endpoints.CloudSQLMySQL), "Cloud SQL for MySQL port"},
				envVar{"MYSQL_USER", components.CloudSQLUser, "Cloud SQL for MySQL user"},
				envVar{"MYSQL_PASSWORD", creds.Password, "generated for this instance; local only"},
				envVar{"MYSQL_DATABASE", components.CloudSQLDatabase, "Cloud SQL for MySQL default database"})
		}
	}

	// MYSQL_PASSWORD is in envSecrets, so the console withholds it (#802).

	// Cloud SQL for PostgreSQL (#584): the libpq variables, which psql, pgx,
	// lib/pq, psycopg and node-postgres all read, plus one URL for code that
	// takes a connection string. PGPASSWORD is the user's generated
	// password, which the server checks (#2208), as MySQL's is.
	// sslmode=disable because the server has no certificate: there is no
	// TLS to negotiate.
	if serviceEnabled(cfg, config.ServiceCloudSQL) && cfg.Endpoints.CloudSQL != 0 {
		if creds, err := loadOrCreatePostgresCredentials(cfg); err == nil {
			vars = append(vars,
				envVar{"PGHOST", host, "Cloud SQL for PostgreSQL: a local PostgreSQL; not the Cloud SQL Admin API"},
				envVar{"PGPORT", fmt.Sprint(cfg.Endpoints.CloudSQL), "Cloud SQL for PostgreSQL port"},
				envVar{"PGUSER", components.CloudSQLUser, "Cloud SQL for PostgreSQL user"},
				envVar{"PGPASSWORD", creds.Password, "generated for this instance; local only"},
				envVar{"PGDATABASE", components.CloudSQLDatabase, "Cloud SQL for PostgreSQL default database"},
				envVar{"PGSSLMODE", "disable", "the local server has no TLS"},
				envVar{"CLOUDBURROW_CLOUDSQL_URL", cloudSQLURL(addr(cfg.Endpoints.CloudSQL)),
					"the same, as one connection string; the password is PGPASSWORD, which libpq and pgx read"})
		}
	}

	// The Cloud SQL Admin API (#1301). gcloud sql calls v1beta4 under
	// sql/, which the override's path keeps; the Go client calls v1 and
	// needs the endpoint in client options.
	if sqlAdminEnabled(cfg) && cfg.Endpoints.SQLAdmin != 0 {
		sa := addr(cfg.Endpoints.SQLAdmin)
		vars = append(vars,
			envVar{"CLOUDSDK_API_ENDPOINT_OVERRIDES_SQL", "http://" + sa + "/", "gcloud sql (databases, users, instances list and describe)"},
			envVar{cliEndpointVar("sqladmin"), sa,
				"the Cloud SQL Admin API, REST, plaintext; read by no client library: pass http://" + sa + "/ to option.WithEndpoint"})
		// The connectors' listener, only when --cloudsql-connector moved it
		// (#1364): at the default, 127.0.0.1:3307, no application needs it.
		if cfg.CloudSQLConnector != "" {
			vars = append(vars, envVar{"CLOUDBURROW_CLOUDSQL_CONNECTOR_ENDPOINT", cfg.CloudSQLConnector,
				"the Cloud SQL connectors' TLS listener; they dial port 3307 at the address connect.get reports, so only a dialer that redirects reads this"})
		}
	}

	// The Backup and DR Service (#1433): gcloud backup-dr, and Terraform's
	// google_backup_dr_* through backup_dr_custom_endpoint.
	if backupDREnabled(cfg) && cfg.Endpoints.BackupDR != 0 {
		bd := addr(cfg.Endpoints.BackupDR)
		vars = append(vars,
			envVar{"CLOUDSDK_API_ENDPOINT_OVERRIDES_BACKUPDR", "http://" + bd + "/", "read by gcloud; gcloud backup-dr vaults, plans, associations, data sources and backups"},
			envVar{cliEndpointVar("backupdr"), bd,
				"the Backup and DR Service API v1, REST, plaintext; read by no client library: pass http://" + bd + "/ to option.WithEndpoint"})
	}

	// Certificate Authority Service (#1834): gcloud privateca, and
	// Terraform's google_privateca_* through privateca_custom_endpoint.
	if privateCAEnabled(cfg) && cfg.Endpoints.PrivateCA != 0 {
		pc := addr(cfg.Endpoints.PrivateCA)
		vars = append(vars,
			envVar{"CLOUDSDK_API_ENDPOINT_OVERRIDES_PRIVATECA", "http://" + pc + "/", "read by gcloud; gcloud privateca pools, roots and certificates"},
			envVar{cliEndpointVar("privateca"), pc,
				"Certificate Authority Service v1, gRPC and JSON, plaintext; read by no client library: pass it to option.WithEndpoint"})
	}

	// BigQuery sharing (Analytics Hub, #1960): the Go client's endpoint,
	// and Terraform's google_bigquery_analytics_hub_* through
	// bigquery_analytics_hub_custom_endpoint. gcloud has no command for it.
	if analyticsHubEnabled(cfg) && cfg.Endpoints.AnalyticsHub != 0 {
		ah := addr(cfg.Endpoints.AnalyticsHub)
		vars = append(vars,
			envVar{cliEndpointVar("analyticshub"), ah,
				"BigQuery sharing (Analytics Hub) v1, gRPC and JSON, plaintext; read by no client library: pass it to option.WithEndpoint"})
	}
	// The Data Lineage API (#2783): the Go clients (lineage and
	// configmanagement). gcloud has no command for it.
	if dataLineageEnabled(cfg) && cfg.Endpoints.DataLineage != 0 {
		dl := addr(cfg.Endpoints.DataLineage)
		vars = append(vars,
			envVar{cliEndpointVar("datalineage"), dl,
				"Data Lineage v1 (lineage and configmanagement), gRPC and JSON, plaintext; read by no client library: pass it to option.WithEndpoint (gRPC), or http://" + dl + " (REST)"})
	}
	// Workflows (#1986): gcloud workflows, the Go clients of both APIs, and
	// Terraform's google_workflows_workflow through
	// workflows_custom_endpoint.
	if workflowsEnabled(cfg) && cfg.Endpoints.Workflows != 0 {
		wf := addr(cfg.Endpoints.Workflows)
		vars = append(vars,
			envVar{"CLOUDSDK_API_ENDPOINT_OVERRIDES_WORKFLOWS", "http://" + wf + "/", "read by gcloud; gcloud workflows deploy, describe, list and delete"},
			envVar{"CLOUDSDK_API_ENDPOINT_OVERRIDES_WORKFLOWEXECUTIONS", "http://" + wf + "/", "read by gcloud; gcloud workflows run and executions"},
			envVar{cliEndpointVar("workflows"), wf,
				"Workflows and Workflow Executions v1, gRPC and JSON, plaintext; read by no client library: pass it to option.WithEndpoint"})
	}
	// Parameter Manager (#2054): gcloud parametermanager, the Go client, and
	// Terraform's google_parameter_manager_* through
	// parameter_manager_custom_endpoint and its regional twin.
	if parameterManagerEnabled(cfg) && cfg.Endpoints.ParameterManager != 0 {
		pm := addr(cfg.Endpoints.ParameterManager)
		vars = append(vars,
			envVar{"CLOUDSDK_API_ENDPOINT_OVERRIDES_PARAMETERMANAGER", "http://" + pm + "/", "read by gcloud; gcloud parametermanager parameters and versions"},
			envVar{cliEndpointVar("parametermanager"), pm,
				"Parameter Manager v1, global and regional, gRPC and JSON, plaintext; read by no client library: pass it to option.WithEndpoint"})
	}
	// App Hub (#2110): gcloud apphub, the Go client, and Terraform's
	// google_apphub_* through apphub_custom_endpoint.
	// AlloyDB for PostgreSQL (#2191): gcloud alloydb, the Go client, the
	// connectors' WithAdminAPIEndpoint, and Terraform's google_alloydb_*
	// through alloydb_custom_endpoint.
	if alloyDBEnabled(cfg) && cfg.Endpoints.AlloyDB != 0 {
		ad := addr(cfg.Endpoints.AlloyDB)
		vars = append(vars,
			envVar{"CLOUDSDK_API_ENDPOINT_OVERRIDES_ALLOYDB", "http://" + ad + "/", "read by gcloud; gcloud alloydb"},
			envVar{cliEndpointVar("alloydb"), ad,
				"AlloyDB v1, v1beta and v1alpha, gRPC and JSON, plaintext; read by no client library: pass it to option.WithEndpoint, or http://" + ad + " to alloydbconn.WithAdminAPIEndpoint"})
		if a := recordedAlloyDBTLS(cfg); a != "" {
			vars = append(vars,
				envVar{"CLOUDBURROW_ALLOYDB_TLS_ENDPOINT", a,
					"AlloyDB's admin API over TLS (gRPC and JSON), for the Java and Python connectors, which open only TLS channels; trust CLOUDBURROW_ALLOYDB_CA_FILE"},
				envVar{"CLOUDBURROW_ALLOYDB_CA_FILE", alloyDBCAFile(cfg),
					"the certificate authority of AlloyDB's TLS endpoint and of its clusters: gRPC's GRPC_DEFAULT_SSL_ROOTS_FILE_PATH, or a JVM trust store"})
		}
		if a := recordedAlloyDBOmniRelay(cfg); a != "" {
			vars = append(vars,
				envVar{"CLOUDBURROW_ALLOYDB_OMNI_RELAY_ENDPOINT", a,
					"the AlloyDB Omni engine's model relay (#2290): oauth2.googleapis.com and *aiplatform.googleapis.com over TLS (send that name as SNI), " +
						"which an Omni server's ML agent signs in to with its key and calls Vertex AI through; trust CLOUDBURROW_ALLOYDB_CA_FILE"},
				envVar{"CLOUDBURROW_ALLOYDB_OMNI_KEYS_DIR", alloyDBOmniKeysDir(cfg),
					"each AlloyDB server's service account key, <server>.json, which only the model relay accepts"})
		}
		if c := alloyDBConnectorEndpoint(cfg); c != "" {
			vars = append(vars, envVar{"CLOUDBURROW_ALLOYDB_CONNECTOR_ENDPOINT", c,
				"the AlloyDB connectors' TLS listener, off port 5433 (--alloydb-connector, --port-base or the instance's port range, or another program holding 5433); the connectors dial 5433 at the address GetConnectionInfo reports, so only a dialer that redirects reads this"})
		}
	}
	if appHubEnabled(cfg) && cfg.Endpoints.AppHub != 0 {
		ah := addr(cfg.Endpoints.AppHub)
		vars = append(vars,
			envVar{"CLOUDSDK_API_ENDPOINT_OVERRIDES_APPHUB", "http://" + ah + "/", "read by gcloud; gcloud apphub"},
			envVar{cliEndpointVar("apphub"), ah,
				"App Hub v1, gRPC and JSON, plaintext; read by no client library: pass it to option.WithEndpoint"})
	}

	// Dataform (#2105): the Go client, and Terraform's
	// google_dataform_repository through dataform_custom_endpoint.
	if dataformEnabled(cfg) && cfg.Endpoints.Dataform != 0 {
		vars = append(vars,
			envVar{cliEndpointVar("dataform"), addr(cfg.Endpoints.Dataform),
				"Dataform v1, gRPC and JSON, plaintext; read by no client library: pass it to option.WithEndpoint"})
	}
	// The Dataproc API's serverless surface (#2156): the Go client's
	// batch, session and session template controllers, and Spark Connect
	// clients of its sessions, on one port.
	if dataprocEnabled(cfg) && cfg.Endpoints.Dataproc != 0 {
		vars = append(vars,
			envVar{cliEndpointVar("dataproc"), addr(cfg.Endpoints.Dataproc),
				"Dataproc v1 batches, sessions and session templates (Serverless for Apache Spark), gRPC and JSON, plaintext; read by no client library: pass it to option.WithEndpoint"})
	}
	// Cloud Trace (#2118): the Cloud Trace API v1 and v2 for the Go client
	// and gcloud, and the Telemetry API's OTLP trace ingestion on the same
	// port, for OpenTelemetry's OTLP exporters (OTLP/gRPC at the root,
	// OTLP/HTTP at /v1/traces).
	if traceEnabled(cfg) && cfg.Endpoints.Trace != 0 {
		tr := addr(cfg.Endpoints.Trace)
		vars = append(vars,
			envVar{"CLOUDSDK_API_ENDPOINT_OVERRIDES_CLOUDTRACE", "http://" + tr + "/", "read by gcloud; gcloud's Cloud Trace commands"},
			envVar{cliEndpointVar("trace"), tr,
				"Cloud Trace API v1 and v2, gRPC and JSON, plaintext; read by no client library: pass it to option.WithEndpoint"},
			envVar{"CLOUDBURROW_TELEMETRY_ENDPOINT", "http://" + tr,
				"the Telemetry API's OTLP trace ingestion (telemetry.googleapis.com); set OTEL_EXPORTER_OTLP_ENDPOINT to it, with OTEL_EXPORTER_OTLP_INSECURE=true for gRPC"})
	}

	// Dataflow (#2215): gcloud dataflow, the Go client, and the Apache
	// Beam SDKs' DataflowRunner (--dataflow_endpoint; Python speaks REST
	// to an endpoint whose host is localhost).
	if dataflowEnabled(cfg) && cfg.Endpoints.Dataflow != 0 {
		df := addr(cfg.Endpoints.Dataflow)
		vars = append(vars,
			envVar{"CLOUDSDK_API_ENDPOINT_OVERRIDES_DATAFLOW", "http://" + df + "/", "read by gcloud; gcloud dataflow"},
			envVar{cliEndpointVar("dataflow"), df,
				"Dataflow v1b3, gRPC and JSON, plaintext; read by no client library: pass it to option.WithEndpoint, or --dataflow_endpoint=http://localhost:PORT to the Beam SDKs"})
	}
	// Database Migration Service (#2252): gcloud database-migration and
	// the Go client.
	if dataMigrationEnabled(cfg) && cfg.Endpoints.DataMigration != 0 {
		dm := addr(cfg.Endpoints.DataMigration)
		vars = append(vars,
			envVar{"CLOUDSDK_API_ENDPOINT_OVERRIDES_DATAMIGRATION", "http://" + dm + "/", "read by gcloud; gcloud database-migration"},
			envVar{cliEndpointVar("datamigration"), dm,
				"Database Migration Service v1, gRPC and JSON, plaintext; read by no client library: pass it to option.WithEndpoint"})
	}
	// Datastream (#3040): gcloud datastream and the Go client.
	if datastreamEnabled(cfg) && cfg.Endpoints.Datastream != 0 {
		ds := addr(cfg.Endpoints.Datastream)
		vars = append(vars,
			envVar{"CLOUDSDK_API_ENDPOINT_OVERRIDES_DATASTREAM", "http://" + ds + "/", "read by gcloud; gcloud datastream"},
			envVar{cliEndpointVar("datastream"), ds,
				"Datastream v1, gRPC and JSON, plaintext; read by no client library: pass it to option.WithEndpoint"})
	}
	// Cloud Workstations (#3374): gcloud workstations, the Go and Python
	// clients, and the gateway's CA, which gcloud's start-tcp-tunnel and
	// ssh (wss:// to a workstation's host) and a browser trust it by.
	if workstationsEnabled(cfg) && cfg.Endpoints.Workstations != 0 {
		ws := addr(cfg.Endpoints.Workstations)
		vars = append(vars,
			envVar{"CLOUDSDK_API_ENDPOINT_OVERRIDES_WORKSTATIONS", "http://" + ws + "/", "read by gcloud; gcloud workstations"},
			envVar{cliEndpointVar("workstations"), ws,
				"Cloud Workstations v1, gRPC and JSON, plaintext, and the workstations' hosts (WORKSTATION.cluster-HASH.cloudworkstations.localhost on this port); read by no client library: pass it to option.WithEndpoint"},
			envVar{"CLOUDBURROW_WORKSTATIONS_CA_FILE", workstationsCAFile(cfg),
				"the CA of the workstations' hosts' TLS certificates: gcloud workstations start-tcp-tunnel and ssh need it as core/custom_ca_certs_file"})
	}
	// Managed Service for Apache Kafka (#2358): gcloud managed-kafka and
	// the Go client; its clusters' SASL_SSL listener, and the CA it is
	// signed by.
	if managedKafkaEnabled(cfg) && cfg.Endpoints.ManagedKafka != 0 {
		mk := addr(cfg.Endpoints.ManagedKafka)
		vars = append(vars,
			envVar{"CLOUDSDK_API_ENDPOINT_OVERRIDES_MANAGEDKAFKA", "http://" + mk + "/", "read by gcloud; gcloud managed-kafka"},
			envVar{cliEndpointVar("managedkafka"), mk,
				"Managed Service for Apache Kafka v1, gRPC and JSON, plaintext; read by no client library: pass it to option.WithEndpoint"})
		if cfg.Endpoints.ManagedKafkaBroker != 0 {
			vars = append(vars,
				envVar{"CLOUDBURROW_MANAGEDKAFKA_BROKERS", addr(cfg.Endpoints.ManagedKafkaBroker),
					"the clusters' SASL_SSL listener; map bootstrap.CLUSTER.REGION.managedkafka.PROJECT.cloud.goog and its broker-N names to it"},
				envVar{"CLOUDBURROW_MANAGEDKAFKA_CA_FILE", managedKafkaCAFile(cfg), "the CA the listener's certificates are signed by; ssl.truststore for Kafka clients"})
		}
		if cfg.Endpoints.ManagedKafkaMTLS > 0 {
			vars = append(vars,
				envVar{"CLOUDBURROW_MANAGEDKAFKA_MTLS_BROKERS", addr(cfg.Endpoints.ManagedKafkaMTLS),
					"the clusters' mTLS listener (Google's port 9192, 9093 here by default); map the same names to it"})
		}
	}
	// Filestore (#2192): the Go client and gcloud filestore (file).
	if filestoreEnabled(cfg) && cfg.Endpoints.Filestore != 0 {
		fs := addr(cfg.Endpoints.Filestore)
		vars = append(vars,
			envVar{"CLOUDSDK_API_ENDPOINT_OVERRIDES_FILE", "http://" + fs + "/", "read by gcloud; gcloud filestore"},
			envVar{cliEndpointVar("filestore"), fs,
				"Filestore v1, gRPC and JSON, plaintext; read by no client library: pass it to option.WithEndpoint"})
	}

	// The Kubernetes Engine API (#1913): gcloud container clusters and
	// node-pools, and Terraform's google_container_* through
	// container_custom_endpoint.
	// The Compute Engine API's VPC networking (#1936): gcloud compute
	// networks, subnets, firewall-rules, routes and addresses, the Go
	// client's REST endpoint, and Terraform's google_compute_*.
	if computeEnabled(cfg) && cfg.Endpoints.Compute != 0 {
		ce := addr(cfg.Endpoints.Compute)
		vars = append(vars,
			envVar{"CLOUDSDK_API_ENDPOINT_OVERRIDES_COMPUTE", "http://" + ce + "/compute/v1/", "read by gcloud; gcloud compute networks, subnets, firewall-rules, routes and addresses"},
			envVar{cliEndpointVar("compute"), ce,
				"the Compute Engine API v1's VPC networking, JSON, plaintext; read by no client library: pass http://ADDR to option.WithEndpoint"},
			// Cloud DNS (#2350), on the Compute port under /dns/v1/: gcloud
			// dns managed-zones and record-sets, the Go client's
			// option.WithEndpoint("http://"+CLOUDBURROW_COMPUTE_ENDPOINT),
			// Terraform's google_dns_* through dns_custom_endpoint.
			envVar{"CLOUDSDK_API_ENDPOINT_OVERRIDES_DNS", "http://" + ce + "/dns/v1/", "read by gcloud; gcloud dns managed-zones, record-sets and record-sets transaction"},
			// The Network Connectivity API (#2400), on the Compute port:
			// gcloud network-connectivity appends v1/.
			envVar{"CLOUDSDK_API_ENDPOINT_OVERRIDES_NETWORKCONNECTIVITY", "http://" + ce + "/", "read by gcloud; gcloud network-connectivity hubs, spokes, internal-ranges and policy-based-routes"},
		)
		// Service Directory (#2357 round 4) at its own port, as Google
		// serves it at a host of its own: gcloud appends v1/; the Go
		// clients dial CLOUDBURROW_SERVICEDIRECTORY_ENDPOINT, gRPC or REST.
		// The Compute port's /servicedirectory/ answers it too.
		if sd := cfg.Endpoints.ServiceDirectory; sd != 0 {
			a := addr(sd)
			vars = append(vars,
				envVar{"CLOUDSDK_API_ENDPOINT_OVERRIDES_SERVICEDIRECTORY", "http://" + a + "/", "read by gcloud; gcloud service-directory namespaces, services, endpoints and locations"},
				envVar{cliEndpointVar("servicedirectory"), a,
					"Service Directory v1 and v1beta1, gRPC and JSON, plaintext; read by no client library: pass it to option.WithEndpoint (gRPC), or http://" + a + " (REST)"})
		}
		if cfg.Endpoints.CloudDNS > 0 {
			vars = append(vars, envVar{"CLOUDBURROW_CLOUDDNS_SERVER", addr(cfg.Endpoints.CloudDNS),
				"Cloud DNS's DNS server, UDP and TCP: its public zones answered authoritatively (dig @HOST -p PORT)"})
		}
	}
	if gkeEnabled(cfg) && cfg.Endpoints.GKE != 0 {
		ge := addr(cfg.Endpoints.GKE)
		vars = append(vars,
			envVar{"CLOUDSDK_API_ENDPOINT_OVERRIDES_CONTAINER", "http://" + ge + "/", "read by gcloud; gcloud container clusters, node-pools and operations"},
			envVar{cliEndpointVar("gke"), ge,
				"the Kubernetes Engine API v1, gRPC and JSON, plaintext; read by no client library: pass it to option.WithEndpoint"})
	}

	// Cloud Monitoring (#1939): gcloud monitoring, and Terraform's
	// google_monitoring_* through monitoring_custom_endpoint.
	if monitoringEnabled(cfg) && cfg.Endpoints.Monitoring != 0 {
		mo := addr(cfg.Endpoints.Monitoring)
		vars = append(vars,
			envVar{"CLOUDSDK_API_ENDPOINT_OVERRIDES_MONITORING", "http://" + mo + "/", "read by gcloud; gcloud monitoring"},
			envVar{cliEndpointVar("monitoring"), mo,
				"Cloud Monitoring API v3, gRPC and JSON, plaintext; read by no client library: pass it to option.WithEndpoint"})
	}
	// The BigQuery Data Transfer Service (#1948): Terraform's
	// google_bigquery_data_transfer_config through
	// bigquery_data_transfer_custom_endpoint.
	if dataTransferEnabled(cfg) && cfg.Endpoints.DataTransfer != 0 {
		dt := addr(cfg.Endpoints.DataTransfer)
		vars = append(vars,
			envVar{cliEndpointVar("datatransfer"), dt,
				"the BigQuery Data Transfer Service v1, gRPC and JSON, plaintext; read by no client library: pass it to option.WithEndpoint"})
	}
	// The Firebase Rules API (#2048), beside Firestore: Terraform's
	// google_firebaserules_ruleset and _release through
	// firebaserules_custom_endpoint. No gcloud command calls the API;
	// gcloud-setup's refusal keeps its firebaserules property local.
	if firebaseRulesEnabled(cfg) && cfg.Endpoints.FirebaseRules != 0 {
		fr := addr(cfg.Endpoints.FirebaseRules)
		vars = append(vars,
			envVar{cliEndpointVar("firebaserules"), fr,
				"the Firebase Rules API v1, REST, plaintext; read by no client library: pass http://" + fr + "/ to option.WithEndpoint"})
	}

	// Service Usage (#1352): gcloud services, and Terraform's
	// google_project_service through service_usage_custom_endpoint.
	if cfg.Endpoints.ServiceUsage > 0 {
		su := addr(cfg.Endpoints.ServiceUsage)
		vars = append(vars,
			envVar{"CLOUDSDK_API_ENDPOINT_OVERRIDES_SERVICEUSAGE", "http://" + su + "/",
				"read by gcloud; gcloud services list, enable and disable"},
			envVar{cliEndpointVar("serviceusage"), su,
				"the Service Usage API v1, REST, plaintext; read by no client library: pass http://" + su + "/ to option.WithEndpoint"})
	}

	// The API Keys API (#1915): gcloud services api-keys, and Terraform's
	// google_apikeys_key through apikeys_custom_endpoint.
	if cfg.Endpoints.APIKeys > 0 {
		ak := addr(cfg.Endpoints.APIKeys)
		vars = append(vars,
			envVar{"CLOUDSDK_API_ENDPOINT_OVERRIDES_APIKEYS", "http://" + ak + "/",
				"read by gcloud; gcloud services api-keys"},
			envVar{cliEndpointVar("apikeys"), ak,
				"the API Keys API v2, REST, plaintext; read by no client library: pass http://" + ak + "/ to option.WithEndpoint"})
	}

	// The Cloud Storage companion APIs (#1957), beside Cloud Storage: gcloud
	// transfer, storage batch-operations and storage insights, and
	// Terraform's storage_transfer and storage_insights endpoints.
	if storageJobsEnabled(cfg) {
		for _, c := range []struct {
			port         int
			name, gcloud string
			title        string
		}{
			{cfg.Endpoints.StorageBatchOperations, "storagebatchoperations", "STORAGEBATCHOPERATIONS", "the Storage Batch Operations API v1"},
			{cfg.Endpoints.StorageInsights, "storageinsights", "STORAGEINSIGHTS", "the Storage Insights API v1"},
			{cfg.Endpoints.StorageTransfer, "storagetransfer", "TRANSFER", "the Storage Transfer Service API v1"}, // gcloud's property is `transfer` (#1975)
		} {
			if c.port <= 0 {
				continue
			}
			a := addr(c.port)
			vars = append(vars,
				envVar{"CLOUDSDK_API_ENDPOINT_OVERRIDES_" + c.gcloud, "http://" + a + "/", "read by gcloud"},
				envVar{cliEndpointVar(c.name), a,
					c.title + ", REST, plaintext; read by no client library: pass http://" + a + " to option.WithEndpoint"})
		}
	}

	// Resource Manager (#298). gcloud reads the override; the client
	// libraries do not, and need the endpoint in client options. gcloud's
	// projects commands call v1, served beside v3 since #301
	// (TestGcloudProjectsThroughGcloudSetup, #682).
	if cfg.Endpoints.ResourceManager != 0 {
		rm := addr(cfg.Endpoints.ResourceManager)
		vars = append(vars,
			envVar{"CLOUDSDK_API_ENDPOINT_OVERRIDES_CLOUDRESOURCEMANAGER", "http://" + rm + "/",
				"read by gcloud; its projects commands use the v1 API, served here with v3"},
			envVar{cliEndpointVar("resourcemanager"), rm,
				"gRPC and REST, plaintext; read by no client library: pass it to option.WithEndpoint"},
			// Cloud Billing and the Budget API (#2109), on the same port.
			// gcloud billing budgets has no override (billingbudgets), so
			// only the client libraries reach budgets here.
			envVar{"CLOUDSDK_API_ENDPOINT_OVERRIDES_CLOUDBILLING", "http://" + rm + "/",
				"read by gcloud billing accounts and projects; Cloud Billing is served on the Resource Manager port"},
			envVar{cliEndpointVar("billing"), rm,
				"Cloud Billing and Budget APIs, gRPC and REST, plaintext; read by no client library: pass it to option.WithEndpoint"})
	}

	// Ingress is reported only when it is actually published, or a developer
	// would export a URL nothing serves.
	if cfg.Endpoints.Ingress != 0 {
		vars = append(vars, envVar{
			"CLOUDBURROW_INGRESS", "http://" + addr(cfg.Endpoints.Ingress),
			"Cloud Run services are served here; see docs/networking.md",
		})
		vars = append(vars, envVar{
			"CLOUDBURROW_DOMAIN", components.DefaultDomain,
			"services are named <service>.<namespace>." + components.DefaultDomain,
		})
	}

	// Every other family gcloud-setup writes, at the address it writes
	// (#3297): the policy above is that each is exported, and one left out
	// was given the local refusal (gcloudRefusalVars), which gcloud reads
	// over the configuration's own override, so `gcloud run` was refused as
	// "not served" by an instance serving Cloud Run.
	set := map[string]bool{}
	for _, v := range vars {
		set[v.Name] = true
	}
	ports := gcloudPorts(cfg)
	for _, v := range gcloudVerified {
		name := gcloudOverridePrefix + strings.ToUpper(v.property)
		if u, ok := gcloudOverrideURL(cfg, ports, v); ok && !set[name] {
			vars = append(vars, envVar{name, u, "read by gcloud; gcloud " + v.property + " at this instance, as gcloud-setup writes it"})
			set[name] = true
		}
	}

	sort.SliceStable(vars, func(i, j int) bool { return vars[i].Name < vars[j].Name })
	return vars
}

// envSecrets are the variables whose value is a credential, with what it
// is. `env` prints them, since a MySQL client needs its password; the
// console's Connect page (#802) names them and never shows the value, since
// the page shows nothing a credential's holder alone should see.
var envSecrets = map[string]string{
	"MYSQL_PASSWORD": "the password generated for this instance's Cloud SQL for MySQL; `cloudburrow env` prints it",
	"PGPASSWORD":     "the password generated for this instance's Cloud SQL for PostgreSQL; `cloudburrow env` prints it",
}

// cloudSQLURL is the connection string for the local PostgreSQL at addr,
// without its password.
func cloudSQLURL(addr string) string {
	return fmt.Sprintf("postgres://%s@%s/%s?sslmode=disable", components.CloudSQLUser, addr, components.CloudSQLDatabase)
}

// cloudSQLURLWithPassword is cloudSQLURL signing in with password.
func cloudSQLURLWithPassword(addr, password string) string {
	u := url.URL{Scheme: "postgres", User: url.UserPassword(components.CloudSQLUser, password), Host: addr,
		Path: "/" + components.CloudSQLDatabase, RawQuery: "sslmode=disable"}
	return u.String()
}

// unexportableEmulators names the enabled emulators whose port `env` cannot
// know, because it is OS-assigned and so known only to the running `up`.
func unexportableEmulators(cfg config.Config) []config.Service {
	var out []config.Service
	for _, s := range cfg.EnabledServices() {
		exported := netfwd.EnvVarFor(string(s)) != "" || s == config.ServiceBigQuery ||
			s == config.ServiceMemorystore || s == config.ServiceCloudSQLMySQL || s == config.ServiceCloudSQL
		if s.IsOptional() && exported && cfg.Endpoints.OptionalPort(s) == 0 {
			out = append(out, s)
		}
	}
	return out
}

func writeShell(w io.Writer, vars []envVar) {
	fmt.Fprintln(w, "# eval \"$(cloudburrow env)\" to apply these to the current shell.")
	fmt.Fprintln(w, "#")
	fmt.Fprintln(w, "# The credentials here are this instance's own: every API of it wants one it")
	fmt.Fprintln(w, "# issued, and none authenticates anything to Google. See docs/credentials.md.")
	refusals := false
	for _, v := range vars {
		if v.Comment == gcloudRefusalComment {
			if !refusals {
				fmt.Fprintf(w, "# gcloud overrides for the APIs this instance does not serve: %s.\n", gcloudRefusalComment)
				refusals = true
			}
			fmt.Fprintf(w, "export %s=%q\n", v.Name, v.Value)
			continue
		}
		fmt.Fprintf(w, "export %s=%q  # %s\n", v.Name, v.Value, v.Comment)
	}
}

func writePlain(w io.Writer, vars []envVar) {
	for _, v := range vars {
		fmt.Fprintf(w, "%s=%s\n", v.Name, v.Value)
	}
}

func writeEnvJSON(w io.Writer, vars []envVar) {
	fmt.Fprintln(w, "{")
	for i, v := range vars {
		comma := ","
		if i == len(vars)-1 {
			comma = ""
		}
		fmt.Fprintf(w, "  %q: %q%s\n", v.Name, v.Value, comma)
	}
	fmt.Fprintln(w, "}")
}

// printCredentials reports the local identity, and what it is not.
func printCredentials(w io.Writer, srv *metadata.Server, adcPath string) {
	fmt.Fprintf(w, "  metadata:   http://%s  (Metadata-Flavor: Google required)\n", srv.Addr())
	fmt.Fprintf(w, "  credentials: %s\n", adcPath)
	fmt.Fprintln(w, "              generated locally and authorises nothing; only the checks")
	fmt.Fprintln(w, "              ADR-0006 lists read a token. `cloudburrow env` exports these.")
}

func serviceEnabled(cfg config.Config, s config.Service) bool {
	for _, e := range cfg.EnabledServices() {
		if e == s {
			return true
		}
	}
	return false
}

// withLivePorts replaces configured ports with the ones a running `up`
// recorded. A service the instance did not report keeps its configured port.
func withLivePorts(cfg config.Config, live map[string]string) config.Config {
	e := &cfg.Endpoints
	for name, field := range map[string]*int{
		"storage": &e.Storage, "pubsub": &e.PubSub, "tasks": &e.Tasks, "run": &e.Run,
		"secretmanager": &e.Secrets, "scheduler": &e.Scheduler, "logging": &e.Logging, "kms": &e.KMS,
		"metadata": &e.Metadata, "control": &e.Control,
		"firestore": &e.Firestore, "firestore-mongodb": &e.FirestoreMongoDB, "datastore": &e.Datastore, "bigtable": &e.Bigtable,
		"spanner": &e.Spanner, "spanner-rest": &e.SpannerREST, "bigquery": &e.BigQuery, "bigquery-storage": &e.BigQueryStorage,
		"memorystore": &e.Memorystore, "cloudsql-mysql": &e.CloudSQLMySQL, "cloudsql": &e.CloudSQL, "resourcemanager": &e.ResourceManager,
		"sqladmin": &e.SQLAdmin,
		// The Memorystore admin API (#1302): without this, an instance
		// started with --port-base exported the default 9021.
		"memorystore-admin": &e.MemorystoreAdmin,
		"serviceusage":      &e.ServiceUsage,
		"apikeys":           &e.APIKeys,
		// The Cloud Storage companion APIs (#1957).
		"storagebatchoperations": &e.StorageBatchOperations,
		"storageinsights":        &e.StorageInsights,
		"storagetransfer":        &e.StorageTransfer,
		"backupdr":               &e.BackupDR,
		"privateca":              &e.PrivateCA,
		"gke":                    &e.GKE,
		"monitoring":             &e.Monitoring,
		"datatransfer":           &e.DataTransfer,
		"firebaserules":          &e.FirebaseRules,
		"compute":                &e.Compute,
		"clouddns":               &e.CloudDNS,
		"servicedirectory":       &e.ServiceDirectory,
		"analyticshub":           &e.AnalyticsHub,
		"datalineage":            &e.DataLineage,
		"workflows":              &e.Workflows,
		"parametermanager":       &e.ParameterManager,
		"dataform":               &e.Dataform,
		"dataproc":               &e.Dataproc,
		"apphub":                 &e.AppHub,
		"alloydb":                &e.AlloyDB,
		"filestore":              &e.Filestore,
		"dataflow":               &e.Dataflow,
		"datamigration":          &e.DataMigration,
		"datastream":             &e.Datastream,
		"workstations":           &e.Workstations,
		"managedkafka":           &e.ManagedKafka,
		"managedkafka-broker":    &e.ManagedKafkaBroker,
		"managedkafka-mtls":      &e.ManagedKafkaMTLS,
		"trace":                  &e.Trace,
		// The local AI endpoint, which serves Vertex AI's Model Registry
		// and Endpoints (#1940) to gcloud-setup and terraform, and Document
		// AI (#1953), which terraform points document_ai_custom_endpoint at.
		"localai":   &e.LocalAI,
		"onnx":      &e.ONNX,
		"tfconvert": &e.TFConvert,
		"spark":     &e.Spark,
		// The ingress gateway, which kind publishes where `up` configured
		// it: without this, `env --name x` for an instance started with
		// --port-base exported the default ingress port (#863).
		"ingress": &e.Ingress,
	} {
		addr, ok := live[name]
		if !ok {
			continue
		}
		_, port, err := net.SplitHostPort(addr)
		if err != nil {
			continue
		}
		if p, err := strconv.Atoi(port); err == nil && p > 0 {
			*field = p
		}
	}
	return cfg
}

// writeTerraformEnv prints the google provider's own environment variables,
// for the services whose Terraform support is Verified. It is rendered from
// the same table as `cloudburrow terraform`, so the two cannot disagree about
// which endpoints are safe to set (#284).
//
// The provider signs in with the instance's credentials fixture, the file
// vars name as GOOGLE_APPLICATION_CREDENTIALS, as GOOGLE_CREDENTIALS: a key
// it exchanges at this instance's token endpoint, again as each token nears
// expiry (#3413). Only the path is printed, as the other formats print it.
// GOOGLE_OAUTH_ACCESS_TOKEN is unset, since the provider prefers it to
// GOOGLE_CREDENTIALS and an earlier version of this output set it to
// "owner", which no API here accepts.
func writeTerraformEnv(w io.Writer, cfg config.Config, vars []envVar) {
	set, skipped := terraformSettings(cfg)
	creds := terraformFixturePath(cfg).credentials
	for _, v := range vars {
		if v.Name == "GOOGLE_APPLICATION_CREDENTIALS" {
			creds = v.Value
		}
	}
	fmt.Fprintln(w, "# eval \"$(cloudburrow env --format terraform)\" before running terraform.")
	fmt.Fprintln(w, "# The provider signs in with this instance's credentials, accepted by it alone.")
	fmt.Fprintf(w, "export GOOGLE_PROJECT=%q\n", cfg.DefaultProject())
	fmt.Fprintln(w, "unset GOOGLE_OAUTH_ACCESS_TOKEN")
	fmt.Fprintf(w, "export GOOGLE_CREDENTIALS=%q\n", creds)
	// The metadata lookups the provider's auth library makes, even with a
	// credentials file, go to this instance, as the wrapper's do
	// (terraformMetadataEnv, #2174): left at metadata.google.internal and
	// 169.254.169.254, they leave the machine.
	for _, kv := range terraformMetadataEnv(cfg) {
		name, value, _ := strings.Cut(kv, "=")
		fmt.Fprintf(w, "export %s=%q\n", name, value)
	}
	for _, e := range set {
		fmt.Fprintf(w, "export %s=%q\n", e.env, e.url)
	}
	for _, s := range skipped {
		fmt.Fprintf(w, "# %s: no Verified Terraform support, so its endpoints are refused locally rather than pointed here\n", s)
	}
	// The local-only guard (#1975): every other endpoint argument of the
	// pinned google and google-beta providers is refused by this instance,
	// so a resource it does not serve fails here instead of reaching Google.
	fmt.Fprintln(w, "# Every other endpoint is refused locally (#1975); none is left at its Google default.")
	var noEnv []string
	for _, r := range terraformRefusals(cfg, set) {
		if unserved.TerraformNoEnv[r.attr] {
			noEnv = append(noEnv, r.attr)
			continue
		}
		fmt.Fprintf(w, "export %s=%q\n", r.env, r.url)
	}
	if len(noEnv) > 0 {
		fmt.Fprintf(w, "# The provider reads no variable for %s: they keep their Google default here; "+
			"`cloudburrow terraform` sets them in the provider block.\n", strings.Join(noEnv, ", "))
	}
}

// composeHost is how a container reaches the host it runs on.
const composeHost = "host.docker.internal"

// writeCompose prints an `environment:` map for a docker-compose service.
//
// Loopback addresses are rewritten to host.docker.internal, since a
// container's loopback is the container. Whether the host's bound address
// is then reachable depends on the Docker engine; docs/configuration.md
// says which. The credentials fixture and gcloud's credential are host
// paths, which do not exist in the container, so they are left out rather
// than exported broken.
func writeCompose(w io.Writer, cfg config.Config, vars []envVar) {
	fmt.Fprintln(w, "# Paste under a service in docker-compose.yml. Generated by `cloudburrow env --format docker-compose`.")
	fmt.Fprintln(w, "# Loopback addresses are rewritten to host.docker.internal; see docs/configuration.md for when")
	fmt.Fprintln(w, "# a container can reach them. GOOGLE_APPLICATION_CREDENTIALS, CLOUDSDK_AUTH_CREDENTIAL_FILE_OVERRIDE")
	fmt.Fprintln(w, "# and BIGQUERYRC are omitted: they name host paths.")
	fmt.Fprintln(w, "environment:")
	for _, v := range vars {
		if v.Name == "GOOGLE_APPLICATION_CREDENTIALS" || v.Name == "CLOUDSDK_AUTH_CREDENTIAL_FILE_OVERRIDE" || v.Name == "BIGQUERYRC" {
			continue
		}
		fmt.Fprintf(w, "  %s: %s\n", v.Name, strconv.Quote(toContainerHost(v.Value)))
	}
}

// toContainerHost rewrites a loopback host, bare or in a URL, to composeHost.
//
// A bare host is a whole value (PGHOST, MYSQL_HOST, REDIS_HOST), and a URL
// may carry a user before it (CLOUDBURROW_CLOUDSQL_URL's cloudburrow@).
func toContainerHost(v string) string {
	switch v {
	case "127.0.0.1", "localhost", "::1":
		return composeHost
	}
	for _, lo := range []string{"127.0.0.1", "localhost", "[::1]"} {
		v = strings.ReplaceAll(v, "//"+lo+":", "//"+composeHost+":")
		v = strings.ReplaceAll(v, "@"+lo+":", "@"+composeHost+":")
		if strings.HasPrefix(v, lo+":") {
			v = composeHost + v[len(lo):]
		}
	}
	// A regional gcloud override's {property}.localhost (gcloudOverrideURL,
	// #3297) is loopback too.
	return loopbackSubdomain.ReplaceAllString(v, "//"+composeHost+":")
}

// loopbackSubdomain is a URL's host under localhost (RFC 6761), such as
// run.localhost, with its port.
var loopbackSubdomain = regexp.MustCompile(`//[a-z0-9-]+\.localhost:`)
