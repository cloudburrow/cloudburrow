package repo

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// scripts/compat-env.sh is the one supported way to set the compat harness's
// environment from a running instance, for a developer and for CI (#711).
// The suites read 48 CLOUDBURROW_TEST_* variables while the README named 13,
// so a contributor's run skipped most of what they changed and looked green.
// These tests keep the script, the suites, the README and the workflows in
// step.

// compatEnvExceptions are the CLOUDBURROW_TEST_* variables in test/compat
// that the script deliberately does not set, because no running instance
// has a value for them: each is a test-mode switch or a fixture a job makes
// for itself. Each must still be listed in test/compat/README.md.
var compatEnvExceptions = map[string]string{
	// The pinned media files CI fetches before the egress cage (#2389,
	// test/compat/testdata/media.tsv); no instance reports them.
	"CLOUDBURROW_TEST_MEDIA": "CI's directory of the tests' pinned media; unset, the tests fetch them",
	// The image Vertex AI Pipelines' tasks run (#2173), which must already
	// be on the host's Docker; no instance reports what the host holds.
	"CLOUDBURROW_TEST_PIPELINE_IMAGE": "opt-in: an image on the host's Docker for pipeline tasks (default python:3-alpine)",
	// The bounded log burst for the AlloyDB collector (#2810), a load run
	// on purpose; no instance reports how much load to put on it.
	"CLOUDBURROW_TEST_ALLOYDB_LOG_BURST": "opt-in load: <MB/s>,<seconds> of auto_explain plans for TestAlloyDBLogBurst2810",
	// The instance under test is a `-tags onnx` build whose BigQuery
	// imports ONNX models (#1711); no instance reports which build it is.
	"CLOUDBURROW_TEST_ONNX": "opt-in switch: the instance is an onnx build run with ONNXRUNTIME_LIB",
	// The host may pull the 1.8 GB apache/spark image for BigQuery's Spark
	// procedures (#2104); no instance reports what the host may pull.
	"CLOUDBURROW_TEST_SPARK": "opt-in switch: the host may pull the apache/spark image and run Spark procedures",
	// The host is a Mac with Apple silicon whose GPU a test may use, and
	// may download about 800 MB of models and runtimes (#2155); no instance
	// reports what the host may download.
	// An instance on the stand-in remote compute host (#2209): the
	// stand-in is a container scripts/remote-compute-standin.sh starts, and
	// no instance reports the container it runs in.
	"CLOUDBURROW_TEST_REMOTE_STANDIN": "set by scripts/remote-compute-standin.sh: the stand-in host's container name",
	"CLOUDBURROW_TEST_REMOTE_INGRESS": "set by hand with CLOUDBURROW_TEST_REMOTE_STANDIN: the remote instance's --port-ingress, forwarded from the host",
	"CLOUDBURROW_TEST_METAL":          "opt-in switch: darwin/arm64 host deploys GGUF and MLX models on the Apple GPU",
	// Test data, not an instance: internal/isoconformance downloads ISO's
	// conformance files only when it is set (#1754).
	"CLOUDBURROW_TEST_DOWNLOADS": "opt-in switch: tests may download test data not cached yet",
	// Restart probes: which half of a probe a run is, and where the probe
	// keeps what it wrote. ci.yml sets them around a stop and an up.
	"CLOUDBURROW_TEST_KMS_PROBE":                "restart probe fixture file",
	"CLOUDBURROW_TEST_SECRETS_PROBE":            "restart probe fixture file",
	"CLOUDBURROW_TEST_TASKS_PROBE":              "restart probe fixture file",
	"CLOUDBURROW_TEST_SCHEDULER_PROBE":          "restart probe fixture file",
	"CLOUDBURROW_TEST_WORKFLOWS_PROBE":          "restart probe fixture file",
	"CLOUDBURROW_TEST_GKE_LOGS_PROBE":           "restart probe fixture file",
	"CLOUDBURROW_TEST_COMPUTE_REOPEN_PROBE":     "restart probe fixture file",
	"CLOUDBURROW_TEST_COMPUTE_TUNNELS_PROBE":    "restart probe fixture file",
	"CLOUDBURROW_TEST_METADATA_BOOT_PROBE":      "restart probe fixture file",
	"CLOUDBURROW_TEST_STORAGE_RESTART_PROBE":    "restart probe mode and fixture file",
	"CLOUDBURROW_TEST_STORAGE_VERSIONING_PROBE": "builtin storage-server restart probe mode and file",
	"CLOUDBURROW_TEST_CLOUDSQL_SETUP":           "restart probe setup switch",
	"CLOUDBURROW_TEST_FIRESTORE_SETUP":          "restart probe setup switch",
	"CLOUDBURROW_TEST_DATASTORE_EXPECT":         "restart probe expectation (present or absent)",
	"CLOUDBURROW_TEST_FIRESTORE_EXPECT":         "restart probe expectation (present or absent)",
	"CLOUDBURROW_TEST_KMS_EXPECT":               "restart probe expectation (present or absent)",
	"CLOUDBURROW_TEST_MEMORYSTORE_EXPECT":       "restart probe expectation (present or absent)",
	"CLOUDBURROW_TEST_MYSQL_EXPECT":             "restart probe expectation (present or absent)",
	"CLOUDBURROW_TEST_CLOUDSQL_EXPECT":          "restart probe expectation (present or absent)",
	"CLOUDBURROW_TEST_SECRETS_EXPECT":           "restart probe expectation (present or absent)",
	"CLOUDBURROW_TEST_TASKS_EXPECT":             "restart probe expectation (present or absent)",
	"CLOUDBURROW_TEST_SCHEDULER_EXPECT":         "restart probe expectation (present or absent)",
	"CLOUDBURROW_TEST_WORKFLOWS_EXPECT":         "restart probe expectation (present or absent)",
	"CLOUDBURROW_TEST_GKE_LOGS_EXPECT":          "restart probe expectation (present or absent)",
	"CLOUDBURROW_TEST_COMPUTE_REOPEN_EXPECT":    "restart probe expectation (present or absent; crash for a developer's check after a killed run)",
	"CLOUDBURROW_TEST_COMPUTE_TUNNELS_EXPECT":   "restart probe expectation (present or absent; crash for a developer's check after a killed run)",
	"CLOUDBURROW_TEST_METADATA_BOOT_EXPECT":     "restart probe expectation (present or absent; crash for a developer's check after a killed run)",
	"CLOUDBURROW_TEST_DATAPROC_HDFS_SETUP":      "restart probe setup switch",
	"CLOUDBURROW_TEST_DATAPROC_HDFS_EXPECT":     "restart probe expectation (present)",
	// The image the Cloud Build arbitrary-step tests run (#1382), when the
	// default alpine:3.20 is not to be pulled; a host choice, not an
	// instance's.
	"CLOUDBURROW_TEST_STEP_IMAGE": "host fixture: an image already on the machine",
	// Google's Cloud SQL Auth Proxy binary (#1421), which `make
	// cloud-sql-proxy` downloads and checks; a host tool, as gcloud is, but
	// no instance has it.
	"CLOUDBURROW_TEST_CLOUD_SQL_PROXY": "host fixture: the pinned binary make cloud-sql-proxy downloads",
	// The registry test (#1383) deploys from the pushed image unless this
	// is set, which skips only that slower Cloud Run step.
	"CLOUDBURROW_TEST_VISION_LABELS": "opt-in switch: the label test downloads an 18.6 MB model",
	"CLOUDBURROW_TEST_VISION_DETECT": "opt-in switch: the detection test downloads 14 MB of models",
	"CLOUDBURROW_TEST_TIMESFM":       "opt-in switch: the instance starts BigQuery's TimesFM and downloads its 925 MB checkpoint",
	// The gated models' fixture (#2295): a fake hub and a stub model on
	// the instance; it accepts no licence and downloads no checkpoint.
	"CLOUDBURROW_TEST_GATED_MODEL_FIXTURE": "fixture: the instance's fake hub and stub model for BigQuery's gated models",
	"CLOUDBURROW_TEST_SKIP_RUN_PULL":       "opt-out switch: skips the Cloud Run pull of the registry test",
	// Model Garden's Hugging Face deploy test (#1840) downloads 1.3 GB of
	// models and runs 6 GB of engine images, beyond a CI shard's budget.
	"CLOUDBURROW_TEST_HF_DEPLOY": "opt-in switch: the Model Garden deploy tests download 1.3 GB of models, 6 GB of images and the Python runtimes' packages",
	// An opt-in switch for a slow test no CI shard runs (#678).
	"CLOUDBURROW_TEST_FUNCTIONS": "opt-in switch",
	// The signed URL tests' key and account, for the builtin storage-server
	// started with --signing-cert; an instance has neither.
	"CLOUDBURROW_TEST_SIGNING_KEY":   "fixture for the builtin storage-server",
	"CLOUDBURROW_TEST_SIGNING_EMAIL": "fixture for the builtin storage-server",
	// The workloads' namespace, which defaults to the one every instance
	// uses; set only for an instance configured with another.
	"CLOUDBURROW_TEST_NAMESPACE": "defaults to the instance default",
	// Whether the vulnerability scanner must be prefetched (#1917): CI's run
	// shard sets it after prefetching; an instance does not say.
	"CLOUDBURROW_TEST_OSV_REQUIRED": "opt-in switch: the scanning tests fail rather than skip without the prefetched scanner",
	// The tools shim and sink, built once by ci.yml's test-binaries job
	// rather than in every compat part; an instance has no binaries.
	"CLOUDBURROW_TEST_TOOLS_PREBUILT": "host fixture: a directory with the prebuilt tools shim and sink",
	// The SDK suites' box (test/tools/sdkbox, #2174), built once by
	// test-binaries; an instance has no binaries.
	"CLOUDBURROW_TEST_SDKBOX": "host fixture: the prebuilt test/tools/sdkbox runner",
	// The block round the instance's kind nodes (test/tools/kindblock,
	// #2390): its directory, which the harness starts before up.
	"CLOUDBURROW_TEST_KIND_EGRESS": "host fixture: test/tools/kindblock's directory (its logs and expected file)",
	// compat.test's own cage (test/tools/gocage, #2389): the sink's log,
	// which only the cage sets, and the escape probe's switch, which only
	// ci.yml's storage shard sets; an instance has neither.
	"CLOUDBURROW_TEST_GOCAGE_LOG":   "set by test/tools/gocage inside its cage: the sink's log",
	"CLOUDBURROW_TEST_GOCAGE_PROBE": "opt-in switch: ci.yml's storage shard runs the cage's escape probe",
}

var compatVarRE = regexp.MustCompile(`CLOUDBURROW_TEST_[A-Z0-9_]*[A-Z0-9]`)

// compatVars returns every CLOUDBURROW_TEST_* variable named in test/compat,
// in any file, whatever its build tags, but the README that documents them.
func compatVars(t *testing.T) map[string]bool {
	t.Helper()
	root := filepath.Join("..", "compat")
	readme := filepath.Join(root, "README.md")
	vars := map[string]bool{}
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || path == readme {
			return err
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, v := range compatVarRE.FindAllString(string(b), -1) {
			vars[v] = true
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(vars) == 0 {
		t.Fatal("found no CLOUDBURROW_TEST_* variable in test/compat")
	}
	return vars
}

func compatEnvScript(t *testing.T) (bash, script string) {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is not on PATH")
	}
	script, err = filepath.Abs(filepath.Join("..", "..", "scripts", "compat-env.sh"))
	if err != nil {
		t.Fatal(err)
	}
	return bash, script
}

// compatEnvList is what the script says it sets.
func compatEnvList(t *testing.T) map[string]bool {
	t.Helper()
	bash, script := compatEnvScript(t)
	out, err := exec.Command(bash, script, "--list").Output()
	if err != nil {
		t.Fatalf("compat-env.sh --list: %v", err)
	}
	list := map[string]bool{}
	for _, v := range strings.Fields(string(out)) {
		list[v] = true
	}
	return list
}

func sortedKeys(m map[string]bool) []string {
	var s []string
	for k := range m {
		s = append(s, k)
	}
	sort.Strings(s)
	return s
}

// A variable a suite reads is either set by the script or a listed
// exception, and the README names it: otherwise a suite added with a new
// variable skips on every developer's instance, and nobody notices.
func TestCompatEnvCoversEveryHarnessVariable(t *testing.T) {
	vars := compatVars(t)
	list := compatEnvList(t)
	for _, v := range sortedKeys(vars) {
		if !list[v] && compatEnvExceptions[v] == "" {
			t.Errorf("%s is read in test/compat but scripts/compat-env.sh does not set it; add it there, "+
				"or, if no instance has a value for it, to compatEnvExceptions with the reason", v)
		}
	}
	for _, v := range sortedKeys(list) {
		if !vars[v] {
			t.Errorf("scripts/compat-env.sh sets %s, which nothing in test/compat reads", v)
		}
		if compatEnvExceptions[v] != "" {
			t.Errorf("%s is both set by scripts/compat-env.sh and listed as an exception", v)
		}
	}
	for v := range compatEnvExceptions {
		if !vars[v] {
			t.Errorf("compatEnvExceptions lists %s, which nothing in test/compat reads", v)
		}
	}

	readme, err := os.ReadFile(filepath.Join("..", "compat", "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	documented := map[string]bool{}
	for _, v := range compatVarRE.FindAllString(string(readme), -1) {
		documented[v] = true
	}
	for _, v := range sortedKeys(vars) {
		if !documented[v] {
			t.Errorf("test/compat/README.md does not list %s", v)
		}
	}
	for _, stale := range []string{"OS-assigned, so two", "--state-dir ./state &"} {
		if strings.Contains(string(readme), stale) {
			t.Errorf("test/compat/README.md still says %q", stale)
		}
	}
	if !strings.Contains(string(readme), "scripts/compat-env.sh") {
		t.Error("test/compat/README.md does not point to scripts/compat-env.sh")
	}
}

// compatEnvFixture writes a recorded instance: its instance directory, with
// the files `up` leaves there, and `env` and `status` output naming it.
func compatEnvFixture(t *testing.T, edit func(env map[string]string)) (dir, envFile, statusFile string) {
	t.Helper()
	dir = filepath.Join(t.TempDir(), "state", "ct")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	write("credentials.json", "{}\n")
	write("kubeconfig", "apiVersion: v1\n")
	write("admin-token", "fixture-admin-token\n")
	// A detached instance stamps each line of its log (#1193).
	// The embeddings line of the last local AI block names the same
	// endpoint for CLOUDBURROW_TEST_EMBEDDINGS (#1765); an earlier up's
	// block is ignored.
	write("up.log", "starting\nlocal AI:  http://127.0.0.1:9001\n  embeddings: not loaded (x)\n"+
		"2026-10-15T10:31:31.107839Z local AI:  http://127.0.0.1:9020\n  model:   m\n"+
		"2026-10-15T10:31:31.107900Z   embeddings: POST /v1/projects/{p}/locations/{l}/publishers/google/models/e:predict\n")
	write("up.json", `{"pid": 1, "control": "127.0.0.1:50001", "log": "`+filepath.Join(dir, "up.log")+`",
  "endpoints": {"control": "127.0.0.1:50001", "metadata": "127.0.0.1:9005", "console": "127.0.0.1:9090",
    "tasks": "127.0.0.1:9003", "secretmanager": "127.0.0.1:9006", "run": "127.0.0.1:50002"}, "iamEnforcement": "on"}`)
	env := map[string]string{
		"GOOGLE_APPLICATION_CREDENTIALS":              filepath.Join(dir, "credentials.json"),
		"GOOGLE_CLOUD_PROJECT":                        "ct-local",
		"STORAGE_EMULATOR_HOST":                       "http://127.0.0.1:50003",
		"PUBSUB_EMULATOR_HOST":                        "127.0.0.1:50004",
		"CLOUDBURROW_SCHEDULER_ENDPOINT":              "127.0.0.1:9008",
		"CLOUDBURROW_MEMORYSTORE_ENDPOINT":            "127.0.0.1:9021",
		"CLOUDBURROW_KMS_ENDPOINT":                    "127.0.0.1:9018",
		"CLOUDBURROW_LOGGING_ENDPOINT":                "127.0.0.1:9009",
		"CLOUDBURROW_RESOURCEMANAGER_ENDPOINT":        "127.0.0.1:9007",
		"CLOUDBURROW_SERVICEUSAGE_ENDPOINT":           "127.0.0.1:9023",
		"CLOUDBURROW_APIKEYS_ENDPOINT":                "127.0.0.1:9029",
		"CLOUDBURROW_STORAGEBATCHOPERATIONS_ENDPOINT": "127.0.0.1:9035",
		"CLOUDBURROW_STORAGEINSIGHTS_ENDPOINT":        "127.0.0.1:9036",
		"CLOUDBURROW_STORAGETRANSFER_ENDPOINT":        "127.0.0.1:9037",
		"SPANNER_EMULATOR_HOST":                       "127.0.0.1:9013",
		"CLOUDBURROW_SPANNER_REST_ENDPOINT":           "http://127.0.0.1:9022",
		"DATASTORE_EMULATOR_HOST":                     "127.0.0.1:9011",
		"FIRESTORE_EMULATOR_HOST":                     "127.0.0.1:9010",
		"CLOUDBURROW_FIRESTORE_MONGODB_ENDPOINT":      "127.0.0.1:9026",
		"CLOUDBURROW_FIRESTORE_MONGODB_CA_FILE":       "/state/ct/firestore-mongodb-ca.pem",
		"BIGTABLE_EMULATOR_HOST":                      "127.0.0.1:9012",
		"REDIS_HOST":                                  "127.0.0.1",
		"REDIS_PORT":                                  "9016",
		"MYSQL_HOST":                                  "127.0.0.1",
		"MYSQL_PORT":                                  "9017",
		"MYSQL_PASSWORD":                              "fixture-'pw'",
		"PGHOST":                                      "127.0.0.1",
		"PGPASSWORD":                                  "fixture-pg",
		"PGPORT":                                      "9019",
		"CLOUDBURROW_SQLADMIN_ENDPOINT":               "127.0.0.1:9020",
		"CLOUDBURROW_CLOUDSQL_CONNECTOR_ENDPOINT":     "127.0.0.1:3307",
		"CLOUDBURROW_BACKUPDR_ENDPOINT":               "127.0.0.1:9024",
		"CLOUDBURROW_PRIVATECA_ENDPOINT":              "127.0.0.1:9028",
		"CLOUDBURROW_GKE_ENDPOINT":                    "127.0.0.1:9030",
		"CLOUDBURROW_DATATRANSFER_ENDPOINT":           "127.0.0.1:9034",
		"CLOUDBURROW_FIREBASERULES_ENDPOINT":          "127.0.0.1:9043",
		"CLOUDBURROW_MONITORING_ENDPOINT":             "127.0.0.1:9033",
		"CLOUDBURROW_COMPUTE_ENDPOINT":                "127.0.0.1:9031",
		"CLOUDBURROW_CLOUDDNS_SERVER":                 "127.0.0.1:9077",
		"CLOUDBURROW_SERVICEDIRECTORY_ENDPOINT":       "127.0.0.1:9079",
		"CLOUDBURROW_BIGQUERY_ENDPOINT":               "http://127.0.0.1:9014",
		"CLOUDBURROW_BIGQUERY_STORAGE_ENDPOINT":       "127.0.0.1:9015",
		"CLOUDBURROW_ANALYTICSHUB_ENDPOINT":           "127.0.0.1:9042",
		"CLOUDBURROW_DATALINEAGE_ENDPOINT":            "127.0.0.1:9081",
		"CLOUDBURROW_WORKFLOWS_ENDPOINT":              "127.0.0.1:9038",
		"CLOUDBURROW_PARAMETERMANAGER_ENDPOINT":       "127.0.0.1:9047",
		"CLOUDBURROW_DATAFORM_ENDPOINT":               "127.0.0.1:9058",
		"CLOUDBURROW_DATAPROC_ENDPOINT":               "127.0.0.1:9066",
		"CLOUDBURROW_DATAFLOW_ENDPOINT":               "127.0.0.1:9074",
		"CLOUDBURROW_DATAMIGRATION_ENDPOINT":          "127.0.0.1:9076",
		"CLOUDBURROW_APPHUB_ENDPOINT":                 "127.0.0.1:9048",
		"CLOUDBURROW_ALLOYDB_ENDPOINT":                "127.0.0.1:9063",
		"CLOUDBURROW_ALLOYDB_CONNECTOR_ENDPOINT":      "127.0.0.1:55433",
		"CLOUDBURROW_ALLOYDB_TLS_ENDPOINT":            "127.0.0.1:55463",
		"CLOUDBURROW_ALLOYDB_CA_FILE":                 "/state/ct/alloydb-ca.pem",
		"CLOUDBURROW_ALLOYDB_OMNI_RELAY_ENDPOINT":     "127.0.0.1:55464",
		"CLOUDBURROW_ALLOYDB_OMNI_KEYS_DIR":           "/state/ct/alloydb-ml-keys",
		"CLOUDBURROW_FILESTORE_ENDPOINT":              "127.0.0.1:9071",
		"CLOUDBURROW_DATASTREAM_ENDPOINT":             "127.0.0.1:9082",
		"CLOUDBURROW_WORKSTATIONS_ENDPOINT":           "127.0.0.1:9083",
		"CLOUDBURROW_WORKSTATIONS_CA_FILE":            "/state/ct/workstations-ca.pem",
		"CLOUDBURROW_MANAGEDKAFKA_ENDPOINT":           "127.0.0.1:9078",
		"CLOUDBURROW_MANAGEDKAFKA_BROKERS":            "127.0.0.1:9092",
		"CLOUDBURROW_MANAGEDKAFKA_MTLS_BROKERS":       "127.0.0.1:9192",
		"CLOUDBURROW_MANAGEDKAFKA_CA_FILE":            "/state/ct/managedkafka-ca.pem",
		"CLOUDBURROW_TRACE_ENDPOINT":                  "127.0.0.1:9052",
	}
	if edit != nil {
		edit(env)
	}
	b, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	envFile = filepath.Join(t.TempDir(), "env.json")
	statusFile = filepath.Join(t.TempDir(), "status.json")
	if err := os.WriteFile(envFile, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statusFile, []byte(`{"schema_version": 3, "state": "ready", "cluster": {"name": "cloudburrow-ct"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir, envFile, statusFile
}

// runCompatEnv runs the script with the recorded sources, --plain, and
// returns its exit status, the variables it printed, and its stderr.
func runCompatEnv(t *testing.T, envFile, statusFile string, extra ...string) (int, map[string]string, string) {
	t.Helper()
	bash, script := compatEnvScript(t)
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq is not on PATH")
	}
	args := append([]string{script, "--plain", "--env-json", envFile, "--status-json", statusFile,
		"--cli", "/opt/cb/bin/cloudburrow", "--gcloud", "/opt/gcloud/bin/gcloud", "--tofu", "/opt/tofu"}, extra...)
	cmd := exec.Command(bash, args...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, line := range strings.Split(strings.TrimRight(string(out), "\n"), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			got[k] = v
		}
	}
	return code, got, stderr.String()
}

// Every variable the script can set comes out of a recorded instance, from
// the source ci.yml's shards used to read it from inline.
func TestCompatEnvFromARecordedInstance(t *testing.T) {
	dir, envFile, statusFile := compatEnvFixture(t, nil)
	flags := []string{"--", "--name", "ct", "--state-dir", filepath.Dir(dir), "--cors-allow-origin", "https://app.test:8443,https://b.test", "--appengine-url", "http://127.0.0.1:18506"}
	code, got, stderr := runCompatEnv(t, envFile, statusFile, append([]string{"--strict"}, flags...)...)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	want := map[string]string{
		"CREDENTIALS":              filepath.Join(dir, "credentials.json"),
		"KUBECONFIG":               filepath.Join(dir, "kubeconfig"),
		"CLUSTER":                  "cloudburrow-ct",
		"CONTROL":                  "127.0.0.1:50001",
		"METADATA":                 "127.0.0.1:9005",
		"CONSOLE":                  "127.0.0.1:9090",
		"ADMIN_TOKEN":              "fixture-admin-token",
		"CLI":                      "/opt/cb/bin/cloudburrow",
		"CLI_ARGS":                 "--name ct --state-dir " + filepath.Dir(dir) + " --cors-allow-origin https://app.test:8443,https://b.test --appengine-url http://127.0.0.1:18506",
		"STORAGE":                  "http://127.0.0.1:50003",
		"CORS_ORIGIN":              "https://app.test:8443",
		"PUBSUB":                   "127.0.0.1:50004",
		"TASKS":                    "127.0.0.1:9003",
		"SECRETS":                  "127.0.0.1:9006",
		"SCHEDULER":                "127.0.0.1:9008",
		"RUN":                      "127.0.0.1:50002",
		"KMS":                      "127.0.0.1:9018",
		"LOGGING":                  "127.0.0.1:9009",
		"RESOURCEMANAGER":          "127.0.0.1:9007",
		"SERVICEUSAGE":             "127.0.0.1:9023",
		"APIKEYS":                  "127.0.0.1:9029",
		"RUN_APIKEYS":              "127.0.0.1:9029",
		"STORAGE_BATCH":            "127.0.0.1:9035",
		"STORAGE_INSIGHTS":         "127.0.0.1:9036",
		"STORAGE_TRANSFER":         "127.0.0.1:9037",
		"RUN_STORAGE":              "http://127.0.0.1:50003",
		"RUN_PUBSUB":               "127.0.0.1:50004",
		"RUN_FIRESTORE":            "127.0.0.1:9010",
		"RUN_DATASTORE":            "127.0.0.1:9011",
		"RUN_GKE":                  "127.0.0.1:9030",
		"RUN_MEMORYSTORE_ADMIN":    "127.0.0.1:9021",
		"RUN_KMS":                  "127.0.0.1:9018",
		"RUN_LOCALAI":              "127.0.0.1:9020",
		"RUN_SCHEDULER":            "127.0.0.1:9008",
		"RUN_LOGGING":              "127.0.0.1:9009",
		"RUN_TRACE":                "127.0.0.1:9052",
		"RUN_BIGQUERY":             "http://127.0.0.1:9014",
		"RUN_SQLADMIN":             "127.0.0.1:9020",
		"TASKS_LOGGING":            "127.0.0.1:9009",
		"BIGQUERY_RESOURCEMANAGER": "127.0.0.1:9007",
		"LOGGING_RESOURCEMANAGER":  "127.0.0.1:9007",
		"RUN_RESOURCEMANAGER":      "127.0.0.1:9007",
		"SQL_RESOURCEMANAGER":      "127.0.0.1:9007",
		"RUN_MYSQL":                "127.0.0.1:9017",
		"RUN_SERVICEUSAGE":         "127.0.0.1:9023",
		"SQL_SERVICEUSAGE":         "127.0.0.1:9023",
		"GKE_SERVICEUSAGE":         "127.0.0.1:9023",
		"SPANNER":                  "127.0.0.1:9013",
		"DATASTORE":                "127.0.0.1:9011",
		"FIRESTORE":                "127.0.0.1:9010",
		"BIGTABLE":                 "127.0.0.1:9012",
		"MEMORYSTORE":              "127.0.0.1:9016",
		"MEMORYSTORE_ADMIN":        "127.0.0.1:9021",
		"MEMORYSTORE_PROJECT":      "ct-local",
		"MYSQL":                    "127.0.0.1:9017",
		"MYSQL_PASSWORD":           "fixture-'pw'",
		"CLOUDSQL":                 "127.0.0.1:9019",
		"CLOUDSQL_PASSWORD":        "fixture-pg",
		"SQLADMIN":                 "127.0.0.1:9020",
		"CLOUDSQL_CONNECTOR":       "127.0.0.1:3307",
		"BACKUPDR":                 "127.0.0.1:9024",
		"PRIVATECA":                "127.0.0.1:9028",
		"GKE":                      "127.0.0.1:9030",
		"ANALYTICSHUB":             "127.0.0.1:9042",
		"DATALINEAGE":              "127.0.0.1:9081",
		"MONITORING":               "127.0.0.1:9033",
		"PUBSUB_MONITORING":        "127.0.0.1:9033",
		"WORKFLOWS":                "127.0.0.1:9038",
		"PARAMETERMANAGER":         "127.0.0.1:9047",
		"DATAFORM":                 "127.0.0.1:9058",
		"DATAPROC":                 "127.0.0.1:9066",
		"DATAFLOW":                 "127.0.0.1:9074",
		"DATAMIGRATION":            "127.0.0.1:9076",
		"APPHUB":                   "127.0.0.1:9048",
		"ALLOYDB":                  "127.0.0.1:9063",
		"ALLOYDB_CONNECTOR":        "127.0.0.1:55433",
		"ALLOYDB_TLS":              "127.0.0.1:55463",
		"ALLOYDB_CA":               "/state/ct/alloydb-ca.pem",
		"ALLOYDB_OMNI_RELAY":       "127.0.0.1:55464",
		"ALLOYDB_OMNI_KEYS":        "/state/ct/alloydb-ml-keys",
		"FILESTORE":                "127.0.0.1:9071",
		"DATASTREAM":               "127.0.0.1:9082",
		"WORKSTATIONS":             "127.0.0.1:9083",
		"WORKSTATIONS_CA":          "/state/ct/workstations-ca.pem",
		"MANAGEDKAFKA":             "127.0.0.1:9078",
		"MANAGEDKAFKA_BROKERS":     "127.0.0.1:9092",
		"MANAGEDKAFKA_MTLS":        "127.0.0.1:9192",
		"MANAGEDKAFKA_CA":          "/state/ct/managedkafka-ca.pem",
		"TRACE":                    "127.0.0.1:9052",
		"COMPUTE":                  "127.0.0.1:9031",
		"CLOUDDNS":                 "127.0.0.1:9077",
		"SERVICEDIRECTORY":         "127.0.0.1:9079",
		"DATATRANSFER":             "127.0.0.1:9034",
		"FIREBASERULES":            "127.0.0.1:9043",
		"BIGQUERY":                 "http://127.0.0.1:9014",
		"BIGQUERY_STORAGE":         "127.0.0.1:9015",
		"BIGQUERY_PROJECT":         "ct-local",
		"LOCALAI":                  "127.0.0.1:9020",
		"PREDICTION":               "127.0.0.1:9020",
		"EMBEDDINGS":               "127.0.0.1:9020",
		"GCLOUD":                   "/opt/gcloud/bin/gcloud",
		"TOFU":                     "/opt/tofu",
		"SPANNER_REST":             "http://127.0.0.1:9022",
		"FIRESTORE_MONGODB":        "127.0.0.1:9026",
		"FIRESTORE_MONGODB_CA":     "/state/ct/firestore-mongodb-ca.pem",
		"SINK_LOGGING":             "127.0.0.1:9009",
		"STORAGE_LOGGING":          "127.0.0.1:9009",
		"SINK_STORAGE":             "http://127.0.0.1:50003",
		"SINK_PUBSUB":              "127.0.0.1:50004",
		"FIRESTORE_STORAGE":        "http://127.0.0.1:50003",
		"CMEK_KMS":                 "127.0.0.1:9018",
		"SQL_PRIVATECA":            "127.0.0.1:9028",
		"SQL_COMPUTE":              "127.0.0.1:9031",
		"MEMORYSTORE_COMPUTE":      "127.0.0.1:9031",
		"FILESTORE_BACKUPDR":       "127.0.0.1:9024",
		"RUN_COMPUTE":              "127.0.0.1:9031",
		"MEMORYSTORE_PRIVATECA":    "127.0.0.1:9028",
		"CLOUDSQL_SECRETS":         "127.0.0.1:9006",
		"NOPUBSUB_STORAGE":         "http://127.0.0.1:50003",
		"SQL_LOGGING":              "127.0.0.1:9009",
		"SQL_MONITORING":           "127.0.0.1:9033",
		"ALLOYDB_BIGQUERY":         "http://127.0.0.1:9014",
		"RUN_MONITORING":           "127.0.0.1:9033",
		"APPENGINE_URL":            "http://127.0.0.1:18506",
		"SCALE_RUN":                "127.0.0.1:50002",
		"SCALE_SECRETS":            "127.0.0.1:9006",
		"IAM_ENFORCEMENT":          "on",

		// A group of its own, so its long name leaves the others' alignment.
		"MEMORYSTORE_RESOURCEMANAGER": "127.0.0.1:9007",
		"FIRESTORE_RESOURCEMANAGER":   "127.0.0.1:9007",
		"BQML_STORAGE":                "http://127.0.0.1:50003",
		"VM_STORAGE":                  "http://127.0.0.1:50003",
	}
	list := compatEnvList(t)
	if len(want) != len(list) {
		t.Errorf("the script lists %d variables; this test checks %d", len(list), len(want))
	}
	for k, v := range want {
		name := "CLOUDBURROW_TEST_" + k
		if !list[name] {
			t.Errorf("%s is not in --list", name)
		}
		if got[name] != v {
			t.Errorf("%s = %q, want %q", name, got[name], v)
		}
	}
	if len(got) != len(want) {
		t.Errorf("printed %d variables, want %d: %v", len(got), len(want), got)
	}

	// --only selects, with or without the prefix, in the order given.
	code, got, stderr = runCompatEnv(t, envFile, statusFile, "--strict", "--only", "STORAGE,CLOUDBURROW_TEST_PUBSUB")
	if code != 0 || len(got) != 2 || got["CLOUDBURROW_TEST_STORAGE"] == "" || got["CLOUDBURROW_TEST_PUBSUB"] == "" {
		t.Errorf("--only STORAGE,CLOUDBURROW_TEST_PUBSUB: exit %d, %v, %s", code, got, stderr)
	}
	// A name the script does not know is a usage error, not a silent skip.
	if code, _, stderr = runCompatEnv(t, envFile, statusFile, "--only", "STORAGE,NOPE"); code != 2 || !strings.Contains(stderr, "CLOUDBURROW_TEST_NOPE") {
		t.Errorf("--only with an unknown name: exit %d, %s", code, stderr)
	}
}

// The export form survives eval, quotes and all.
func TestCompatEnvExportsEvaluate(t *testing.T) {
	_, envFile, statusFile := compatEnvFixture(t, nil)
	bash, script := compatEnvScript(t)
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq is not on PATH")
	}
	out, err := exec.Command(bash, "-c", `set -e; e=$("$1" --strict --only MYSQL_PASSWORD,STORAGE --env-json "$2" --status-json "$3"); eval "$e"; `+
		`printf '%s|%s' "$CLOUDBURROW_TEST_MYSQL_PASSWORD" "$(printenv CLOUDBURROW_TEST_STORAGE)"`,
		"x", script, envFile, statusFile).CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if string(out) != "fixture-'pw'|http://127.0.0.1:50003" {
		t.Errorf("after eval: %q", out)
	}
}

// --strict is the per-shard check ci.yml used to do inline: a missing value
// or a port of 0 fails, naming the variable. Without it, the variable is
// left out and named on stderr, so a developer's tests for it skip.
func TestCompatEnvStrictFailsOnAMissingValue(t *testing.T) {
	_, envFile, statusFile := compatEnvFixture(t, func(env map[string]string) { delete(env, "PUBSUB_EMULATOR_HOST") })
	code, _, stderr := runCompatEnv(t, envFile, statusFile, "--strict", "--only", "STORAGE,PUBSUB")
	if code == 0 || !strings.Contains(stderr, "CLOUDBURROW_TEST_PUBSUB is empty") {
		t.Errorf("a missing PUBSUB_EMULATOR_HOST: exit %d, stderr %q", code, stderr)
	}
	code, got, stderr := runCompatEnv(t, envFile, statusFile, "--only", "STORAGE,PUBSUB")
	if code != 0 || got["CLOUDBURROW_TEST_STORAGE"] == "" || len(got) != 1 || !strings.Contains(stderr, "CLOUDBURROW_TEST_PUBSUB") {
		t.Errorf("without --strict: exit %d, %v, stderr %q", code, got, stderr)
	}

	_, envFile, statusFile = compatEnvFixture(t, func(env map[string]string) { env["CLOUDBURROW_KMS_ENDPOINT"] = "127.0.0.1:0" })
	code, _, stderr = runCompatEnv(t, envFile, statusFile, "--strict", "--only", "KMS")
	if code == 0 || !strings.Contains(stderr, "unbound port: CLOUDBURROW_TEST_KMS=127.0.0.1:0") {
		t.Errorf("a port of 0: exit %d, stderr %q", code, stderr)
	}

	// The connectors' listeners are exported only when moved off their
	// default ports, so --strict leaves them out rather than failing
	// (managedkafka's parts, main's run 47033607547).
	_, envFile, statusFile = compatEnvFixture(t, func(env map[string]string) {
		delete(env, "CLOUDBURROW_CLOUDSQL_CONNECTOR_ENDPOINT")
		delete(env, "CLOUDBURROW_ALLOYDB_CONNECTOR_ENDPOINT")
	})
	code, got, stderr = runCompatEnv(t, envFile, statusFile, "--strict", "--only", "STORAGE,CLOUDSQL_CONNECTOR,ALLOYDB_CONNECTOR")
	if code != 0 || got["CLOUDBURROW_TEST_STORAGE"] == "" || len(got) != 1 {
		t.Errorf("connectors at their default ports: exit %d, %v, stderr %q", code, got, stderr)
	}

	dir, envFile, statusFile := compatEnvFixture(t, nil)
	if err := os.Remove(filepath.Join(dir, "admin-token")); err != nil {
		t.Fatal(err)
	}
	code, _, stderr = runCompatEnv(t, envFile, statusFile, "--strict", "--only", "ADMIN_TOKEN")
	if code == 0 || !strings.Contains(stderr, "CLOUDBURROW_TEST_ADMIN_TOKEN is empty") {
		t.Errorf("no admin token: exit %d, stderr %q", code, stderr)
	}
}

// The workflows set the script's variables through the script, never by an
// inline jq of their own, which is how ci.yml and the README drifted apart.
func TestWorkflowsSetCompatEnvThroughTheScript(t *testing.T) {
	list := compatEnvList(t)
	assign := regexp.MustCompile(`(CLOUDBURROW_TEST_[A-Z0-9_]*[A-Z0-9])=\$\(`)
	for _, file := range []string{"ci.yml", "arm64.yml"} {
		_, jobs := workflowJobs(t, file)
		for name, job := range jobs {
			for _, m := range assign.FindAllStringSubmatch(job, -1) {
				if list[m[1]] {
					t.Errorf("%s job %s sets %s itself; take it from scripts/compat-env.sh", file, name, m[1])
				}
			}
		}
	}
	_, ci := workflowJobs(t, "ci.yml")
	for _, want := range []string{
		`COMPAT_ENV=$(scripts/compat-env.sh --strict --only "$TEST_VARS"`,
		`scripts/compat-env.sh --strict --plain --only "$PROBE_VARS"`,
		`scripts/compat-env.sh --strict --plain --only STORAGE,PUBSUB,RUN`,
		// The browser step's variables, and per shard only the services
		// that shard's instance serves, which its browser tests read back
		// through the official clients: --strict would fail elsewhere (#895).
		`BROWSER_VARS=CONSOLE,CONTROL,ADMIN_TOKEN,CLUSTER,CREDENTIALS` + "\n",
		`if [ "$SHARD" = emulators ]; then BROWSER_VARS+=,DATASTORE,FIRESTORE,BIGTABLE,SPANNER,KMS,DATATRANSFER,ANALYTICSHUB,BIGQUERY; fi`,
		`if [ "$SHARD" = memorystore ]; then BROWSER_VARS+=,MEMORYSTORE_ADMIN,MEMORYSTORE_PROJECT; fi`,
		`if [ "$SHARD" = storage ]; then BROWSER_VARS+=,LOGGING,STORAGE,PUBSUB,TASKS,SCHEDULER,RESOURCEMANAGER,SERVICEUSAGE,APIKEYS,STORAGE_BATCH,STORAGE_INSIGHTS,STORAGE_TRANSFER,KUBECONFIG,MONITORING; fi`,
		`if [ "$SHARD" = run ] || [ "$SHARD" = crossservice ]; then BROWSER_VARS+=,RUN,KMS,SECRETS,LOGGING,BIGQUERY,BIGQUERY_PROJECT,RUN_SERVICEUSAGE,WORKFLOWS,STORAGE,MONITORING,KUBECONFIG,RUN_FIRESTORE,RUN_DATASTORE,DATAFORM; fi`,
		`if [ "$SHARD" = sql ]; then BROWSER_VARS+=,SQLADMIN,BACKUPDR,SECRETS,COMPUTE,STORAGE,ALLOYDB,KMS; fi`,
		`if [ "$SHARD" = remotehosts ]; then BROWSER_VARS+=,KUBECONFIG; fi`,
		`scripts/compat-env.sh --strict --only "$BROWSER_VARS"`,
	} {
		if !strings.Contains(ci["compat"], want) {
			t.Errorf("ci.yml's compat job does not run %q", want)
		}
	}
	verify, err := os.ReadFile(filepath.Join("..", "..", "scripts", "verify-local.sh"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`BROWSER_VARS=CONSOLE,CONTROL,ADMIN_TOKEN,CLUSTER,CREDENTIALS` + "\n",
		`if [ "$shard" = emulators ]; then BROWSER_VARS+=,DATASTORE,FIRESTORE,BIGTABLE,SPANNER,KMS,DATATRANSFER,ANALYTICSHUB,BIGQUERY; fi`,
		`if [ "$shard" = memorystore ]; then BROWSER_VARS+=,MEMORYSTORE_ADMIN,MEMORYSTORE_PROJECT; fi`,
		`if [ "$shard" = storage ]; then BROWSER_VARS+=,LOGGING,STORAGE,PUBSUB,TASKS,SCHEDULER,RESOURCEMANAGER,SERVICEUSAGE,APIKEYS,STORAGE_BATCH,STORAGE_INSIGHTS,STORAGE_TRANSFER,KUBECONFIG,MONITORING; fi`,
		`if [ "$shard" = run ] || [ "$shard" = crossservice ]; then BROWSER_VARS+=,RUN,KMS,SECRETS,LOGGING,BIGQUERY,BIGQUERY_PROJECT,RUN_SERVICEUSAGE,WORKFLOWS,STORAGE,MONITORING,KUBECONFIG,RUN_FIRESTORE,RUN_DATASTORE,DATAFORM; fi`,
		`if [ "$shard" = sql ]; then BROWSER_VARS+=,SQLADMIN,BACKUPDR,SECRETS,COMPUTE,STORAGE,ALLOYDB,KMS; fi`,
		`if [ "$shard" = remotehosts ]; then BROWSER_VARS+=,KUBECONFIG; fi`,
		`scripts/compat-env.sh --only "$BROWSER_VARS"`,
	} {
		if !strings.Contains(string(verify), want) {
			t.Errorf("scripts/verify-local.sh's browser suite does not run %q", want)
		}
	}
	if !strings.Contains(ci["check"], "shellcheck -s bash .github/scripts/*.sh scripts/compat-env.sh") {
		t.Error("ci.yml's check job does not shellcheck scripts/compat-env.sh as bash")
	}
	_, arm := workflowJobs(t, "arm64.yml")
	if !strings.Contains(arm["cluster"], "scripts/compat-env.sh --strict --only STORAGE,PUBSUB") {
		t.Error("arm64.yml does not take its endpoints from scripts/compat-env.sh")
	}
}

// CLOUDBURROW_TEST_CLI_ARGS always names the instance and its state
// directory (#927): flags without them would let a test's `cloudburrow`
// resolve the default instance. The missing ones come from the instance
// directory env reports; a flag the tests would split is refused; and
// --plain says its unquoted lines must not be sourced.
func TestCompatEnvCLIArgsNameTheInstance(t *testing.T) {
	dir, envFile, statusFile := compatEnvFixture(t, nil)
	state := filepath.Dir(dir)
	for _, c := range []struct {
		flags []string
		want  string
	}{
		{nil, "--name ct --state-dir " + state},
		{[]string{"--services", "storage"}, "--services storage --name ct --state-dir " + state},
		{[]string{"--name", "ct"}, "--name ct --state-dir " + state},
		{[]string{"--state-dir=" + state}, "--state-dir=" + state + " --name ct"},
		{[]string{"--name", "ct", "--state-dir", state}, "--name ct --state-dir " + state},
	} {
		code, got, stderr := runCompatEnv(t, envFile, statusFile, append([]string{"--strict", "--only", "CLI_ARGS", "--"}, c.flags...)...)
		if code != 0 || got["CLOUDBURROW_TEST_CLI_ARGS"] != c.want {
			t.Errorf("flags %q: exit %d, CLI_ARGS %q, want %q; %s", c.flags, code, got["CLOUDBURROW_TEST_CLI_ARGS"], c.want, stderr)
		}
		if !strings.Contains(stderr, "CLOUDBURROW_TEST_CLI_ARGS is not shell-quoted in --plain output") {
			t.Errorf("flags %q: --plain did not warn that CLI_ARGS is unquoted: %q", c.flags, stderr)
		}
	}

	code, _, stderr := runCompatEnv(t, envFile, statusFile, "--only", "CLI_ARGS", "--", "--name", "ct", "--state-dir", "/a dir")
	if code == 0 || !strings.Contains(stderr, `the flag "/a dir" contains whitespace`) {
		t.Errorf("a flag with a space: exit %d, %s", code, stderr)
	}

	// No instance directory to take them from: refused, not guessed.
	_, envFile, statusFile = compatEnvFixture(t, func(env map[string]string) { delete(env, "GOOGLE_APPLICATION_CREDENTIALS") })
	code, _, stderr = runCompatEnv(t, envFile, statusFile, "--only", "CLI_ARGS")
	if code == 0 || !strings.Contains(stderr, "name no --name and --state-dir") {
		t.Errorf("no instance directory: exit %d, %s", code, stderr)
	}
}

// CLOUDBURROW_TEST_EMBEDDINGS is set only when the last up loaded the
// embedding runtime (#1765): a default build's `embeddings: not loaded`
// leaves it unset, so its tests skip rather than meet a 501.
func TestCompatEnvEmbeddingsOnlyWhenLoaded(t *testing.T) {
	dir, envFile, statusFile := compatEnvFixture(t, nil)
	log := "local AI:  http://127.0.0.1:9001\n  embeddings: POST /v1/x:predict\n" +
		"2026-10-15T10:31:31.107839Z local AI:  http://127.0.0.1:9020\n" +
		"2026-10-15T10:31:31.107900Z   embeddings: not loaded (every :predict answers 501)\n"
	if err := os.WriteFile(filepath.Join(dir, "up.log"), []byte(log), 0o600); err != nil {
		t.Fatal(err)
	}
	code, got, stderr := runCompatEnv(t, envFile, statusFile, "--only", "EMBEDDINGS,LOCALAI")
	if code != 0 || got["CLOUDBURROW_TEST_EMBEDDINGS"] != "" || got["CLOUDBURROW_TEST_LOCALAI"] != "127.0.0.1:9020" {
		t.Errorf("exit %d, %v, %s", code, got, stderr)
	}
	if !strings.Contains(stderr, "CLOUDBURROW_TEST_EMBEDDINGS") {
		t.Errorf("the unset variable is not named on stderr: %s", stderr)
	}
}

// Without --cli, CLOUDBURROW_TEST_CLI is the checkout's bin/cloudburrow, else
// the bin/cloudburrow-onnx that `make build-onnx` writes (#1651: the
// EmbedContent suites run against an onnx build, which has no
// bin/cloudburrow), else cloudburrow on PATH.
func TestCompatEnvDefaultCLI(t *testing.T) {
	bash, script := compatEnvScript(t)
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq is not on PATH")
	}
	_, envFile, statusFile := compatEnvFixture(t, nil)
	src, err := os.ReadFile(script)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	for _, d := range []string{"scripts", "bin"} {
		if err := os.Mkdir(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	copied := filepath.Join(root, "scripts", "compat-env.sh")
	if err := os.WriteFile(copied, src, 0o755); err != nil {
		t.Fatal(err)
	}
	cli := func() string {
		t.Helper()
		cmd := exec.Command(bash, copied, "--plain", "--only", "CLI", "--env-json", envFile, "--status-json", statusFile)
		cmd.Env = append(os.Environ(), "PATH=/usr/bin:/bin:"+filepath.Dir(mustLook(t, "jq")))
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("compat-env.sh: %v", err)
		}
		_, v, _ := strings.Cut(strings.TrimSpace(string(out)), "=")
		return v
	}
	exe := func(name string) {
		if err := os.WriteFile(filepath.Join(root, "bin", name), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	exe("cloudburrow-onnx")
	if got, want := cli(), filepath.Join(root, "bin", "cloudburrow-onnx"); got != want {
		t.Errorf("only an onnx build: CLI %q, want %q", got, want)
	}
	exe("cloudburrow")
	if got, want := cli(), filepath.Join(root, "bin", "cloudburrow"); got != want {
		t.Errorf("both builds: CLI %q, want %q", got, want)
	}
}

func mustLook(t *testing.T, name string) string {
	t.Helper()
	p, err := exec.LookPath(name)
	if err != nil {
		t.Skipf("%s is not on PATH", name)
	}
	return p
}
