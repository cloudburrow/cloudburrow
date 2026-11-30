package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// shortBackoff makes download's waits without a Retry-After 1ms for a test.
func shortBackoff(t *testing.T) {
	t.Helper()
	old := downloadBackoff
	downloadBackoff = func(int) time.Duration { return time.Millisecond }
	t.Cleanup(func() { downloadBackoff = old })
}

// TestFetchSparkConnectorWaitsOutTooManyRequests (#2328): Maven Central
// answered 429 Too Many Requests for the BigQuery connector for Spark and
// the batch failed. A busy answer (429, or 503 with a Retry-After) is
// asked again after the wait it names, and the jar is the pinned one.
func TestFetchSparkConnectorWaitsOutTooManyRequests(t *testing.T) {
	shortBackoff(t)
	body := []byte("connector jar")
	h := sha256.Sum256(body)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch calls.Add(1) {
		case 1:
			http.Error(w, "slow down", http.StatusTooManyRequests)
		case 2:
			w.Header().Set("Retry-After", "0")
			http.Error(w, "slow down", http.StatusTooManyRequests)
		case 3:
			w.Header().Set("Retry-After", "0")
			http.Error(w, "busy", http.StatusServiceUnavailable)
		default:
			_, _ = w.Write(body)
		}
	}))
	defer srv.Close()
	dir := t.TempDir()
	rt := sparkRuntime{connectorURL: srv.URL + "/spark-3.5-bigquery.jar", connectorSHA: hex.EncodeToString(h[:]),
		connectorFile: "spark-3.5-bigquery.jar", sparkVersion: "3.5"}
	var log strings.Builder
	p, err := fetchSparkConnector(context.Background(), dir, rt, &log)
	if err != nil {
		t.Fatalf("fetchSparkConnector: %v", err)
	}
	if got, _ := os.ReadFile(p); string(got) != string(body) || p != filepath.Join(dir, rt.connectorFile) {
		t.Fatalf("got %s with %q", p, got)
	}
	if n := calls.Load(); n != 4 {
		t.Fatalf("%d requests, want 4 (three busy answers, then the jar)", n)
	}
	if !strings.Contains(log.String(), "fetching the BigQuery connector for Spark 3.5") {
		t.Fatalf("log %q does not say what it fetches", log.String())
	}
	// Cached: no further request.
	if _, err := fetchSparkConnector(context.Background(), dir, rt, io.Discard); err != nil || calls.Load() != 4 {
		t.Fatalf("second fetch: %v after %d requests, want the cached jar", err, calls.Load())
	}
}

// TestDownloadGivesUpAndDoesNotRetryOtherErrors: a server busy on every
// ask is given up on after downloadRetries more asks, its status in the
// error; a 404 or a 503 without Retry-After is not asked again.
func TestDownloadGivesUpAndDoesNotRetryOtherErrors(t *testing.T) {
	shortBackoff(t)
	for _, c := range []struct {
		status     int
		retryAfter string
		want       int32
	}{
		{http.StatusTooManyRequests, "", int32(downloadRetries) + 1},
		{http.StatusNotFound, "", 1},
		{http.StatusServiceUnavailable, "", 1},
		{http.StatusInternalServerError, "0", 1},
	} {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			if c.retryAfter != "" {
				w.Header().Set("Retry-After", c.retryAfter)
			}
			http.Error(w, "no", c.status)
		}))
		err := download(context.Background(), srv.URL, filepath.Join(t.TempDir(), "f"))
		srv.Close()
		if err == nil || !strings.Contains(err.Error(), http.StatusText(c.status)) {
			t.Errorf("%d: error %v, want one naming the status", c.status, err)
		}
		if n := calls.Load(); n != c.want {
			t.Errorf("%d (Retry-After %q): %d requests, want %d", c.status, c.retryAfter, n, c.want)
		}
	}
}

// TestDownloadStopsWaitingWhenCancelled: a wait for a busy server ends
// with the caller's context.
func TestDownloadStopsWaitingWhenCancelled(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "60")
		http.Error(w, "slow down", http.StatusTooManyRequests)
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := download(ctx, srv.URL, filepath.Join(t.TempDir(), "f"))
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 10*time.Second {
		t.Fatalf("download: %v after %v, want the context's deadline promptly", err, time.Since(start))
	}
}

// TestBusyWaitHonoursRetryAfter: seconds and dates are honoured up to
// maxRetryAfter, a date in the past is no wait, and without a usable
// Retry-After the nth backoff is used.
func TestBusyWaitHonoursRetryAfter(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	resp := func(status int, ra string) *http.Response {
		r := &http.Response{StatusCode: status, Header: http.Header{}}
		if ra != "" {
			r.Header.Set("Retry-After", ra)
		}
		return r
	}
	for _, c := range []struct {
		r    *http.Response
		want time.Duration
		busy bool
	}{
		{resp(429, "7"), 7 * time.Second, true},
		{resp(429, "100000"), maxRetryAfter, true},
		{resp(503, now.Add(30*time.Second).Format(http.TimeFormat)), 30 * time.Second, true},
		{resp(429, now.Add(-time.Hour).Format(http.TimeFormat)), 0, true},
		{resp(429, ""), downloadBackoff(2), true},
		{resp(429, "soon"), downloadBackoff(2), true},
		{resp(503, ""), 0, false},
		{resp(200, "5"), 0, false},
	} {
		got, busy := busyWait(c.r, 2, now)
		if got != c.want || busy != c.busy {
			t.Errorf("%d Retry-After %q: %v %v, want %v %v", c.r.StatusCode, c.r.Header.Get("Retry-After"), got, busy, c.want, c.busy)
		}
	}
	if downloadBackoff(0) != 5*time.Second || downloadBackoff(10) != time.Minute {
		t.Errorf("backoff %v .. %v, want 5s .. 1m", downloadBackoff(0), downloadBackoff(10))
	}
}
