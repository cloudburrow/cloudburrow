package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/httpfetch"
	"github.com/cloudburrow/cloudburrow/internal/httpfetch/httpfetchtest"
)

// fastPinnedFetch shortens fetchPinned's retry waits for the test.
func fastPinnedFetch(t *testing.T) {
	t.Helper()
	old := pinnedFetch
	t.Cleanup(func() { pinnedFetch = old })
	pinnedFetch.BaseDelay = time.Millisecond
}

func hexSum(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

// #2329: a Dataproc or Spark jar whose download fails transiently (a 502,
// then a body cut mid-stream) is retried, resumed with a Range from where
// it stopped, and written only once it matches its pin.
func TestFetchPinnedRetriesAndResumes(t *testing.T) {
	fastPinnedFetch(t)
	jar := bytes.Repeat([]byte("spark-bigquery-connector "), 40000) // ~1 MB
	srv := httpfetchtest.New(t, jar, httpfetchtest.Step{Status: 502}, httpfetchtest.Step{Cut: 300000})
	p := filepath.Join(t.TempDir(), "lake", "iceberg.jar")
	var log strings.Builder
	got, err := fetchPinned(context.Background(), p, srv.URL+"/iceberg.jar", hexSum(jar), "Iceberg", &log)
	if err != nil {
		t.Fatalf("fetchPinned: %v\n%s", err, log.String())
	}
	if b, _ := os.ReadFile(got); !bytes.Equal(b, jar) {
		t.Fatalf("fetched %d bytes, not the jar", len(b))
	}
	if want := []string{"", "", "bytes=300000-"}; fmt.Sprint(srv.Ranges()) != fmt.Sprint(want) {
		t.Errorf("Ranges %q, want %q", srv.Ranges(), want)
	}
	if !strings.Contains(log.String(), "502") || !strings.Contains(log.String(), "retrying") {
		t.Errorf("the retries are not noted:\n%s", log.String())
	}
	// Cached: no request the second time.
	if _, err := fetchPinned(context.Background(), p, srv.URL+"/iceberg.jar", hexSum(jar), "Iceberg", io.Discard); err != nil || len(srv.Requests()) != 3 {
		t.Errorf("second fetchPinned = %v after %d requests; want the cached jar", err, len(srv.Requests()))
	}
}

// A mismatch of the pin and a 404 are not retried, and leave no file.
func TestFetchPinnedDoesNotRetryAMismatchOrA404(t *testing.T) {
	fastPinnedFetch(t)
	srv := httpfetchtest.New(t, []byte("other bytes"))
	dir := t.TempDir()
	p := filepath.Join(dir, "x.jar")
	_, err := fetchPinned(context.Background(), p, srv.URL+"/x.jar", hexSum([]byte("pinned")), "x", io.Discard)
	if !errors.Is(err, httpfetch.ErrChecksum) || len(srv.Requests()) != 1 {
		t.Errorf("fetchPinned = %v after %d requests; want one, refused as a mismatch", err, len(srv.Requests()))
	}
	gone := httpfetchtest.New(t, nil, httpfetchtest.Step{Status: 404})
	if _, err := fetchPinned(context.Background(), p, gone.URL+"/x.jar", hexSum([]byte("pinned")), "x", io.Discard); err == nil || len(gone.Requests()) != 1 {
		t.Errorf("fetchPinned of a 404 = %v after %d requests; want one", err, len(gone.Requests()))
	}
	if es, _ := os.ReadDir(dir); len(es) != 0 {
		t.Errorf("left %v", es)
	}
}

// The BigQuery connector for Spark goes through fetchPinned: a 503 with
// Retry-After is waited out.
func TestFetchSparkConnectorRetries(t *testing.T) {
	fastPinnedFetch(t)
	jar := []byte("connector")
	srv := httpfetchtest.New(t, jar, httpfetchtest.Step{Status: 503, RetryAfter: "1"})
	rt := sparkRuntime{connectorURL: srv.URL + "/c.jar", connectorSHA: hexSum(jar), connectorFile: "c.jar", sparkVersion: "3.5"}
	start := time.Now()
	p, err := fetchSparkConnector(context.Background(), t.TempDir(), rt, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(p); !bytes.Equal(b, jar) || time.Since(start) < time.Second {
		t.Errorf("connector %q after %s; want it after the 1 s Retry-After", b, time.Since(start))
	}
}
