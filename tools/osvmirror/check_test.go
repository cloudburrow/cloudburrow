package main

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/osvscan"
)

// TestParsePinsReadsThisTreesPins: parsing pins.go gives exactly what it
// compiles to, so a candidate's pins are read as its build would see them.
func TestParsePinsReadsThisTreesPins(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "internal", "osvscan", "pins.go"))
	if err != nil {
		t.Fatal(err)
	}
	snaps, mirrored, err := parsePins(string(b))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(snaps, osvscan.Snapshots) {
		t.Errorf("parsed %+v\nwant %+v", snaps, osvscan.Snapshots)
	}
	if !reflect.DeepEqual(mirrored, osvscan.Mirrored) {
		t.Errorf("parsed Mirrored %v, want %v", mirrored, osvscan.Mirrored)
	}
	for _, bad := range []string{"", "package osvscan\nvar Mirrored = []string{\"Alpine\"}\n", "var Snapshots = []Snapshot{\n}\n"} {
		if _, _, err := parsePins(bad); err == nil {
			t.Errorf("parsePins(%q) gave no error", bad)
		}
	}
}

// checkPins writes a pins.go with these snapshots (Ubuntu not mirrored).
func checkPins(t *testing.T, snaps ...osvscan.Snapshot) string {
	t.Helper()
	var b strings.Builder
	b.WriteString("package osvscan\n\nvar Snapshots = []Snapshot{\n")
	for _, s := range snaps {
		fmt.Fprintf(&b, "\t{%q, %q, %q, %d},\n", s.Ecosystem, s.Generation, s.SHA256, s.Size)
	}
	b.WriteString("}\n\nvar Mirrored = []string{\"Alpine\", \"Debian\", \"Go\"}\n")
	p := filepath.Join(t.TempDir(), "pins.go")
	if err := os.WriteFile(p, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestCheck(t *testing.T) {
	old := checkRetryPause
	checkRetryPause = 0
	t.Cleanup(func() { checkRetryPause = old })
	h := strings.Repeat("a", 64)
	alpine := osvscan.Snapshot{Ecosystem: "Alpine", Generation: "1", SHA256: h, Size: 100}
	debian := osvscan.Snapshot{Ecosystem: "Debian", Generation: "2", SHA256: strings.Repeat("b", 64), Size: 200}
	golang := osvscan.Snapshot{Ecosystem: "Go", Generation: "3", SHA256: strings.Repeat("c", 64), Size: 300}
	ubuntu := osvscan.Snapshot{Ecosystem: "Ubuntu", Generation: "4", SHA256: strings.Repeat("d", 64), Size: 400}
	pins := checkPins(t, alpine, debian, golang, ubuntu)

	// What each source serves: path -> size; a 0 size means a 5xx once.
	type served struct {
		host, path, gen string
		size            int64
		noRange         bool
	}
	var (
		mu     sync.Mutex
		asked  []string
		failed = map[string]bool{}
		files  []served
	)
	local(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		asked = append(asked, r.Host+r.URL.Path)
		mu.Unlock()
		if r.Header.Get("Range") != "bytes=0-0" {
			t.Errorf("%s%s asked without Range: bytes=0-0", r.Host, r.URL.Path)
		}
		for _, f := range files {
			if f.host != r.Host || f.path != r.URL.Path || (f.gen != "" && r.URL.Query().Get("generation") != f.gen) {
				continue
			}
			if f.size == 0 {
				mu.Lock()
				first := !failed[r.URL.Path]
				failed[r.URL.Path] = true
				mu.Unlock()
				if first {
					http.Error(w, "busy", http.StatusServiceUnavailable)
					return
				}
				f.size = 300
			}
			if f.noRange {
				w.Header().Set("Content-Length", fmt.Sprint(f.size))
				_, _ = w.Write(bytes.Repeat([]byte("x"), int(f.size)))
				return
			}
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-0/%d", f.size))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("x"))
			return
		}
		http.NotFound(w, r)
	})
	const osv = "osv-vulnerabilities.storage.googleapis.com"
	run := func(mirrors string) (string, error) {
		var log bytes.Buffer
		err := runCheck(context.Background(), []string{"-pins", pins, "-mirror", mirrors, "-timeout", "1m"}, &log)
		return log.String(), err
	}

	// Alpine upstream (ranged), Debian only in an earlier release, Go
	// upstream without Range support, after one 503.
	files = []served{
		{host: osv, path: "/Alpine/all.zip", gen: "1", size: 100},
		{host: "mirror.test", path: "/v2/" + osvscan.MirrorSnapshotAsset(debian), size: 200},
		{host: osv, path: "/Go/all.zip", gen: "3", size: 0, noRange: true},
	}
	out, err := run("https://mirror.test/v1,https://mirror.test/v2")
	if err != nil {
		t.Fatalf("check: %v\n%s", err, out)
	}
	for _, want := range []string{
		"Alpine generation 1: served by https://" + osv + "/Alpine/all.zip?generation=1\n",
		"Debian generation 2: served by https://mirror.test/v2/" + osvscan.MirrorSnapshotAsset(debian) + "\n",
		"Go generation 3: served by https://" + osv + "/Go/all.zip?generation=3\n",
		"all 3 mirrored OSV pins are served\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the log lacks %q:\n%s", want, out)
		}
	}
	for _, a := range asked {
		if strings.Contains(a, "Ubuntu") {
			t.Errorf("Ubuntu, which is not mirrored, was checked: %s", a)
		}
	}
	var deb []string
	for _, a := range asked {
		if strings.Contains(a, "Debian") {
			deb = append(deb, a)
		}
	}
	got := strings.Join(deb, " ")
	if want := osv + "/Debian/all.zip mirror.test/v1/osv-db-Debian-bbbbbbbbbbbbbbbb.zip mirror.test/v2/osv-db-Debian-bbbbbbbbbbbbbbbb.zip"; got != want {
		t.Errorf("Debian's sources were not asked upstream first, then in order: %s", got)
	}

	// Debian served nowhere, and Alpine's generation at the wrong size:
	// both named, on a last "missing:" line, and an error.
	files = []served{
		{host: osv, path: "/Alpine/all.zip", gen: "1", size: 99},
		{host: osv, path: "/Go/all.zip", gen: "3", size: 300},
	}
	out, err = run("https://mirror.test/v1")
	if err == nil {
		t.Fatalf("check passed with Debian served nowhere:\n%s", out)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if last := lines[len(lines)-1]; last != "missing: Alpine generation 1, Debian generation 2" {
		t.Errorf("last line %q", last)
	}
	for _, want := range []string{"Debian generation 2: NOT SERVED", "404 Not Found", "serves 99 bytes, the pin is 100"} {
		if !strings.Contains(out, want) {
			t.Errorf("the log lacks %q:\n%s", want, out)
		}
	}
	if !strings.Contains(err.Error(), "Alpine generation 1, Debian generation 2") {
		t.Errorf("the error does not name them: %v", err)
	}
}

// TestCheckIsBounded: a source that never answers costs at most the
// request bound, and the whole check its -timeout.
func TestCheckIsBounded(t *testing.T) {
	oldT, oldP := checkRequestTimeout, checkRetryPause
	checkRequestTimeout, checkRetryPause = 200*time.Millisecond, 0
	t.Cleanup(func() { checkRequestTimeout, checkRetryPause = oldT, oldP })
	stop := make(chan struct{})
	local(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-stop:
		case <-r.Context().Done():
		}
	})
	t.Cleanup(func() { close(stop) })
	pins := checkPins(t, osvscan.Snapshot{Ecosystem: "Alpine", Generation: "1", SHA256: strings.Repeat("a", 64), Size: 1})
	start := time.Now()
	var log bytes.Buffer
	err := runCheck(context.Background(), []string{"-pins", pins, "-mirror", "https://a.test,https://b.test,https://c.test", "-timeout", "1s"}, &log)
	if err == nil || !strings.Contains(log.String(), "missing: Alpine generation 1") {
		t.Errorf("a source that never answers passed: %v\n%s", err, log.String())
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("the check took %s with a 1s -timeout", d)
	}
}
