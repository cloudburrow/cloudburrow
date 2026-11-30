package hostai

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/httpfetch/httpfetchtest"
)

func fastArchiveFetch(t *testing.T) {
	t.Helper()
	old := archiveFetch
	t.Cleanup(func() { archiveFetch = old })
	archiveFetch.BaseDelay = time.Millisecond
}

// #2329: the llama.cpp archive's download is retried after a 500 and
// resumed with a Range after it is cut mid-stream.
func TestLlamaServerRetriesAndResumesTheArchive(t *testing.T) {
	fastArchiveFetch(t)
	b := tarball(t, []entry{{name: "llama-b1/", typ: tar.TypeDir},
		{name: "llama-b1/llama-server", body: "#!/bin/sh\n" + strings.Repeat("# padding\n", 20000), typ: tar.TypeReg}})
	h := sha256.Sum256(b)
	cut := len(b) / 2
	srv := httpfetchtest.New(t, b, httpfetchtest.Step{Status: 500}, httpfetchtest.Step{Cut: cut})
	in := &Installer{Dir: t.TempDir(), ArchiveURL: srv.URL + "/llama.tar.gz", ArchiveSHA256: hex.EncodeToString(h[:])}
	bin, err := in.LlamaServer(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(bin); err != nil || !st.Mode().IsRegular() {
		t.Fatalf("llama-server: %v", err)
	}
	if want := []string{"", "", fmt.Sprintf("bytes=%d-", cut)}; fmt.Sprint(srv.Ranges()) != fmt.Sprint(want) {
		t.Errorf("Ranges %q, want %q", srv.Ranges(), want)
	}
}

// A 403 is not retried.
func TestLlamaServerDoesNotRetryA403(t *testing.T) {
	fastArchiveFetch(t)
	srv := httpfetchtest.New(t, nil, httpfetchtest.Step{Status: 403})
	in := &Installer{Dir: t.TempDir(), ArchiveURL: srv.URL + "/a", ArchiveSHA256: strings.Repeat("0", 64)}
	if _, err := in.LlamaServer(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("LlamaServer = %v", err)
	}
	if n := len(srv.Requests()); n != 1 {
		t.Errorf("%d requests, want 1", n)
	}
}
