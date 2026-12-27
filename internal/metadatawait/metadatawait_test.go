package metadatawait

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Run returns only once the metadata server answers as one: not while
// nothing or something else does.
func TestRunWaitsForTheMetadataServer3452(t *testing.T) {
	t.Parallel()
	var asked atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Metadata-Flavor") != "Google" || r.URL.Path != "/computeMetadata/v1/universe/universe-domain" {
			t.Errorf("asked %s with Metadata-Flavor %q", r.URL.Path, r.Header.Get("Metadata-Flavor"))
		}
		switch asked.Add(1) {
		case 1:
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		case 2: // not a metadata server
			return
		}
		w.Header().Set("Metadata-Flavor", "Google")
		_, _ = io.WriteString(w, "googleapis.com")
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := Run(ctx, []string{strings.TrimPrefix(srv.URL, "http://")}, io.Discard, io.Discard); err != nil || asked.Load() != 3 {
		t.Errorf("Run = %v after %d requests; want nil after 3", err, asked.Load())
	}
}

func TestRunEndsWithItsContext3452(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.NotFoundHandler())
	host := strings.TrimPrefix(srv.URL, "http://")
	srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if err := Run(ctx, []string{host}, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "did not answer") {
		t.Errorf("Run with nothing there = %v; want an error once its context ends", err)
	}
	for _, args := range [][]string{nil, {""}, {"--help"}, {"a", "b"}} {
		if err := Run(context.Background(), args, io.Discard, io.Discard); !errors.Is(err, ErrUsage) {
			t.Errorf("Run(%q) = %v; want ErrUsage", args, err)
		}
	}
}
