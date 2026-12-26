package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/unserved"
)

func TestGcloudSetupWritesOnlyItsOwnConfiguration(t *testing.T) {
	testGcloudSetup(t, t.TempDir(), t.TempDir())
}

// The configuration holds file paths (credential_file_override) beside the
// endpoints, and a temporary directory's random name can contain a port's
// digits, as ".../TestGcloudSetupWritesOnlyItsOwnConfiguration2432190042/"
// did (#921). The endpoint checks compare parsed values, so such a path
// neither fails nor satisfies them.
func TestGcloudSetupEndpointChecksIgnorePortDigitsInPaths(t *testing.T) {
	gdir := filepath.Join(t.TempDir(), "gcloud-9004")
	stateDir := filepath.Join(t.TempDir(), "state-9004-9001")
	conf := testGcloudSetup(t, gdir, stateDir)
	// The paths really do carry the digits, so a substring check on "9004"
	// would have failed here.
	if !strings.Contains(conf, "9004") {
		t.Fatalf("the configuration does not contain the state dir path:\n%s", conf)
	}
}

// parseGcloudConfig reads gcloud's INI format into section -> key -> value.
func parseGcloudConfig(t *testing.T, conf string) map[string]map[string]string {
	t.Helper()
	sections := map[string]map[string]string{}
	var cur map[string]string
	for _, line := range strings.Split(conf, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case line == "" || strings.HasPrefix(line, "#"):
		case strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]"):
			name := line[1 : len(line)-1]
			if sections[name] == nil {
				sections[name] = map[string]string{}
			}
			cur = sections[name]
		default:
			k, v, ok := strings.Cut(line, "=")
			if !ok || cur == nil {
				t.Fatalf("unparsable configuration line %q:\n%s", line, conf)
			}
			cur[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	return sections
}

// testGcloudSetup runs gcloud-setup and teardown with gcloud's configuration
// in gdir and the instance state in stateDir, and returns the configuration
// it wrote.
func testGcloudSetup(t *testing.T, gdir, stateDir string) string {
	t.Helper()
	t.Setenv("CLOUDSDK_CONFIG", gdir)
	// A user's existing gcloud state, which must not change.
	_ = os.MkdirAll(filepath.Join(gdir, "configurations"), 0o755)
	def := filepath.Join(gdir, "configurations", "config_default")
	_ = os.WriteFile(def, []byte("[core]\nproject = my-real-project\n"), 0o644)
	active := filepath.Join(gdir, "active_config")
	_ = os.WriteFile(active, []byte("default"), 0o644)

	args := []string{"--name", "gcs", "--state-dir", stateDir, "--services", "storage,pubsub,tasks,secretmanager,scheduler,run"}
	var out, errOut bytes.Buffer
	if err := runGcloudSetup(args, &out, &errOut); err != nil {
		t.Fatalf("gcloud-setup: %v\n%s", err, errOut.String())
	}
	// And bq's flags file (#3441), which names this instance's endpoint.
	rc := filepath.Join(stateDir, "gcs", bigqueryRCName)
	// And the metadata variables bq's launcher reads, as `env` exports
	// them (TestGcloudSetupExportsEnvsBqVariables compares the values).
	want := "export CLOUDSDK_ACTIVE_CONFIG_NAME=cloudburrow-gcs\nexport BIGQUERYRC=" + shellQuote(rc) + "\n"
	for _, n := range []string{"GCE_METADATA_ROOT", "GCE_METADATA_HOST", "GCE_METADATA_IP"} {
		want += "export " + n + "=127.0.0.1:9005\n"
	}
	if got := out.String(); got != want {
		t.Errorf("stdout = %q, want %q", got, want)
	}
	if !strings.Contains(errOut.String(), "with the configuration alone, bq asks metadata.google.internal and calls bigquery.googleapis.com") {
		t.Errorf("gcloud-setup does not say what bq does without the export lines:\n%s", errOut.String())
	}
	if b, err := os.ReadFile(rc); err != nil || !strings.HasPrefix(string(b), "--api=http://") || !strings.Contains(string(b), "\n--project_id=") {
		t.Errorf("bq's flags file = %q, %v", b, err)
	}
	b, err := os.ReadFile(filepath.Join(gdir, "configurations", "config_cloudburrow-gcs"))
	if err != nil {
		t.Fatal(err)
	}
	conf := string(b)
	sections := parseGcloudConfig(t, conf)
	// Exactly the Verified gcloud endpoints: Cloud Run's v1 API (#1293) at
	// run.localhost, so gcloud's {region}- host still resolves; Resource
	// Manager is always served, so written whatever --services selects (#682),
	// and at cloudresourcemanager.localhost for regional tag bindings (#1350).
	wantOverrides := map[string]string{
		"storage":              "http://127.0.0.1:9001/storage/v1/",
		"pubsub":               "http://127.0.0.1:9002/",
		"cloudtasks":           "http://127.0.0.1:9003/",
		"secretmanager":        "http://127.0.0.1:9006/",
		"cloudresourcemanager": "http://cloudresourcemanager.localhost:9007/",
		"serviceusage":         "http://127.0.0.1:9023/",
		"apikeys":              "http://127.0.0.1:9029/",
		// The Cloud Storage companion APIs (#1957), served with Cloud Storage.
		"transfer":               "http://127.0.0.1:9037/",
		"storagebatchoperations": "http://127.0.0.1:9035/",
		"storageinsights":        "http://127.0.0.1:9036/",
		"iam":                    "http://127.0.0.1:9007/",
		"cloudidentity":          "http://127.0.0.1:9007/",
		"policytroubleshooter":   "http://127.0.0.1:9007/",
		"cloudasset":             "http://127.0.0.1:9007/",
		"orgpolicy":              "http://127.0.0.1:9007/",
		"cloudquotas":            "http://127.0.0.1:9007/",
		"cloudbilling":           "http://127.0.0.1:9007/",
		"cloudscheduler":         "http://127.0.0.1:9008/",
		"run":                    "http://run.localhost:9004/",
		// Artifact Registry and Cloud Build on the Run port (#1347).
		"artifactregistry": "http://127.0.0.1:9004/",
		"cloudbuild":       "http://127.0.0.1:9004/",
		"cloudfunctions":   "http://127.0.0.1:9004/",
		// Secure Source Manager under its prefix on the Run port (#1527).
		"securesourcemanager": "http://127.0.0.1:9004/securesourcemanager/",
		// Developer Connect under its prefix on the Run port (#1546).
		"developerconnect":  "http://127.0.0.1:9004/developerconnect/",
		"containeranalysis": "http://127.0.0.1:9004/containeranalysis/",
		// Eventarc under its prefix on the Run port (#1877).
		"eventarc":           "http://127.0.0.1:9004/eventarc/",
		"eventarcpublishing": "http://127.0.0.1:9004/eventarcpublishing/",
		// IAM Credentials at the metadata server (#303), for
		// --impersonate-service-account now that gcloud sends a
		// credential (#3385).
		"iamcredentials": "http://127.0.0.1:9005/",
	}
	// Every other override of the pinned gcloud is the local refusal on the
	// Resource Manager port (#1975), so none is left at googleapis.com.
	local := map[string]string{}
	for k, v := range sections["api_endpoint_overrides"] {
		if v == unserved.URL("http://127.0.0.1:9007", k) {
			continue
		}
		local[k] = v
	}
	if !reflect.DeepEqual(local, wantOverrides) {
		t.Errorf("api_endpoint_overrides pointed here = %v, want %v:\n%s", local, wantOverrides, conf)
	}
	for _, p := range unserved.GcloudOverrides() {
		if _, ok := sections["api_endpoint_overrides"][p]; !ok {
			t.Errorf("gcloud's %s override is not written, so gcloud would call Google for it", p)
		}
	}
	if got := sections["auth"]["token_host"]; !strings.HasPrefix(got, "http://127.0.0.1:") {
		t.Errorf("auth/token_host = %q, want this instance's token endpoint", got)
	}
	if p := sections["core"]["project"]; p == "" {
		t.Errorf("configuration sets no core/project:\n%s", conf)
	}
	// Without both, gcloud probes metadata.google.internal (#2038).
	if sections["core"]["check_gce_metadata"] != "false" || sections["metrics"]["environment"] == "" {
		t.Errorf("configuration leaves gcloud's GCE probe on (core/check_gce_metadata, metrics/environment):\n%s", conf)
	}
	auth := sections["auth"]
	// gcloud sends its own credential (#3385): Secret Manager serves a
	// payload only to a credential this instance issued.
	if auth["disable_credentials"] != "false" {
		t.Errorf("auth/disable_credentials = %q, want false:\n%s", auth["disable_credentials"], conf)
	}

	if f := auth["credential_file_override"]; !strings.HasPrefix(f, stateDir+string(filepath.Separator)) {
		t.Errorf("auth/credential_file_override = %q, want a file under %s", f, stateDir)
	} else {
		// An authorized_user credential: with a service account loaded,
		// gcloud's google-auth looks up its Regional Access Boundary at
		// iamcredentials.googleapis.com (#2303).
		var cred struct {
			Type     string `json:"type"`
			TokenURI string `json:"token_uri"`
		}
		b, err := os.ReadFile(f)
		if err != nil || json.Unmarshal(b, &cred) != nil || cred.Type != "authorized_user" || cred.TokenURI != sections["auth"]["token_host"] {
			t.Errorf("auth/credential_file_override %s is not an authorized_user refreshed at auth/token_host (%v): %s", f, err, b)
		}
	}
	if d, _ := os.ReadFile(def); string(d) != "[core]\nproject = my-real-project\n" {
		t.Errorf("the default configuration changed: %q", d)
	}
	if a, _ := os.ReadFile(active); string(a) != "default" {
		t.Errorf("active_config changed: %q", a)
	}

	// Teardown removes it, and a second teardown is harmless.
	for i := 0; i < 2; i++ {
		out.Reset()
		if err := runGcloudTeardown(args, &out, &errOut); err != nil {
			t.Fatalf("teardown %d: %v", i+1, err)
		}
		want := "unset CLOUDSDK_ACTIVE_CONFIG_NAME\nif [ \"${BIGQUERYRC:-}\" = " + shellQuote(filepath.Join(stateDir, "gcs", bigqueryRCName)) +
			" ]; then unset BIGQUERYRC; fi\n"
		for _, n := range []string{"GCE_METADATA_ROOT", "GCE_METADATA_HOST", "GCE_METADATA_IP"} {
			want += "if [ \"${" + n + ":-}\" = 127.0.0.1:9005 ]; then unset " + n + "; fi\n"
		}
		if out.String() != want {
			t.Errorf("teardown stdout = %q", out.String())
		}
	}
	if _, err := os.Stat(filepath.Join(gdir, "configurations", "config_cloudburrow-gcs")); !os.IsNotExist(err) {
		t.Errorf("the configuration survived teardown: %v", err)
	}
	if _, err := os.Stat(def); err != nil {
		t.Errorf("teardown touched the default configuration: %v", err)
	}
	return conf
}

// A configuration of the same name the user wrote themselves is never
// overwritten or deleted.
func TestGcloudSetupLeavesAForeignConfigurationAlone(t *testing.T) {
	gdir := t.TempDir()
	t.Setenv("CLOUDSDK_CONFIG", gdir)
	p := filepath.Join(gdir, "configurations", "config_cloudburrow-mine")
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	_ = os.WriteFile(p, []byte("[core]\nproject = hand-made\n"), 0o644)
	args := []string{"--name", "mine", "--state-dir", t.TempDir()}
	var out, errOut bytes.Buffer
	if err := runGcloudSetup(args, &out, &errOut); err == nil {
		t.Error("setup overwrote a configuration it did not write")
	}
	if err := runGcloudTeardown(args, &out, &errOut); err == nil {
		t.Error("teardown removed a configuration it did not write")
	}
	if b, _ := os.ReadFile(p); string(b) != "[core]\nproject = hand-made\n" {
		t.Errorf("the hand-made configuration changed: %q", b)
	}
}

// TestGcloudSetupExportsEnvsBqVariables (#3441): every variable gcloud-setup
// exports beside the configuration's name is one `env` exports, with the
// same value, and every one of `env`'s that bq or gcloud needs and no gcloud
// configuration can set (gcloudSetupEnvNames) is among them, so the two
// commands cannot drift. Teardown unsets exactly what setup exported, and
// only while it still has that value.
func TestGcloudSetupExportsEnvsBqVariables(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("CLOUDSDK_CONFIG", t.TempDir())
	args := []string{"--name", "cmp", "--state-dir", stateDir, "--services", "storage,bigquery", "--port-base", "26000"}
	var out, errOut bytes.Buffer
	if err := runGcloudSetup(args, &out, &errOut); err != nil {
		t.Fatalf("gcloud-setup: %v\n%s", err, errOut.String())
	}
	setup := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		kv, ok := strings.CutPrefix(line, "export ")
		if !ok {
			t.Fatalf("gcloud-setup printed %q", line)
		}
		n, v, _ := strings.Cut(kv, "=")
		setup[n] = strings.Trim(v, "'")
	}
	var env map[string]string
	if err := json.Unmarshal([]byte(runEnvFormat(t, append([]string{"--offline"}, args...), "json")), &env); err != nil {
		t.Fatal(err)
	}
	for n, v := range setup {
		if n == "CLOUDSDK_ACTIVE_CONFIG_NAME" {
			continue
		}
		if env[n] != v {
			t.Errorf("gcloud-setup exports %s=%q, env %q", n, v, env[n])
		}
	}
	for _, n := range gcloudSetupEnvNames {
		if env[n] == "" {
			t.Errorf("env does not export %s", n)
		}
		if _, ok := setup[n]; !ok {
			t.Errorf("gcloud-setup does not export %s, which env does", n)
		}
	}
	if !strings.HasPrefix(setup["GCE_METADATA_ROOT"], "127.0.0.1:26") {
		t.Errorf("GCE_METADATA_ROOT = %q, not this instance's metadata port", setup["GCE_METADATA_ROOT"])
	}

	out.Reset()
	if err := runGcloudTeardown(args, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	for n, v := range setup {
		if n == "CLOUDSDK_ACTIVE_CONFIG_NAME" {
			continue
		}
		if line := "if [ \"${" + n + ":-}\" = " + shellQuote(v) + " ]; then unset " + n + "; fi\n"; !strings.Contains(out.String(), line) {
			t.Errorf("teardown does not unset %s only while it is %q:\n%s", n, v, out.String())
		}
	}
}
