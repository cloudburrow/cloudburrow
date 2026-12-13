package main

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/prefetch"
)

// imageArchive is a `docker save`-shaped archive of one image of
// linux/<arch>, named ref.
func imageArchive(t *testing.T, ref, arch string) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range [][2]string{
		{"blobs/sha256/layer", "layer bytes"},
		{"blobs/sha256/cfg", `{"architecture":"` + arch + `","os":"linux","rootfs":{"type":"layers"}}`},
		{"index.json", `{"schemaVersion":2,"manifests":[{"digest":"sha256:idx","annotations":{"io.containerd.image.name":"` + prefetch.CanonicalName(ref) + `"}}]}`},
		{"manifest.json", `[{"Config":"blobs/sha256/cfg","RepoTags":null,"Layers":["blobs/sha256/layer"]}]`},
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

// olderCache writes, where a cache before #2641 kept them (images/, by
// reference alone), an archive of linux/<arch> for each image of cfg's
// plan. It returns the plan's artifacts.
func olderCache(t *testing.T, cfg config.Config, arch func(prefetch.Artifact) string) []prefetch.Artifact {
	t.Helper()
	legacy := prefetch.Cache{Dir: prefetch.CacheDir(cfg.StateDir)}
	arts := legacy.Artifacts(offlinePlan(context.Background(), cfg, prefetch.ExecRunner{}))
	for _, a := range arts {
		if a.Kind == prefetch.Manifest {
			continue
		}
		p := legacy.Path(a)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, imageArchive(t, a.Ref, arch(a)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return arts
}

// A cache prefetched where Docker was amd64, used where it is arm64
// (fakeTools's), is not used (#2641): `up --offline` refuses, naming the
// image and the architecture it was prefetched for, and `up` loads none of
// its images into this Docker, where they would not run. Before, the cache
// was keyed by reference alone and handed arm64 Docker the amd64 kind node
// image.
func TestUpRefusesACachePrefetchedForAnotherArch2641(t *testing.T) {
	log := fakeTools(t)
	cfg, err := config.Load(config.Options{Args: []string{"--state-dir", t.TempDir(), "--name", "otherarch",
		"--services", "memorystore"}, Output: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	arts := olderCache(t, cfg, func(prefetch.Artifact) string { return "amd64" })
	ctx := context.Background()
	var out bytes.Buffer
	_, err = newOfflineCache(ctx, cfg, true, prefetch.ExecRunner{}, &out)
	if !errors.Is(err, prefetch.ErrMissing) {
		t.Fatalf("up --offline with an amd64 cache on arm64 Docker = %v, want ErrMissing", err)
	}
	for _, want := range []string{"kind node image", arts[0].Ref, "linux-amd64 only, not for linux/arm64", "another architecture"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not say %q: %v", want, err)
		}
	}
	if !strings.Contains(out.String(), "is for linux/amd64, not this Docker's linux/arm64") {
		t.Errorf("up did not say the cache's images are for another architecture:\n%s", out.String())
	}

	oc, err := newOfflineCache(ctx, cfg, false, prefetch.ExecRunner{}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	oc.use(components0(cfg), cfg)
	if err := (offlineHostComponent{oc}).Start(ctx); err != nil {
		t.Fatal(err)
	}
	if got := calls(t, log); strings.Contains(got, "docker load") {
		t.Errorf("up loaded an amd64 image into arm64 Docker:\n%s", got)
	}
}

// `cloudburrow prefetch` stores again, for the Docker's architecture, an
// image an older cache holds for another (#2641): the arm64 Docker's kind
// node image is saved beside the amd64 one, which is kept, while an image
// already cached for arm64 is not stored again.
func TestPrefetchStoresAgainAnImageCachedForAnotherArch2641(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "calls.log")
	arm := filepath.Join(dir, "arm64.tar")
	if err := os.WriteFile(arm, imageArchive(t, config.DefaultNodeImage, "arm64"), 0o644); err != nil {
		t.Fatal(err)
	}
	docker := `#!/bin/sh
echo "docker $*" >> "` + log + `"
case "$*" in
  "version --format"*) echo arm64 ;;
  "image inspect "*) exit 1 ;;
  "pull --quiet "*) ;;
  "save "*) cat "` + arm + `" ;;
  *) echo "unexpected: docker $*" >&2; exit 97 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(docker), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	state := t.TempDir()
	args := []string{"--name", "pfarch", "--state-dir", state, "--services", "secretmanager"}
	cfg, err := config.Load(config.Options{Args: args, Output: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	// The kind node image prefetched where Docker was amd64; the rest (the
	// console terminal's image) where it was arm64.
	arts := olderCache(t, cfg, func(a prefetch.Artifact) string {
		if a.Kind == prefetch.HostImage {
			return "amd64"
		}
		return "arm64"
	})
	if arts[0].Ref != config.DefaultNodeImage || len(arts) < 2 {
		t.Fatalf("artifacts %+v, want the kind node image first and more", arts)
	}
	var out bytes.Buffer
	if err := runPrefetch(context.Background(), args, &out, &out); err != nil {
		t.Fatalf("prefetch: %v\n%s", err, out.String())
	}
	b, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	got := string(b)
	if !strings.Contains(got, "docker save "+config.DefaultNodeImage) {
		t.Fatalf("prefetch did not store the kind node image for arm64 Docker:\n%s\n%s", got, out.String())
	}
	if n := strings.Count(got, "docker save "); n != 1 {
		t.Errorf("%d images saved, want the kind node image's alone:\n%s", n, got)
	}
	// Each image where the cache keeps it for its architecture
	// (images/linux-<arch>/), of that architecture: the amd64 kind node
	// image kept, the arm64 one beside it.
	legacy := prefetch.Cache{Dir: prefetch.CacheDir(state)}
	for _, arch := range []string{"arm64", "amd64"} {
		for _, a := range arts {
			if arch == "amd64" && a.Kind != prefetch.HostImage {
				continue
			}
			p := filepath.Join(prefetch.CacheDir(state), "images", "linux-"+arch, filepath.Base(legacy.Path(a)))
			if got := archiveArch(t, p); got != arch {
				t.Errorf("%s for %s: %s holds %q", a.Ref, arch, p, got)
			}
		}
	}
}

// archiveArch is the architecture an image archive's config names, or
// what is wrong with it.
func archiveArch(t *testing.T, path string) string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		return err.Error()
	}
	defer f.Close()
	tr := tar.NewReader(f)
	for {
		h, err := tr.Next()
		if err != nil {
			return "no config: " + err.Error()
		}
		if h.Name == "blobs/sha256/cfg" {
			var cfg struct{ Architecture string }
			if err := json.NewDecoder(tr).Decode(&cfg); err != nil {
				return err.Error()
			}
			return cfg.Architecture
		}
	}
}
