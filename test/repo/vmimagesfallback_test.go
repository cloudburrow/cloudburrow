package repo

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/vmimages"
)

// A Debian or Ubuntu VM image reads its apt indexes from the
// distribution's snapshot service first, but a dead or slow snapshot
// must not fail the build: in main run 47311541923 (2026-12-04)
// snapshot.ubuntu.com took 6 to 15 s a file and an ubuntu-2404-lts
// attempt had fetched one InRelease after 272 s of its five minutes.
// apt-install bounds the snapshot's apt-get update and package download
// and then falls back, saying so, to the live archive's sources
// Dockerfile.debian wrote, signed with the same keyring and with
// Valid-Until checked.
func TestVMImageSnapshotFallsBackToTheLiveArchive(t *testing.T) {
	dir := filepath.Join("..", "..", "internal", "service", "compute", "guest")
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	install, dockerfile := read("apt-install"), read("Dockerfile.debian")

	m := regexp.MustCompile(`(?m)^SNAPSHOT_BUDGET=(\d+)$`).FindStringSubmatch(install)
	if m == nil {
		t.Fatal("apt-install sets no SNAPSHOT_BUDGET")
	}
	secs, _ := strconv.Atoi(m[1])
	if budget := time.Duration(secs) * time.Second; budget <= 0 || budget > vmimages.AttemptTimeout/2 {
		t.Errorf("apt-install's SNAPSHOT_BUDGET %s leaves an attempt of %s less than half for the fallback and the installs", budget, vmimages.AttemptTimeout)
	}
	for _, want := range []string{"timeout ", "--download-only", "/etc/apt/cloudburrow-live.sources", "FALLBACK to the live archive"} {
		if !strings.Contains(install, want) {
			t.Errorf("apt-install has no %q", want)
		}
	}

	// The live sources: one printf a distribution, ending in
	// cloudburrow-live.sources, each stanza signed and none skipping
	// Valid-Until.
	var live []string
	for rest := dockerfile; ; {
		i := strings.Index(rest, "> /etc/apt/cloudburrow-live.sources")
		if i < 0 {
			break
		}
		block := rest[:i]
		if j := strings.LastIndex(block, "printf '%s\\n'"); j >= 0 {
			block = block[j:]
		}
		live = append(live, block)
		rest = rest[i+1:]
	}
	if len(live) != 2 {
		t.Fatalf("Dockerfile.debian writes cloudburrow-live.sources %d times, want 2 (Debian, Ubuntu)", len(live))
	}
	all := live[0] + live[1]
	for _, want := range []string{
		"http://deb.debian.org/debian'", "http://deb.debian.org/debian-security'",
		`"URIs: $live"`,
		"Signed-By: /usr/share/keyrings/debian-archive-keyring.gpg",
		"Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg",
	} {
		if !strings.Contains(all, want) {
			t.Errorf("Dockerfile.debian's live sources have no %q", want)
		}
	}
	// $live, the Ubuntu archive of the build's architecture.
	for _, want := range []string{"live=http://archive.ubuntu.com/ubuntu ;;", "live=http://ports.ubuntu.com/ubuntu-ports ;;"} {
		if !strings.Contains(dockerfile, want) {
			t.Errorf("Dockerfile.debian has no %q", want)
		}
	}
	for _, l := range live {
		if strings.Contains(l, "Check-Valid-Until") || strings.Contains(l, "snapshot.") {
			t.Errorf("Dockerfile.debian's live sources skip Valid-Until or name a snapshot:\n%s", l)
		}
		if n, s := strings.Count(l, "Types: deb"), strings.Count(l, "Signed-By: "); n == 0 || n != s {
			t.Errorf("Dockerfile.debian's live sources have %d stanzas and %d Signed-By:\n%s", n, s, l)
		}
	}
	if !strings.Contains(dockerfile, "rm -f /etc/apt/cloudburrow-live.sources") {
		t.Error("Dockerfile.debian leaves the unused live sources in the image")
	}
}
