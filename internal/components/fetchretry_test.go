package components

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// manifestServer serves fakeManifests' bodies by name, answering the first
// request for each name in fail with that status, and counts requests.
func manifestServer(t *testing.T, fail map[string]int, body func(name string) string) (*httptest.Server, func(string) int) {
	t.Helper()
	var mu sync.Mutex
	hits := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/")
		mu.Lock()
		hits[name]++
		n := hits[name]
		mu.Unlock()
		if code, ok := fail[name]; ok && n == 1 {
			w.WriteHeader(code)
			return
		}
		_, _ = w.Write([]byte(body(name)))
	}))
	t.Cleanup(srv.Close)
	return srv, func(name string) int { mu.Lock(); defer mu.Unlock(); return hits[name] }
}

func servedManifests(base string) []Manifest {
	var out []Manifest
	for _, m := range fakeManifests {
		m.URL = base + "/" + m.Name
		out = append(out, m)
	}
	return out
}

// One 500 from GitHub's release download of serving-core.yaml failed a
// whole up (main run 46411429005, compat part 11). The installer's own
// fetch retries it, and the install goes on.
func TestKnativeInstallRetriesATransientDownloadFailure(t *testing.T) {
	t.Parallel()
	srv, hits := manifestServer(t, map[string]int{"serving-core.yaml": 500},
		func(name string) string { return "# " + name + "\n" })
	in := newTestInstaller(&recordingRunner{})
	in.Fetch = nil // the real HTTP fetch
	in.Manifests = servedManifests(srv.URL)
	if err := in.InstallKnative(context.Background(), time.Minute); err != nil {
		t.Fatalf("InstallKnative after one 500 = %v", err)
	}
	if n := hits("serving-core.yaml"); n != 2 {
		t.Errorf("serving-core.yaml requested %d times, want 2", n)
	}
}

func TestKnativeInstallFailsAtOnceOnA404(t *testing.T) {
	t.Parallel()
	srv, hits := manifestServer(t, map[string]int{"serving-crds.yaml": 404},
		func(name string) string { return "# " + name + "\n" })
	in := newTestInstaller(&recordingRunner{})
	in.Fetch = nil
	in.Manifests = servedManifests(srv.URL)
	err := in.InstallKnative(context.Background(), time.Minute)
	if !errors.Is(err, ErrInstallFailed) || !strings.Contains(err.Error(), "download serving-crds.yaml") ||
		!strings.Contains(err.Error(), "404") {
		t.Fatalf("InstallKnative = %v; want ErrInstallFailed naming the 404", err)
	}
	if n := hits("serving-crds.yaml"); n != 1 {
		t.Errorf("a 404 was requested %d times, want 1", n)
	}
}

// A download that does not match its pin is refused, not retried: the
// bytes arrived, and the same server would send them again.
func TestKnativeInstallDoesNotRetryAHashMismatch(t *testing.T) {
	t.Parallel()
	srv, hits := manifestServer(t, nil, func(string) string { return "kind: ClusterRoleBinding\n" })
	r := &recordingRunner{}
	in := newTestInstaller(r)
	in.Fetch = nil
	in.Manifests = servedManifests(srv.URL)
	err := in.InstallKnative(context.Background(), time.Minute)
	if !errors.Is(err, ErrInstallFailed) || !strings.Contains(err.Error(), "not the pinned") {
		t.Fatalf("InstallKnative = %v; want the sha256 refusal", err)
	}
	if n := hits("serving-crds.yaml"); n != 1 {
		t.Errorf("a mismatched manifest was requested %d times, want 1", n)
	}
	for _, c := range r.calls {
		if strings.Contains(c, " apply ") {
			t.Errorf("kubectl apply ran for a mismatched manifest: %s", c)
		}
	}
}
