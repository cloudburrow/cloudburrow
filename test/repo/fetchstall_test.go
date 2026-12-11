package repo

import (
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// CI's download scripts against a server that accepts a connection and
// never answers (#2620). Main's run 47796761772's crossservice 13/27 sat 8
// minutes in .github/scripts/fetch-artifact.sh's API curl, which retried
// but had no --max-time, printing nothing, until the job's 15-minute limit
// cancelled it. Each script now gives up within its bound with an ::error
// naming what it was fetching and why.

// stalledListener accepts connections and never reads or writes on them.
func stalledListener(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var conns []net.Conn
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		ln.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			c.Close()
		}
	})
	return "http://" + ln.Addr().String()
}

func requireTools(t *testing.T, tools ...string) {
	t.Helper()
	for _, tool := range tools {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not on PATH", tool)
		}
	}
}

// runCIScript runs .github/scripts/<script> with env and args, and returns
// its exit error, its output and how long it took.
func runCIScript(t *testing.T, script string, env []string, args ...string) (error, string, time.Duration) {
	t.Helper()
	path, err := filepath.Abs(filepath.Join("..", "..", ".github", "scripts", script))
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	cmd := exec.Command("bash", append([]string{path}, args...)...)
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + tmp, "RUNNER_TEMP=" + tmp}, env...)
	start := time.Now()
	out, err := cmd.CombinedOutput()
	return err, string(out), time.Since(start)
}

func wantStallError(t *testing.T, err error, out string, took, within time.Duration, want ...string) {
	t.Helper()
	if err == nil {
		t.Fatalf("the script succeeded against a server that never answers:\n%s", out)
	}
	if took > within {
		t.Errorf("the script gave up after %v, past its %v bound:\n%s", took, within, out)
	}
	for _, w := range want {
		if !strings.Contains(out, w) {
			t.Errorf("the output lacks %q:\n%s", w, out)
		}
	}
}

// The API call that hung run 47796761772: the artifacts list.
func TestFetchArtifactGivesUpOnAStalledAPI(t *testing.T) {
	requireTools(t, "bash", "curl", "jq", "unzip", "sha256sum")
	api := stalledListener(t)
	err, out, took := runCIScript(t, "fetch-artifact.sh", []string{
		"GH_TOKEN=fake", "GITHUB_REPOSITORY=o/r", "GITHUB_RUN_ID=7", "GITHUB_API_URL=" + api,
		"FETCH_API_SECONDS=2", "FETCH_ARTIFACT_SECONDS=8",
	}, t.TempDir(), "instance-images-crossservice")
	wantStallError(t, err, out, took, 30*time.Second,
		"fetch-artifact.sh: GitHub API /actions/runs/7/artifacts?name=instance-images-crossservice&per_page=100: try 1 of 4 failed: timed out",
		"::error title=fetch-artifact.sh::GitHub API /actions/runs/7/artifacts?name=instance-images-crossservice&per_page=100: the GitHub API call failed:")
}

// The API answers, and the blob it redirects to accepts and stalls: each
// range fails when no byte came for FETCH_STALL_SECONDS, and the artifact
// fails within the invocation's bound, named.
func TestFetchArtifactGivesUpOnAStalledBlob(t *testing.T) {
	requireTools(t, "bash", "curl", "jq", "unzip", "sha256sum")
	f := fakeRunArtifacts(t)
	stall := make(chan struct{})
	t.Cleanup(func() { close(stall) })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/blob/") {
			select {
			case <-r.Context().Done():
			case <-stall:
			}
			return
		}
		f.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	err, out, took := runCIScript(t, "fetch-artifact.sh", []string{
		"GH_TOKEN=fake", "GITHUB_REPOSITORY=o/r", "GITHUB_RUN_ID=7", "GITHUB_API_URL=" + srv.URL,
		"FETCH_STALL_SECONDS=2", "FETCH_ARTIFACT_SECONDS=10",
	}, t.TempDir(), "test-binaries")
	wantStallError(t, err, out, took, 30*time.Second,
		"fetch-artifact.sh: test-binaries: range 0-",
		"try 1 of 6 failed: timed out",
		"::error title=fetch-artifact.sh::test-binaries (0.0 MB): 0.0 MB came, and a range of it failed")
}

// SETUP_DEADLINE, which the compat job sets, ends every call before it.
func TestFetchArtifactStopsAtSetupDeadline(t *testing.T) {
	requireTools(t, "bash", "curl", "jq", "unzip", "sha256sum")
	api := stalledListener(t)
	err, out, took := runCIScript(t, "fetch-artifact.sh", []string{
		"GH_TOKEN=fake", "GITHUB_REPOSITORY=o/r", "GITHUB_RUN_ID=7", "GITHUB_API_URL=" + api,
		"SETUP_DEADLINE=" + strconv.FormatInt(time.Now().Add(3*time.Second).Unix(), 10),
	}, t.TempDir(), "instance-images-crossservice")
	wantStallError(t, err, out, took, 20*time.Second, "::error title=fetch-artifact.sh::", "no time was left before setup's deadline (SETUP_DEADLINE")
}

func TestFetchURLGivesUpOnAStalledServer(t *testing.T) {
	requireTools(t, "bash", "curl")
	url := stalledListener(t) + "/kubectl"
	dest := filepath.Join(t.TempDir(), "kubectl")
	err, out, took := runCIScript(t, "fetch-url.sh", []string{"FETCH_URL_STALL_SECONDS=2"},
		"-m", "12", "-t", "3", "kubectl v1.36.4", url, dest)
	wantStallError(t, err, out, took, 25*time.Second,
		"fetch-url.sh: kubectl v1.36.4: try 1 of 3 failed: stalled: no byte for 2 s",
		"::error title=download failed::kubectl v1.36.4 ("+url+"): ",
		"; gave up after ", "(bounds: no byte for 2 s; 12 s in all)")
	if _, err := os.Stat(dest); err == nil {
		t.Error("the failed download left its file")
	}
}

// The whole bound holds when the server trickles: bytes keep coming, so no
// stall, but the download never finishes.
func TestFetchURLGivesUpAtItsWholeBound(t *testing.T) {
	requireTools(t, "bash", "curl")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "1000000")
		for i := 0; i < 1000; i++ {
			if _, err := w.Write([]byte("xxxxxxxx")); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(200 * time.Millisecond):
			}
		}
	}))
	t.Cleanup(srv.Close)
	dest := filepath.Join(t.TempDir(), "f")
	err, out, took := runCIScript(t, "fetch-url.sh", []string{"FETCH_URL_STALL_SECONDS=2"},
		"-m", "4", "-t", "3", "the slow file", srv.URL+"/f", dest)
	wantStallError(t, err, out, took, 15*time.Second,
		"reached its 4 s bound",
		"::error title=download failed::the slow file (")
}

func TestFetchURLFetches(t *testing.T) {
	requireTools(t, "bash", "curl")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("the bytes"))
	}))
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	dest := filepath.Join(dir, "f")
	log := filepath.Join(dir, "log.tsv")
	err, out, _ := runCIScript(t, "fetch-url.sh", []string{"FETCH_ARTIFACT_LOG=" + log}, "the file", srv.URL+"/f", dest)
	if err != nil {
		t.Fatalf("fetch-url.sh: %v\n%s", err, out)
	}
	if b, _ := os.ReadFile(dest); string(b) != "the bytes" {
		t.Errorf("the file holds %q", b)
	}
	if b, _ := os.ReadFile(log); !strings.HasPrefix(string(b), "the file\t") {
		t.Errorf("FETCH_ARTIFACT_LOG holds %q, want a line for the file", b)
	}
	if !strings.Contains(out, "fetch-url.sh: the file: 0.0 MB in") {
		t.Errorf("no line with its size and time:\n%s", out)
	}
}

// bounded.sh ends a command that never returns: here an unbounded curl to
// the stalled server, as a gh or docker pull would hang.
func TestBoundedEndsAStalledCommand(t *testing.T) {
	requireTools(t, "bash", "curl")
	url := stalledListener(t)
	err, out, took := runCIScript(t, "bounded.sh", nil, "-m", "2", "-t", "2", "the release's tag", "--", "curl", "-s", url)
	wantStallError(t, err, out, took, 20*time.Second,
		"bounded.sh: the release's tag: try 1 of 2 failed: no result in 2 s (killed)",
		"::error title=network call failed::the release's tag: no result in 2 s (killed); gave up after 2 of 2 tries")
	if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 124 {
		t.Errorf("bounded.sh exited %v, want 124", err)
	}
}

// And passes a command's stdin, stdout and status through.
func TestBoundedPassesThrough(t *testing.T) {
	requireTools(t, "bash")
	path, _ := filepath.Abs(filepath.Join("..", "..", ".github", "scripts", "bounded.sh"))
	cmd := exec.Command("bash", path, "-m", "10", "a read", "--", "tr", "a-z", "A-Z")
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "RUNNER_TEMP=" + t.TempDir()}
	cmd.Stdin = strings.NewReader("hello")
	out, err := cmd.Output()
	if err != nil || string(out) != "HELLO" {
		t.Errorf("bounded.sh tr = %q, %v; want HELLO", out, err)
	}
	err, outs, _ := runCIScript(t, "bounded.sh", nil, "-m", "10", "a failure", "--", "bash", "-c", "exit 3")
	if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 3 || !strings.Contains(outs, "::error title=network call failed::a failure: exit status 3") {
		t.Errorf("bounded.sh 'exit 3' = %v:\n%s", err, outs)
	}
}
