//go:build compat

package compat

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	developerconnect "cloud.google.com/go/developerconnect/apiv1"
	dcpb "cloud.google.com/go/developerconnect/apiv1/developerconnectpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// covers: google.cloud.developerconnect.v1.DeveloperConnect/CreateAccountConnector, google.cloud.developerconnect.v1.DeveloperConnect/GetAccountConnector, google.cloud.developerconnect.v1.DeveloperConnect/UpdateAccountConnector, google.cloud.developerconnect.v1.DeveloperConnect/DeleteAccountConnector
//
// TestTerraformDeveloperConnectAccountConnector (#1578): a
// google_developer_connect_account_connector of the GOOGLE system provider
// (served since #2105, the instance's own OAuth authorization server)
// applies with the official hashicorp/google provider through `cloudburrow
// terraform` (developer_connect_custom_endpoint on the Run port). The
// official client reads its scopes, labels and annotations back and
// Terraform reads the same oauth_start_uri; the plan is clean; new scopes,
// labels and annotations apply in place; the plan is clean again; it
// imports (the provider's importer leaves labels and annotations to the
// next apply, in place); and destroy deletes it. A GITHUB connector fails to apply with
// the server's UNIMPLEMENTED (its OAuth is github.com's, which no instance
// reaches).
func TestTerraformDeveloperConnectAccountConnector(t *testing.T) {
	h := New(t)
	_ = runClient(t, h) // skips without CLOUDBURROW_TEST_RUN
	m := newTFModule(t)
	dc, err := developerconnect.NewClient(h.Context(), runClientOptions(h)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dc.Close() })
	suffix := strings.TrimPrefix(h.Project(), "cb-test-")
	connID := "tfac-" + suffix
	name := runParent(h) + "/accountConnectors/" + connID
	t.Cleanup(func() {
		if op, err := dc.DeleteAccountConnector(h.Context(), &dcpb.DeleteAccountConnectorRequest{Name: name, Force: true}); err == nil {
			_ = op.Wait(h.Context())
		}
	})
	module := func(team, note string, scopes ...string) string {
		q := make([]string, len(scopes))
		for i, s := range scopes {
			q[i] = fmt.Sprintf("%q", s)
		}
		return fmt.Sprintf(`
resource "google_developer_connect_account_connector" "a" {
  project              = %q
  location             = "us-central1"
  account_connector_id = %q
  labels               = { team = %q }
  annotations          = { note = %q }
  provider_oauth_config {
    system_provider_id = "GOOGLE"
    scopes             = [%s]
  }
}

output "start" {
  value = google_developer_connect_account_connector.a.oauth_start_uri
}
`, h.Project(), connID, team, note, strings.Join(q, ", "))
	}
	check := func(when, team, note string, scopes ...string) {
		t.Helper()
		a, err := dc.GetAccountConnector(h.Context(), &dcpb.GetAccountConnectorRequest{Name: name})
		if err != nil {
			t.Fatalf("%s, GetAccountConnector: %v", when, err)
		}
		pc := a.GetProviderOauthConfig()
		if pc.GetSystemProviderId() != dcpb.SystemProvider_GOOGLE || !slices.Equal(pc.GetScopes(), scopes) ||
			a.GetLabels()["team"] != team || a.GetAnnotations()["note"] != note {
			t.Errorf("%s, the connector = %v; want scopes %v, team=%s, note=%s", when, a, scopes, team, note)
		}
		if got := strings.TrimSpace(m.stdout("output", "-raw", "start")); got == "" || got != a.GetOauthStartUri() {
			t.Errorf("%s, Terraform's oauth_start_uri %q; the official client's %q", when, got, a.GetOauthStartUri())
		}
	}

	email := "https://www.googleapis.com/auth/userinfo.email"
	platform := "https://www.googleapis.com/auth/cloud-platform"
	m.write(module("build", "first", email))
	m.must("init", "-input=false", "-no-color")
	m.apply()
	check("after apply", "build", "first", email)
	m.planClean()

	m.write(module("release", "second", email, platform))
	out := m.must("apply", "-auto-approve", "-input=false", "-no-color")
	if !strings.Contains(out, "0 added, 1 changed, 0 destroyed") {
		t.Errorf("the change was not applied in place:\n%s", lastLines(out, 30))
	}
	check("after the change", "release", "second", email, platform)
	m.planClean()

	// Import: out of the state, then back by its ID. The provider's
	// importer leaves labels and annotations out of the state (they are
	// non-authoritative: only effective_labels and effective_annotations
	// are read), so the first apply after it sets them again in place and
	// changes nothing else; the plan is then clean.
	m.must("state", "rm", "google_developer_connect_account_connector.a")
	m.must("import", "-input=false", "-no-color", "google_developer_connect_account_connector.a", name)
	if out := m.must("show", "-no-color"); !strings.Contains(out, "provider_oauth_config") || !strings.Contains(out, platform) {
		t.Errorf("the imported state lacks the connector's provider_oauth_config:\n%s", lastLines(out, 30))
	}
	out = m.must("apply", "-auto-approve", "-input=false", "-no-color")
	if !strings.Contains(out, "0 added, 1 changed, 0 destroyed") {
		t.Errorf("the apply after import was not the labels' and annotations' in place:\n%s", lastLines(out, 30))
	}
	check("after import", "release", "second", email, platform)
	m.planClean()

	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	if _, err := dc.GetAccountConnector(h.Context(), &dcpb.GetAccountConnectorRequest{Name: name}); status.Code(err) != codes.NotFound {
		t.Errorf("GetAccountConnector after destroy: %v; want NotFound", err)
	}

	// A hosted provider is refused at create.
	m.write(strings.Replace(module("x", "y", "repo"), `"GOOGLE"`, `"GITHUB"`, 1))
	if out, err := m.tf("apply", "-auto-approve", "-input=false", "-no-color"); err == nil || !strings.Contains(out, "501") && !strings.Contains(out, "UNIMPLEMENTED") && !strings.Contains(out, "not implemented") {
		t.Errorf("a GITHUB connector applied, or failed otherwise (%v):\n%s", err, lastLines(out, 20))
	}
	if _, err := dc.GetAccountConnector(h.Context(), &dcpb.GetAccountConnectorRequest{Name: name}); status.Code(err) != codes.NotFound {
		t.Errorf("GetAccountConnector after the GITHUB apply: %v; want NotFound", err)
	}
}
