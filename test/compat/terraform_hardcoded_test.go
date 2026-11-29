//go:build compat

package compat

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
	"testing"

	arapi "google.golang.org/api/artifactregistry/v1"
	"google.golang.org/api/option"
)

// TestTerraformRefusesHardCodedDataSources (#1578): the data sources whose
// URLs hashicorp/google 8.12.0 builds from a fixed Google host, whatever the
// custom endpoints say, are refused by the plain `cloudburrow terraform`
// before Terraform runs, though the Run port, Storage and Resource Manager
// are served: a plan of google_cloud_run_locations
// (https://run.googleapis.com/v1/), google_artifact_registry_locations
// (https://artifactregistry.googleapis.com/v1/), google_storage_buckets
// (https://storage.googleapis.com/storage/v1/b), google_projects
// (https://cloudresourcemanager.googleapis.com/v1/projects) or
// google_folders (.../v3/folders) fails naming it and why, and `init`
// (offline) still runs. Before #1578 the wrapper let the first two through
// to Google. google_iam_testable_permissions is no longer here: from 8.11.0
// it honours iam_beta_custom_endpoint (TestTerraformIAMTestablePermissions).
// --intercept-hardcoded serves all five locally
// (TestTerraformLocationsIntercepted, TestTerraformListDataSourcesIntercepted).
func TestTerraformRefusesHardCodedDataSources(t *testing.T) {
	h := New(t)
	shardEndpoint(h, envRunResourceManager, EnvResourceManager)
	h.Endpoint(EnvRun) // skips where the Run port is not served
	for _, c := range []struct{ typ, body, host string }{
		{"google_cloud_run_locations", `data "google_cloud_run_locations" "l" {}`, "run.googleapis.com"},
		{"google_artifact_registry_locations", `data "google_artifact_registry_locations" "l" {}`, "artifactregistry.googleapis.com"},
		{"google_storage_buckets", `data "google_storage_buckets" "b" {}`, "storage.googleapis.com"},
		{"google_projects", `data "google_projects" "p" {
  filter = "id:p"
}`, "cloudresourcemanager.googleapis.com"},
		{"google_folders", `data "google_folders" "f" {
  parent_id = "organizations/100000000001"
}`, "cloudresourcemanager.googleapis.com"},
	} {
		t.Run(c.typ, func(t *testing.T) {
			m := newTFModule(t)
			m.write("\n" + c.body + "\n")
			m.must("init", "-input=false", "-no-color")
			out, err := m.tf("plan", "-input=false", "-no-color")
			if err == nil {
				t.Fatalf("plan of %s ran:\n%s", c.typ, lastLines(out, 20))
			}
			if !strings.Contains(out, "refusing to run terraform plan") || !strings.Contains(out, c.typ+" (") || !strings.Contains(out, c.host) {
				t.Errorf("plan of %s failed, but not with the wrapper's refusal naming it and %s:\n%s", c.typ, c.host, lastLines(out, 20))
			}
		})
	}
}

// TestTerraformBigQueryTableDropColumnHardCoded (#1578) measures a gap: a
// plan whose google_bigquery_table schema drops a column makes
// hashicorp/google 8.4.0 list the table's row access policies (to decide
// whether to replace it) at https://bigquery.googleapis.com/bigquery/v2/,
// whatever bigquery_custom_endpoint says (bigQueryTableHasRowAccessPolicy
// in resource_bigquery_table.go). The provider ignores that call's error,
// so the plan succeeds, proposing an in-place update, but the request goes
// to Google: here the tools container's internal network blocks it and
// logs it (#2174), and the test expects exactly that escape and asserts it
// was made; the provider's debug log shows the request. TF_LOG=DEBUG, which
// that log needs, also makes the provider ask
// https://openidconnect.googleapis.com/v1/userinfo for the identity it logs
// (GetCurrentUserEmail in transport/config.go, 8.12.0, read 2026-11-28): a
// second hard-coded host, blocked and asserted the same way: this is the
// plain wrapper, the control, which since #2279 warns that TF_LOG sends it. Before #2174 a closed proxy refused both,
// uncounted. The wrapper cannot refuse the resource for it; its opt-in
// --intercept-hardcoded serves both calls locally, the userinfo from the
// metadata server since #2279, so nothing leaves the machine even under
// TF_LOG=DEBUG (TestTerraformBigQueryTableDropColumnIntercepted). When a
// provider honours the endpoint, or stops asking userinfo, this test
// fails: then docs/gaps.md's row moves.
func TestTerraformBigQueryTableDropColumnHardCoded(t *testing.T) {
	h := New(t)
	_, project := bigqueryClient(t, h) // skips without CLOUDBURROW_TEST_BIGQUERY
	m := newTFModule(t)
	ds := "tfdrop_" + strings.ReplaceAll(h.Project(), "-", "_")
	module := func(columns string) string {
		return fmt.Sprintf(`
resource "google_bigquery_dataset" "d" {
  project                    = %[1]q
  dataset_id                 = %[2]q
  location                   = "US"
  delete_contents_on_destroy = true
}
resource "google_bigquery_table" "t" {
  project             = %[1]q
  dataset_id          = google_bigquery_dataset.d.dataset_id
  table_id            = "t"
  deletion_protection = false
  schema              = jsonencode([%[3]s])
}
`, project, ds, columns)
	}
	both := `{ name = "a", type = "STRING", mode = "NULLABLE" }, { name = "b", type = "STRING", mode = "NULLABLE" }`
	m.write(module(both))
	m.must("init", "-input=false", "-no-color")
	m.apply()
	m.planClean()
	m.write(module(`{ name = "a", type = "STRING", mode = "NULLABLE" }`))
	t.Setenv("TF_LOG", "DEBUG") // toolEnv passes it on
	all := toolEscapes(t)
	google := expectEscapes(t, []string{"bigquery.googleapis.com", "openidconnect.googleapis.com"}, 443)
	out, err := m.tf("plan", "-input=false", "-no-color")
	t.Setenv("TF_LOG", "")
	got := google()
	if err != nil {
		t.Fatalf("a plan dropping a column failed: %v\n%s", err, lastLines(out, 20))
	}
	if !slices.ContainsFunc(got, func(l string) bool { return strings.HasPrefix(l, "EGRESS dns bigquery.googleapis.com") }) ||
		!slices.Contains(got, "EGRESS tcp 198.18.0.1:443") {
		t.Errorf("the plan did not look up and dial bigquery.googleapis.com:443 in the tools container (escapes %v); if the provider now honours bigquery_custom_endpoint, update docs/gaps.md", all())
	}
	if !slices.ContainsFunc(got, func(l string) bool { return strings.HasPrefix(l, "EGRESS dns openidconnect.googleapis.com") }) {
		t.Errorf("under TF_LOG=DEBUG the plain provider did not look up openidconnect.googleapis.com (escapes %v); if it no longer does, drop it here and update docs/gaps.md", all())
	}
	if !strings.Contains(out, "TF_LOG=DEBUG makes hashicorp/google ask https://openidconnect.googleapis.com/v1/userinfo") {
		t.Errorf("the plain wrapper did not warn that TF_LOG=DEBUG sends the provider's userinfo call to Google:\n%s", lastLines(out, 20))
	}
	if other := all(); len(other) != len(got) {
		t.Errorf("the plan tried to reach more than bigquery.googleapis.com:443 and openidconnect.googleapis.com:443: %v", other)
	}
	path := "/bigquery/v2/projects/" + project + "/datasets/" + ds + "/tables/t/rowAccessPolicies"
	if !strings.Contains(out, "GET "+path) || !strings.Contains(out, "Host: bigquery.googleapis.com") {
		t.Errorf("a plan dropping a column did not call Google's rowAccessPolicies; if the provider now honours bigquery_custom_endpoint, update docs/gaps.md:\n%s", lastLines(out, 40))
	}
	if !strings.Contains(out, "update in-place") {
		t.Errorf("the plan did not update the table in place:\n%s", lastLines(out, 40))
	}
	m.write(module(both)) // so the cleanup's destroy plans
}

// TestTerraformBigQueryTableDropColumnIntercepted (#1578): with `cloudburrow
// terraform --intercept-hardcoded`, the provider's hard-coded
// rowAccessPolicies call reaches this instance's BigQuery front through the
// wrapper's local HTTPS intercept (an ephemeral CA the Terraform run alone
// trusts, a loopback proxy that serves bigquery.googleapis.com locally and
// refuses everything else), so a dropped column plans as Google's would:
//   - with no row access policy, the plan updates the table in place, the
//     apply drops the column (read back through the official client) and
//     the next plan is clean;
//   - with a row access policy on the table, dropping a column plans a
//     replacement, as the provider does against Google, where egress
//     blocked it planned in place (TestTerraformBigQueryTableDropColumnHardCoded);
//   - the first of those plans runs under TF_LOG=DEBUG, where the provider
//     also asks https://openidconnect.googleapis.com/v1/userinfo for the
//     identity it logs: the intercept serves it from the metadata server
//     (#2279), the provider logs the instance's account, and the tools
//     container's egress block logs no escape at all.
//
// On macOS a provider built with a Go before 1.27 ignores SSL_CERT_FILE,
// which the wrapper names; the test then skips. Linux, CI's, honours it.
func TestTerraformBigQueryTableDropColumnIntercepted(t *testing.T) {
	h := New(t)
	c, project := bigqueryClient(t, h) // skips without CLOUDBURROW_TEST_BIGQUERY
	m := newTFModule(t)
	m.flags = append(m.flags, "--intercept-hardcoded")
	ds := "tfdropi_" + strings.ReplaceAll(h.Project(), "-", "_")
	module := func(columns string) string {
		return fmt.Sprintf(`
resource "google_bigquery_dataset" "d" {
  project                    = %[1]q
  dataset_id                 = %[2]q
  location                   = "US"
  delete_contents_on_destroy = true
}
resource "google_bigquery_table" "t" {
  project             = %[1]q
  dataset_id          = google_bigquery_dataset.d.dataset_id
  table_id            = "t"
  deletion_protection = false
  schema              = jsonencode([%[3]s])
}
`, project, ds, columns)
	}
	colA := `{ name = "a", type = "STRING", mode = "NULLABLE" }`
	colB := `{ name = "b", type = "STRING", mode = "NULLABLE" }`
	m.write(module(colA + ", " + colB))
	m.must("init", "-input=false", "-no-color")
	m.apply()
	m.planClean()

	m.write(module(colA))
	t.Setenv("TF_LOG", "DEBUG") // toolEnv passes it on
	escapes := toolEscapes(t)
	out := m.must("plan", "-input=false", "-no-color")
	t.Setenv("TF_LOG", "")
	if strings.Contains(out, "ignores SSL_CERT_FILE") {
		t.Skipf("the provider cannot trust the intercept's CA on this OS:\n%s", lastLines(out, 5))
	}
	if got := escapes(); len(got) != 0 {
		t.Errorf("under TF_LOG=DEBUG with --intercept-hardcoded the plan tried to leave the machine: %v", got)
	}
	if !interceptServed(out) {
		t.Fatalf("the plan's rowAccessPolicies call did not go through the intercept:\n%s", lastLines(out, 30))
	}
	if !interceptServedHost(out, "openidconnect.googleapis.com") {
		t.Errorf("under TF_LOG=DEBUG the provider's userinfo call did not go through the intercept:\n%s", lastLines(out, 30))
	}
	me := strings.TrimPrefix(callerMember(project), "serviceAccount:")
	if !strings.Contains(out, "Terraform is using this identity: "+me) {
		t.Errorf("under TF_LOG=DEBUG the provider did not log the instance's account %s from userinfo:\n%s", me, lastLines(out, 40))
	}
	if strings.Contains(out, "--intercept-hardcoded refused") {
		t.Errorf("the intercept refused a request of the plan:\n%s", lastLines(out, 20))
	}
	if !strings.Contains(out, "update in-place") || strings.Contains(out, "must be replaced") {
		t.Fatalf("with no row access policy, dropping a column should update in place:\n%s", lastLines(out, 40))
	}
	m.apply()
	md, err := c.Dataset(ds).Table("t").Metadata(h.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(md.Schema) != 1 || md.Schema[0].Name != "a" {
		t.Errorf("after the apply the table's schema is %v, want only a", md.Schema)
	}
	m.planClean()

	// Back to two columns (an addition, in place), then a policy.
	m.write(module(colA + ", " + colB))
	m.apply()
	m.planClean()
	if _, err := c.Query("CREATE ROW ACCESS POLICY p ON `" + ds + ".t` GRANT TO ('allUsers') FILTER USING (TRUE)").Read(h.Context()); err != nil {
		t.Fatalf("CREATE ROW ACCESS POLICY: %v", err)
	}
	m.write(module(colA))
	out = m.must("plan", "-input=false", "-no-color")
	if !interceptServed(out) {
		t.Fatalf("the plan's rowAccessPolicies call did not go through the intercept:\n%s", lastLines(out, 30))
	}
	if !strings.Contains(out, "must be replaced") {
		t.Errorf("with a row access policy, dropping a column should replace the table:\n%s", lastLines(out, 40))
	}
	m.write(module(colA + ", " + colB)) // so the cleanup's destroy plans
}

// interceptServed reports whether the wrapper's intercept says it served
// at least one request to bigquery.googleapis.com.
func interceptServed(out string) bool { return interceptServedHost(out, "bigquery.googleapis.com") }

// interceptServedHost reports whether the wrapper's intercept says it
// served at least one request to host.
func interceptServedHost(out, host string) bool {
	suffix := " request(s) to " + host + " locally"
	return strings.Contains(out, suffix) && !strings.Contains(out, "served 0"+suffix)
}

// covers: run.projects.locations.list, google.cloud.location.Locations/ListLocations
//
// TestTerraformLocationsIntercepted (#1578): with `cloudburrow terraform
// --intercept-hardcoded`, the data sources google_cloud_run_locations and
// google_artifact_registry_locations, which hashicorp/google builds from
// https://run.googleapis.com/v1/ and https://artifactregistry.googleapis.com/v1/
// whatever its custom endpoints say, are no longer refused: the wrapper's
// local intercept serves both hosts from the Run port, and each lists what
// the official generated client's first page lists (Cloud Run v1's
// projects.locations.list, and Artifact Registry's under its own prefix),
// as the provider, which does not page, reads Google's. Without the flag
// they stay refused (TestTerraformRefusesHardCodedDataSources). On macOS a
// provider built with a Go before 1.27 ignores SSL_CERT_FILE, which the
// wrapper names; the test then skips. Linux, CI's, honours it.
func TestTerraformLocationsIntercepted(t *testing.T) {
	h := New(t)
	shardEndpoint(h, envRunResourceManager, EnvResourceManager)
	endpoint := h.Endpoint(EnvRun) // skips where the Run port is not served
	rv1 := runV1Client(t, h)
	rl, err := rv1.Projects.Locations.List("projects/" + h.Project()).Context(h.Context()).Do()
	if err != nil {
		t.Fatalf("run v1 projects.locations.list: %v", err)
	}
	ar, err := arapi.NewService(h.Context(), option.WithEndpoint("http://"+endpoint+"/artifactregistry/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	al, err := ar.Projects.Locations.List("projects/" + h.Project()).Context(h.Context()).Do()
	if err != nil {
		t.Fatalf("artifactregistry projects.locations.list: %v", err)
	}
	var wantRun, wantAR []string
	for _, l := range rl.Locations {
		wantRun = append(wantRun, l.LocationId)
	}
	for _, l := range al.Locations {
		wantAR = append(wantAR, l.LocationId)
	}
	sort.Strings(wantRun)
	sort.Strings(wantAR)
	if len(wantRun) == 0 || len(wantAR) == 0 {
		t.Fatalf("the clients list %d Cloud Run and %d Artifact Registry locations", len(wantRun), len(wantAR))
	}

	m := newTFModule(t)
	m.flags = append(m.flags, "--intercept-hardcoded")
	m.write(`
data "google_cloud_run_locations" "run" {}
data "google_artifact_registry_locations" "ar" {}
output "run" { value = data.google_cloud_run_locations.run.locations }
output "ar"  { value = data.google_artifact_registry_locations.ar.locations }
`)
	m.must("init", "-input=false", "-no-color")
	out, err := m.tf("apply", "-auto-approve", "-input=false", "-no-color")
	if strings.Contains(out, "ignores SSL_CERT_FILE") {
		t.Skipf("the provider cannot trust the intercept's CA on this OS:\n%s", lastLines(out, 5))
	}
	if err != nil {
		t.Fatalf("apply: %v\n%s", err, lastLines(out, 30))
	}
	for _, host := range []string{"run.googleapis.com", "artifactregistry.googleapis.com"} {
		if !interceptServedHost(out, host) {
			t.Errorf("the data sources' calls to %s did not go through the intercept:\n%s", host, lastLines(out, 30))
		}
	}
	for _, c := range []struct {
		name string
		want []string
	}{{"run", wantRun}, {"ar", wantAR}} {
		var got []string
		if err := json.Unmarshal([]byte(m.stdout("output", "-json", c.name)), &got); err != nil {
			t.Fatalf("output %s: %v", c.name, err)
		}
		if strings.Join(got, ",") != strings.Join(c.want, ",") {
			t.Errorf("output %s = %v; the official client lists %v", c.name, got, c.want)
		}
	}
	m.planClean()
}

// TestTerraformClientOpenIDUserinfo (#2279): the data source
// google_client_openid_userinfo asks a literal
// https://openidconnect.googleapis.com/v1/userinfo (GetCurrentUserEmail in
// transport/config.go, 8.12.0, read 2026-11-28), which no endpoint argument
// moves. The plain wrapper refuses a module declaring it, naming that host,
// before Terraform runs; with --intercept-hardcoded the intercept serves
// the host from the metadata server's OpenID Connect userinfo, the data
// source reads the instance's account (the ADC fixture's client_email, as
// Google answers for the provider's token), and the tools container's
// egress block logs no escape.
func TestTerraformClientOpenIDUserinfo(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvMetadata)
	h.Endpoint(EnvResourceManager)
	path := strings.TrimSpace(os.Getenv(EnvCredentials))
	if path == "" {
		t.Skipf("%s is not set", EnvCredentials)
	}
	raw, err := os.ReadFile(path)
	var fixture struct {
		ClientEmail string `json:"client_email"`
	}
	if err != nil || json.Unmarshal(raw, &fixture) != nil || fixture.ClientEmail == "" {
		t.Fatalf("read the fixture's client_email from %s: %v", path, err)
	}
	body := `
data "google_client_openid_userinfo" "me" {}
output "email" { value = data.google_client_openid_userinfo.me.email }
`
	plain := newTFModule(t)
	plain.write(body)
	plain.must("init", "-input=false", "-no-color")
	out, err := plain.tf("plan", "-input=false", "-no-color")
	if err == nil {
		t.Fatalf("plan of google_client_openid_userinfo ran without --intercept-hardcoded:\n%s", lastLines(out, 20))
	}
	if !strings.Contains(out, "refusing to run terraform plan") || !strings.Contains(out, "google_client_openid_userinfo (") || !strings.Contains(out, "openidconnect.googleapis.com") {
		t.Errorf("plan of google_client_openid_userinfo failed, but not with the wrapper's refusal naming it and openidconnect.googleapis.com:\n%s", lastLines(out, 20))
	}

	m := newTFModule(t)
	m.flags = append(m.flags, "--intercept-hardcoded")
	m.write(body)
	m.must("init", "-input=false", "-no-color")
	escapes := toolEscapes(t)
	out, err = m.tf("apply", "-auto-approve", "-input=false", "-no-color")
	if strings.Contains(out, "ignores SSL_CERT_FILE") {
		t.Skipf("the provider cannot trust the intercept's CA on this OS:\n%s", lastLines(out, 5))
	}
	if err != nil {
		t.Fatalf("apply: %v\n%s", err, lastLines(out, 30))
	}
	if got := escapes(); len(got) != 0 {
		t.Errorf("google_client_openid_userinfo with --intercept-hardcoded tried to leave the machine: %v", got)
	}
	if !interceptServedHost(out, "openidconnect.googleapis.com") {
		t.Errorf("the data source's userinfo call did not go through the intercept:\n%s", lastLines(out, 30))
	}
	var email string
	if err := json.Unmarshal([]byte(m.stdout("output", "-json", "email")), &email); err != nil {
		t.Fatalf("output email: %v", err)
	}
	if email != fixture.ClientEmail {
		t.Errorf("google_client_openid_userinfo.email = %q, want the instance's account %s", email, fixture.ClientEmail)
	}
	m.planClean()
}
