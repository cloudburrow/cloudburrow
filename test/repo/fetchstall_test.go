package repo

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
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

// One range of the blob crawls (main run 49089741994's
// instance-images-memorystore had 1482 of its 1836 MB at 96 s and took
// 423 s): the stream that finds no chunk left requests the crawling chunk
// again, the faster copy wins, and the artifact is whole, its digest
// checked, long before the crawl would end.
func TestFetchArtifactRerequestsACrawlingRange(t *testing.T) {
	requireTools(t, "bash", "curl", "jq", "unzip", "sha256sum")
	f := fakeRunArtifacts(t)
	// A 9 MB artifact in 1 MB chunks: the first request for bytes from
	// 4 MiB on sends one byte a second; later ones are served at once.
	big, data := bigFakeArtifact(t, "instance-images-crawl")
	f.arts = append([]*fakeArtifact{big}, f.arts...)
	var mu sync.Mutex
	crawled := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/blob/5000" && strings.HasPrefix(r.Header.Get("Range"), "bytes=4194304-") {
			mu.Lock()
			crawled++
			first := crawled == 1
			mu.Unlock()
			if first {
				w.Header().Set("Content-Range", fmt.Sprintf("bytes 4194304-5242879/%d", len(big.zip)))
				w.Header().Set("Content-Length", "1048576")
				w.WriteHeader(http.StatusPartialContent)
				for i := 0; i < 1<<20; i++ {
					select {
					case <-r.Context().Done():
						return
					case <-time.After(time.Second):
					}
					w.Write(big.zip[4194304+i : 4194304+i+1])
					w.(http.Flusher).Flush()
				}
				return
			}
		}
		f.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	dest := t.TempDir()
	err, out, took := runCIScript(t, "fetch-artifact.sh", []string{
		"GH_TOKEN=fake", "GITHUB_REPOSITORY=o/r", "GITHUB_RUN_ID=7", "GITHUB_API_URL=" + srv.URL,
		"FETCH_CHUNK_MB=1", "FETCH_STREAMS=4", "FETCH_HEDGE_SECONDS=3", "FETCH_STALL_SECONDS=60",
	}, dest, "instance-images-crawl")
	if err != nil {
		t.Fatalf("fetch-artifact.sh: %v\n%s", err, out)
	}
	if took > 30*time.Second {
		t.Errorf("took %s: the crawling range was not requested again\n%s", took, out)
	}
	for _, want := range []string{"range 4194304-5242879: on its way for", "requesting it again", "instance-images-crawl: 9 MB in", "10 chunks, 4 streams"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	got, err := os.ReadFile(filepath.Join(dest, "big.tar"))
	if err != nil || !bytes.Equal(got, data) {
		t.Errorf("big.tar: %d bytes, %v; want the artifact's %d", len(got), err, len(data))
	}
}

// bigFakeArtifact: a 9 MiB artifact, id 5000, whose zip stores big.tar
// uncompressed, and big.tar's bytes.
func bigFakeArtifact(t *testing.T, name string) (*fakeArtifact, []byte) {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	zf, err := zw.CreateHeader(&zip.FileHeader{Name: "big.tar", Method: zip.Store})
	if err != nil {
		t.Fatal(err)
	}
	data := make([]byte, 9<<20)
	for i := range data {
		data[i] = byte(i * 7)
	}
	zf.Write(data)
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(buf.Bytes())
	return &fakeArtifact{id: 5000, name: name, zip: buf.Bytes(), digest: "sha256:" + hex.EncodeToString(sum[:])}, data
}

// Each chunk is taken by one stream only, whatever mkdir does when two
// make one directory at once. The streams claimed chunks with mkdir, and
// Ubuntu 26.04's (uutils coreutils 0.10.0) exits 0 for both of two
// concurrent mkdirs of one directory: main run 50217954600 (#3154) took
// TestFetchArtifactRerequestsACrawlingRange's crawling chunk twice, the
// second copy fetched it at once, and the crawl was never reported or
// requested again. Here a mkdir that always succeeds (mkdir -p), as the
// worst of those races, is first on PATH, and every range must be asked
// for once.
func TestFetchArtifactClaimsEachChunkOnce(t *testing.T) {
	requireTools(t, "bash", "curl", "jq", "unzip", "sha256sum", "mkdir")
	realMkdir, _ := exec.LookPath("mkdir")
	bin := t.TempDir()
	shim := "#!/bin/sh\nexec " + realMkdir + " -p \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "mkdir"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	f := fakeRunArtifacts(t)
	big, data := bigFakeArtifact(t, "instance-images-once")
	f.arts = append([]*fakeArtifact{big}, f.arts...)
	var mu sync.Mutex
	asked := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/blob/5000" {
			mu.Lock()
			asked[r.Header.Get("Range")]++
			mu.Unlock()
		}
		f.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	dest := t.TempDir()
	path, err := filepath.Abs(filepath.Join("..", "..", ".github", "scripts", "fetch-artifact.sh"))
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	cmd := exec.Command("bash", path, dest, "instance-images-once")
	cmd.Env = []string{"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"), "HOME=" + tmp, "RUNNER_TEMP=" + tmp,
		"GH_TOKEN=fake", "GITHUB_REPOSITORY=o/r", "GITHUB_RUN_ID=7", "GITHUB_API_URL=" + srv.URL,
		"FETCH_CHUNK_MB=1", "FETCH_STREAMS=4"}
	outb, err := cmd.CombinedOutput()
	out := string(outb)
	if err != nil {
		t.Fatalf("fetch-artifact.sh: %v\n%s", err, out)
	}
	mu.Lock()
	defer mu.Unlock()
	n := (len(big.zip) + 1<<20 - 1) >> 20
	if len(asked) != n {
		t.Errorf("%d distinct ranges asked for, want the %d chunks: %v\n%s", len(asked), n, asked, out)
	}
	for i := 0; i < n; i++ {
		last := min((i+1)<<20, len(big.zip)) - 1
		rng := fmt.Sprintf("bytes=%d-%d", i<<20, last)
		if asked[rng] != 1 {
			t.Errorf("%s asked for %d times, want once (two streams took the chunk)\n%s", rng, asked[rng], out)
		}
	}
	got, err := os.ReadFile(filepath.Join(dest, "big.tar"))
	if err != nil || !bytes.Equal(got, data) {
		t.Errorf("big.tar: %d bytes, %v; want the artifact's %d", len(got), err, len(data))
	}
}

// GitHub's secondary rate limit (main run 49089741994: 12 parts failed
// setup on "HTTP error 403" four times in 12 to 15 s): a 403 or 429 with
// Retry-After, or with "rate limit" in its answer, is tried again after
// the wait it asks for, beyond the four tries an error gets.
func TestFetchArtifactWaitsOutTheRateLimit(t *testing.T) {
	requireTools(t, "bash", "curl", "jq", "unzip", "sha256sum")
	f := fakeRunArtifacts(t)
	var mu sync.Mutex
	refused := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		n := refused
		if n < 5 && r.URL.Path == "/repos/o/r/actions/runs/7/artifacts" {
			refused++
			mu.Unlock()
			if n%2 == 0 {
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(http.StatusTooManyRequests)
			} else {
				w.WriteHeader(http.StatusForbidden)
			}
			fmt.Fprint(w, `{"message":"You have exceeded a secondary rate limit. Please wait a few minutes before you try again."}`)
			return
		}
		mu.Unlock()
		f.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	err, out, _ := runCIScript(t, "fetch-artifact.sh", []string{
		"GH_TOKEN=fake", "GITHUB_REPOSITORY=o/r", "GITHUB_RUN_ID=7", "GITHUB_API_URL=" + srv.URL,
		"FETCH_ARTIFACT_SECONDS=200", "FETCH_RATE_WAIT=1",
	}, t.TempDir(), "test-binaries")
	if err != nil {
		t.Fatalf("fetch-artifact.sh: %v\n%s", err, out)
	}
	for _, want := range []string{"try 1 of 10 failed: HTTP error", "GitHub's rate limit (Retry-After 1", "try 5 of 10 failed", "test-binaries: 0 MB in"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}
