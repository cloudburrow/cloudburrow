package httpfetch

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func sum(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

// payload is a body large enough to be cut in two.
var payload = bytes.Repeat([]byte("0123456789abcdef"), 64<<10) // 1 MiB

// cut writes the first n bytes of body after headers that promise all of
// it, then closes the connection: a CDN dropping a download mid-stream.
// (A server-side RST is not used: macOS's loopback can hold it until the
// client's 30 s keep-alive probe; resetBody makes the reset instead.)
func cut(t *testing.T, w http.ResponseWriter, body []byte, n int) {
	t.Helper()
	_, _ = w.Write(body[:n])
	w.(http.Flusher).Flush()
	conn, _, err := w.(http.Hijacker).Hijack()
	if err != nil {
		t.Error(err)
		return
	}
	_ = conn.Close()
}

// resetTransport fails the body of its first response with ECONNRESET
// after n bytes, as the kernel reports a peer's reset.
type resetTransport struct {
	n    int64
	used atomic.Bool
}

func (rt *resetTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := http.DefaultTransport.RoundTrip(r)
	if err != nil || rt.used.Swap(true) {
		return resp, err
	}
	resp.Body = &resetBody{rc: resp.Body, left: rt.n}
	return resp, nil
}

type resetBody struct {
	rc   io.ReadCloser
	left int64
}

func (b *resetBody) Read(p []byte) (int, error) {
	if b.left <= 0 {
		return 0, &net.OpError{Op: "read", Net: "tcp", Err: os.NewSyscallError("read", syscall.ECONNRESET)}
	}
	if int64(len(p)) > b.left {
		p = p[:b.left]
	}
	n, err := b.rc.Read(p)
	b.left -= int64(n)
	return n, err
}

func (b *resetBody) Close() error { return b.rc.Close() }

// rangeServer serves body with ranges when asked, ETag "v1", cutting the
// first full response after half the body when failFirst; it records the Range and If-Range
// of each request.
type rangeServer struct {
	t         *testing.T
	body      []byte
	ranges    bool // Accept-Ranges: bytes, and Range honoured
	mu        sync.Mutex
	requests  []string // "Range|If-Range" of each request
	failFirst bool
}

func (s *rangeServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.requests = append(s.requests, r.Header.Get("Range")+"|"+r.Header.Get("If-Range"))
	first := len(s.requests) == 1
	s.mu.Unlock()
	w.Header().Set("ETag", `"v1"`)
	if s.ranges {
		w.Header().Set("Accept-Ranges", "bytes")
	}
	if rg := r.Header.Get("Range"); s.ranges && rg != "" && r.Header.Get("If-Range") == `"v1"` {
		from, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(rg, "bytes="), "-"))
		if err != nil || from >= len(s.body) {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, len(s.body)-1, len(s.body)))
		w.Header().Set("Content-Length", strconv.Itoa(len(s.body)-from))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(s.body[from:])
		return
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(s.body)))
	if first && s.failFirst {
		cut(s.t, w, s.body, len(s.body)/2)
		return
	}
	_, _ = w.Write(s.body)
}

func fileOpts(body []byte) FileOptions {
	return FileOptions{Options: fast, SHA256: sum(body), Size: int64(len(body))}
}

// The issue's case: a download reset mid-stream (ECONNRESET) is resumed
// from where it stopped, with a Range guarded by If-Range, and the file is
// whole.
func TestFileResumesAResetDownload(t *testing.T) {
	t.Parallel()
	s := &rangeServer{t: t, body: payload, ranges: true}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	dst := filepath.Join(t.TempDir(), "model.bin")
	var progress atomic.Int64
	o := fileOpts(payload)
	o.Progress = func(d int64) { progress.Add(d) }
	o.Client = &http.Client{Transport: &resetTransport{n: int64(len(payload) / 2)}}
	var logged []string
	o.Logf = func(f string, a ...any) { logged = append(logged, fmt.Sprintf(f, a...)) }
	n, err := File(context.Background(), srv.URL, dst, o)
	if err != nil {
		t.Fatalf("File = %v", err)
	}
	if b, _ := os.ReadFile(dst); !bytes.Equal(b, payload) {
		t.Fatalf("file has %d bytes, not the payload", len(b))
	}
	half := len(payload) / 2
	if want := []string{"|", fmt.Sprintf("bytes=%d-|\"v1\"", half)}; fmt.Sprint(s.requests) != fmt.Sprint(want) {
		t.Errorf("requests %q, want %q", s.requests, want)
	}
	if len(logged) != 1 || !strings.Contains(logged[0], "connection reset by peer") {
		t.Errorf("retries logged %q; want the one reset", logged)
	}
	if n != int64(len(payload)) || progress.Load() != int64(len(payload)) {
		t.Errorf("received %d bytes, progress %d; want %d each (half, then the rest)", n, progress.Load(), len(payload))
	}
	assertNoPartials(t, filepath.Dir(dst))
}

// A body the server cuts short of its Content-Length is resumed too.
func TestFileResumesACutShortDownload(t *testing.T) {
	t.Parallel()
	s := &rangeServer{t: t, body: payload, ranges: true, failFirst: true}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	dst := filepath.Join(t.TempDir(), "f")
	if _, err := File(context.Background(), srv.URL, dst, fileOpts(payload)); err != nil {
		t.Fatalf("File = %v", err)
	}
	if b, _ := os.ReadFile(dst); !bytes.Equal(b, payload) {
		t.Fatal("file is not the payload")
	}
	if want := []string{"|", fmt.Sprintf("bytes=%d-|\"v1\"", len(payload)/2)}; fmt.Sprint(s.requests) != fmt.Sprint(want) {
		t.Errorf("requests %q, want %q", s.requests, want)
	}
}

// A server that does not accept ranges is asked for the whole file again.
func TestFileRestartsWithoutRanges(t *testing.T) {
	t.Parallel()
	s := &rangeServer{t: t, body: payload, failFirst: true}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	dst := filepath.Join(t.TempDir(), "jar")
	var progress atomic.Int64
	o := fileOpts(payload)
	o.Progress = func(d int64) { progress.Add(d) }
	if _, err := File(context.Background(), srv.URL, dst, o); err != nil {
		t.Fatalf("File = %v", err)
	}
	if b, _ := os.ReadFile(dst); !bytes.Equal(b, payload) {
		t.Fatal("file is not the payload")
	}
	if fmt.Sprint(s.requests) != "[| |]" {
		t.Errorf("requests %q, want two without Range", s.requests)
	}
	if progress.Load() != int64(len(payload)) {
		t.Errorf("progress %d after the restart, want %d", progress.Load(), len(payload))
	}
}

// A file changed since the first response (If-Range no longer matches)
// is sent whole, and File starts again rather than splicing two versions.
func TestFileRestartsWhenTheFileChanged(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		if hits.Add(1) == 1 {
			w.Header().Set("ETag", `"old"`)
			cut(t, w, payload, 1000)
			return
		}
		w.Header().Set("ETag", `"new"`) // the If-Range "old" does not match: 200
		_, _ = w.Write(payload)
	}))
	t.Cleanup(srv.Close)
	dst := filepath.Join(t.TempDir(), "f")
	if _, err := File(context.Background(), srv.URL, dst, fileOpts(payload)); err != nil {
		t.Fatalf("File = %v", err)
	}
	if b, _ := os.ReadFile(dst); !bytes.Equal(b, payload) {
		t.Fatal("file is not the payload")
	}
}

// A body of other bytes fails at once with ErrChecksum, leaves dst as it
// was and no temporary file behind.
func TestFileChecksumMismatchIsNotRetried(t *testing.T) {
	t.Parallel()
	srv, hits := serve(t, "tampered", []int{200}, nil)
	dir := t.TempDir()
	dst := filepath.Join(dir, "f")
	if err := os.WriteFile(dst, []byte("previous"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := File(context.Background(), srv.URL, dst, FileOptions{Options: fast, SHA256: sum([]byte("genuine"))})
	if !errors.Is(err, ErrChecksum) {
		t.Fatalf("File = %v; want ErrChecksum", err)
	}
	if hits.Load() != 1 {
		t.Errorf("%d requests, want 1", hits.Load())
	}
	if b, _ := os.ReadFile(dst); string(b) != "previous" {
		t.Errorf("dst = %q; want it untouched", b)
	}
	assertNoPartials(t, dir)
}

func TestFileStatuses(t *testing.T) {
	t.Parallel()
	for code, want := range map[int]int32{404: 1, 403: 1, 410: 1, 408: 2, 429: 2, 500: 2, 502: 2, 503: 2} {
		srv, hits := serve(t, "ok", []int{code, 200}, nil)
		dir := t.TempDir()
		_, err := File(context.Background(), srv.URL, filepath.Join(dir, "f"), FileOptions{Options: fast, SHA256: sum([]byte("ok"))})
		if got := hits.Load(); got != want {
			t.Errorf("HTTP %d: %d requests, want %d (err %v)", code, got, want, err)
		}
		if (want == 1) != (err != nil) {
			t.Errorf("HTTP %d: File = %v", code, err)
		}
		if want == 1 {
			assertNoPartials(t, dir)
		}
	}
}

func TestFileHonoursRetryAfter(t *testing.T) {
	t.Parallel()
	srv, hits := serve(t, "ok", []int{429, 200}, func(n int, h http.Header) {
		if n == 1 {
			h.Set("Retry-After", "1")
		}
	})
	start := time.Now()
	if _, err := File(context.Background(), srv.URL, filepath.Join(t.TempDir(), "f"), FileOptions{Options: fast, SHA256: sum([]byte("ok"))}); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d < time.Second || hits.Load() != 2 {
		t.Errorf("%d requests in %s; want 2, a second apart", hits.Load(), d)
	}
}

// A body past Size fails at once.
func TestFileLargerThanItsSizeFails(t *testing.T) {
	t.Parallel()
	srv, hits := serve(t, "0123456789", []int{200}, nil)
	_, err := File(context.Background(), srv.URL, filepath.Join(t.TempDir(), "f"), FileOptions{Options: fast, Size: 4})
	if !errors.Is(err, ErrTooLarge) || hits.Load() != 1 {
		t.Fatalf("File = %v after %d requests; want ErrTooLarge after 1", err, hits.Load())
	}
}

// A server that stops sending is given up on after Stall, and retried.
func TestFileStallIsRetried(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			w.Header().Set("Content-Length", "2")
			_, _ = w.Write([]byte("o"))
			w.(http.Flusher).Flush()
			select {
			case <-release:
			case <-r.Context().Done():
			}
			return
		}
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(srv.Close)
	o := FileOptions{Options: fast, SHA256: sum([]byte("ok")), Stall: 200 * time.Millisecond}
	dst := filepath.Join(t.TempDir(), "f")
	if _, err := File(context.Background(), srv.URL, dst, o); err != nil {
		t.Fatalf("File = %v", err)
	}
	if b, _ := os.ReadFile(dst); string(b) != "ok" || hits.Load() != 2 {
		t.Errorf("file %q after %d requests", b, hits.Load())
	}
}

// A server that never answers is given up on after Stall too, and
// retried: the wait for the response's headers is bounded, not only the
// body's gaps (#2907, main run 49198198654's Kafka Connect jars).
func TestFileNoResponseIsRetried(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			select {
			case <-release:
			case <-r.Context().Done():
			}
			return
		}
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(srv.Close)
	o := FileOptions{Options: fast, SHA256: sum([]byte("ok")), Stall: 200 * time.Millisecond}
	dst := filepath.Join(t.TempDir(), "f")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := File(ctx, srv.URL, dst, o); err != nil {
		t.Fatalf("File = %v", err)
	}
	if b, _ := os.ReadFile(dst); string(b) != "ok" || hits.Load() != 2 {
		t.Errorf("file %q after %d requests", b, hits.Load())
	}
}

// A server that never answers any request fails File once its attempts
// run out, as a transient Error that says so, well before the caller's
// deadline.
func TestFileNoResponseEndsTransient(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(srv.Close)
	o := FileOptions{Options: Options{BaseDelay: time.Millisecond, Budget: 10 * time.Second, Attempts: 2},
		SHA256: sum([]byte("ok")), Stall: 100 * time.Millisecond}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	start := time.Now()
	_, err := File(ctx, srv.URL, filepath.Join(t.TempDir(), "f"), o)
	var he *Error
	if !errors.As(err, &he) || !he.Transient || he.Attempts != 2 || !strings.Contains(err.Error(), "no response") {
		t.Fatalf("File = %v; want a transient Error after 2 attempts saying no response came", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("File took %s; want about two stalls of 100 ms", d)
	}
}

// Progress resets the count of attempts: a server that drops every
// response after a further slice still delivers the file.
func TestFileProgressRenewsTheAttempts(t *testing.T) {
	t.Parallel()
	const step = 64 << 10
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		from := 0
		if rg := r.Header.Get("Range"); rg != "" {
			from, _ = strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(rg, "bytes="), "-"))
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, len(payload)-1, len(payload)))
		}
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)-from))
		if from > 0 {
			w.WriteHeader(http.StatusPartialContent)
		}
		rest := payload[from:]
		if len(rest) > step {
			cut(t, w, rest, step)
			return
		}
		_, _ = w.Write(rest)
	}))
	t.Cleanup(srv.Close)
	dst := filepath.Join(t.TempDir(), "f")
	if _, err := File(context.Background(), srv.URL, dst, fileOpts(payload)); err != nil {
		t.Fatalf("File = %v", err)
	}
	if want := int32(len(payload) / step); hits.Load() != want {
		t.Errorf("%d requests, want %d", hits.Load(), want)
	}
}

// The header option is sent on every request, the retry's too.
func TestFileSendsHeader(t *testing.T) {
	t.Parallel()
	var auth []string
	var mu sync.Mutex
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		auth = append(auth, r.Header.Get("Authorization"))
		mu.Unlock()
		if hits.Add(1) == 1 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(srv.Close)
	o := FileOptions{Options: fast, SHA256: sum([]byte("ok")), Header: http.Header{"Authorization": {"Bearer t"}}}
	if _, err := File(context.Background(), srv.URL, filepath.Join(t.TempDir(), "f"), o); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(auth) != "[Bearer t Bearer t]" {
		t.Errorf("Authorization %q", auth)
	}
}

type permanent struct{}

func (permanent) Error() string   { return "refused" }
func (permanent) Permanent() bool { return true }

type refusing struct{}

func (refusing) RoundTrip(*http.Request) (*http.Response, error) { return nil, permanent{} }

// An error that says it is permanent (the egress guard's) is not retried.
func TestAPermanentTransportErrorIsNotRetried(t *testing.T) {
	t.Parallel()
	o := fast
	o.Client = &http.Client{Transport: refusing{}}
	_, err := Get(context.Background(), "https://example.invalid/x", o)
	var fe *Error
	if !errors.As(err, &fe) || fe.Transient || fe.Attempts != 1 {
		t.Fatalf("Get = %v; want one permanent attempt", err)
	}
}

func TestParseContentRange(t *testing.T) {
	t.Parallel()
	for v, want := range map[string][3]int64{
		"bytes 10-19/20": {10, 20, 1}, "bytes 0-0/*": {0, -1, 1}, "bytes */20": {0, 0, 0}, "": {0, 0, 0}, "items 1-2/3": {0, 0, 0},
	} {
		f, tot, ok := parseContentRange(v)
		if ok != (want[2] == 1) || (ok && (f != want[0] || tot != want[1])) {
			t.Errorf("parseContentRange(%q) = %d, %d, %v", v, f, tot, ok)
		}
	}
}

func assertNoPartials(t *testing.T, dir string) {
	t.Helper()
	es, _ := os.ReadDir(dir)
	for _, e := range es {
		if strings.Contains(e.Name(), ".part-") {
			t.Errorf("temporary file %s left behind", e.Name())
		}
	}
}

// Every request carries UserAgent, not Go's default (which Maven
// Central's CDN refuses with 429), unless Header sets its own.
func TestFileUserAgent(t *testing.T) {
	t.Parallel()
	var got []string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = append(got, strings.Join(r.Header.Values("User-Agent"), ","))
		mu.Unlock()
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(srv.Close)
	if _, err := File(context.Background(), srv.URL, filepath.Join(t.TempDir(), "f"), FileOptions{Options: fast, SHA256: sum([]byte("ok"))}); err != nil {
		t.Fatal(err)
	}
	o := FileOptions{Options: fast, Header: http.Header{"User-Agent": {"mine"}}}
	if _, err := File(context.Background(), srv.URL, filepath.Join(t.TempDir(), "f"), o); err != nil {
		t.Fatal(err)
	}
	if _, err := Get(context.Background(), srv.URL, fast); err != nil {
		t.Fatal(err)
	}
	if want := []string{UserAgent, "mine", UserAgent}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("User-Agents %q, want %q", got, want)
	}
}
