package localai

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/httpfetch"
	"github.com/cloudburrow/cloudburrow/internal/httpfetch/httpfetchtest"
)

func fastPinFetch(t *testing.T) {
	t.Helper()
	old := PinFetch
	t.Cleanup(func() { PinFetch = old })
	PinFetch = httpfetch.Options{BaseDelay: time.Millisecond}
}

// #2329: a pinned model file whose download is answered 503 with
// Retry-After, then cut mid-stream, is fetched whole: the wait honoured,
// the rest asked for with a Range, the progress ending at its size.
func TestFetchPinnedRetriesAndResumes(t *testing.T) {
	fastPinFetch(t)
	model := bytes.Repeat([]byte("onnx"), 200000)
	h := sha256.Sum256(model)
	srv := httpfetchtest.New(t, model, httpfetchtest.Step{Status: 503, RetryAfter: "1"}, httpfetchtest.Step{Cut: 300000})
	m := Model{ID: "t", Repo: "r", Pin: &Pin{Revision: "abc", BaseURL: srv.URL + "/abc",
		Files: []PinnedFile{{Path: "model.onnx", Bytes: int64(len(model)), SHA256: hex.EncodeToString(h[:])}}}}
	c := Cache{Dir: t.TempDir()}
	var last int64
	start := time.Now()
	if err := c.FetchPinned(context.Background(), m, func(_ string, done int64) { last = done }); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) < time.Second {
		t.Errorf("retried after %s, before the 1 s Retry-After", time.Since(start))
	}
	if b, _ := os.ReadFile(c.PinnedPath(m, m.Pin.Files[0])); !bytes.Equal(b, model) {
		t.Fatal("the cached file is not the model")
	}
	if want := []string{"", "", "bytes=300000-"}; fmt.Sprint(srv.Ranges()) != fmt.Sprint(want) {
		t.Errorf("Ranges %q, want %q", srv.Ranges(), want)
	}
	if last != int64(len(model)) {
		t.Errorf("progress ended at %d, want %d", last, len(model))
	}
}

// A file of other bytes is ErrChecksumMismatch after one request.
func TestFetchPinnedDoesNotRetryAMismatch(t *testing.T) {
	fastPinFetch(t)
	srv := httpfetchtest.New(t, []byte("tampered"))
	h := sha256.Sum256([]byte("genuine"))
	m := Model{ID: "t", Repo: "r", Pin: &Pin{Revision: "abc", BaseURL: srv.URL + "/abc",
		Files: []PinnedFile{{Path: "model.onnx", Bytes: 7, SHA256: hex.EncodeToString(h[:])}}}}
	if err := (Cache{Dir: t.TempDir()}).FetchPinned(context.Background(), m, nil); !errors.Is(err, ErrChecksumMismatch) {
		t.Fatalf("FetchPinned = %v; want ErrChecksumMismatch", err)
	}
	if n := len(srv.Requests()); n != 1 {
		t.Errorf("%d requests, want 1", n)
	}
}
