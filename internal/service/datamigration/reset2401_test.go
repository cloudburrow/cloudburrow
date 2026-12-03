package datamigration

import (
	"net/http"
	"testing"
)

// TestResetProjectReleasesSSHTunnels (#2401): a project's reset releases
// its source profiles' SSH tunnels (their Deployment, Service and
// Secret), as deleting each profile does.
func TestResetProjectReleasesSSHTunnels(t *testing.T) {
	f := newFake()
	s := testServer(t, "", f)
	h := NewRESTHandler(s)
	if c, m := restCall(t, h, http.MethodPost, "/v1/"+parent+"/connectionProfiles?connectionProfileId=src", `{"postgresql":{"host":"pgsrc","port":5432,
		"username":"migrator","password":"pw","forwardSshConnectivity":{"hostname":"bastion","username":"tunnel","password":"sshpw"}}}`); c != 200 {
		t.Fatalf("a profile through SSH: %d %v", c, m)
	}
	if err := s.ResetProject("other-project"); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	n := len(f.releases)
	f.mu.Unlock()
	if n != 0 {
		t.Fatalf("another project's reset released %d tunnels", n)
	}
	if err := s.ResetProject("p1"); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.releases) != 1 {
		t.Errorf("the project's reset released %v, want its profile's tunnel", f.releases)
	}
}
