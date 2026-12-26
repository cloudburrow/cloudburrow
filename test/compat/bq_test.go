//go:build compat

package compat

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// bq, the Cloud SDK's BigQuery CLI, against the BigQuery emulator (#696).
// Every command runs in a fresh CLOUDSDK_CONFIG and an empty BIGQUERYRC,
// with nothing inherited from the caller's CLOUDSDK_*, GOOGLE_* or GCE_*
// variables, in the tools container with no proxy variable (#2174).
//
// Every API needs a credential the instance issued (#3413). bq's gcloud
// wrapper refuses a command with "You do not currently have an active
// account selected" unless gcloud has a credential or --oauth_access_token
// is on the command line. `cloudburrow env` exports gcloud's
// (CLOUDSDK_AUTH_CREDENTIAL_FILE_OVERRIDE), which the wrapper hands bq.
//
// Measured with bq 2.1.42 (Google Cloud CLI 593.0.0), in the tools container:
//
//   - The exported CLOUDSDK_API_ENDPOINT_OVERRIDES_BIGQUERY is read only with
//     --nouse_google_auth. bq takes gcloud's properties from `gcloud config
//     config-helper`, which fails with no account even with the credential
//     file, and bq then carries on at bigquery.googleapis.com, with the
//     credential's token. --nouse_google_auth makes it read them from `gcloud
//     config list` instead, which needs no account.
//   - --api http://<endpoint> with --project_id works whatever the auth flag,
//     from the command line or from the flags file BIGQUERYRC names. `env`
//     and gcloud-setup export such a file (#3441), so plain bq reaches this
//     instance and nothing else (TestBqPlainThroughTheExportedEnvironment).

// bqToken is the token flag bq's wrapper requires before it runs a command:
// the instance's token (#3413). Only bq's arguments are ever logged, never
// its flags, so the token is not.
func bqToken(t *testing.T) string {
	t.Helper()
	tok, err := theInstanceToken(context.Background())
	if err != nil {
		t.Skip(err)
	}
	return "--oauth_access_token=" + tok
}

type bqSession struct {
	t     *testing.T
	bin   string
	env   []string
	flags []string
}

// newBqSession is bq with the given variables and global flags, in an
// isolated configuration, in the tools container with no proxy variable.
func newBqSession(t *testing.T, vars map[string]string, flags ...string) *bqSession {
	t.Helper()
	bin := bqBinary(t)
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "CLOUDSDK_") && !strings.HasPrefix(kv, "GOOGLE_") &&
			!strings.HasPrefix(kv, "GCE_") && !strings.HasPrefix(kv, "BIGQUERYRC=") {
			env = append(env, kv)
		}
	}
	for k, v := range vars {
		env = append(env, k+"="+v)
	}
	dir := t.TempDir()
	// An empty flags file, unless the variables name one (`cloudburrow
	// env`'s, #3441).
	if _, ok := vars["BIGQUERYRC"]; !ok {
		rc := filepath.Join(dir, "bigqueryrc")
		if err := os.WriteFile(rc, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		env = append(env, "BIGQUERYRC="+rc)
	}
	env = append(env, "CLOUDSDK_CONFIG="+filepath.Join(dir, "gcloud"),
		"CLOUDSDK_CORE_DISABLE_PROMPTS=1", "CLOUDSDK_CORE_DISABLE_USAGE_REPORTING=true",
		"CLOUDSDK_COMPONENT_MANAGER_DISABLE_UPDATE_CHECK=true", "CLOUDSDK_CORE_CHECK_GCE_METADATA=false")
	return &bqSession{t: t, bin: bin, env: withoutProxy(env), flags: flags}
}

// run returns bq's stdout and stderr apart: bq --format=json prints the
// result on stdout, and gcloud's config-helper complaint, when there is one,
// on stderr.
func (b *bqSession) run(extraEnv []string, args ...string) (string, string, error) {
	cmd := exec.Command(b.bin, append(append([]string{}, b.flags...), args...)...)
	cmd.Env = append(append([]string{}, b.env...), extraEnv...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

func (b *bqSession) must(args ...string) string {
	b.t.Helper()
	out, errOut, err := b.run(nil, args...)
	if err != nil {
		b.t.Fatalf("bq %s: %v\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), err, out, errOut)
	}
	return out
}

// exerciseBq drives mk (dataset and table), insert, query and rm through
// bq, and checks each step through the official Go client too, so the
// commands are shown to have reached this emulator.
func exerciseBq(t *testing.T, h *Harness, b *bqSession, dataset string) {
	c, project := bigqueryClient(t, h)
	ds := c.Dataset(dataset)
	t.Cleanup(func() { _ = ds.DeleteWithContents(h.Context()) })

	b.must("mk", "--dataset", project+":"+dataset)
	if _, err := ds.Metadata(h.Context()); err != nil {
		t.Fatalf("the dataset bq made is not in the emulator: %v", err)
	}
	b.must("mk", "--table", dataset+".orders", "id:INTEGER,region:STRING,amount:FLOAT")
	md, err := ds.Table("orders").Metadata(h.Context())
	if err != nil {
		t.Fatalf("the table bq made is not in the emulator: %v", err)
	}
	var cols []string
	for _, f := range md.Schema {
		cols = append(cols, f.Name+":"+string(f.Type))
	}
	if strings.Join(cols, ",") != "id:INTEGER,region:STRING,amount:FLOAT" {
		t.Errorf("bq's schema read back as %v", cols)
	}

	rows := filepath.Join(t.TempDir(), "rows.json")
	if err := os.WriteFile(rows, []byte(`{"id":1,"region":"eu","amount":10}
{"id":2,"region":"eu","amount":5.5}
{"id":3,"region":"us","amount":7}
{"id":4,"region":"us","amount":1}
`), 0o600); err != nil {
		t.Fatal(err)
	}
	b.must("insert", dataset+".orders", rows)

	out := b.must("query", "--nouse_legacy_sql", "--format=json",
		"SELECT region, SUM(amount) AS total, COUNT(*) AS n FROM `"+project+"."+dataset+
			".orders` WHERE amount > 2 GROUP BY region ORDER BY region")
	var got []map[string]string
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &got); err != nil {
		t.Fatalf("bq query printed no JSON rows: %v\n%s", err, out)
	}
	want := []map[string]string{{"region": "eu", "total": "15.5", "n": "2"}, {"region": "us", "total": "7", "n": "1"}}
	if len(got) != len(want) {
		t.Fatalf("bq query returned %v, want %v", got, want)
	}
	for i := range want {
		for k, v := range want[i] {
			if got[i][k] != v {
				t.Errorf("bq query row %d: %s = %q, want %q (%v)", i, k, got[i][k], v, got)
			}
		}
	}

	b.must("rm", "-f", "-t", dataset+".orders")
	if _, err := ds.Table("orders").Metadata(h.Context()); !isNotFound(err) {
		t.Errorf("the table bq removed still answers: %v", err)
	}
	b.must("rm", "-f", "-r", "-d", dataset)
	if _, err := ds.Metadata(h.Context()); !isNotFound(err) {
		t.Errorf("the dataset bq removed still answers: %v", err)
	}
}

// bqEnv is what `cloudburrow env` exports, with its BigQuery override
// checked against the endpoint the harness was given.
func bqEnv(t *testing.T, h *Harness) map[string]string {
	t.Helper()
	endpoint := strings.TrimSuffix(h.Endpoint(EnvBigQuery), "/")
	vars := envVarsFromCLI(t)
	if got := vars["CLOUDSDK_API_ENDPOINT_OVERRIDES_BIGQUERY"]; got != endpoint+"/" {
		t.Fatalf("cloudburrow env exported CLOUDSDK_API_ENDPOINT_OVERRIDES_BIGQUERY=%q, want %q", got, endpoint+"/")
	}
	if vars["CLOUDSDK_CORE_PROJECT"] == "" {
		t.Fatalf("cloudburrow env exported no CLOUDSDK_CORE_PROJECT: %v", vars)
	}
	return vars
}

// TestBqThroughTheExportedOverride (#696): with the variables `cloudburrow
// env` exports, and no other configuration, bq --nouse_google_auth
// --oauth_access_token=<the instance's token> makes a dataset and a table, inserts
// rows, runs a GoogleSQL query and removes both, against the emulator.
func TestBqThroughTheExportedOverride(t *testing.T) {
	h := New(t)
	vars := bqEnv(t, h)
	b := newBqSession(t, vars, "--nouse_google_auth", bqToken(t))
	exerciseBq(t, h, b, strings.ReplaceAll(h.Project(), "-", "_")+"_bqenv")
}

// TestBqThroughTheAPIFlag (#696): with no override in the environment,
// --api http://<endpoint> and --project_id, and the instance's token, are
// enough: bq runs the same commands against the emulator. gcloud's
// config-helper still complains of no account on stderr; --nouse_google_auth
// quiets it.
func TestBqThroughTheAPIFlag(t *testing.T) {
	h := New(t)
	endpoint := strings.TrimSuffix(h.Endpoint(EnvBigQuery), "/")
	_, project := bigqueryClient(t, h)
	b := newBqSession(t, nil, "--api", endpoint, "--project_id", project, bqToken(t))
	for _, kv := range b.env {
		if strings.HasPrefix(kv, "CLOUDSDK_API_ENDPOINT_OVERRIDES_BIGQUERY=") {
			t.Fatalf("the session inherited %s; this test is of the flag alone", kv)
		}
	}
	exerciseBq(t, h, b, strings.ReplaceAll(h.Project(), "-", "_")+"_bqapi")
}

// TestBqPlainThroughTheExportedEnvironment (#3441): with the variables
// `cloudburrow env` exports and no flag at all, plain bq makes a dataset and
// a table, inserts rows, runs a query and removes both against this
// instance, and nothing leaves the machine. bq's gcloud wrapper hands it the
// exported gcloud credential (CLOUDSDK_AUTH_CREDENTIAL_FILE_OVERRIDE) but
// reads no gcloud property without an account, the BigQuery override among
// them, so before BIGQUERYRC it went to bigquery.googleapis.com with the
// instance's token. The flags file BIGQUERYRC names gives it --api and
// --project_id of this instance.
func TestBqPlainThroughTheExportedEnvironment(t *testing.T) {
	h := New(t)
	bigqueryClient(t, h) // skips without its project, which exerciseBq needs
	vars := bqEnv(t, h)
	rc := vars["BIGQUERYRC"]
	if rc == "" {
		t.Fatalf("cloudburrow env exported no BIGQUERYRC")
	}
	b, err := os.ReadFile(rc)
	endpoint := strings.TrimSuffix(h.Endpoint(EnvBigQuery), "/")
	if err != nil || !strings.Contains(string(b), "--api="+endpoint+"\n") {
		t.Fatalf("BIGQUERYRC %s = %q, %v; want --api=%s", rc, b, err, endpoint)
	}
	s := newBqSession(t, vars)
	escapes := toolEscapes(t)
	if out, errOut, err := s.run(nil, "ls"); err != nil {
		t.Fatalf("plain bq ls: %v\nstdout:\n%s\nstderr:\n%s", err, out, errOut)
	}
	exerciseBq(t, h, s, strings.ReplaceAll(h.Project(), "-", "_")+"_bqplain")
	if got := escapes(); len(got) != 0 {
		t.Errorf("plain bq sent requests off the machine: %v", got)
	}
}
