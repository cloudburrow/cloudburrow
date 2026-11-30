package beamrun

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

	"github.com/cloudburrow/cloudburrow/internal/httpfetch/httpfetchtest"
)

func fastPinnedFetch(t *testing.T) {
	t.Helper()
	old := pinnedFetch
	t.Cleanup(func() { pinnedFetch = old })
	pinnedFetch.BaseDelay = time.Millisecond
}

// #2329: a Beam YAML package whose download hits a 429 and is then cut
// mid-stream is retried and resumed, and kept only as its pinned bytes.
func TestFetchPinnedPackageRetriesAndResumes(t *testing.T) {
	fastPinnedFetch(t)
	whl := bytes.Repeat([]byte("PK wheel "), 60000)
	h := sha256.Sum256(whl)
	srv := httpfetchtest.New(t, whl, httpfetchtest.Step{Status: 429}, httpfetchtest.Step{Cut: 200000})
	pk := PyPackage{Name: "pyyaml", Version: "6", File: "p.whl", URL: srv.URL + "/p.whl", SHA256: hex.EncodeToString(h[:])}
	path := filepath.Join(t.TempDir(), "p.whl")
	if err := fetchPinned(context.Background(), pk, path); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); !bytes.Equal(b, whl) {
		t.Fatal("the wheel is not the pinned bytes")
	}
	if want := []string{"", "", "bytes=200000-"}; fmt.Sprint(srv.Ranges()) != fmt.Sprint(want) {
		t.Errorf("Ranges %q, want %q", srv.Ranges(), want)
	}
	// Cached: not fetched again.
	if err := fetchPinned(context.Background(), pk, path); err != nil || len(srv.Requests()) != 3 {
		t.Errorf("second fetchPinned = %v after %d requests", err, len(srv.Requests()))
	}
}

// A wheel of other bytes, or a 404, is one request and no file.
func TestFetchPinnedPackageDoesNotRetryPermanentFailures(t *testing.T) {
	fastPinnedFetch(t)
	h := sha256.Sum256([]byte("genuine"))
	dir := t.TempDir()
	for _, srv := range []*httpfetchtest.Server{httpfetchtest.New(t, []byte("tampered")), httpfetchtest.New(t, nil, httpfetchtest.Step{Status: 404})} {
		pk := PyPackage{Name: "p", Version: "1", File: "p.whl", URL: srv.URL + "/p.whl", SHA256: hex.EncodeToString(h[:])}
		err := fetchPinned(context.Background(), pk, filepath.Join(dir, "p.whl"))
		if err == nil || !(strings.Contains(err.Error(), "not the pinned") || strings.Contains(err.Error(), "404")) {
			t.Errorf("fetchPinned = %v", err)
		}
		if n := len(srv.Requests()); n != 1 {
			t.Errorf("%d requests, want 1 (%v)", n, err)
		}
	}
	if es, _ := os.ReadDir(dir); len(es) != 0 {
		t.Errorf("left %v", es)
	}
}
