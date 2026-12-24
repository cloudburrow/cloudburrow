package nbruntime

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// #3413: a Colab runtime that runs as no identity of its own has the
// instance's credentials from its metadata server, which the kernel's
// clients refresh; a Workbench instance naming the instance's account is
// still refused (#3398).
func TestColabMetadataGivesInstanceToken3413(t *testing.T) {
	const owner = "cloudburrow-local@p.iam.gserviceaccount.com"
	m := &Manager{Owner: owner, InstanceToken: func() string { return "instance-tok" }}
	s := &session{project: "p"}
	j := &Jupyter{Account: owner, Mint: func(string) (string, error) { return m.InstanceToken(), nil }}
	get := func(h http.Handler, path string) (int, string) {
		srv := httptest.NewServer(h)
		defer srv.Close()
		req, _ := http.NewRequest(http.MethodGet, srv.URL+path, nil)
		req.Header.Set("Metadata-Flavor", "Google")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	const tokenPath = "/computeMetadata/v1/instance/service-accounts/default/token"
	if code, body := get(m.metadataHandlerFor(s, j, true), tokenPath); code != http.StatusOK || !strings.Contains(body, "instance-tok") {
		t.Errorf("Colab runtime's token = %d %q, want the instance's", code, body)
	}
	if code, body := get(m.metadataHandlerFor(s, j, true), "/computeMetadata/v1/instance/service-accounts/default/email"); code != http.StatusOK || body != owner {
		t.Errorf("Colab runtime's email = %d %q", code, body)
	}
	// No identity tokens: the instance's are not given out.
	if code, body := get(m.metadataHandlerFor(s, j, true), "/computeMetadata/v1/instance/service-accounts/default/identity?audience=https://x.example"); code == http.StatusOK {
		t.Errorf("Colab runtime's identity token = %d %q, want a refusal", code, body)
	}
	// A Workbench instance naming the instance's account is refused.
	ws := &session{project: "p", opts: Options{Jupyter: j}}
	if code, body := get(m.metadataHandler(ws), tokenPath); code != http.StatusForbidden || strings.Contains(body, "instance-tok") {
		t.Errorf("Workbench instance as the instance = %d %q, want 403", code, body)
	}
}
