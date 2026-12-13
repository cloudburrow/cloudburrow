package prefetch

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// platformArchive is a `docker save`-shaped archive of one image whose
// config is for os/arch.
func platformArchive(t *testing.T, goos, arch string) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	add := func(name, body string) {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	add("blobs/sha256/layer", "layer bytes")
	add("blobs/sha256/cfg", `{"architecture":"`+arch+`","os":"`+goos+`","rootfs":{"type":"layers"}}`)
	add("index.json", `{"schemaVersion":2,"manifests":[{"digest":"sha256:idx"}]}`)
	add("manifest.json", `[{"Config":"blobs/sha256/cfg","RepoTags":null,"Layers":["blobs/sha256/layer"]}]`)
	add("oci-layout", `{"imageLayoutVersion":"1.0.0"}`)
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestArchivePlatform2641(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	put := func(name string, b []byte) string {
		p := filepath.Join(dir, name)
		write(t, p, b)
		return p
	}
	if got, err := ArchivePlatform(put("arm.tar", platformArchive(t, "linux", "arm64"))); err != nil || got != "linux/arm64" {
		t.Errorf("ArchivePlatform(arm64) = %q, %v", got, err)
	}
	if got, err := ArchivePlatform(put("amd.tar", platformArchive(t, "linux", "amd64"))); err != nil || got != "linux/amd64" {
		t.Errorf("ArchivePlatform(amd64) = %q, %v", got, err)
	}
	// archive's config is "{}": no platform to read, an error, not a guess.
	if got, err := ArchivePlatform(put("none.tar", archive(t, true))); err == nil {
		t.Errorf("ArchivePlatform of a config with no architecture = %q, want an error", got)
	}
	if got, err := ArchivePlatform(put("junk.tar", []byte("archive:x"))); err == nil {
		t.Errorf("ArchivePlatform of a file that is no archive = %q, want an error", got)
	}
}

// The cache keeps an image per platform when it has an Arch (#2641): the
// same reference prefetched for amd64 and for arm64 are two files, and
// neither cache sees the other's.
func TestCacheKeepsImagesPerPlatform2641(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	amd, arm := Cache{Dir: dir, Arch: "amd64"}, Cache{Dir: dir, Arch: "arm64"}
	a := Artifact{Kind: HostImage, What: "kind node image", Ref: "kindest/node:v1@sha256:node"}
	if amd.Path(a) == arm.Path(a) {
		t.Fatalf("both platforms keep %s at %s", a.Ref, amd.Path(a))
	}
	if want := filepath.Join(dir, "images", "linux-amd64", "kindest_node_v1_sha256_node.tar"); amd.Path(a) != want {
		t.Errorf("amd64's path = %s, want %s", amd.Path(a), want)
	}
	write(t, arm.Path(a), platformArchive(t, "linux", "arm64"))
	if amd.Has(a) {
		t.Fatal("the amd64 cache uses the arm64 archive")
	}
	if !arm.Has(a) {
		t.Fatal("the arm64 cache does not find its archive")
	}
	// up --offline names the other platform's copy, not just "missing".
	msg := amd.MissingError(a).Error()
	for _, want := range []string{"linux-arm64 only", "not for linux/amd64", "another architecture", amd.Path(a)} {
		if !strings.Contains(msg, want) {
			t.Errorf("refusal %q does not say %q", msg, want)
		}
	}
	m := Artifact{Kind: Manifest, Name: "serving-core.yaml", SHA256: strings.Repeat("a", 64)}
	if amd.Path(m) != arm.Path(m) {
		t.Errorf("a manifest is kept per platform: %s, %s", amd.Path(m), arm.Path(m))
	}
}

// An older cache keeps its images in images/ for no platform: Migrate
// files each under the platform its config names, so the one of this
// platform is used, the one of another platform is kept for it but never
// used here, an unreadable one is left alone and unused, and a duplicate
// of an image already filed goes.
func TestMigrateFilesAnOlderCacheByPlatform2641(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	legacy := Cache{Dir: dir}
	c := Cache{Dir: dir, Arch: "amd64"}
	node := Artifact{Kind: HostImage, What: "kind node image", Ref: "kindest/node:v1@sha256:node"}
	sdk := Artifact{Kind: NodeImage, What: "backend image", Ref: "gcr.io/sdk@sha256:sdk"}
	odd := Artifact{Kind: NodeImage, What: "backend image", Ref: "gcr.io/odd@sha256:odd"}
	dup := Artifact{Kind: NodeImage, What: "backend image", Ref: "gcr.io/dup@sha256:dup"}
	write(t, legacy.Path(node), platformArchive(t, "linux", "arm64"))
	write(t, legacy.Path(sdk), platformArchive(t, "linux", "amd64"))
	write(t, legacy.Path(odd), []byte("archive:odd"))
	write(t, legacy.Path(dup), platformArchive(t, "linux", "amd64"))
	write(t, c.Path(dup), platformArchive(t, "linux", "amd64"))
	write(t, filepath.Join(dir, "images", ".partial-123"), []byte("half"))

	var out bytes.Buffer
	if err := c.Migrate(&out); err != nil {
		t.Fatal(err)
	}
	if c.Has(node) {
		t.Error("the arm64 kind node image counts as cached for amd64")
	}
	arm := Cache{Dir: dir, Arch: "arm64"}
	if !arm.Has(node) {
		t.Error("the arm64 kind node image was not kept for arm64")
	}
	if !c.Has(sdk) {
		t.Error("the amd64 image is not cached for amd64 after the migration")
	}
	if c.Has(odd) {
		t.Error("an archive of no readable platform counts as cached")
	}
	if _, err := os.Stat(legacy.Path(odd)); err != nil {
		t.Errorf("the unreadable archive was not left where it was: %v", err)
	}
	if _, err := os.Stat(legacy.Path(dup)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the duplicate of a filed image is still in images/: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "images", ".partial-123")); err != nil {
		t.Errorf("a partial file was touched: %v", err)
	}
	for _, want := range []string{"kindest_node_v1_sha256_node.tar is for linux/arm64, not this Docker's linux/amd64",
		"prefetch stores the linux/amd64 image beside it", "gcr.io_odd_sha256_odd.tar"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the migration did not say %q:\n%s", want, out.String())
		}
	}
	// Run again, it finds nothing more to move and says only the
	// unreadable archive again.
	out.Reset()
	if err := c.Migrate(&out); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "moved") {
		t.Errorf("a second migration moved something:\n%s", out.String())
	}
}

// platformRunner is a Docker daemon of one platform that holds an image
// for another until `docker pull --platform` pulls it for that one.
type platformRunner struct {
	t        *testing.T
	mu       sync.Mutex
	calls    []string
	holds    string // the platform docker save writes
	built    string // the platform a built image is
	pulledAs string
}

func (r *platformRunner) Run(_ context.Context, name string, args ...string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c := name + " " + strings.Join(args, " ")
	r.calls = append(r.calls, c)
	if strings.HasPrefix(c, "docker pull --quiet --platform ") {
		r.holds, r.pulledAs = args[3], args[3]
	}
	return "{}", nil
}

func (r *platformRunner) RunStdout(_ context.Context, w io.Writer, name string, args ...string) error {
	r.mu.Lock()
	c := name + " " + strings.Join(args, " ")
	r.calls = append(r.calls, c)
	holds := r.holds
	if strings.Contains(c, "dev.local/") {
		holds = r.built
	}
	r.mu.Unlock()
	goos, arch, _ := strings.Cut(holds, "/")
	_, err := w.Write(platformArchive(r.t, goos, arch))
	return err
}

// Prefetch checks each archive for the cache's platform before it counts
// as cached (#2641): an image the daemon holds for another platform is
// pulled for the cache's and saved again; one this CLI built for another
// is refused, and nothing is cached for it.
func TestPrefetchStoresOnlyTheCachesPlatform2641(t *testing.T) {
	t.Parallel()
	c := Cache{Dir: t.TempDir(), Arch: "amd64"}
	r := &platformRunner{t: t, holds: "linux/arm64", built: "linux/amd64"}
	p := &Prefetcher{Cache: c, Runner: r, Platform: "linux/amd64",
		BuildStorage: func(context.Context) (string, error) { return "dev.local/cloudburrow-storage:abc", nil }}
	plan := Plan{NodeImage: "kindest/node:v1@sha256:node", Storage: true, StorageImage: "dev.local/cloudburrow-storage:abc", Arch: "amd64"}
	if _, err := p.Run(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	if r.pulledAs != "linux/amd64" {
		t.Errorf("the arm64 image the daemon held was not pulled for linux/amd64:\n%s", strings.Join(r.calls, "\n"))
	}
	for _, a := range c.Artifacts(plan) {
		got, err := ArchivePlatform(c.Path(a))
		if err != nil || got != "linux/amd64" {
			t.Errorf("%s is cached as %q (%v), want linux/amd64", a.Ref, got, err)
		}
	}

	c2 := Cache{Dir: t.TempDir(), Arch: "amd64"}
	r2 := &platformRunner{t: t, holds: "linux/amd64", built: "linux/arm64"}
	p2 := &Prefetcher{Cache: c2, Runner: r2, Platform: "linux/amd64",
		BuildStorage: func(context.Context) (string, error) { return "dev.local/cloudburrow-storage:abc", nil }}
	_, err := p2.Run(context.Background(), plan)
	var wrong *WrongPlatformError
	if !errors.As(err, &wrong) || wrong.Got != "linux/arm64" || wrong.Want != "linux/amd64" ||
		!strings.Contains(err.Error(), "is for linux/arm64, not linux/amd64; not caching it") {
		t.Fatalf("a built image of another platform: %v, want WrongPlatformError", err)
	}
	if a := c2.Artifacts(plan)[1]; c2.Has(a) {
		t.Error("the built image of another platform was cached")
	}
	if entries, _ := os.ReadDir(filepath.Dir(c2.Path(c2.Artifacts(plan)[1]))); len(entries) != 1 {
		t.Errorf("the platform's directory holds %d files, want the node image's alone", len(entries))
	}
}
