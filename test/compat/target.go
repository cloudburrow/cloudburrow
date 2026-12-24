package compat

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/unserved"
)

// The instance a CLI- or gcloud-driving test reaches must be the one the
// harness's endpoints name (#927). Those tests run `cloudburrow` with
// CLOUDBURROW_TEST_CLI_ARGS, and a mangled or incomplete value (an
// unquoted `compat-env.sh --plain` line sourced by a shell, a missing
// --state-dir) resolves the default instance instead: gcloud then created
// resources on a developer's long-running instance on the default ports
// while the gRPC checks went to the harness's. So before any test runs,
// TestMain asks the CLI, with those flags, which endpoints it resolves, and
// fails the whole run when any differs from the harness's (checkTarget);
// and a gcloud session keeps only the endpoint overrides that match the
// harness's (gcloudRestrictConfig), with nothing inherited from the caller's
// gcloud environment (gcloudTargetEnv).

// targetEndpoint is one harness variable the CLI's own report must agree
// with, and how to read the CLI's value for it.
type targetEndpoint struct {
	// harness is the variable, without the CLOUDBURROW_TEST_ prefix.
	harness string
	// reported reads the CLI's value from `env --format json` and
	// `status --format json`; empty when the CLI reports none.
	reported func(env map[string]string, st targetStatus) string
}

// targetStatus is what `cloudburrow status --format json` reports that the
// check reads.
type targetStatus struct {
	Instance   string `json:"instance"`
	ControlURL string `json:"control_url"`
	ConsoleURL string `json:"console_url"`
}

func envKey(k string) func(map[string]string, targetStatus) string {
	return func(env map[string]string, _ targetStatus) string { return env[k] }
}

func hostPort(h, p string) func(map[string]string, targetStatus) string {
	return func(env map[string]string, _ targetStatus) string {
		if env[h] == "" || env[p] == "" {
			return ""
		}
		return net.JoinHostPort(env[h], env[p])
	}
}

// targetEndpoints are the harness variables naming an address of the
// instance, with where `env` and `status` report the same address. They
// follow scripts/compat-env.sh's sources. RUN_* are left out: a caller may
// point them at in-cluster addresses the CLI does not report.
var targetEndpoints = []targetEndpoint{
	{"CONTROL", func(_ map[string]string, st targetStatus) string { return st.ControlURL }},
	{"CONSOLE", func(_ map[string]string, st targetStatus) string { return st.ConsoleURL }},
	{"METADATA", envKey("GCE_METADATA_HOST")},
	{"STORAGE", envKey("STORAGE_EMULATOR_HOST")},
	{"PUBSUB", envKey("PUBSUB_EMULATOR_HOST")},
	{"TASKS", envKey("CLOUDBURROW_TASKS_ENDPOINT")},
	{"SECRETS", envKey("CLOUDBURROW_SECRETMANAGER_ENDPOINT")},
	{"RUN", envKey("CLOUDBURROW_RUN_ENDPOINT")},
	{"SCHEDULER", envKey("CLOUDBURROW_SCHEDULER_ENDPOINT")},
	{"KMS", envKey("CLOUDBURROW_KMS_ENDPOINT")},
	{"LOGGING", envKey("CLOUDBURROW_LOGGING_ENDPOINT")},
	{"RESOURCEMANAGER", envKey("CLOUDBURROW_RESOURCEMANAGER_ENDPOINT")},
	{"SERVICEUSAGE", envKey("CLOUDBURROW_SERVICEUSAGE_ENDPOINT")},
	{"APIKEYS", envKey("CLOUDBURROW_APIKEYS_ENDPOINT")},
	{"STORAGE_BATCH", envKey("CLOUDBURROW_STORAGEBATCHOPERATIONS_ENDPOINT")},
	{"STORAGE_INSIGHTS", envKey("CLOUDBURROW_STORAGEINSIGHTS_ENDPOINT")},
	{"STORAGE_TRANSFER", envKey("CLOUDBURROW_STORAGETRANSFER_ENDPOINT")},
	{"SPANNER", envKey("SPANNER_EMULATOR_HOST")},
	{"SPANNER_REST", envKey("CLOUDBURROW_SPANNER_REST_ENDPOINT")},
	{"DATASTORE", envKey("DATASTORE_EMULATOR_HOST")},
	{"FIRESTORE", envKey("FIRESTORE_EMULATOR_HOST")},
	{"FIRESTORE_MONGODB", envKey("CLOUDBURROW_FIRESTORE_MONGODB_ENDPOINT")},
	{"BIGTABLE", envKey("BIGTABLE_EMULATOR_HOST")},
	{"BIGQUERY", envKey("CLOUDBURROW_BIGQUERY_ENDPOINT")},
	{"BIGQUERY_STORAGE", envKey("CLOUDBURROW_BIGQUERY_STORAGE_ENDPOINT")},
	{"MEMORYSTORE", hostPort("REDIS_HOST", "REDIS_PORT")},
	{"MYSQL", hostPort("MYSQL_HOST", "MYSQL_PORT")},
	{"CLOUDSQL", hostPort("PGHOST", "PGPORT")},
	{"SQLADMIN", envKey("CLOUDBURROW_SQLADMIN_ENDPOINT")},
	{"CLOUDSQL_CONNECTOR", envKey("CLOUDBURROW_CLOUDSQL_CONNECTOR_ENDPOINT")},
	{"MEMORYSTORE_ADMIN", envKey("CLOUDBURROW_MEMORYSTORE_ENDPOINT")},
	{"BACKUPDR", envKey("CLOUDBURROW_BACKUPDR_ENDPOINT")},
	{"PRIVATECA", envKey("CLOUDBURROW_PRIVATECA_ENDPOINT")},
	{"GKE", envKey("CLOUDBURROW_GKE_ENDPOINT")},
	{"ANALYTICSHUB", envKey("CLOUDBURROW_ANALYTICSHUB_ENDPOINT")},
	{"DATALINEAGE", envKey("CLOUDBURROW_DATALINEAGE_ENDPOINT")},
	{"COMPUTE", envKey("CLOUDBURROW_COMPUTE_ENDPOINT")},
	{"CLOUDDNS", envKey("CLOUDBURROW_CLOUDDNS_SERVER")},
	{"SERVICEDIRECTORY", envKey("CLOUDBURROW_SERVICEDIRECTORY_ENDPOINT")},
	{"DATATRANSFER", envKey("CLOUDBURROW_DATATRANSFER_ENDPOINT")},
	{"FIREBASERULES", envKey("CLOUDBURROW_FIREBASERULES_ENDPOINT")},
	{"WORKFLOWS", envKey("CLOUDBURROW_WORKFLOWS_ENDPOINT")},
	{"PARAMETERMANAGER", envKey("CLOUDBURROW_PARAMETERMANAGER_ENDPOINT")},
	{"DATAFORM", envKey("CLOUDBURROW_DATAFORM_ENDPOINT")},
	{"DATAPROC", envKey("CLOUDBURROW_DATAPROC_ENDPOINT")},
	{"DATAFLOW", envKey("CLOUDBURROW_DATAFLOW_ENDPOINT")},
	{"DATAMIGRATION", envKey("CLOUDBURROW_DATAMIGRATION_ENDPOINT")},
	{"APPHUB", envKey("CLOUDBURROW_APPHUB_ENDPOINT")},
	{"ALLOYDB", envKey("CLOUDBURROW_ALLOYDB_ENDPOINT")},
	{"ALLOYDB_CONNECTOR", envKey("CLOUDBURROW_ALLOYDB_CONNECTOR_ENDPOINT")},
	{"ALLOYDB_TLS", envKey("CLOUDBURROW_ALLOYDB_TLS_ENDPOINT")},
	{"ALLOYDB_CA", envKey("CLOUDBURROW_ALLOYDB_CA_FILE")},
	{"ALLOYDB_OMNI_RELAY", envKey("CLOUDBURROW_ALLOYDB_OMNI_RELAY_ENDPOINT")},
	{"ALLOYDB_OMNI_KEYS", envKey("CLOUDBURROW_ALLOYDB_OMNI_KEYS_DIR")},
	{"FILESTORE", envKey("CLOUDBURROW_FILESTORE_ENDPOINT")},
	{"DATASTREAM", envKey("CLOUDBURROW_DATASTREAM_ENDPOINT")},
	{"WORKSTATIONS", envKey("CLOUDBURROW_WORKSTATIONS_ENDPOINT")},
	{"WORKSTATIONS_CA", envKey("CLOUDBURROW_WORKSTATIONS_CA_FILE")},
	{"MANAGEDKAFKA", envKey("CLOUDBURROW_MANAGEDKAFKA_ENDPOINT")},
	{"MANAGEDKAFKA_BROKERS", envKey("CLOUDBURROW_MANAGEDKAFKA_BROKERS")},
	{"MANAGEDKAFKA_MTLS", envKey("CLOUDBURROW_MANAGEDKAFKA_MTLS_BROKERS")},
	{"MANAGEDKAFKA_CA", envKey("CLOUDBURROW_MANAGEDKAFKA_CA_FILE")},
	{"TRACE", envKey("CLOUDBURROW_TRACE_ENDPOINT")},
}

// normalizeEndpoint reduces an address to host:port, so that
// "http://127.0.0.1:9000/storage/v1/" and "localhost:9000" compare equal.
// Loopback and unspecified hosts are one host: the port is what tells two
// local instances apart.
func normalizeEndpoint(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.Index(s, "://"); i >= 0 {
		s = s[i+3:]
	}
	if i := strings.Index(s, "/"); i >= 0 {
		s = s[:i]
	}
	host, port, err := net.SplitHostPort(s)
	if err != nil {
		return s
	}
	if strings.HasSuffix(host, ".localhost") {
		host = "localhost" // RFC 6761: loopback, as gcloud-setup writes run's
	}
	switch host {
	case "localhost", "127.0.0.1", "::1", "0.0.0.0", "::", "":
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port)
}

// targetMismatches compares the harness's endpoints (by variable, without
// the prefix) with the CLI's report for the same flags. It returns how many
// it compared and one line per disagreement. A variable the harness sets
// and the CLI does not report is a disagreement too: that instance does not
// serve what the harness was told it does.
func targetMismatches(harness, env map[string]string, st targetStatus) (compared int, problems []string) {
	for _, e := range targetEndpoints {
		want := strings.TrimSpace(harness[e.harness])
		if want == "" {
			continue
		}
		compared++
		got := e.reported(env, st)
		switch {
		case got == "":
			problems = append(problems, fmt.Sprintf("CLOUDBURROW_TEST_%s=%s, but the CLI's instance reports no such endpoint", e.harness, want))
		case normalizeEndpoint(got) != normalizeEndpoint(want):
			problems = append(problems, fmt.Sprintf("CLOUDBURROW_TEST_%s=%s, but the CLI's instance has it at %s", e.harness, want, got))
		}
	}
	// The ADC fixture lives in the instance directory, so it names the
	// instance whatever its ports.
	if want := strings.TrimSpace(harness["CREDENTIALS"]); want != "" {
		compared++
		if got := env["GOOGLE_APPLICATION_CREDENTIALS"]; filepath.Clean(got) != filepath.Clean(want) {
			problems = append(problems, fmt.Sprintf("CLOUDBURROW_TEST_CREDENTIALS=%s, but the CLI's instance has %s", want, got))
		}
	}
	return compared, problems
}

// checkTarget is the whole check: the CLI's `env --format json` and
// `status --format json` output for CLOUDBURROW_TEST_CLI_ARGS against the
// harness's variables. It fails when anything disagrees, and when nothing
// could be compared, since then nothing ties the CLI to the harness.
func checkTarget(harness map[string]string, cliArgs []string, envJSON, statusJSON []byte) error {
	var env map[string]string
	if err := json.Unmarshal(envJSON, &env); err != nil {
		return fmt.Errorf("`cloudburrow env %s --format json` printed no JSON object (%v): %s", strings.Join(cliArgs, " "), err, envJSON)
	}
	var st targetStatus
	if err := json.Unmarshal(statusJSON, &st); err != nil {
		return fmt.Errorf("`cloudburrow status %s --format json` printed no JSON object (%v): %s", strings.Join(cliArgs, " "), err, statusJSON)
	}
	compared, problems := targetMismatches(harness, env, st)
	var b strings.Builder
	fmt.Fprintf(&b, "CLOUDBURROW_TEST_CLI_ARGS=%q names instance %q", strings.Join(cliArgs, " "), st.Instance)
	switch {
	case len(problems) > 0:
		fmt.Fprintf(&b, ", which is not the instance the harness's endpoints name:\n  %s\n", strings.Join(problems, "\n  "))
	case compared == 0:
		b.WriteString(", but no CLOUDBURROW_TEST_ endpoint is set to check it against (set CLOUDBURROW_TEST_CONTROL)\n")
	default:
		return nil
	}
	b.WriteString("the CLI- and gcloud-driving tests would reach another instance; nothing ran. " +
		"Take CLOUDBURROW_TEST_CLI_ARGS and the endpoints from one `eval \"$(scripts/compat-env.sh <the instance's flags>)\"` (test/compat/README.md)")
	return errors.New(b.String())
}

// gcloudOverrides are the gcloud api_endpoint_overrides properties
// `cloudburrow gcloud-setup` writes, with the harness variables naming the
// same endpoint, the first one set vouching for it. Logging is also vouched
// for by RUN_LOGGING: the run shard exports Cloud Logging under that name
// only, so the Logging suite stays in served, and without it the run
// shard's gcloud sessions dropped the logging override and `gcloud run
// services logs read` went to logging.googleapis.com (#1333, CI run
// 38794283268). RUN_LOGGING is not target-checked, but the override it
// vouches for must still equal it, so an in-cluster address fails rather
// than passes.
var gcloudOverrides = []struct {
	property string
	harness  []string
}{
	// RUN_STORAGE too, for the same reason as RUN_LOGGING: `gcloud run
	// deploy --source` uploads its source in the run shard (#1347).
	// And the SINK_ names, which the emulators shard exports for the
	// Logging sinks' tests beside BigQuery (#1404). LOGGING_RESOURCEMANAGER:
	// the served shard's Resource Manager, for the Logging folder tests.
	// FIRESTORE_STORAGE: the emulators shard's, for Firestore's exports (#1500).
	{"storage", []string{"STORAGE", "RUN_STORAGE", "SINK_STORAGE", "FIRESTORE_STORAGE"}},
	{"pubsub", []string{"PUBSUB", "SINK_PUBSUB"}},
	{"cloudkms", []string{"KMS"}},
	// IAM Credentials is the metadata server's (#303), which gcloud-setup
	// names since its configuration turned credentials on (#3385).
	{"iamcredentials", []string{"METADATA"}},
	{"kmsinventory", []string{"KMS"}},
	{"secretmanager", []string{"SECRETS"}},
	{"cloudtasks", []string{"TASKS"}},
	{"cloudscheduler", []string{"SCHEDULER"}},
	{"logging", []string{"LOGGING", "RUN_LOGGING", "SINK_LOGGING"}},
	{"observability", []string{"LOGGING", "RUN_LOGGING", "SINK_LOGGING"}},
	{"cloudresourcemanager", []string{"RESOURCEMANAGER", "LOGGING_RESOURCEMANAGER", "RUN_RESOURCEMANAGER"}},
	{"iam", []string{"RESOURCEMANAGER"}},
	// Cloud Identity groups (#1812), on the Resource Manager port.
	{"cloudidentity", []string{"RESOURCEMANAGER"}},
	{"policytroubleshooter", []string{"RESOURCEMANAGER"}},
	// Cloud Asset Inventory's IAM policy analysis (#2112), on the Resource
	// Manager port.
	{"cloudasset", []string{"RESOURCEMANAGER"}},
	// The Organization Policy API v2 (#1890), on the Resource Manager port.
	{"orgpolicy", []string{"RESOURCEMANAGER"}},
	// The Cloud Quotas API (#2030), on the Resource Manager port.
	{"cloudquotas", []string{"RESOURCEMANAGER"}},
	// Cloud Billing (#2109), on the Resource Manager port.
	{"cloudbilling", []string{"RESOURCEMANAGER"}},
	{"serviceusage", []string{"SERVICEUSAGE", "RUN_SERVICEUSAGE"}},
	{"apikeys", []string{"APIKEYS", "RUN_APIKEYS"}},
	// The Cloud Storage companion APIs (#1957), each on its own port.
	{"storagebatchoperations", []string{"STORAGE_BATCH"}},
	{"storageinsights", []string{"STORAGE_INSIGHTS"}},
	// gcloud's Storage Transfer property is `transfer` (#1975).
	{"transfer", []string{"STORAGE_TRANSFER"}},
	{"run", []string{"RUN"}},
	// Served on the Run port (#1347).
	{"artifactregistry", []string{"RUN"}},
	{"cloudbuild", []string{"RUN"}},
	{"containeranalysis", []string{"RUN"}},
	{"cloudfunctions", []string{"RUN"}},
	{"securesourcemanager", []string{"RUN"}},
	{"developerconnect", []string{"RUN"}},
	{"eventarc", []string{"RUN"}},
	{"eventarcpublishing", []string{"RUN"}},
	{"sql", []string{"SQLADMIN"}},
	{"redis", []string{"MEMORYSTORE_ADMIN"}},
	{"memorystore", []string{"MEMORYSTORE_ADMIN"}},
	{"backupdr", []string{"BACKUPDR"}},
	{"privateca", []string{"PRIVATECA"}},
	{"container", []string{"GKE"}},
	// GKE Hub (#2357 round 5): fleets and their servicedirectory feature, on
	// the Kubernetes Engine port.
	{"gkehub", []string{"GKE"}},
	{"monitoring", []string{"MONITORING"}},
	{"compute", []string{"COMPUTE"}},
	// Cloud DNS (#2350), on the Compute port under /dns/v1/.
	{"dns", []string{"COMPUTE"}},
	// Service Directory (#2357), at its own port since round 4.
	{"servicedirectory", []string{"SERVICEDIRECTORY"}},
	// Network Connectivity (#2400), on the Compute port at its root.
	{"networkconnectivity", []string{"COMPUTE"}},
	{"workflows", []string{"WORKFLOWS"}},
	{"workflowexecutions", []string{"WORKFLOWS"}},
	{"parametermanager", []string{"PARAMETERMANAGER"}},
	{"apphub", []string{"APPHUB"}},
	// Dataproc (#2162): gcloud dataproc's REST, on the Dataproc port.
	{"dataproc", []string{"DATAPROC"}},
	// Dataflow (#2215): gcloud dataflow's REST, on the Dataflow port.
	{"dataflow", []string{"DATAFLOW"}},
	// Database Migration Service (#2252): gcloud database-migration's REST.
	{"datamigration", []string{"DATAMIGRATION"}},
	// Datastream (#3040): gcloud datastream's REST.
	{"datastream", []string{"DATASTREAM"}},
	// Cloud Workstations (#3374): gcloud workstations' REST, on the port
	// that also serves the workstations' hosts.
	{"workstations", []string{"WORKSTATIONS"}},
	// Managed Service for Apache Kafka (#2358): gcloud managed-kafka's REST.
	{"managedkafka", []string{"MANAGEDKAFKA"}},
	{"alloydb", []string{"ALLOYDB"}},
	{"file", []string{"FILESTORE"}},
	// Bigtable's admin REST API, on the Bigtable front's port (#1440).
	{"bigtableadmin", []string{"BIGTABLE"}},
	// Spanner's admin REST API and the Firestore Admin API (#1461).
	{"spanner", []string{"SPANNER_REST"}},
	{"firestore", []string{"FIRESTORE"}},
	{"datastore", []string{"DATASTORE"}},
	// Vertex AI's Model Registry and Endpoints, on the local AI endpoint
	// (#1940).
	{"aiplatform", []string{"PREDICTION"}},
}

// gcloudRestrictConfig checks a configuration `cloudburrow gcloud-setup`
// wrote against the harness and keeps only the endpoint overrides the
// harness vouches for. An override naming another endpoint than the
// harness's for its service is a problem, and the test must not run; one
// for a service the harness has no endpoint for is replaced by a local
// refusal (#1975): the harness's Resource Manager's, which answers it with
// CloudBurrow's message, or a closed loopback port. It was dropped, which
// left gcloud at that API's googleapis.com default, held back only by the
// egress guard (#1957's transfer commands reached it so). gcloud-setup's
// own refusals are kept when they name the harness's Resource Manager.
// Everything outside [api_endpoint_overrides] is kept as written.
func gcloudRestrictConfig(conf string, harness map[string]string) (string, []string) {
	want := map[string]string{}
	for _, o := range gcloudOverrides {
		for _, v := range o.harness {
			if want[o.property] = strings.TrimSpace(harness[v]); want[o.property] != "" {
				break
			}
		}
	}
	var out strings.Builder
	var problems []string
	in := false
	sc := bufio.NewScanner(strings.NewReader(conf))
	for sc.Scan() {
		line := sc.Text()
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "[") {
			in = t == "[api_endpoint_overrides]"
		} else if k, v, ok := strings.Cut(t, "="); in && ok {
			k, v = strings.TrimSpace(k), strings.TrimSpace(v)
			h, known := want[k]
			refusal := "http://127.0.0.1:1/"
			if rm := strings.TrimSpace(harness["RESOURCEMANAGER"]); rm != "" {
				refusal = "http://" + normalizeEndpoint(rm) + unserved.PathPrefix + k + "/"
			}
			switch {
			case !known || h == "":
				if !strings.Contains(v, unserved.PathPrefix) || normalizeEndpoint(v) != normalizeEndpoint(refusal) {
					line = k + " = " + refusal
				}
			case normalizeEndpoint(h) != normalizeEndpoint(v):
				problems = append(problems, fmt.Sprintf("gcloud-setup wrote %s = %s, but the harness's endpoint for it is %s", k, v, h))
				continue
			}
		}
		out.WriteString(line + "\n")
	}
	return out.String(), problems
}

// gcloudTargetEnv is the environment a gcloud-driving test runs gcloud and
// `cloudburrow gcloud-setup` in: base without any variable that could point
// gcloud at another instance or project, such as the endpoint overrides and
// project an `eval "$(cloudburrow env)"` for another instance exported, which
// gcloud prefers to any configuration: every CLOUDSDK_*, GOOGLE_*, GCE_* and
// BOTO_* variable and every *_EMULATOR_HOST, as bq's and `env`'s sessions
// already drop. The test adds its own CLOUDSDK_CONFIG and
// CLOUDSDK_ACTIVE_CONFIG_NAME.
func gcloudTargetEnv(base []string) []string {
	var env []string
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "CLOUDSDK_") || strings.HasPrefix(k, "GOOGLE_") || strings.HasPrefix(k, "GCE_") ||
			strings.HasPrefix(k, "BOTO_") || strings.HasSuffix(k, "_EMULATOR_HOST") {
			continue
		}
		env = append(env, kv)
	}
	return env
}
