package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/prefetch"
	"github.com/cloudburrow/cloudburrow/test/sampleimage"
)

// nodeDocker is fakeDocker with a Docker that holds the pinned kind node
// image or not, and that saves it as `docker save` would.
type nodeDocker struct {
	*fakeDocker
	t       *testing.T
	holds   bool
	pulled  int
	created bool
}

func (d *nodeDocker) Run(ctx context.Context, name string, args ...string) (string, error) {
	c := name + " " + strings.Join(args, " ")
	switch {
	case strings.HasPrefix(c, "docker image inspect") && strings.HasSuffix(c, config.DefaultNodeImage):
		d.record(name, args)
		if !d.holds {
			return "", errors.New("Error: No such image: " + config.DefaultNodeImage)
		}
		return "sha256:" + strings.Repeat("a", 64), nil
	case strings.HasPrefix(c, "docker pull"):
		d.record(name, args)
		d.pulled++
		d.holds = true
		return "", nil
	case strings.HasPrefix(c, "kind create"):
		d.created = true
	}
	return d.fakeDocker.Run(ctx, name, args...)
}

func (d *nodeDocker) RunStdout(ctx context.Context, w io.Writer, name string, args ...string) error {
	if name == "docker" && len(args) > 0 && args[0] == "save" {
		d.record(name, args)
		_, err := w.Write(ociArchive(d.t))
		return err
	}
	return d.fakeDocker.RunStdout(ctx, w, name, args...)
}

// -no-node-pull refuses, naming the pinned node image and where it comes
// from, before any cluster is made when Docker lacks that image: `kind
// create cluster` would pull it from Docker Hub itself, which took main
// run 50421065300's workloads group past its 4 minutes (#3244).
func TestNoNodePullRefusesToLetKindPullTheNodeImage(t *testing.T) {
	d := &nodeDocker{fakeDocker: newFake(), t: t}
	var out bytes.Buffer
	err := run(context.Background(), []string{"-store-only", "-no-node-pull", "-on-demand", "workloads", "-cache", t.TempDir()}, d, &out)
	if err == nil {
		t.Fatal("-no-node-pull started a throwaway cluster though Docker lacks the pinned node image")
	}
	for _, w := range []string{config.DefaultNodeImage, "-no-node-pull", "kind-node-image.sh load"} {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("the refusal does not name %q: %v", w, err)
		}
	}
	if d.created || d.pulled != 0 || strings.Contains(d.joined(), "kind create") {
		t.Errorf("-no-node-pull made a cluster or pulled:\n%s", d.joined())
	}

	// Docker holds it: the node image is the pinned one.
	d.holds = true
	got, err := loadedNodeImage(d, config.DefaultNodeImage)(context.Background())
	if err != nil || got != config.DefaultNodeImage {
		t.Errorf("loadedNodeImage with the image held = %q, %v; want %q", got, err, config.DefaultNodeImage)
	}
	if err := run(context.Background(), []string{"-no-node-pull", "-cache", t.TempDir(), "-cluster", "x"}, d, &out); err == nil {
		t.Error("-no-node-pull without -store-only was accepted")
	}
}

// -list -missing prints only what the cache lacks: the node-images action
// loads the kind node image only for a step that will start a cluster.
func TestListMissingPrintsOnlyWhatTheCacheLacks(t *testing.T) {
	cache := prefetch.Cache{Dir: t.TempDir()}
	have := sampleimage.PipelineTaskImage
	p := cache.Path(Artifact(have))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("archive:"+have), 0o644); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := run(context.Background(), []string{"-on-demand", "workloads", "-list", "-missing", "-cache", cache.Dir}, &fakeDocker{}, &out); err != nil {
		t.Fatal(err)
	}
	lines := strings.Fields(out.String())
	if len(lines) != 1 || lines[0] == have || Registry(lines[0]) == "docker.io" {
		t.Errorf("-list -missing printed %q; want the one image the cache lacks (the NFS server), not %s", lines, have)
	}
	out.Reset()
	if err := run(context.Background(), []string{"-on-demand", "workloads", "-registry", "docker.io", "-list", "-missing", "-cache", cache.Dir}, &fakeDocker{}, &out); err != nil {
		t.Fatal(err)
	}
	if out.Len() != 0 {
		t.Errorf("-registry docker.io -list -missing printed %q with every Docker Hub image cached", out.String())
	}
	if err := run(context.Background(), []string{"-on-demand", "workloads", "-missing", "-cache", cache.Dir}, &fakeDocker{}, &out); err == nil {
		t.Error("-missing without -list was accepted")
	}
}

// -node-image -store-only stores the pinned kind node image as `cloudburrow
// prefetch` stores it (named, at the host image's path), from Docker when
// Docker holds it, and a second run finds it cached and asks Docker for
// nothing.
func TestNodeImageIsStoredOnceAsPrefetchStoresIt(t *testing.T) {
	cache := prefetch.Cache{Dir: t.TempDir()}
	d := &nodeDocker{fakeDocker: newFake(), t: t, holds: true}
	var out bytes.Buffer
	if err := run(context.Background(), []string{"-node-image", "-list"}, d, &out); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(out.String()); got != config.DefaultNodeImage {
		t.Errorf("-node-image -list printed %q, want %q", got, config.DefaultNodeImage)
	}
	if err := run(context.Background(), []string{"-node-image", "-store-only", "-cache", cache.Dir}, d, &out); err != nil {
		t.Fatal(err)
	}
	if d.pulled != 0 {
		t.Errorf("Docker held the node image, and it was pulled %d time(s)", d.pulled)
	}
	a := NodeImageArtifact()
	if !cache.Has(a) {
		t.Fatalf("the node image is not at %s:\n%s", cache.Path(a), out.String())
	}
	b, err := os.ReadFile(cache.Path(a))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(b, []byte(`"io.containerd.image.name":"`+prefetch.CanonicalName(config.DefaultNodeImage)+`"`)) {
		t.Error("the stored archive does not name the pinned node image (prefetch.Name), so docker load would leave it nameless")
	}
	if want := filepath.Join(cache.Dir, "images", "kindest_node_v1.36.4_sha256_"); !strings.HasPrefix(cache.Path(a), want) {
		t.Errorf("the node image is at %s; .github/scripts/kind-node-image.sh expects %s<digest>.tar", cache.Path(a), want)
	}
	n := len(d.calls)
	if err := run(context.Background(), []string{"-node-image", "-store-only", "-cache", cache.Dir}, d, &out); err != nil {
		t.Fatal(err)
	}
	if len(d.calls) != n {
		t.Errorf("a cached node image asked Docker again: %v", d.calls[n:])
	}
	for _, bad := range [][]string{
		{"-node-image", "-on-demand", "workloads", "-store-only", "-cache", cache.Dir},
		{"-node-image", "-cache", cache.Dir, "-cluster", "x"},
	} {
		if err := run(context.Background(), bad, d, &out); err == nil {
			t.Errorf("%v was accepted", bad)
		}
	}
}

// -prune with -registry docker.io keeps the group's other registries'
// archives: the node-images action restores a group's carried copy (its
// registry.k8s.io and ghcr.io images too) before its Docker Hub step
// prunes (#3244).
func TestPruneWithARegistryKeepsTheGroupsOtherImages(t *testing.T) {
	cache := prefetch.Cache{Dir: t.TempDir()}
	all, err := sampleimage.OnDemand("workloads")
	if err != nil {
		t.Fatal(err)
	}
	stale := "docker.io/library/python@sha256:" + strings.Repeat("1", 64)
	for _, ref := range append([]string{stale}, all...) {
		p := cache.Path(Artifact(ref))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("archive:"+ref), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	// Every image is cached, so nothing is pulled and no cluster made.
	if err := run(context.Background(), []string{"-store-only", "-prune", "-no-node-pull", "-on-demand", "workloads", "-registry", "docker.io", "-cache", cache.Dir}, newFake(), &out); err != nil {
		t.Fatal(err)
	}
	for _, ref := range all {
		if !cache.Has(Artifact(ref)) {
			t.Errorf("-prune -registry docker.io removed %s, an image of the group", ref)
		}
	}
	if cache.Has(Artifact(stale)) {
		t.Error("-prune kept an archive no group pins")
	}
}
