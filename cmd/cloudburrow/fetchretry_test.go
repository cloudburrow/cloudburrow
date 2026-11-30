package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestGetRetryingWaitsOutBusyAnswers: a server answering 429 (as Maven
// Central did to the nightly's parallel parts, #2276) and 503 is asked
// again until it answers, and one that never stops is given up on with
// its answer named.
func TestGetRetryingWaitsOutBusyAnswers(t *testing.T) {
	defer func(d time.Duration) { fetchBackoff = d }(fetchBackoff)
	fetchBackoff = time.Millisecond
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch n.Add(1) {
		case 1:
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
		case 2:
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			_, _ = io.WriteString(w, "jar")
		}
	}))
	defer srv.Close()
	resp, err := getRetrying(context.Background(), srv.Client(), srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(b) != "jar" || n.Load() != 3 {
		t.Fatalf("got %d %q after %d requests, want 200 \"jar\" after 3", resp.StatusCode, b, n.Load())
	}

	busy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer busy.Close()
	if _, err := getRetrying(context.Background(), busy.Client(), busy.URL); err == nil || !strings.Contains(err.Error(), "429 Too Many Requests, 6 times") {
		t.Fatalf("a server always busy: %v, want its 429 named after %d attempts", err, fetchAttempts)
	}

	missing := httptest.NewServer(http.NotFoundHandler())
	defer missing.Close()
	resp, err = getRetrying(context.Background(), missing.Client(), missing.URL)
	if err != nil || resp.StatusCode != http.StatusNotFound {
		t.Fatalf("a 404 is answered at once: %v %v", resp, err)
	}
	resp.Body.Close()
}
