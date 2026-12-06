package sparkproc

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// runKernelFetch runs kernel/fetch.sh over a lock of one jar served by h,
// with no wait between tries, and returns the jar's directory, its
// output and its error.
func runKernelFetch(t *testing.T, h http.Handler, want string) (string, string, error) {
	t.Helper()
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("no curl")
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	tmp := t.TempDir()
	s := sha256.Sum256([]byte(want))
	lock := filepath.Join(tmp, "x.lock")
	body := "# a lock\n" + hex.EncodeToString(s[:]) + " " + srv.URL + "/maven2/a/b/1.0/b-1.0.jar\n"
	if err := os.WriteFile(lock, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(tmp, "lib")
	cmd := exec.Command("bash", "kernel/fetch.sh", lock, dir)
	cmd.Env = append(os.Environ(), "FETCH_TRIES=3", "FETCH_WAIT=0")
	out, err := cmd.CombinedOutput()
	return dir, string(out), err
}

// A wrong body (main run 47680580110's Maven Central), then the jar: the
// jar is fetched again and kept.
func TestKernelFetchRetriesAWrongBody(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	dir, out, err := runKernelFetch(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			_, _ = w.Write([]byte("<html>throttled</html>"))
			return
		}
		_, _ = w.Write([]byte("the jar"))
	}), "the jar")
	if err != nil {
		t.Fatalf("fetch.sh: %v\n%s", err, out)
	}
	b, err := os.ReadFile(filepath.Join(dir, "001-b-1.0.jar"))
	if err != nil || string(b) != "the jar" || hits.Load() != 2 {
		t.Fatalf("jar %q (%v) after %d requests\n%s", b, err, hits.Load(), out)
	}
}

// A body that stays wrong fails after FETCH_TRIES, naming the jar, the
// URL, the status and both digests.
func TestKernelFetchFailureNamesEverything(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	_, out, err := runKernelFetch(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte("slow down"))
	}), "the jar")
	if err == nil {
		t.Fatalf("fetch.sh succeeded:\n%s", out)
	}
	wrong := sha256.Sum256([]byte("slow down"))
	pin := sha256.Sum256([]byte("the jar"))
	for _, want := range []string{"b-1.0.jar from http", "/maven2/a/b/1.0/b-1.0.jar", "HTTP 429",
		"got sha256 " + hex.EncodeToString(wrong[:]), "want sha256 " + hex.EncodeToString(pin[:]), "after 3 tries"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	// curl's own --retry 3 retries a 429 within each of the 3 tries.
	if hits.Load() < 3 {
		t.Errorf("%d requests, want at least 3", hits.Load())
	}
}
