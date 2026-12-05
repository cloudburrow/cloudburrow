package main

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/prefetch"
	"github.com/cloudburrow/cloudburrow/test/sampleimage"
)

// fakeDocker plays docker and kind for a one-node cluster.
type fakeDocker struct {
	mu      sync.Mutex
	calls   []string
	present map[string]bool   // images the node's CRI has
	copied  map[string][]byte // what docker cp put in the node, by path
	export  []byte            // what the node's ctr export writes
}

func (f *fakeDocker) record(name string, args []string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := name + " " + strings.Join(args, " ")
	f.calls = append(f.calls, c)
	return c
}

func (f *fakeDocker) Run(_ context.Context, name string, args ...string) (string, error) {
	c := f.record(name, args)
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case c == "kind get nodes --name cb-test":
		return "cb-test-control-plane\n", nil
	case c == "docker version --format {{.Server.Arch}}":
		return "amd64\n", nil
	case strings.Contains(c, " crictl inspecti -q "):
		if f.present[args[len(args)-1]] {
			return "{}", nil
		}
		return "", errors.New("no such image")
	case strings.Contains(c, " images pull "):
		f.present[args[len(args)-1]] = true
		return "", nil
	case name == "docker" && len(args) == 3 && args[0] == "cp":
		b, err := os.ReadFile(args[1])
		if err != nil {
			return "", err
		}
		f.copied[args[2][strings.Index(args[2], ":")+1:]] = b
		return "", nil
	case strings.Contains(c, " stat -c %s /var/cloudburrow-prefetch-export.tar"):
		// The node's ctr export, which docker cp then copies out.
		return strconv.Itoa(len(f.export)), nil
	case strings.Contains(c, " stat -c %s "):
		return strconv.Itoa(len(f.copied[args[len(args)-1]])), nil
	case strings.Contains(c, " images ls name=="):
		// The digest the imported image's name points at (Loader.nameByDigest).
		return strings.TrimPrefix(args[len(args)-1], "name==") + " application/vnd.oci.image.index.v1+json sha256:" +
			strings.Repeat("d", 64) + " 1.0 MiB linux/amd64 -\n", nil
	case strings.Contains(c, " images import "):
		// The archive names its image (io.containerd.image.name), which
		// the test's archives carry as their whole content or, for one
		// the fake exported, in index.json.
		b := f.copied[args[len(args)-1]]
		if ref, ok := strings.CutPrefix(string(b), "archive:"); ok {
			f.present[ref] = true
		} else if m := annotated.FindSubmatch(b); m != nil {
			f.present[string(m[1])] = true
		}
		return "", nil
	}
	return "", nil
}

var annotated = regexp.MustCompile(`"io\.containerd\.image\.name":"([^"]+)"`)

func (f *fakeDocker) RunStdout(_ context.Context, w io.Writer, name string, args ...string) error {
	f.record(name, args)
	if name != "docker" || len(args) == 0 || args[0] != "cp" {
		return errors.New("unexpected streamed command")
	}
	tw := tar.NewWriter(w)
	if err := tw.WriteHeader(&tar.Header{Name: path.Base(args[1]), Mode: 0o644, Size: int64(len(f.export)), Typeflag: tar.TypeReg}); err != nil {
		return err
	}
	if _, err := tw.Write(f.export); err != nil {
		return err
	}
	return tw.Close()
}

func (f *fakeDocker) joined() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.calls, "\n")
}

func newFake() *fakeDocker {
	return &fakeDocker{present: map[string]bool{}, copied: map[string][]byte{}}
}

// ociArchive is a complete one-image archive, as a node's ctr export
// writes one.
func ociArchive(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range [][2]string{
		{"blobs/sha256/cfg", "{}"},
		{"blobs/sha256/layer", "layer bytes"},
		{"index.json", `{"schemaVersion":2,"manifests":[{"digest":"sha256:idx"}]}`},
		{"manifest.json", `[{"Config":"blobs/sha256/cfg","RepoTags":null,"Layers":["blobs/sha256/layer"]}]`},
		{"oci-layout", `{"imageLayoutVersion":"1.0.0"}`},
	} {
		if err := tw.WriteHeader(&tar.Header{Name: e[0], Mode: 0o644, Size: int64(len(e[1]))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(e[1])); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// With every archive cached, the preload imports the images the suites
// deploy, test/sampleimage's Ref among them, into the node the way `up`
// imports a cached node image, and pulls nothing: the run that follows
// never asks ghcr.io for them.
func TestPreloadImportsTheDeployedDigestsFromTheCacheAndNeverPulls(t *testing.T) {
	dir := t.TempDir()
	c := prefetch.Cache{Dir: dir}
	for _, ref := range sampleimage.All() {
		p := c.Path(Artifact(ref))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("archive:"+ref), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	f := newFake()
	var out bytes.Buffer
	if err := run(context.Background(), []string{"-cache", dir, "-cluster", "cb-test", "-offline"}, f, &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	calls := f.joined()
	if strings.Contains(calls, " pull") {
		t.Errorf("pulled with every image cached:\n%s", calls)
	}
	// The import `up` runs (images.Loader.ImportArchive): not --digests,
	// whose import-<date> name broke container creation, nor
	// --all-platforms.
	if strings.Contains(calls, "--digests") || strings.Contains(calls, "--all-platforms") {
		t.Errorf("imported with a flag that breaks a digest-pinned image:\n%s", calls)
	}
	if n := strings.Count(calls, "docker exec --privileged cb-test-control-plane ctr --namespace=k8s.io images import --snapshotter=overlayfs "); n != len(sampleimage.All()) {
		t.Errorf("%d imports, want %d:\n%s", n, len(sampleimage.All()), calls)
	}
	if !f.present[sampleimage.Ref] || !f.present[sampleimage.UpdateRef] {
		t.Errorf("the node has %v, want %s and %s", f.present, sampleimage.Ref, sampleimage.UpdateRef)
	}

	// A second preload finds the node has both and imports nothing.
	f.mu.Lock()
	f.calls = nil
	f.mu.Unlock()
	if err := run(context.Background(), []string{"-cache", dir, "-cluster", "cb-test", "-offline"}, f, io.Discard); err != nil {
		t.Fatal(err)
	}
	if calls := f.joined(); strings.Contains(calls, " import ") || strings.Contains(calls, "docker cp") {
		t.Errorf("imported into a node that had the images:\n%s", calls)
	}
}

// An image the cache lacks is pulled once, by its digest, in the
// instance's node, as prefetch pulls a node image, and kept in the cache,
// named for the reference, so the next run (another CI part, under the
// same cache key) imports it rather than pulling.
func TestPreloadPullsAMissOnceAndCachesIt(t *testing.T) {
	dir := t.TempDir()
	f := newFake()
	f.export = ociArchive(t)
	var out bytes.Buffer
	if err := run(context.Background(), []string{"-cache", dir, "-cluster", "cb-test"}, f, &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	calls := f.joined()
	for _, ref := range sampleimage.All() {
		want := "docker exec cb-test-control-plane ctr --namespace=k8s.io images pull --platform linux/amd64 " + ref
		if !strings.Contains(calls, want) {
			t.Errorf("no %q in:\n%s", want, calls)
		}
		b, err := os.ReadFile(prefetch.Cache{Dir: dir}.Path(Artifact(ref)))
		if err != nil {
			t.Fatalf("%s was not cached: %v", ref, err)
		}
		if !bytes.Contains(b, []byte(`"io.containerd.image.name":"`+ref+`"`)) {
			t.Errorf("the cached archive of %s is not named for it", ref)
		}
	}

	g := newFake()
	if err := run(context.Background(), []string{"-cache", dir, "-cluster", "cb-test", "-offline"}, g, io.Discard); err != nil {
		t.Fatal(err)
	}
	if calls := g.joined(); strings.Contains(calls, " pull") {
		t.Errorf("a second instance pulled what the first cached:\n%s", calls)
	}
	for _, ref := range sampleimage.All() {
		if !g.present[ref] {
			t.Errorf("the second node lacks %s after importing the cached archive", ref)
		}
	}
}

func TestPreloadOfflineRefusesAMiss(t *testing.T) {
	f := newFake()
	err := run(context.Background(), []string{"-cache", t.TempDir(), "-cluster", "cb-test", "-offline"}, f, io.Discard)
	if err == nil || !strings.Contains(err.Error(), sampleimage.Ref) {
		t.Fatalf("run(-offline) with an empty cache = %v, want a refusal naming %s", err, sampleimage.Ref)
	}
	if calls := f.joined(); strings.Contains(calls, " pull") {
		t.Errorf("-offline pulled:\n%s", calls)
	}
}

var helloworld = regexp.MustCompile(`ghcr\.io/knative/helloworld-go@sha256:[0-9a-f]{64}`)

// Every helloworld-go image the suites deploy by digest is one the
// preload loads: they name it through test/sampleimage, and no test names
// a digest of its own, which CI would not have preloaded and the node
// would pull from ghcr.io at test time. CI runs the preload (ci.yml).
func TestTheSuitesDeployOnlyThePreloadedDigests(t *testing.T) {
	root := filepath.Join("..", "..")
	err := filepath.WalkDir(filepath.Join(root, "test"), func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == "sampleimage" || d.Name() == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		switch filepath.Ext(p) {
		case ".go", ".yaml", ".yml", ".json", ".tf", ".py", ".mjs", ".js", ".sh":
		default:
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		for _, m := range helloworld.FindAll(b, -1) {
			t.Errorf("%s names %s; name it through test/sampleimage, whose Refs CI preloads", p, m)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"test/compat/sampleimage_test.go", "test/browser/sampleimage_test.go"} {
		b, err := os.ReadFile(filepath.Join(root, f))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), "const sampleImage = sampleimage.Ref\n") {
			t.Errorf("%s's sampleImage is not test/sampleimage's Ref", f)
		}
	}
	for _, ref := range sampleimage.Refs {
		if !helloworld.MatchString(ref) || helloworld.FindString(ref) != ref {
			t.Errorf("%s is not a helloworld-go reference pinned by digest", ref)
		}
	}
	ci, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(ci), "go run ./tools/sampleimage ") {
		t.Error("ci.yml does not run tools/sampleimage, so the suites' instances would pull the sample images at test time")
	}
}

// The node-images action keys its cache by a group's Docker Hub images,
// as -registry docker.io -list prints them (docs/ci.md, "The Actions cache
// budget"): Docker Hub's anonymous pulls are the rate-limited ones.
func TestRegistryAndList(t *testing.T) {
	for ref, want := range map[string]string{
		"postgres:9.6-alpine@sha256:8342":              "docker.io",
		"percona/percona-xtrabackup:8.0":               "docker.io",
		"docker.io/library/python@sha256:0f95":         "docker.io",
		"index.docker.io/library/redis:7":              "docker.io",
		"ghcr.io/ggml-org/llama.cpp:server":            "ghcr.io",
		"registry.k8s.io/pause:3.10.1":                 "registry.k8s.io",
		"localhost/x:1":                                "localhost",
		"localhost:5000/x:1":                           "localhost:5000",
		"registry.k8s.io/e2e-test-images/volume/nfs@x": "registry.k8s.io",
	} {
		if got := Registry(ref); got != want {
			t.Errorf("Registry(%q) = %q, want %q", ref, got, want)
		}
	}

	var out bytes.Buffer
	if err := run(context.Background(), []string{"-on-demand", "workloads", "-registry", "docker.io", "-list"}, &fakeDocker{}, &out); err != nil {
		t.Fatal(err)
	}
	if got, want := out.String(), sampleimage.PipelineTaskImage+"\n"; got != want {
		t.Errorf("-on-demand workloads -registry docker.io -list printed %q, want %q", got, want)
	}
	out.Reset()
	if err := run(context.Background(), []string{"-on-demand", "workloads", "-list"}, &fakeDocker{}, &out); err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(out.String(), "\n"); got != 2 {
		t.Errorf("-on-demand workloads -list printed %d lines, want 2:\n%s", got, out.String())
	}
}

// -prune leaves exactly the listed images' archives (and anything that is
// not an image archive) in a cache restored from older pins.
func TestPruneKeepsOnlyTheListedImages(t *testing.T) {
	cache := prefetch.Cache{Dir: t.TempDir()}
	keep := sampleimage.PipelineTaskImage
	stale := "docker.io/library/python@sha256:" + strings.Repeat("1", 64)
	for _, ref := range []string{keep, stale} {
		p := cache.Path(Artifact(ref))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("archive:"+ref), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	other := filepath.Join(cache.Dir, "images", "notes.txt")
	if err := os.WriteFile(other, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := Prune(cache, []string{keep}, &out); err != nil {
		t.Fatal(err)
	}
	if !cache.Has(Artifact(keep)) {
		t.Error("Prune removed a listed image's archive")
	}
	if cache.Has(Artifact(stale)) {
		t.Error("Prune kept an archive of an image not listed")
	}
	if _, err := os.Stat(other); err != nil {
		t.Error("Prune removed a file that is no image archive")
	}
	if err := Prune(prefetch.Cache{Dir: filepath.Join(cache.Dir, "absent")}, []string{keep}, &out); err != nil {
		t.Errorf("Prune of an empty cache: %v", err)
	}
	if err := run(context.Background(), []string{"-prune", "-cache", cache.Dir, "-cluster", "x"}, &fakeDocker{}, &out); err == nil {
		t.Error("-prune without -store-only was accepted")
	}
}
