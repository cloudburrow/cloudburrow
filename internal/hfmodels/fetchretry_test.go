package hfmodels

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

func fastFileFetch(t *testing.T) {
	t.Helper()
	old := FileFetch
	t.Cleanup(func() { FileFetch = old })
	FileFetch.BaseDelay = time.Millisecond
}

// #2329: a model file whose download hits a 429 and is then reset
// mid-stream is retried and resumed from where it stopped, the token sent
// on every request, and the file checked against its size and SHA-256.
func TestFetchFilesRetriesAndResumes(t *testing.T) {
	fastFileFetch(t)
	weights := bytes.Repeat([]byte("safetensors!"), 100000)
	sum := sha256.Sum256(weights)
	hub := httpfetchtest.New(t, weights, httpfetchtest.Step{Status: 429}, httpfetchtest.Step{Cut: 500000})
	m := &Manager{Dir: t.TempDir(), Base: hub.URL, FreeBytes: func(string) (int64, error) { return 60 << 30, nil }}
	dir := filepath.Join(m.Dir, "org--tiny")
	files := []File{{Path: "model.safetensors", Size: int64(len(weights)), SHA256: hex.EncodeToString(sum[:])}}
	if err := m.FetchFiles(context.Background(), "org/tiny", rev, files, dir, "hf_secret", nil); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "model.safetensors")); !bytes.Equal(b, weights) {
		t.Fatalf("model file has %d bytes, not the weights", len(b))
	}
	reqs := hub.Requests()
	if want := []string{"", "", "bytes=500000-"}; fmt.Sprint(hub.Ranges()) != fmt.Sprint(want) {
		t.Errorf("Ranges %q, want %q", hub.Ranges(), want)
	}
	for _, r := range reqs {
		if r.Authorization != "Bearer hf_secret" || r.Path != "/org/tiny/resolve/"+rev+"/model.safetensors" {
			t.Errorf("request %+v", r)
		}
	}
}

// A file of other bytes is refused at once, with the token kept out of
// the error, and no partial directory is left.
func TestFetchFilesRefusesAMismatchOnce(t *testing.T) {
	fastFileFetch(t)
	hub := httpfetchtest.New(t, []byte("tampered"))
	m := &Manager{Dir: t.TempDir(), Base: hub.URL, FreeBytes: func(string) (int64, error) { return 60 << 30, nil }}
	sum := sha256.Sum256([]byte("genuine!"))
	dir := filepath.Join(m.Dir, "org--tiny")
	err := m.FetchFiles(context.Background(), "org/tiny", rev, []File{{Path: "w.bin", Size: 8, SHA256: hex.EncodeToString(sum[:])}}, dir, "hf_secret", nil)
	if err == nil || !strings.Contains(err.Error(), "does not match its SHA-256") || strings.Contains(err.Error(), "hf_secret") {
		t.Fatalf("FetchFiles = %v", err)
	}
	if n := len(hub.Requests()); n != 1 {
		t.Errorf("%d requests, want 1", n)
	}
	if es, _ := os.ReadDir(m.Dir); len(es) != 0 {
		t.Errorf("left %v", es)
	}
}
