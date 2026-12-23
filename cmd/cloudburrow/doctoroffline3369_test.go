package main

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/doctor"
	"github.com/cloudburrow/cloudburrow/internal/prefetch"
)

// After an upgrade that moves the kind node image's tag, doctor's offline
// cache result names the tag the cache holds it at, says another
// CloudBurrow version prefetched it, and says to prefetch again with this
// release (#3369). With nothing of the image cached it says neither.
func TestDoctorOfflineCacheNamesThePreviousReleasesTag3369(t *testing.T) {
	cfg, err := config.Load(config.Options{Args: []string{"--state-dir", t.TempDir(), "--name", "upgraded",
		"--services", "memorystore"}, Output: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	runner := fixedArchRunner("amd64")
	res := offlineCacheResult(context.Background(), cfg, runner, doctor.Report{})
	if strings.Contains(res.Detail, "another CloudBurrow version") || strings.Contains(res.Remedy, "again with this release") {
		t.Errorf("empty cache: %q / %q blames another CloudBurrow version", res.Detail, res.Remedy)
	}

	cache := prefetch.Cache{Dir: prefetch.CacheDir(cfg.StateDir), Arch: "amd64"}
	repo, _, _ := strings.Cut(config.DefaultNodeImage, "@")
	repo = repo[:strings.LastIndex(repo, ":")]
	old := repo + ":v1.0.0-previous@sha256:" + strings.Repeat("0", 64)
	path := cache.Path(prefetch.Artifact{Kind: prefetch.HostImage, Ref: old})
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	var named bytes.Buffer
	if err := prefetch.Name(bytes.NewReader(amd64Archive(t)), &named, prefetch.CanonicalName(old)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, named.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	res = offlineCacheResult(context.Background(), cfg, runner, doctor.Report{})
	for _, want := range []string{"first missing: kind node image " + config.DefaultNodeImage,
		"docker.io/kindest/node:v1.0.0-previous@sha256:", "another CloudBurrow version"} {
		if !strings.Contains(res.Detail, want) {
			t.Errorf("detail %q does not say %q", res.Detail, want)
		}
	}
	if !strings.Contains(res.Remedy, "run `cloudburrow prefetch` again with this release, with the same flags") {
		t.Errorf("remedy %q does not say to prefetch again with this release", res.Remedy)
	}
}

// amd64Archive is a `docker save`-shaped archive of one linux/amd64 image.
func amd64Archive(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range [][2]string{
		{"blobs/sha256/layer", "layer bytes"},
		{"blobs/sha256/cfg", `{"architecture":"amd64","os":"linux","rootfs":{"type":"layers"}}`},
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
