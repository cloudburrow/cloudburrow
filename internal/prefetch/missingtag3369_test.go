package prefetch

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

// namedArchive is a `docker save`-shaped archive of one os/arch image,
// named ref as prefetch names what it stores.
func namedArchive(t *testing.T, ref, goos, arch string) []byte {
	t.Helper()
	var out bytes.Buffer
	if err := Name(bytes.NewReader(platformArchive(t, goos, arch)), &out, CanonicalName(ref)); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// After an upgrade that moves an image's tag, the cache holds the image's
// repository at the previous release's tag: up --offline names that tag,
// says another CloudBurrow version prefetched it and to prefetch again
// with this release (#3369). An archive whose file name only looks like
// the repository's, but whose image is another's, is not named.
func TestMissingErrorNamesTheRepositoryAtAnotherTag3369(t *testing.T) {
	t.Parallel()
	c := Cache{Dir: t.TempDir(), Arch: "amd64"}
	storage := Artifact{Kind: HostImage, What: "storage server image", Ref: "dev.local/cloudburrow-storage:v1.0.3", Built: true}
	old := Artifact{Kind: HostImage, Ref: "dev.local/cloudburrow-storage:v1.0.2"}
	decoy := Artifact{Kind: HostImage, Ref: "dev.local/cloudburrow-storage/sub:v1.0.2"}
	write(t, c.Path(old), namedArchive(t, old.Ref, "linux", "amd64"))
	write(t, c.Path(decoy), namedArchive(t, decoy.Ref, "linux", "amd64"))

	if c.Has(storage) {
		t.Fatal("the cache has v1.0.3's image, given only v1.0.2's")
	}
	if got := c.OtherTags(storage); len(got) != 1 || got[0] != "dev.local/cloudburrow-storage:v1.0.2" {
		t.Fatalf("OtherTags = %q, want only dev.local/cloudburrow-storage:v1.0.2", got)
	}
	err := c.MissingError(storage)
	if !errors.Is(err, ErrMissing) {
		t.Error("the refusal is not ErrMissing")
	}
	msg := err.Error()
	for _, want := range []string{"storage server image dev.local/cloudburrow-storage:v1.0.3", c.Path(storage),
		"at dev.local/cloudburrow-storage:v1.0.2 instead", "another CloudBurrow version",
		"run `cloudburrow prefetch` again with this release, with the same flags", "Offline and air-gapped use"} {
		if !strings.Contains(msg, want) {
			t.Errorf("refusal %q does not say %q", msg, want)
		}
	}
	if strings.Contains(msg, "sub") {
		t.Errorf("refusal %q names another repository's image", msg)
	}
	if strings.Contains(msg, "another architecture") {
		t.Errorf("refusal %q blames the architecture", msg)
	}

	// A pin by tag and digest: the cache's archive names its image by
	// digest alone, and the refusal gives it the tag its file name keeps.
	node := Artifact{Kind: HostImage, What: "kind node image", Ref: "kindest/node:v1.35.1@sha256:new"}
	prev := Artifact{Kind: HostImage, Ref: "kindest/node:v1.35.0@sha256:old"}
	write(t, c.Path(prev), namedArchive(t, prev.Ref, "linux", "amd64"))
	if got := c.OtherTags(node); len(got) != 1 || got[0] != "docker.io/kindest/node:v1.35.0@sha256:old" {
		t.Fatalf("OtherTags = %q, want only docker.io/kindest/node:v1.35.0@sha256:old", got)
	}
	if msg := c.MissingError(node).Error(); !strings.Contains(msg, "docker.io/kindest/node:v1.35.0@sha256:old") {
		t.Errorf("refusal %q does not name the cached tag", msg)
	}
}

// The same reference cached for another architecture only keeps its own
// message (#2641), and is no other tag.
func TestMissingErrorOtherArchitectureIsNotAnotherTag3369(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	amd, arm := Cache{Dir: dir, Arch: "amd64"}, Cache{Dir: dir, Arch: "arm64"}
	a := Artifact{Kind: HostImage, What: "kind node image", Ref: "kindest/node:v1@sha256:node"}
	write(t, arm.Path(a), namedArchive(t, a.Ref, "linux", "arm64"))
	if got := amd.OtherTags(a); len(got) != 0 {
		t.Errorf("OtherTags = %q, want none", got)
	}
	msg := amd.MissingError(a).Error()
	for _, want := range []string{"linux-arm64 only", "not for linux/amd64", "another architecture", amd.Path(a),
		"against a Docker of this architecture"} {
		if !strings.Contains(msg, want) {
			t.Errorf("refusal %q does not say %q", msg, want)
		}
	}
	if strings.Contains(msg, "another CloudBurrow version") {
		t.Errorf("refusal %q blames another CloudBurrow version", msg)
	}
}

// With nothing cached the refusal says only that the image is missing and
// how to prefetch it.
func TestMissingErrorNothingCached3369(t *testing.T) {
	t.Parallel()
	for _, c := range []Cache{{Dir: t.TempDir(), Arch: "amd64"}, {Dir: t.TempDir()}} {
		a := Artifact{Kind: HostImage, What: "kind node image", Ref: "kindest/node:v1@sha256:node"}
		if got := c.OtherTags(a); len(got) != 0 {
			t.Errorf("OtherTags of an empty cache = %q", got)
		}
		msg := c.MissingError(a).Error()
		for _, want := range []string{"kind node image kindest/node:v1@sha256:node", c.Path(a),
			"Run `cloudburrow prefetch` with the same flags on a machine that can reach the network"} {
			if !strings.Contains(msg, want) {
				t.Errorf("refusal %q does not say %q", msg, want)
			}
		}
		for _, not := range []string{"another CloudBurrow version", "another architecture", " only,"} {
			if strings.Contains(msg, not) {
				t.Errorf("refusal %q says %q of an empty cache", msg, not)
			}
		}
		m := Artifact{Kind: Manifest, What: "Knative YAML", Ref: "https://example.test/serving-core.yaml",
			Name: "serving-core.yaml", SHA256: strings.Repeat("a", 64)}
		if got := c.OtherTags(m); got != nil {
			t.Errorf("OtherTags of a manifest = %q", got)
		}
	}
}
