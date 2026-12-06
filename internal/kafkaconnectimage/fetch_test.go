package kafkaconnectimage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/httpfetch"
)

func sum(b string) string { s := sha256.Sum256([]byte(b)); return hex.EncodeToString(s[:]) }

const jar = "PK\x03\x04 the genuine jar's bytes"

// errorPage is what main run 47680580110's Maven Central sent for every
// jar: a 200 with other bytes than the pin's.
const errorPage = "<html><body>Too many requests</body></html>"

// serveBodies answers request n with bodies[n] (the last one thereafter),
// as text/html for errorPage.
func serveBodies(t *testing.T, bodies ...string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := int(hits.Add(1)) - 1
		if n >= len(bodies) {
			n = len(bodies) - 1
		}
		if bodies[n] == errorPage {
			w.Header().Set("Content-Type", "text/html")
		}
		_, _ = w.Write([]byte(bodies[n]))
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func fastFetch(c *http.Client) FetchOptions {
	return FetchOptions{
		Options:    httpfetch.Options{Client: c, BaseDelay: time.Millisecond, Attempts: 2, Budget: 5 * time.Second},
		RoundDelay: time.Millisecond,
	}
}

// The run's case: a wrong body, then the genuine one, is fetched again and
// kept once it matches the pin.
func TestFetchRetriesABodyOfOtherBytes(t *testing.T) {
	t.Parallel()
	srv, hits := serveBodies(t, errorPage, jar)
	dir := t.TempDir()
	d := Download{File: "sf/x-1.0.jar", URL: srv.URL + "/x-1.0.jar", SHA256: sum(jar)}
	var logged []string
	o := fastFetch(srv.Client())
	o.Logf = func(f string, a ...any) { logged = append(logged, f) }
	paths, err := fetchAll(context.Background(), dir, []Download{d}, o)
	if err != nil {
		t.Fatalf("fetchAll = %v", err)
	}
	if hits.Load() != 2 {
		t.Errorf("%d requests, want 2", hits.Load())
	}
	b, err := os.ReadFile(paths[d.File])
	if err != nil || string(b) != jar {
		t.Fatalf("cached %q (%v), want the jar", b, err)
	}
	if paths[d.File] != filepath.Join(dir, d.SHA256[:16]+"-x-1.0.jar") {
		t.Errorf("cached at %s", paths[d.File])
	}
	if len(logged) != 1 {
		t.Errorf("logged %q, want the one retry", logged)
	}
	// Cached: a second fetch asks nothing.
	if _, err := fetchAll(context.Background(), dir, []Download{d}, o); err != nil || hits.Load() != 2 {
		t.Errorf("refetch = %v after %d requests; want none made", err, hits.Load())
	}
}

// A body that never matches fails after Rounds, naming the jar, its URL,
// the status and both digests, and leaves nothing in the cache.
func TestFetchFailureNamesJarURLStatusAndDigests(t *testing.T) {
	t.Parallel()
	srv, hits := serveBodies(t, errorPage)
	dir := t.TempDir()
	d := Download{File: "sf/guava-33.8.0-jre.jar", URL: srv.URL + "/guava-33.8.0-jre.jar", SHA256: sum(jar)}
	o := fastFetch(srv.Client())
	o.Rounds = 3
	_, err := fetchAll(context.Background(), dir, []Download{d}, o)
	var fe *FetchError
	if !errors.As(err, &fe) {
		t.Fatalf("fetchAll = %v; want a FetchError", err)
	}
	if hits.Load() != 3 || fe.Rounds != 3 {
		t.Errorf("%d requests, %d rounds; want 3 each", hits.Load(), fe.Rounds)
	}
	if fe.File != d.File || fe.URL != d.URL || fe.Status != "200 OK" || fe.ContentType != "text/html" ||
		fe.Got != sum(errorPage) || fe.Want != d.SHA256 || !errors.Is(err, httpfetch.ErrChecksum) {
		t.Errorf("FetchError %+v", fe)
	}
	msg := err.Error()
	for _, want := range []string{d.File, d.URL, "HTTP 200 OK", "text/html", "got sha256 " + sum(errorPage), "want sha256 " + d.SHA256} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q lacks %q", msg, want)
		}
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Errorf("cache holds %v", left)
	}
}

// A 404 is not retried, and its status is named.
func TestFetchNotFoundIsNotRetried(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	d := Download{File: "a.jar", URL: srv.URL + "/a.jar", SHA256: sum(jar)}
	_, err := fetchAll(context.Background(), t.TempDir(), []Download{d}, fastFetch(srv.Client()))
	var fe *FetchError
	if !errors.As(err, &fe) || fe.Status != "404 Not Found" || fe.Got != "" || hits.Load() != 1 {
		t.Fatalf("fetchAll = %v after %d requests; want one 404", err, hits.Load())
	}
	if !strings.Contains(err.Error(), "HTTP 404 Not Found") || !strings.Contains(err.Error(), "want sha256 "+d.SHA256) {
		t.Errorf("error %q", err)
	}
}

// A 503 that outlasts httpfetch's attempts is started over in a new round.
func TestFetchRetriesTransientFailuresAcrossRounds(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) <= 2 { // both of the first round's attempts
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(jar))
	}))
	t.Cleanup(srv.Close)
	d := Download{File: "a.jar", URL: srv.URL + "/a.jar", SHA256: sum(jar)}
	if _, err := fetchAll(context.Background(), t.TempDir(), []Download{d}, fastFetch(srv.Client())); err != nil || hits.Load() != 3 {
		t.Fatalf("fetchAll = %v after %d requests; want success on the third", err, hits.Load())
	}
}

// stage lays the cached files out as the Dockerfile's dl/ expects.
func TestStage(t *testing.T) {
	t.Parallel()
	src := filepath.Join(t.TempDir(), "abc-x.jar")
	if err := os.WriteFile(src, []byte(jar), 0o644); err != nil {
		t.Fatal(err)
	}
	ctxDir := t.TempDir()
	if err := stage(ctxDir, map[string]string{"sf/x.jar": src, "pubsub.jar": src}); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"dl/sf/x.jar", "dl/pubsub.jar"} {
		if b, err := os.ReadFile(filepath.Join(ctxDir, f)); err != nil || string(b) != jar {
			t.Errorf("%s: %q, %v", f, b, err)
		}
	}
}

// The Dockerfile fetches nothing itself: every download comes from the
// build context and is checked against its pin, which the Dockerfile
// (and so the Tag) carries.
func TestDockerfileChecksEveryDownload(t *testing.T) {
	df := Dockerfile()
	if strings.Contains(df, "ADD ") || strings.Contains(df, "://") {
		t.Errorf("the Dockerfile downloads:\n%s", df)
	}
	for _, d := range Downloads() {
		if !strings.Contains(df, "\n"+d.SHA256+"  "+d.File+"\n") {
			t.Errorf("SHA256SUMS lacks %s", d.File)
		}
	}
	if !strings.Contains(df, "RUN cd /dl && sha256sum -c SHA256SUMS\n") {
		t.Errorf("the Dockerfile checks nothing:\n%s", df)
	}
	seen := map[string]bool{}
	for _, d := range Downloads() {
		if seen[d.File] {
			t.Errorf("two downloads at %s", d.File)
		}
		seen[d.File] = true
	}
}
