package nbruntime

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// #3402: a Workbench instance whose service account has the owner
// account's ID is refused a token and an identity token in any project,
// not only when its email is the instance's own (Owner), and with Owner
// unset: such an account, which an earlier release let a user create, is
// never the instance.
func TestJupyterMetadataRefusesOwnerIDAccountsInAnyProject3402(t *testing.T) {
	for _, tc := range []struct{ owner, account string }{
		{"cloudburrow-local@p.iam.gserviceaccount.com", "cloudburrow-local@other-project.iam.gserviceaccount.com"},
		{"", "cloudburrow-local@p.iam.gserviceaccount.com"},
		{"", "CLOUDBURROW-LOCAL@q.iam.gserviceaccount.com"},
	} {
		calls := 0
		m := &Manager{Owner: tc.owner}
		s := &session{project: "p", opts: Options{Jupyter: &Jupyter{Name: "one", ID: "7", Account: tc.account,
			Mint:   func(a string) (string, error) { calls++; return "tok:" + a, nil },
			MintID: func(a string, _ map[string]any) (string, error) { calls++; return "id:" + a, nil }}}}
		srv := httptest.NewServer(m.metadataHandler(s))
		for _, path := range []string{
			"/computeMetadata/v1/instance/service-accounts/default/token",
			"/computeMetadata/v1/instance/service-accounts/" + tc.account + "/token",
			"/computeMetadata/v1/instance/service-accounts/default/identity?audience=https://x.example",
		} {
			req, _ := http.NewRequest(http.MethodGet, srv.URL+path, nil)
			req.Header.Set("Metadata-Flavor", "Google")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusForbidden || strings.Contains(string(b), "tok:") || strings.Contains(string(b), "id:") {
				t.Errorf("%s as %s (owner %q) = %d %q, want 403", path, tc.account, tc.owner, resp.StatusCode, b)
			}
		}
		srv.Close()
		if calls != 0 {
			t.Errorf("%s: minted %d tokens", tc.account, calls)
		}
	}
}
