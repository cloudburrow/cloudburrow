package prefetch

import (
	"archive/tar"
	"bytes"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

// writeLayoutTar writes img as an OCI image layout archive named ref, as
// `ctr images export` writes one, into dir.
func writeLayoutTar(t *testing.T, dir, file, ref string, idx v1.ImageIndex) {
	t.Helper()
	tmp := t.TempDir()
	p, err := layout.Write(tmp, empty.Index)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.AppendIndex(idx, layout.WithAnnotations(map[string]string{annotationName: ref})); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := filepath.WalkDir(tmp, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(tmp, path)
		if err := tw.WriteHeader(&tar.Header{Name: filepath.ToSlash(rel), Mode: 0o644, Size: int64(len(b)), Typeflag: tar.TypeReg}); err != nil {
			return err
		}
		_, err = tw.Write(b)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, file), buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

func randomIndex(t *testing.T) (v1.ImageIndex, v1.Image) {
	t.Helper()
	img, err := random.Image(2048, 2)
	if err != nil {
		t.Fatal(err)
	}
	idx := mutate.AppendManifests(empty.Index, mutate.IndexAddendum{Add: img,
		Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: "arm64"}}})
	return idx, img
}

// TestMirrorServesTheOfflineCache2754: a kind node's containerd, sent to
// the mirror by its hosts.toml, pulls an image `cloudburrow prefetch`
// stored by tag and by digest, every layer included, from the cache's
// platform directory; an image the cache lacks is a 404 naming it
// UNPREFETCHED, logged once when the mirror is the pull's only host.
func TestMirrorServesTheOfflineCache2754(t *testing.T) {
	cache := Cache{Dir: t.TempDir(), Arch: "arm64"}
	idx, img := randomIndex(t)
	writeLayoutTar(t, cache.imagesDir(), "postgres_15.tar", "docker.io/library/postgres:15", idx)
	var log strings.Builder
	m := &Mirror{Cache: cache, LocalOnly: true, Out: &log}
	srv := httptest.NewServer(m)
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")

	idxDigest, _ := idx.Digest()
	for _, ref := range []string{host + "/library/postgres:15", host + "/library/postgres@" + idxDigest.String()} {
		r, err := name.ParseReference(ref, name.Insecure)
		if err != nil {
			t.Fatal(err)
		}
		got, err := remote.Index(r)
		if err != nil {
			t.Fatalf("pull %s: %v", ref, err)
		}
		if d, _ := got.Digest(); d != idxDigest {
			t.Fatalf("pull %s: digest %s, want %s", ref, d, idxDigest)
		}
		im, err := got.IndexManifest()
		if err != nil || len(im.Manifests) != 1 {
			t.Fatalf("pull %s: index %v %v", ref, im, err)
		}
		pi, err := got.Image(im.Manifests[0].Digest)
		if err != nil {
			t.Fatal(err)
		}
		layers, err := pi.Layers()
		if err != nil || len(layers) != 2 {
			t.Fatalf("layers %v %v", layers, err)
		}
		want, _ := img.Layers()
		for i, l := range layers {
			rc, err := l.Compressed()
			if err != nil {
				t.Fatal(err)
			}
			b, err := io.ReadAll(rc)
			rc.Close()
			if err != nil {
				t.Fatalf("layer %d: %v", i, err)
			}
			wc, _ := want[i].Compressed()
			wb, _ := io.ReadAll(wc)
			if !bytes.Equal(b, wb) {
				t.Fatalf("layer %d differs", i)
			}
		}
	}

	// As containerd asks a mirror: the registry in ns.
	resp, err := http.Head(srv.URL + "/v2/library/postgres/manifests/15?ns=docker.io")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("Docker-Content-Digest") != idxDigest.String() ||
		resp.Header.Get("Content-Type") != "application/vnd.oci.image.index.v1+json" {
		t.Fatalf("HEAD: %d %v", resp.StatusCode, resp.Header)
	}

	for i := 0; i < 2; i++ {
		resp, err = http.Get(srv.URL + "/v2/library/redis/manifests/7?ns=docker.io")
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 404 || !strings.Contains(string(body), "UNPREFETCHED: docker.io/library/redis:7 is not in the offline cache") {
			t.Fatalf("miss: %d %s", resp.StatusCode, body)
		}
	}
	if n := strings.Count(log.String(), "UNPREFETCHED docker.io/library/redis:7"); n != 1 {
		t.Fatalf("logged %d times, want once:\n%s", n, log.String())
	}

	// The registry is named: ghcr.io's image is not Docker Hub's.
	resp, err = http.Get(srv.URL + "/v2/library/postgres/manifests/15?ns=ghcr.io")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Fatalf("ghcr.io/library/postgres:15: %d, want 404", resp.StatusCode)
	}
}

// TestMirrorFindsArchivesAddedLater2754: an on-demand group prefetched
// while the instance runs is served on the first miss after it.
func TestMirrorFindsArchivesAddedLater2754(t *testing.T) {
	cache := Cache{Dir: t.TempDir(), Arch: "amd64"}
	m := &Mirror{Cache: cache}
	if held := m.Held(); len(held) != 0 {
		t.Fatalf("held %v", held)
	}
	idx, _ := randomIndex(t)
	writeLayoutTar(t, cache.imagesDir(), "k.tar", "registry.k8s.io/kube-proxy:v1.36.4@sha256:b33fcdd8319290736e566f5fc2225ca07d3c2dfc025fb006342791aa31be4603", idx)
	m.scanned = m.scanned.Add(-rescanEvery)
	srv := httptest.NewServer(m)
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/v2/kube-proxy/manifests/v1.36.4?ns=registry.k8s.io")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("after the archive was added: %d", resp.StatusCode)
	}
	// Another platform's directory answers no tag (#2641, #2696).
	other := Cache{Dir: cache.Dir, Arch: "arm64"}
	if held := (&Mirror{Cache: other}).Held(); len(held) != 0 {
		t.Fatalf("arm64 mirror holds amd64's %v", held)
	}
}

func TestMirrorHostsTOML2754(t *testing.T) {
	local := MirrorHostsTOML("172.18.0.1:20111", true)
	if !strings.HasPrefix(local, "server = \"http://172.18.0.1:20111\"\n") || !strings.Contains(local, "[host.\"http://172.18.0.1:20111\"]") {
		t.Fatalf("local only:\n%s", local)
	}
	first := MirrorHostsTOML("172.18.0.1:20111", false)
	if strings.Contains(first, "server") || !strings.Contains(first, "capabilities = [\"pull\", \"resolve\"]") {
		t.Fatalf("mirror first:\n%s", first)
	}
}
