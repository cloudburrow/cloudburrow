package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// TestFetchPinnedWaitsOutBusyAnswers: Maven Central answering 429 to the
// nightly's parallel Spark parts (#2276) and then 503 is asked again
// until it serves the connector, and a server that never stops being
// busy is given up on with its answer named. (Was getRetrying's test;
// fetchPinned retries through httpfetch since #2329.)
func TestFetchPinnedWaitsOutBusyAnswers(t *testing.T) {
	fastPinnedFetch(t)
	jar := []byte("spark-bigquery-connector")
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch n.Add(1) {
		case 1:
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
		case 2:
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			_, _ = w.Write(jar)
		}
	}))
	defer srv.Close()
	p := filepath.Join(t.TempDir(), "connector.jar")
	got, err := fetchPinned(context.Background(), p, srv.URL+"/connector.jar", hexSum(jar), "the BigQuery connector for Spark", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(got); !bytes.Equal(b, jar) || n.Load() != 3 {
		t.Fatalf("got %q after %d requests, want the jar after 3", b, n.Load())
	}

	busy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer busy.Close()
	q := filepath.Join(t.TempDir(), "busy.jar")
	if _, err := fetchPinned(context.Background(), q, busy.URL+"/busy.jar", hexSum(jar), "busy", io.Discard); err == nil || !strings.Contains(err.Error(), "429") {
		t.Fatalf("a server always busy: %v, want its 429 named", err)
	}
	if _, err := os.Stat(q); !os.IsNotExist(err) {
		t.Fatalf("a failed fetch left %s behind (%v)", q, err)
	}
}
