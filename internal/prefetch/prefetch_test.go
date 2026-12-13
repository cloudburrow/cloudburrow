package prefetch

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/images"
)

func TestCanonicalName(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"mysql:8.4@sha256:0744":                    "docker.io/library/mysql@sha256:0744",
		"valkey/valkey:8.1-alpine@sha256:081c":     "docker.io/valkey/valkey@sha256:081c",
		"kindest/node:v1.36.4@sha256:099e":         "docker.io/kindest/node@sha256:099e",
		"gcr.io/cloud-spanner-emulator/e@sha256:c": "gcr.io/cloud-spanner-emulator/e@sha256:c",
		"docker.io/envoyproxy/envoy:v1.37-latest":  "docker.io/envoyproxy/envoy:v1.37-latest",
		"localhost:5000/x:1":                       "localhost:5000/x:1",
		"dev.local/cloudburrow-storage:abc":        "dev.local/cloudburrow-storage:abc",
		"registry:5000/team/app:1@sha256:d":        "registry:5000/team/app@sha256:d",
	} {
		if got := CanonicalName(in); got != want {
			t.Errorf("CanonicalName(%q) = %q, want %q", in, got, want)
		}
	}
}

// archive builds a `docker save`-shaped archive. Its index names no image,
// as Docker's does for a reference pinned by digest.
func archive(t *testing.T, withLayer bool) []byte {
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
	add("blobs/sha256/cfg", "{}")
	if withLayer {
		add("blobs/sha256/layer", "layer bytes")
	}
	add("index.json", `{"schemaVersion":2,"manifests":[{"digest":"sha256:idx","annotations":{"containerd.io/distribution.source.docker.io":"x/y"}}]}`)
	add("manifest.json", `[{"Config":"blobs/sha256/cfg","RepoTags":null,"Layers":["blobs/sha256/layer"]}]`)
	add("oci-layout", `{"imageLayoutVersion":"1.0.0"}`)
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func entries(t *testing.T, b []byte) map[string]string {
	t.Helper()
	out := map[string]string{}
	tr := tar.NewReader(bytes.NewReader(b))
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(tr)
		out[h.Name] = string(body)
	}
}

// The cache names the image in the archive's index, which is what makes a
// load find it by the pinned reference again (#604), and changes nothing
// else.
func TestNameAnnotatesTheIndexOnly(t *testing.T) {
	t.Parallel()
	in := archive(t, true)
	var out bytes.Buffer
	if err := Name(bytes.NewReader(in), &out, "docker.io/x/y@sha256:idx"); err != nil {
		t.Fatal(err)
	}
	got, want := entries(t, out.Bytes()), entries(t, in)
	for name, body := range want {
		if name == "index.json" {
			continue
		}
		if got[name] != body {
			t.Errorf("%s changed: %q, want %q", name, got[name], body)
		}
	}
	var index struct {
		Manifests []struct {
			Annotations map[string]string
		}
	}
	if err := json.Unmarshal([]byte(got["index.json"]), &index); err != nil {
		t.Fatal(err)
	}
	ann := index.Manifests[0].Annotations
	if ann[annotationName] != "docker.io/x/y@sha256:idx" {
		t.Errorf("annotations = %v, want the image named", ann)
	}
	if ann["containerd.io/distribution.source.docker.io"] != "x/y" {
		t.Errorf("an existing annotation was lost: %v", ann)
	}
}

// Docker 29 saved an image as its index and manifest alone and exited 0
// (measured, the Spanner emulator's). Such an archive must not be cached.
func TestNameRefusesAnIncompleteArchive(t *testing.T) {
	t.Parallel()
	err := Name(bytes.NewReader(archive(t, false)), io.Discard, "docker.io/x/y@sha256:idx")
	if err == nil || !strings.Contains(err.Error(), "incomplete") || !strings.Contains(err.Error(), "blobs/sha256/layer") {
		t.Errorf("Name() = %v, want the missing layer named", err)
	}
}

const coreYAML = `apiVersion: v1
kind: ConfigMap
data:
  queue-sidecar-image: gcr.io/knative-releases/knative.dev/serving/cmd/queue@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
---
spec:
  template:
    spec:
      containers:
        - name: controller
          image: gcr.io/knative-releases/knative.dev/serving/cmd/controller@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
        - image: "docker.io/envoyproxy/envoy:v1.37-latest"
          name: gateway
        - name: again
          image: gcr.io/knative-releases/knative.dev/serving/cmd/controller@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
---
# a CRD schema names the field with no value
properties:
  image:
    description: Container image name.
`

func TestImagesIn(t *testing.T) {
	t.Parallel()
	got := ImagesIn([]byte(coreYAML))
	want := []string{
		"gcr.io/knative-releases/knative.dev/serving/cmd/queue@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"gcr.io/knative-releases/knative.dev/serving/cmd/controller@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		"docker.io/envoyproxy/envoy:v1.37-latest",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("ImagesIn = %q, want %q", got, want)
	}
}

func testPlan() Plan {
	return Plan{
		NodeImage:    "kindest/node:v1@sha256:node",
		Storage:      true,
		StorageImage: "dev.local/cloudburrow-storage:abc",
		// Built by this CLI too, not pulled (#1061).
		BigQuery:      true,
		BigQueryImage: "dev.local/cloudburrow-bigquery:def",
		Arch:          "arm64",
		Images: map[string][]string{
			"gcr.io/sdk@sha256:sdk": {"pubsub", "bigtable"},
		},
		Knative: []KnativeManifest{{Name: "serving-core.yaml", URL: "https://example.test/serving-core.yaml", SHA256: sha256Hex([]byte(coreYAML))}},
	}
}

func write(t *testing.T, path string, b []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// The artifacts come in the order `up` needs them, so the first missing is
// the first `up --offline` would have fetched; Knative's images join the
// list once the YAML naming them is cached.
func TestArtifactsAndFirstMissing(t *testing.T) {
	t.Parallel()
	c := Cache{Dir: t.TempDir()}
	p := testPlan()
	arts := c.Artifacts(p)
	var refs []string
	for _, a := range arts {
		refs = append(refs, a.Ref)
	}
	want := []string{"kindest/node:v1@sha256:node", "dev.local/cloudburrow-storage:abc", "dev.local/cloudburrow-bigquery:def",
		"gcr.io/sdk@sha256:sdk", "https://example.test/serving-core.yaml"}
	if strings.Join(refs, " ") != strings.Join(want, " ") {
		t.Fatalf("artifacts = %q, want %q", refs, want)
	}
	first, missing := c.FirstMissing(arts)
	if !missing || first.What != "kind node image" {
		t.Fatalf("first missing = %+v, want the node image", first)
	}
	msg := c.MissingError(first).Error()
	for _, s := range []string{"kind node image", "kindest/node:v1@sha256:node", "cloudburrow prefetch", c.Path(first)} {
		if !strings.Contains(msg, s) {
			t.Errorf("refusal %q does not name %q", msg, s)
		}
	}
	if !errors.Is(c.MissingError(first), ErrMissing) {
		t.Error("the refusal is not ErrMissing")
	}

	for _, a := range arts[:4] {
		write(t, c.Path(a), []byte("archive"))
	}
	if first, _ := c.FirstMissing(c.Artifacts(p)); first.Name != "serving-core.yaml" {
		t.Fatalf("first missing = %+v, want serving-core.yaml", first)
	}
	// A YAML that does not match its pin is missing, not cached.
	write(t, c.Path(arts[4]), []byte(coreYAML+"# edited\n"))
	if first, _ := c.FirstMissing(c.Artifacts(p)); first.Name != "serving-core.yaml" {
		t.Fatalf("an edited YAML counted as cached: first missing = %+v", first)
	}
	write(t, c.Path(arts[4]), []byte(coreYAML))
	arts = c.Artifacts(p)
	if len(arts) != 8 {
		t.Fatalf("with the YAML cached, %d artifacts, want its 3 images added: %+v", len(arts), arts)
	}
	if first, _ := c.FirstMissing(arts); !strings.Contains(first.Ref, "cmd/queue@") {
		t.Errorf("first missing = %+v, want the queue image the YAML names", first)
	}
	if !arts[7].Unpinned || arts[5].Unpinned {
		t.Errorf("only the tag-named Envoy is unpinned: %+v", arts[5:])
	}
}

// fakeRunner records every command and answers from a script.
type fakeRunner struct {
	mu      sync.Mutex
	calls   []string
	present map[string]bool // images the daemon or node has
	archive []byte          // what docker save or ctr export writes
	// loadAs names the image each cached file holds, as a load would.
	loadAs map[string]string
	// copied holds what docker cp put in the node, by path.
	copied map[string][]byte
	// copies are what successive docker cp of the node's export deliver,
	// before archive: a copy cut short (#2456).
	copies [][]byte
	// exportSize, when set, is the export's size stat reports in the
	// node; otherwise the size of what the next docker cp delivers.
	exportSize int
}

// nextCopy is what the next docker cp of the node's export delivers;
// peek leaves it for that copy.
func (f *fakeRunner) nextCopy(peek bool) []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.copies) == 0 {
		return f.archive
	}
	b := f.copies[0]
	if !peek {
		f.copies = f.copies[1:]
	}
	return b
}

func (f *fakeRunner) record(name string, args []string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := name + " " + strings.Join(args, " ")
	f.calls = append(f.calls, c)
	return c
}

func (f *fakeRunner) Run(_ context.Context, name string, args ...string) (string, error) {
	c := f.record(name, args)
	switch {
	case strings.HasPrefix(c, "docker image inspect "), strings.Contains(c, " crictl inspecti -q "):
		f.mu.Lock()
		has := f.present[args[len(args)-1]]
		f.mu.Unlock()
		if has {
			return "{}", nil
		}
		return "", errors.New("No such image")
	case strings.HasPrefix(c, "docker load "):
		f.mu.Lock()
		f.present[f.loadAs[args[len(args)-1]]] = true
		f.mu.Unlock()
		return "", nil
	case strings.HasPrefix(c, "kind get nodes"):
		return "node-1\n", nil
	case name == "docker" && len(args) == 3 && args[0] == "cp":
		// docker cp FILE NODE:PATH, an archive into a node.
		b, err := os.ReadFile(args[1])
		if err != nil {
			return "", err
		}
		f.mu.Lock()
		if f.copied == nil {
			f.copied = map[string][]byte{}
		}
		f.copied[args[2][strings.Index(args[2], ":")+1:]] = b
		f.mu.Unlock()
		return "", nil
	case strings.Contains(c, " stat -c %s "+nodeExport):
		if f.exportSize > 0 {
			return strconv.Itoa(f.exportSize), nil
		}
		return strconv.Itoa(len(f.nextCopy(true))), nil
	case strings.Contains(c, " stat -c %s "):
		f.mu.Lock()
		defer f.mu.Unlock()
		return strconv.Itoa(len(f.copied[args[len(args)-1]])), nil
	case strings.Contains(c, " images ls name=="):
		// The digest the imported image's name points at (Loader.nameByDigest).
		return strings.TrimPrefix(args[len(args)-1], "name==") + " application/vnd.oci.image.index.v1+json sha256:" +
			strings.Repeat("d", 64) + " 1.0 MiB linux/amd64 -\n", nil
	case strings.Contains(c, " images import "):
		f.mu.Lock()
		f.present[strings.TrimPrefix(string(f.copied[args[len(args)-1]]), "archive:")] = true
		f.mu.Unlock()
		return "", nil
	}
	return "", nil
}

func (f *fakeRunner) RunStdout(_ context.Context, w io.Writer, name string, args ...string) error {
	f.record(name, args)
	if name == "docker" && len(args) > 0 && args[0] == "cp" {
		// docker cp CONTAINER:FILE - writes a tar holding the file.
		body := f.nextCopy(false)
		tw := tar.NewWriter(w)
		if err := tw.WriteHeader(&tar.Header{Name: path.Base(args[1]), Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			return err
		}
		if _, err := tw.Write(body); err != nil {
			return err
		}
		return tw.Close()
	}
	_, err := w.Write(f.archive)
	return err
}

func (f *fakeRunner) joined() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.calls, "\n")
}

// Prefetch pulls what the daemon lacks, pulls node images in a throwaway
// node, checks and names every archive, and a second run finds everything
// cached and runs nothing.
func TestPrefetcherStoresEverythingOnce(t *testing.T) {
	t.Parallel()
	c := Cache{Dir: t.TempDir()}
	r := &fakeRunner{present: map[string]bool{"kindest/node:v1@sha256:node": true}, archive: archive(t, true)}
	fetched := 0
	nodeStarted, nodeStopped := 0, 0
	p := &Prefetcher{
		Cache:  c,
		Runner: r,
		Fetch: func(_ context.Context, url string) ([]byte, error) {
			fetched++
			return []byte(coreYAML), nil
		},
		BuildStorage:  func(context.Context) (string, error) { return "dev.local/cloudburrow-storage:abc", nil },
		BuildBigQuery: func(context.Context) (string, error) { return "dev.local/cloudburrow-bigquery:def", nil },
		Node: func(context.Context) (string, func(), error) {
			nodeStarted++
			return "helper-node", func() { nodeStopped++ }, nil
		},
		Platform: "linux/arm64",
	}
	stored, err := p.Run(context.Background(), testPlan())
	if err != nil {
		t.Fatal(err)
	}
	if len(stored) != 8 || fetched != 1 || nodeStarted != 1 || nodeStopped != 1 {
		t.Fatalf("stored %d, fetched %d, node started %d stopped %d; want 8, 1, 1, 1", len(stored), fetched, nodeStarted, nodeStopped)
	}
	calls := r.joined()
	for _, want := range []string{
		"docker save kindest/node:v1@sha256:node",
		"docker save dev.local/cloudburrow-storage:abc",
		"docker save dev.local/cloudburrow-bigquery:def",
		"docker exec helper-node ctr --namespace=k8s.io images pull --platform linux/arm64 gcr.io/sdk@sha256:sdk",
		// Every blob of the platform's image, for the export (#2456).
		"docker exec helper-node ctr --namespace=k8s.io content fetch --platform linux/arm64 gcr.io/sdk@sha256:sdk",
		"docker exec helper-node ctr --namespace=k8s.io images export --platform linux/arm64 " + nodeExport + " docker.io/envoyproxy/envoy:v1.37-latest",
		"docker cp helper-node:" + nodeExport + " -",
		"docker exec helper-node rm -f " + nodeExport,
	} {
		if !strings.Contains(calls, want) {
			t.Errorf("no %q in:\n%s", want, calls)
		}
	}
	if strings.Contains(calls, "docker pull") {
		t.Errorf("pulled an image the daemon had:\n%s", calls)
	}
	for _, s := range stored {
		if !s.Fresh || !c.Has(s.Artifact) {
			t.Errorf("%s: fresh %v, cached %v", s.Ref, s.Fresh, c.Has(s.Artifact))
		}
	}

	r2 := &fakeRunner{present: map[string]bool{}}
	p.Runner, p.Fetch = r2, func(context.Context, string) ([]byte, error) { t.Fatal("fetched again"); return nil, nil }
	p.Node = func(context.Context) (string, func(), error) { t.Fatal("started a node again"); return "", nil, nil }
	stored, err = p.Run(context.Background(), testPlan())
	if err != nil {
		t.Fatal(err)
	}
	if calls := r2.joined(); calls != "" {
		t.Errorf("a second prefetch ran commands:\n%s", calls)
	}
	for _, s := range stored {
		if s.Fresh {
			t.Errorf("%s reported fresh on the second run", s.Ref)
		}
	}
}

// A YAML that does not match its pin is refused and not cached.
func TestPrefetcherRefusesAManifestThatDoesNotMatchItsPin(t *testing.T) {
	t.Parallel()
	c := Cache{Dir: t.TempDir()}
	p := &Prefetcher{Cache: c, Runner: &fakeRunner{present: map[string]bool{}},
		Fetch: func(context.Context, string) ([]byte, error) { return []byte("tampered"), nil }}
	_, err := p.Run(context.Background(), testPlan())
	if err == nil || !strings.Contains(err.Error(), "not the pinned") {
		t.Fatalf("Run() = %v, want the pin mismatch", err)
	}
	if _, err := os.Stat(c.Path(Artifact{Kind: Manifest, Name: "serving-core.yaml", SHA256: testPlan().Knative[0].SHA256})); err == nil {
		t.Error("the tampered YAML was cached")
	}
}

// `up` with a cache loads the host images into Docker and imports the node
// images into the node, and pulls nothing: no `docker pull`, no ctr pull,
// no download. What the daemon or node already has is left alone.
func TestLoaderUsesTheCacheAndNeverPulls(t *testing.T) {
	t.Parallel()
	c := Cache{Dir: t.TempDir()}
	p := testPlan()
	write(t, c.Path(Artifact{Kind: Manifest, Name: "serving-core.yaml", SHA256: p.Knative[0].SHA256}), []byte(coreYAML))
	arts := c.Artifacts(p)
	for _, a := range arts {
		if a.Kind != Manifest {
			write(t, c.Path(a), []byte("archive:"+a.Ref))
		}
	}
	r := &fakeRunner{present: map[string]bool{"dev.local/cloudburrow-storage:abc": true, "ghcr.io/bq@sha256:bigquery": true}}
	r.loadAs = map[string]string{}
	for _, a := range arts {
		r.loadAs[c.Path(a)] = a.Ref
	}
	l := &Loader{Cache: c, Runner: r, Nodes: &images.Loader{ClusterName: "cloudburrow-x", Runner: r}}
	if err := l.LoadHost(context.Background(), arts); err != nil {
		t.Fatal(err)
	}
	if err := l.LoadNodes(context.Background(), arts); err != nil {
		t.Fatal(err)
	}
	calls := r.joined()
	if strings.Contains(calls, " pull") || strings.Contains(calls, "curl") {
		t.Errorf("up pulled with a complete cache:\n%s", calls)
	}
	if !strings.Contains(calls, "docker load --quiet --input "+c.Path(arts[0])) {
		t.Errorf("the node image was not loaded from the cache:\n%s", calls)
	}
	if strings.Contains(calls, "docker load --quiet --input "+c.Path(arts[1])) {
		t.Errorf("the storage image the daemon had was loaded again:\n%s", calls)
	}
	imports := strings.Count(calls, "ctr --namespace=k8s.io images import")
	// The node lacked the SDK image and Knative's three; it had BigQuery's.
	if imports != 4 {
		t.Errorf("%d imports, want 4:\n%s", imports, calls)
	}

	fetch := c.Fetcher(p, func(context.Context, string) ([]byte, error) {
		t.Fatal("downloaded a YAML that is cached")
		return nil, nil
	}, true)
	b, err := fetch(context.Background(), p.Knative[0].URL)
	if err != nil || string(b) != coreYAML {
		t.Errorf("cached fetch = %q, %v", b, err)
	}
	if _, err := fetch(context.Background(), "https://example.test/other.yaml"); !errors.Is(err, ErrMissing) {
		t.Errorf("offline fetch of an uncached URL = %v, want ErrMissing", err)
	}
}

func TestFetcherFallsBackOnlineOnly(t *testing.T) {
	t.Parallel()
	c := Cache{Dir: t.TempDir()}
	p := testPlan()
	online := c.Fetcher(p, func(_ context.Context, url string) ([]byte, error) { return []byte("from " + url), nil }, false)
	if b, err := online(context.Background(), p.Knative[0].URL); err != nil || !strings.HasPrefix(string(b), "from ") {
		t.Errorf("online, uncached: %q, %v; want the download", b, err)
	}
	offline := c.Fetcher(p, func(context.Context, string) ([]byte, error) {
		t.Fatal("downloaded offline")
		return nil, nil
	}, true)
	_, err := offline(context.Background(), p.Knative[0].URL)
	if !errors.Is(err, ErrMissing) || !strings.Contains(err.Error(), "serving-core.yaml") {
		t.Errorf("offline, uncached: %v; want ErrMissing naming the YAML", err)
	}
}

// A YAML `up` downloads is kept in the cache once it matches its pin, so
// the next up does not download it again; one that does not match is
// returned, for the installer to refuse, and not kept.
func TestFetcherCachesWhatMatchesThePin(t *testing.T) {
	t.Parallel()
	c := Cache{Dir: t.TempDir()}
	p := testPlan()
	a := Artifact{Kind: Manifest, Ref: p.Knative[0].URL, SHA256: p.Knative[0].SHA256, Name: p.Knative[0].Name}

	bad := c.Fetcher(p, func(context.Context, string) ([]byte, error) { return []byte("tampered"), nil }, false)
	if b, err := bad(context.Background(), a.Ref); err != nil || string(b) != "tampered" {
		t.Fatalf("mismatched download = %q, %v; want it returned as is", b, err)
	}
	if c.Has(a) {
		t.Fatal("a download that does not match its pin was cached")
	}
	if _, err := os.Stat(c.Path(a)); !os.IsNotExist(err) {
		t.Fatalf("a mismatched download left %s: %v", c.Path(a), err)
	}

	downloads := 0
	online := c.Fetcher(p, func(context.Context, string) ([]byte, error) { downloads++; return []byte(coreYAML), nil }, false)
	for range 2 {
		if b, err := online(context.Background(), a.Ref); err != nil || string(b) != coreYAML {
			t.Fatalf("online fetch = %q, %v", b, err)
		}
	}
	if downloads != 1 {
		t.Errorf("%d downloads, want 1: the verified copy was not cached", downloads)
	}
	if !c.Has(a) {
		t.Error("the verified download is not in the cache")
	}
	offline := c.Fetcher(p, func(context.Context, string) ([]byte, error) {
		t.Fatal("downloaded a YAML an earlier up cached")
		return nil, nil
	}, true)
	if b, err := offline(context.Background(), a.Ref); err != nil || string(b) != coreYAML {
		t.Errorf("offline fetch after an online up = %q, %v", b, err)
	}
}

// The console terminal's image is prefetched like any node image, pulled in
// the throwaway node, but it is optional (#824): `up --offline` does not
// need it, LoadNodes leaves it to LoadOptional, which imports it when
// cached and does nothing when not.
func TestTheTerminalImageIsPrefetchedAndOptional(t *testing.T) {
	t.Parallel()
	c := Cache{Dir: t.TempDir()}
	p := testPlan()
	p.Knative = nil
	p.Terminal = "gcr.io/google.com/cloudsdktool/google-cloud-cli@sha256:term"
	arts := c.Artifacts(p)
	last := arts[len(arts)-1]
	if last.Ref != p.Terminal || !last.Optional || last.Kind != NodeImage || last.What != TerminalWhat {
		t.Fatalf("last artifact = %+v, want the optional terminal image", last)
	}
	for _, a := range arts[:len(arts)-1] {
		write(t, c.Path(a), []byte("archive:"+a.Ref))
	}
	if first, missing := c.FirstMissing(arts); missing {
		t.Errorf("up --offline would refuse for %+v, which is optional", first)
	}

	r := &fakeRunner{present: map[string]bool{}, archive: archive(t, true)}
	pf := &Prefetcher{Cache: c, Runner: r, Platform: "linux/amd64",
		Node: func(context.Context) (string, func(), error) { return "helper-node", func() {}, nil }}
	stored, err := pf.Run(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	calls := r.joined()
	if !strings.Contains(calls, "docker exec helper-node ctr --namespace=k8s.io images pull --platform linux/amd64 "+p.Terminal) {
		t.Errorf("the terminal image was not pulled in the node:\n%s", calls)
	}
	if s := stored[len(stored)-1]; s.Ref != p.Terminal || !s.Fresh || !c.Has(s.Artifact) {
		t.Errorf("the terminal image was not stored: %+v", s)
	}

	// The fake import takes the image a stand-in archive names.
	write(t, c.Path(last), []byte("archive:"+last.Ref))
	lr := &fakeRunner{present: map[string]bool{}}
	l := &Loader{Cache: c, Runner: lr, Nodes: &images.Loader{ClusterName: "cloudburrow-x", Runner: lr}}
	if err := l.LoadNodes(context.Background(), arts); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(lr.joined(), p.Terminal) {
		t.Errorf("LoadNodes imported the optional terminal image before anything started:\n%s", lr.joined())
	}
	done, err := l.LoadOptional(context.Background(), last)
	if err != nil || !done || !lr.present[p.Terminal] {
		t.Errorf("LoadOptional = %v, %v; imported %v", done, err, lr.present[p.Terminal])
	}
	empty := &Loader{Cache: Cache{Dir: t.TempDir()}, Runner: lr, Nodes: l.Nodes}
	if done, err := empty.LoadOptional(context.Background(), last); done || err != nil {
		t.Errorf("LoadOptional of an uncached image = %v, %v; want nothing done", done, err)
	}
}

// A docker cp tar cut short inside its archive is refused, never cached
// as an image (#1805).
func TestUnwrapCopyRefusesAShortCopy(t *testing.T) {
	t.Parallel()
	a := archive(t, true)
	var full bytes.Buffer
	tw := tar.NewWriter(&full)
	if err := tw.WriteHeader(&tar.Header{Name: "x.tar", Mode: 0o644, Size: int64(len(a)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(a); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := unwrapCopy(bytes.NewReader(full.Bytes()), io.Discard, "docker.io/library/x:1", int64(len(a))); err != nil {
		t.Fatalf("a whole copy: %v", err)
	}
	short := full.Bytes()[:512+len(a)/2]
	if err := unwrapCopy(bytes.NewReader(short), io.Discard, "docker.io/library/x:1", 0); err == nil {
		t.Fatal("a copy cut short was accepted")
	}
}

// The patched Spanner emulator this CLI embeds (#2029) is an image it
// builds, listed after BigQuery's and built by BuildSpanner, not pulled.
func TestPrefetcherBuildsThePatchedSpannerImage(t *testing.T) {
	t.Parallel()
	c := Cache{Dir: t.TempDir()}
	plan := testPlan()
	plan.SpannerImage = "dev.local/cloudburrow-spanner-emulator:1.5.58-cb.x-abc"
	arts := c.Artifacts(plan)
	if a := arts[3]; a.Ref != plan.SpannerImage || !a.Built || !a.Spanner || a.Kind != HostImage {
		t.Fatalf("artifact 3 = %+v, want the built Spanner image", a)
	}
	built := 0
	p := &Prefetcher{Cache: c, Runner: &fakeRunner{archive: archive(t, true)},
		BuildSpanner: func(context.Context) (string, error) { built++; return plan.SpannerImage, nil }}
	if err := p.storeHost(context.Background(), arts[3]); err != nil || built != 1 {
		t.Fatalf("storeHost = %v, built %d", err, built)
	}
	if strings.Contains(p.Runner.(*fakeRunner).joined(), " pull") {
		t.Error("the Spanner image was pulled")
	}
}

// cutAfterBlobs is a node export cut short after its blobs, ending cleanly
// as a tar: what PR #2456's run 47181621262 got for redis:4.0.14-alpine
// ("the archive has no OCI index.json").
func cutAfterBlobs(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for name, body := range map[string]string{"blobs/sha256/cfg": "{}", "blobs/sha256/layer": "layer bytes"} {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func nodeImagePrefetcher(t *testing.T, r *fakeRunner) (*Prefetcher, Artifact) {
	t.Helper()
	c := Cache{Dir: t.TempDir()}
	a := Artifact{Kind: NodeImage, Ref: "redis:4.0.14-alpine@sha256:aaf7c123077a5e45ab2328b5ef7e201b5720616efac498d55e65a7afbb96ae20"}
	return &Prefetcher{Cache: c, Runner: r, Platform: "linux/amd64",
		Node: func(context.Context) (string, func(), error) { return "helper-node", func() {}, nil }}, a
}

// A node image whose copy comes out incomplete is exported and copied
// again, not pulled again, and cached whole (#2456).
func TestStoreNodeImagesExportsAgainAfterAnIncompleteCopy(t *testing.T) {
	t.Parallel()
	r := &fakeRunner{present: map[string]bool{}, archive: archive(t, true), copies: [][]byte{cutAfterBlobs(t), cutAfterBlobs(t)}}
	p, a := nodeImagePrefetcher(t, r)
	if err := p.StoreNodeImages(context.Background(), []Artifact{a}); err != nil {
		t.Fatal(err)
	}
	calls := r.joined()
	if n := strings.Count(calls, " images export "); n != 3 {
		t.Errorf("exported %d times, want 3 (two copies cut short):\n%s", n, calls)
	}
	if n := strings.Count(calls, " images pull "); n != 1 {
		t.Errorf("pulled %d times, want 1:\n%s", n, calls)
	}
	if n := strings.Count(calls, " rm -f "+nodeExport); n != 3 {
		t.Errorf("removed the node's export %d times, want after each of 3:\n%s", n, calls)
	}
	b, err := os.ReadFile(p.Cache.Path(a))
	if err != nil {
		t.Fatal(err)
	}
	if e := entries(t, b); !strings.Contains(e["index.json"], CanonicalName(a.Ref)) || e["blobs/sha256/layer"] == "" {
		t.Errorf("the cached archive is not the whole one, named: %v", e)
	}
}

// One that is incomplete every time fails, saying why, and caches
// nothing: a copy shorter than the node's file, or an archive without its
// index.
func TestStoreNodeImagesRefusesAnArchiveIncompleteEveryTime(t *testing.T) {
	t.Parallel()
	for name, r := range map[string]*fakeRunner{
		"short copy": {present: map[string]bool{}, archive: archive(t, true), exportSize: len(archive(t, true)) + 512},
		"no index":   {present: map[string]bool{}, archive: cutAfterBlobs(t)},
	} {
		p, a := nodeImagePrefetcher(t, r)
		err := p.StoreNodeImages(context.Background(), []Artifact{a})
		want := map[string]string{"short copy": "docker cp's copy is", "no index": "has no OCI index.json (it ended after 2 entries"}[name]
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want an error with %q", name, err, want)
		}
		if n := strings.Count(r.joined(), " images export "); n != exportTries {
			t.Errorf("%s: exported %d times, want %d", name, n, exportTries)
		}
		if p.Cache.Has(a) {
			t.Errorf("%s: an incomplete archive was cached", name)
		}
	}
}

// An on-demand host image BuildOnDemand builds is built, not pulled, and
// saved (#2696).
func TestStoreHostBuildsOnDemand2696(t *testing.T) {
	r := &fakeRunner{present: map[string]bool{}, archive: []byte("archive")}
	var built []string
	p := &Prefetcher{Cache: Cache{Dir: t.TempDir()}, Runner: r,
		BuildOnDemand: func(_ context.Context, ref string) (bool, error) { built = append(built, ref); return true, nil }}
	a := Artifact{Kind: HostImage, Ref: "cloudburrow-vm-debian-12:abc", Optional: true, Group: "compute"}
	_ = p.storeHost(context.Background(), a)
	if len(built) != 1 {
		t.Fatalf("built %v", built)
	}
	saved := false
	for _, c := range r.calls {
		if strings.HasPrefix(c, "docker pull") {
			t.Errorf("pulled a built image: %s", c)
		}
		saved = saved || strings.HasPrefix(c, "docker save")
	}
	if !saved {
		t.Errorf("did not save it: %v", r.calls)
	}
}

// A node image the node cannot pull is pulled by Docker and saved; an
// optional one that cannot be had at all is left out, not fatal (#2696).
func TestStoreNodeImagesFallsBackToDocker2696(t *testing.T) {
	ref := "postgres:9.6-alpine@sha256:" + strings.Repeat("a", 64)
	gone := "postgres:18.4-alpine@sha256:" + strings.Repeat("b", 64)
	r := &nodePullFails{fakeRunner: fakeRunner{present: map[string]bool{}, archive: []byte("archive")}, dockerFails: gone}
	p := &Prefetcher{Cache: Cache{Dir: t.TempDir()}, Runner: r, Platform: "linux/arm64",
		Node: func(context.Context) (string, func(), error) { return "node", func() {}, nil }}
	arts := []Artifact{{Kind: NodeImage, Ref: ref, Optional: true, Group: "postgres"},
		{Kind: NodeImage, Ref: gone, Optional: true, Group: "postgres"}}
	if err := p.StoreNodeImages(context.Background(), arts); err != nil {
		t.Fatalf("StoreNodeImages: %v", err)
	}
	pulled, saved := false, false
	for _, c := range r.calls {
		pulled = pulled || c == "docker pull --quiet --platform linux/arm64 "+ref
		saved = saved || c == "docker save --platform linux/arm64 "+ref
	}
	if !pulled || !saved {
		t.Errorf("Docker did not pull and save %s: %v", ref, r.calls)
	}
	arts[1].Optional = false
	if err := p.StoreNodeImages(context.Background(), arts[1:]); err == nil {
		t.Error("a required image that cannot be had did not fail")
	}
}

// nodePullFails is fakeRunner whose node pulls all fail, and whose Docker
// pull of dockerFails does too.
type nodePullFails struct {
	fakeRunner
	dockerFails string
}

func (f *nodePullFails) Run(ctx context.Context, name string, args ...string) (string, error) {
	c := name + " " + strings.Join(args, " ")
	switch {
	case strings.Contains(c, " ctr --namespace=k8s.io images pull "):
		f.record(name, args)
		return "", errors.New("429 Too Many Requests")
	case strings.HasPrefix(c, "docker pull ") && strings.HasSuffix(c, f.dockerFails):
		f.record(name, args)
		return "", errors.New("429 Too Many Requests")
	case strings.HasPrefix(c, "docker pull "):
		f.record(name, args)
		return "", nil
	}
	return f.fakeRunner.Run(ctx, name, args...)
}

// An attestation manifest beside the image is kept and left unnamed;
// the image is named (#2696).
func TestNameIndexSkipsAttestation2696(t *testing.T) {
	in := `{"schemaVersion":2,"manifests":[{"digest":"sha256:a"},{"digest":"sha256:b","annotations":{"io.containerd.manifest.subject":"sha256:a"}}]}`
	out, err := nameIndex([]byte(in), "docker.io/library/postgres:18@sha256:x")
	if err != nil {
		t.Fatal(err)
	}
	var idx struct {
		Manifests []struct {
			Digest      string
			Annotations map[string]string
		}
	}
	if err := json.Unmarshal(out, &idx); err != nil {
		t.Fatal(err)
	}
	if len(idx.Manifests) != 2 || idx.Manifests[0].Annotations[annotationName] != "docker.io/library/postgres:18@sha256:x" ||
		idx.Manifests[1].Annotations[annotationName] != "" {
		t.Errorf("nameIndex = %s", out)
	}
	if _, err := nameIndex([]byte(`{"manifests":[{"digest":"sha256:a"},{"digest":"sha256:b"}]}`), "n"); err == nil {
		t.Error("two images accepted")
	}
}

// slowImports is a fakeRunner whose ctr imports and docker loads each wait
// until two of them are running, or a second has passed, and that counts
// how many ran at once.
type slowImports struct {
	*fakeRunner
	mu       sync.Mutex
	running  int
	most     int
	two      chan struct{}
	twoClose sync.Once
	fail     string // an import of this archive fails
}

func (s *slowImports) Run(ctx context.Context, name string, args ...string) (string, error) {
	c := name + " " + strings.Join(args, " ")
	if !strings.Contains(c, " images import ") && !strings.HasPrefix(c, "docker load ") {
		return s.fakeRunner.Run(ctx, name, args...)
	}
	s.mu.Lock()
	s.running++
	if s.running > s.most {
		s.most = s.running
	}
	if s.running >= 2 {
		s.twoClose.Do(func() { close(s.two) })
	}
	s.mu.Unlock()
	select {
	case <-s.two:
	case <-time.After(time.Second):
	}
	defer func() { s.mu.Lock(); s.running--; s.mu.Unlock() }()
	if s.fail != "" && strings.Contains(c, " images import ") {
		s.fakeRunner.mu.Lock()
		what := string(s.fakeRunner.copied[args[len(args)-1]])
		s.fakeRunner.mu.Unlock()
		if what == "archive:"+s.fail {
			return "", errors.New("ctr: failed to import " + s.fail)
		}
	}
	return s.fakeRunner.Run(ctx, name, args...)
}

// LoadHost and LoadNodes load several cached images at once (#2620): one
// at a time, a slow CI runner's `up` spent nearly three minutes on them
// (main run 49123174743's run 4/22). Every image still loads, and a failed
// import is still LoadNodes' error, naming the image.
func TestLoaderLoadsSeveralImagesAtOnce2620(t *testing.T) {
	t.Parallel()
	c := Cache{Dir: t.TempDir()}
	p := testPlan()
	// The cached Knative YAML names Knative's images, three more node images.
	write(t, c.Path(Artifact{Kind: Manifest, Name: "serving-core.yaml", SHA256: p.Knative[0].SHA256}), []byte(coreYAML))
	arts := c.Artifacts(p)
	for _, a := range arts {
		if a.Kind != Manifest {
			write(t, c.Path(a), []byte("archive:"+a.Ref))
		}
	}
	newRunner := func(fail string) *slowImports {
		f := &fakeRunner{present: map[string]bool{}, loadAs: map[string]string{}}
		for _, a := range arts {
			f.loadAs[c.Path(a)] = a.Ref
		}
		return &slowImports{fakeRunner: f, two: make(chan struct{}), fail: fail}
	}

	r := newRunner("")
	l := &Loader{Cache: c, Runner: r, Nodes: &images.Loader{ClusterName: "cloudburrow-x", Runner: r}, Out: io.Discard}
	if err := l.LoadHost(context.Background(), arts); err != nil {
		t.Fatal(err)
	}
	if r.most < 2 {
		t.Errorf("LoadHost loaded %d image at a time, want several", r.most)
	}
	r.most, r.two, r.twoClose = 0, make(chan struct{}), sync.Once{}
	if err := l.LoadNodes(context.Background(), arts); err != nil {
		t.Fatal(err)
	}
	if r.most < 2 || r.most > loadWidth {
		t.Errorf("LoadNodes imported %d images at a time, want 2 to %d", r.most, loadWidth)
	}
	for _, a := range arts {
		if a.Kind == Manifest || a.Optional {
			continue
		}
		if !r.present[a.Ref] {
			t.Errorf("%s was not loaded", a.Ref)
		}
	}

	var node Artifact
	for _, a := range arts {
		if a.Kind == NodeImage && !a.Optional {
			node = a
			break
		}
	}
	r = newRunner(node.Ref)
	l = &Loader{Cache: c, Runner: r, Nodes: &images.Loader{ClusterName: "cloudburrow-x", Runner: r}, Out: io.Discard}
	err := l.LoadNodes(context.Background(), arts)
	if err == nil || !strings.Contains(err.Error(), node.What) || !strings.Contains(err.Error(), "failed to import") {
		t.Errorf("LoadNodes with %s's import failing = %v, want that failure, naming it", node.Ref, err)
	}
}
