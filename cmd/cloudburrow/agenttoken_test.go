package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/metadata"
	"github.com/cloudburrow/cloudburrow/internal/modelgarden"
	"github.com/cloudburrow/cloudburrow/internal/service/vertexai"
)

// TestAgentTokens (#3413): a service agent's token names the agent, is
// judged by its roles only under IAM enforcement, is kept between calls,
// and an OnIssue hook may ask for one itself.
func TestAgentTokens(t *testing.T) {
	creds, err := metadata.LoadOrCreate(t.TempDir(), "demo-local", "http://127.0.0.1:1/token")
	if err != nil {
		t.Fatal(err)
	}
	const agent = "service-1@gcp-sa-alloydb.iam.gserviceaccount.com"
	for _, enforced := range []bool{false, true} {
		a := &agentTokens{creds: creds, enforced: enforced}
		tok := a.token(agent)
		var it metadata.IssuedToken
		ok := false
		for _, l := range creds.LiveTokens(time.Now()) {
			if l.Hash == metadata.TokenHash(tok) {
				it, ok = l, true
			}
		}
		if tok == "" || !ok || it.Email != agent || it.Owner || it.Service == enforced {
			t.Errorf("enforced %v: issued %v %+v", enforced, ok, it)
		}
		if a.token(agent) != tok {
			t.Errorf("enforced %v: a second call minted another token", enforced)
		}
		if m := a.mint(agent); m == "" || m == tok {
			t.Errorf("enforced %v: mint gave the kept token, whose life is partly spent", enforced)
		}
		if a.token("other@p.iam.gserviceaccount.com") == tok {
			t.Errorf("enforced %v: two accounts share a token", enforced)
		}
	}
	if (*agentTokens)(nil).token(agent) != "" || (*agentTokens)(nil).mint(agent) != "" || (&agentTokens{creds: creds}).token("") != "" || alloyDBAgent("") != "" {
		t.Error("a token without credentials or an account")
	}
}

// TestAsRunGoogle (#3413): a pipeline launcher's request carries the run's
// token to Google API names only (egress sends those to the instance's own
// endpoints), never to a host its author chose, nor over a signed URL's
// own signature.
func TestAsRunGoogle(t *testing.T) {
	ctx := vertexai.WithRunAsToken(context.Background(), "run-token")
	for url, want := range map[string]string{
		"https://storage.googleapis.com/b/t.yaml":                         "Bearer run-token",
		"https://us-central1-aiplatform.googleapis.com/v1/projects/p":     "Bearer run-token",
		"http://storage.googleapis.com/b/t.yaml":                          "",
		"https://example.com/t.yaml":                                      "",
		"https://storage.googleapis.com.example.com/t.yaml":               "",
		"https://storage.googleapis.com/b/t.yaml?X-Goog-Signature=00":     "",
		"https://storage.googleapis.com/b/t.yaml?Signature=00&Expires=99": "",
	} {
		req := httptest.NewRequest(http.MethodGet, url, nil)
		asRunGoogle(ctx, req)
		if got := req.Header.Get("Authorization"); got != want {
			t.Errorf("%s: Authorization %q, want %q", url, got, want)
		}
	}
}

// TestFakeHubNeedsItsKey (#3413): the fixture's fake hub is reached
// without an instance credential by its key alone, for downloads.
func TestFakeHubNeedsItsKey(t *testing.T) {
	s := &timesFMService{g: &modelgarden.GatedService{Fixture: true, FakeHubKey: "k"}}
	req := func(method, path string) bool {
		return s.fakeHubRequest(httptest.NewRequest(method, path, nil))
	}
	const hub = "/v1/gated-models/fakehub/"
	if !req(http.MethodGet, hub+"k/m/resolve/r/f") || !req(http.MethodHead, hub+"k/m/resolve/r/f") {
		t.Error("a download with the key is not open")
	}
	if req(http.MethodPost, hub+"k/m") || req(http.MethodGet, hub+"x/m") || req(http.MethodGet, hub+"m") || req(http.MethodGet, modelgarden.GatedTermsPath) {
		t.Error("a request without the key, or not a download, is open")
	}
	s.g.Fixture = false
	if req(http.MethodGet, hub+"k/m") || (&timesFMService{}).fakeHubRequest(httptest.NewRequest(http.MethodGet, hub+"k/m", nil)) {
		t.Error("open outside the fixture")
	}
}

// TestDMSScriptNamesGcloudsCredential (#3413): generateSshScript's script
// points gcloud at the instance's credential file, which exists, so its
// Compute Engine calls are not refused; the script holds no secret itself.
func TestDMSScriptNamesGcloudsCredential(t *testing.T) {
	cfg := config.Default()
	cfg.StateDir = t.TempDir()
	cfg.Services = append(cfg.Services, config.ServiceCompute)
	cfg.Endpoints.Compute = 9042
	env, err := (&dmsBackend{cfg: cfg}).scriptEnv()
	if err != nil {
		t.Fatal(err)
	}
	last := env[len(env)-1]
	file, ok := strings.CutPrefix(last, "CLOUDSDK_AUTH_CREDENTIAL_FILE_OVERRIDE=")
	if !ok {
		t.Fatalf("the script's settings: %v", env)
	}
	if fi, err := os.Stat(strings.Trim(file, "'")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("gcloud's credential file %s: %v %v", file, fi, err)
	}
}
