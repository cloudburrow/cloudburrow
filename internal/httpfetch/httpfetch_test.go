package httpfetch

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

// fast keeps the retries' waits short.
var fast = Options{BaseDelay: time.Millisecond, Budget: 10 * time.Second}

// serve answers the n-th request (from 1) with codes[n-1], the last code
// for every later one, and counts the requests.
func serve(t *testing.T, body string, codes []int, header func(n int, h http.Header)) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := int(hits.Add(1))
		code := codes[min(n, len(codes))-1]
		if header != nil {
			header(n, w.Header())
		}
		w.WriteHeader(code)
		if code == http.StatusOK {
			_, _ = w.Write([]byte(body))
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

// The failure that broke compat part 11: one 500 from the release CDN.
func TestA500ThenA200Succeeds(t *testing.T) {
	t.Parallel()
	srv, hits := serve(t, "serving-core", []int{500, 200}, nil)
	b, err := Get(context.Background(), srv.URL, fast)
	if err != nil || string(b) != "serving-core" {
		t.Fatalf("Get = %q, %v; want the body after one retry", b, err)
	}
	if hits.Load() != 2 {
		t.Errorf("%d requests, want 2", hits.Load())
	}
}

func TestA404FailsAtOnce(t *testing.T) {
	t.Parallel()
	srv, hits := serve(t, "", []int{404}, nil)
	_, err := Get(context.Background(), srv.URL, fast)
	var se *StatusError
	if !errors.As(err, &se) || se.StatusCode != 404 {
		t.Fatalf("Get = %v; want a 404 StatusError", err)
	}
	var fe *Error
	if !errors.As(err, &fe) || fe.Transient || fe.Attempts != 1 {
		t.Errorf("Get = %#v; want one permanent attempt", fe)
	}
	if hits.Load() != 1 {
		t.Errorf("%d requests for a 404, want 1", hits.Load())
	}
}

// Every 4xx but 408 and 429 is permanent; those two and every 5xx are not.
func TestWhichStatusesAreRetried(t *testing.T) {
	t.Parallel()
	for code, want := range map[int]int32{400: 1, 401: 1, 403: 1, 410: 1, 408: 2, 429: 2, 500: 2, 502: 2, 503: 2, 504: 2} {
		srv, hits := serve(t, "ok", []int{code, 200}, nil)
		_, err := Get(context.Background(), srv.URL, fast)
		if got := hits.Load(); got != want {
			t.Errorf("HTTP %d: %d requests, want %d (err %v)", code, got, want, err)
		}
	}
}

func TestRetryAfterIsHonoured(t *testing.T) {
	t.Parallel()
	srv, hits := serve(t, "ok", []int{503, 200}, func(n int, h http.Header) {
		if n == 1 {
			h.Set("Retry-After", "1")
		}
	})
	start := time.Now()
	b, err := Get(context.Background(), srv.URL, fast)
	if err != nil || string(b) != "ok" {
		t.Fatalf("Get = %q, %v", b, err)
	}
	if d := time.Since(start); d < time.Second {
		t.Errorf("retried after %s, before the 1 s Retry-After", d)
	}
	if hits.Load() != 2 {
		t.Errorf("%d requests, want 2", hits.Load())
	}
}

func TestRetryAfterAsADate(t *testing.T) {
	t.Parallel()
	if d := parseRetryAfter(time.Now().Add(3 * time.Second).UTC().Format(http.TimeFormat)); d < time.Second || d > 3*time.Second {
		t.Errorf("Retry-After date = %s, want about 2-3 s", d)
	}
	for _, v := range []string{"", "-1", "soon", "Mon, 01 Jan 2001 00:00:00 GMT"} {
		if d := parseRetryAfter(v); d != 0 {
			t.Errorf("Retry-After %q = %s, want 0", v, d)
		}
	}
}

// A Retry-After past the budget ends the retries rather than being cut
// short.
func TestRetryAfterPastTheBudgetGivesUp(t *testing.T) {
	t.Parallel()
	srv, hits := serve(t, "ok", []int{429, 200}, func(_ int, h http.Header) { h.Set("Retry-After", "120") })
	start := time.Now()
	_, err := Get(context.Background(), srv.URL, fast)
	var fe *Error
	if !errors.As(err, &fe) || !fe.Transient {
		t.Fatalf("Get = %v; want the 429, given up on", err)
	}
	if hits.Load() != 1 || time.Since(start) > 5*time.Second {
		t.Errorf("%d requests in %s; want 1, at once", hits.Load(), time.Since(start))
	}
}

func TestRetriesAreBounded(t *testing.T) {
	t.Parallel()
	srv, hits := serve(t, "", []int{500}, nil)
	_, err := Get(context.Background(), srv.URL, fast)
	var fe *Error
	if !errors.As(err, &fe) || !fe.Transient || fe.Attempts != DefaultAttempts {
		t.Fatalf("Get = %v; want %d attempts", err, DefaultAttempts)
	}
	if hits.Load() != DefaultAttempts {
		t.Errorf("%d requests, want %d", hits.Load(), DefaultAttempts)
	}
}

// A body cut short of its Content-Length is retried.
func TestAShortReadIsRetried(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			w.Header().Set("Content-Length", strconv.Itoa(100))
			_, _ = w.Write([]byte("half"))
			return // the server closes the connection short of 100 bytes
		}
		_, _ = w.Write([]byte("whole"))
	}))
	t.Cleanup(srv.Close)
	b, err := Get(context.Background(), srv.URL, fast)
	if err != nil || string(b) != "whole" {
		t.Fatalf("Get = %q, %v", b, err)
	}
	if hits.Load() != 2 {
		t.Errorf("%d requests, want 2", hits.Load())
	}
}

// A refused connection is retried, until the budget runs out.
func TestARefusedConnectionIsRetried(t *testing.T) {
	t.Parallel()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	_, err = Get(context.Background(), "http://"+addr+"/x", fast)
	var fe *Error
	if !errors.As(err, &fe) || !fe.Transient || fe.Attempts != DefaultAttempts {
		t.Errorf("Get = %v; want %d attempts at a refused port", err, DefaultAttempts)
	}
}

func TestTooLargeFailsAtOnce(t *testing.T) {
	t.Parallel()
	srv, hits := serve(t, "0123456789", []int{200}, nil)
	o := fast
	o.MaxBytes = 4
	if _, err := Get(context.Background(), srv.URL, o); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("Get = %v; want ErrTooLarge", err)
	}
	if hits.Load() != 1 {
		t.Errorf("%d requests, want 1", hits.Load())
	}
}

func TestTheCallersContextStopsTheRetries(t *testing.T) {
	t.Parallel()
	srv, hits := serve(t, "", []int{500}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	o := fast
	o.BaseDelay = time.Hour
	o.Budget = 2 * time.Hour
	go func() { time.Sleep(100 * time.Millisecond); cancel() }()
	start := time.Now()
	if _, err := Get(ctx, srv.URL, o); err == nil {
		t.Fatal("Get succeeded")
	}
	if time.Since(start) > 10*time.Second || hits.Load() != 1 {
		t.Errorf("%d requests in %s after the cancel", hits.Load(), time.Since(start))
	}
}
