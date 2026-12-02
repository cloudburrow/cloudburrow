package console

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/byoc"
	"github.com/cloudburrow/cloudburrow/internal/byoc/awsprov"
	"github.com/cloudburrow/cloudburrow/internal/byoc/azureprov"
	"github.com/cloudburrow/cloudburrow/internal/byoc/keychain"
)

// TestComputePolicy (#2209): GET /api/compute/policy is the
// least-privilege grant for the cloud's administrator, behind the admin
// token; ?download=1 is the document alone, as a file.
func TestComputePolicy(t *testing.T) {
	m, err := byoc.NewManager(byoc.Options{Dir: t.TempDir(), Keychain: keychain.NewMemory(),
		Drivers:     []byoc.Driver{awsprov.NewDriver(awsprov.Options{}), azureprov.New(azureprov.Options{})},
		IPLookup:    func(context.Context) (string, error) { return "203.0.113.1", nil },
		OpenBrowser: func(string) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	s := New("", func(context.Context) Status { return Status{} })
	s.SetCloudCompute(m, "dev", func(_ context.Context, authz string) error {
		if authz != "Bearer "+computeTestToken {
			return &InstanceRefusal{Status: http.StatusUnauthorized, Message: "missing or wrong admin token"}
		}
		return nil
	})
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)

	if code := computeCall(t, srv, "GET", "/api/compute/policy?cloud=aws", "", false, nil); code != http.StatusUnauthorized {
		t.Errorf("without the token = %d", code)
	}
	var pol byoc.Policy
	if code := computeCall(t, srv, "GET", "/api/compute/policy?cloud=aws", "", true, &pol); code != http.StatusOK ||
		pol.Kind != "IAM policy" || pol.Filename != "cloudburrow-aws-policy.json" || len(pol.Steps) == 0 ||
		len(pol.Permissions) != len(awsprov.Permissions()) || len(pol.Document) == 0 {
		t.Fatalf("aws = %d %+v", code, pol)
	}
	if code := computeCall(t, srv, "GET", "/api/compute/policy?cloud=azure", "", true, &pol); code != http.StatusOK ||
		pol.Kind != "Azure custom role" || pol.Name != azureprov.RoleName {
		t.Fatalf("azure = %d %+v", code, pol)
	}
	req, _ := http.NewRequest("GET", srv.URL+"/api/compute/policy?cloud=azure&download=1", nil)
	req.Header.Set("Authorization", "Bearer "+computeTestToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("Content-Disposition") != `attachment; filename="cloudburrow-azure-role.json"` ||
		string(b) != string(azureprov.RoleDefinition("")) {
		t.Errorf("download = %d %v\n%s", resp.StatusCode, resp.Header, b)
	}
	for path, want := range map[string]int{
		"/api/compute/policy":                       http.StatusBadRequest,
		"/api/compute/policy?cloud=gcp":             http.StatusBadRequest,
		"/api/compute/policy?connection=aws-nobody": http.StatusNotFound,
	} {
		if code := computeCall(t, srv, "GET", path, "", true, nil); code != want {
			t.Errorf("%s = %d, want %d", path, code, want)
		}
	}
}

// TestComputePolicyOfACloudWithout: a driver that ships no policy is 404,
// not a made-up document.
func TestComputePolicyOfACloudWithout(t *testing.T) {
	srv, _, _ := computeServer(t)
	if code := computeCall(t, srv, "GET", "/api/compute/policy?cloud=aws", "", true, nil); code != http.StatusNotFound {
		t.Errorf("byoctest's aws = %d", code)
	}
}
