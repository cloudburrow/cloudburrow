package nbruntime

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// #3413: a Colab runtime with end-user credentials has its end user's
// token from its metadata server, which the kernel's clients refresh; it
// is never the instance's own (#3398), whichever account it names.
func TestColabMetadataGivesEndUserTokenNeverOwner3413(t *testing.T) {
	const owner = "cloudburrow-local@p.iam.gserviceaccount.com"
	m := &Manager{Owner: owner, MintFor: func(a string) (string, error) { return "tok:" + a, nil }}
	s := &session{project: "p"}
	get := func(account, path string) (int, string) {
		srv := httptest.NewServer(m.metadataHandlerFor(s, &Jupyter{Account: account, Mint: m.MintFor}))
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
	const user = "developer@cloudburrow.local"
	if code, body := get(user, tokenPath); code != http.StatusOK || !strings.Contains(body, "tok:"+user) {
		t.Errorf("end user's token = %d %q", code, body)
	}
	if code, body := get(user, "/computeMetadata/v1/instance/service-accounts/default/email"); code != http.StatusOK || body != user {
		t.Errorf("end user's email = %d %q", code, body)
	}
	for _, a := range []string{owner, "cloudburrow-local@other.iam.gserviceaccount.com"} {
		if code, body := get(a, tokenPath); code != http.StatusForbidden || strings.Contains(body, "tok:") {
			t.Errorf("a runtime naming the instance's account %s = %d %q, want 403", a, code, body)
		}
	}
}
