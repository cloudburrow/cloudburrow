package osvscan

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/httpfetch"
	"github.com/cloudburrow/cloudburrow/internal/httpfetch/httpfetchtest"
)

var fastRetry = httpfetch.Options{BaseDelay: time.Millisecond}

// #2329: a snapshot whose mirror answers 503 and then drops the body
// mid-stream is retried and resumed on that mirror; the next source is not
// needed.
func TestFetchFileRetriesAndResumes(t *testing.T) {
	db := bytes.Repeat([]byte("osv-vulnerabilities "), 50000)
	h := sha256.Sum256(db)
	mirror := httpfetchtest.New(t, db, httpfetchtest.Step{Status: 503}, httpfetchtest.Step{Cut: 400000})
	upstream := httpfetchtest.New(t, db)
	path := filepath.Join(t.TempDir(), "Alpine.zip")
	f := Fetcher{Retry: fastRetry}
	if _, err := f.FetchFile(context.Background(), []string{mirror.URL + "/a", upstream.URL + "/a"}, path, hex.EncodeToString(h[:]), int64(len(db)), 0o644); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); !bytes.Equal(b, db) {
		t.Fatal("the snapshot is not the pinned bytes")
	}
	if want := []string{"", "", "bytes=400000-"}; fmt.Sprint(mirror.Ranges()) != fmt.Sprint(want) {
		t.Errorf("mirror Ranges %q, want %q", mirror.Ranges(), want)
	}
	if n := len(upstream.Requests()); n != 0 {
		t.Errorf("upstream asked %d times; the mirror recovered", n)
	}
}

// A source answering 404 or serving other bytes is tried once, and the
// next source used: the mirror fallback is kept.
func TestFetchFileFallsBackWithoutRetryingPermanentFailures(t *testing.T) {
	bin := []byte("osv-scanner")
	h := sha256.Sum256(bin)
	gone := httpfetchtest.New(t, nil, httpfetchtest.Step{Status: 404})
	wrong := httpfetchtest.New(t, []byte("not the scanner"))
	good := httpfetchtest.New(t, bin)
	path := filepath.Join(t.TempDir(), "osv-scanner")
	var log strings.Builder
	f := Fetcher{Retry: fastRetry, Logf: func(format string, a ...any) { fmt.Fprintf(&log, format, a...) }}
	if _, err := f.FetchFile(context.Background(), []string{gone.URL + "/b", wrong.URL + "/b", good.URL + "/b"}, path, hex.EncodeToString(h[:]), int64(len(bin)), 0o755); err != nil {
		t.Fatal(err)
	}
	if len(gone.Requests()) != 1 || len(wrong.Requests()) != 1 {
		t.Errorf("404 source asked %d times, mismatching one %d; want once each", len(gone.Requests()), len(wrong.Requests()))
	}
	if !strings.Contains(log.String(), httpfetch.ErrChecksum.Error()) {
		t.Errorf("the mismatch is not logged:\n%s", log.String())
	}
	if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0o755 {
		t.Errorf("binary %v, %v; want mode 0755", st, err)
	}
	_, err := f.FetchFile(context.Background(), []string{wrong.URL + "/b"}, filepath.Join(t.TempDir(), "x"), hex.EncodeToString(h[:]), 0, 0o644)
	if err == nil || !strings.Contains(err.Error(), httpfetch.ErrChecksum.Error()) {
		t.Errorf("FetchFile = %v", err)
	}
}
