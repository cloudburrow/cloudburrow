package storageserver

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/service/storage"
)

// TestReadinessNeedsNoCredential (#3413): the path the Deployment's
// readiness probe gets is answered 200 with no credential, as a kubelet
// probe presents none, while an API call without one is refused, and the
// API with the instance's token is served.
func TestReadinessNeedsNoCredential(t *testing.T) {
	probe := components.BuiltinStorageBackend("cb", "unused", false, false, nil, nil).ReadinessPath
	if probe == "" || strings.HasPrefix(probe, "/storage/") {
		t.Fatalf("the readiness probe gets %q; want the server's own readiness path, not an API call", probe)
	}
	srv, err := storage.NewServer(storage.Options{})
	if err != nil {
		t.Fatal(err)
	}
	h := httptest.NewServer(Handler(srv, nil))
	t.Cleanup(h.Close)
	get := func(c *http.Client, path string) (int, string) {
		t.Helper()
		resp, err := c.Get(h.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	if code, b := get(anonClient, probe); code != 200 {
		t.Errorf("GET %s with no credential = %d %s; want 200", probe, code, b)
	}
	if code, b := get(anonClient, "/storage/v1/b?project=_"); code != 401 {
		t.Errorf("buckets.list with no credential = %d %s; want 401", code, b)
	}
	if code, b := get(http.DefaultClient, "/storage/v1/b?project=_"); code != 200 {
		t.Errorf("buckets.list with the instance's token = %d %s; want 200", code, b)
	}
}
