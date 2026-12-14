package sparkproc

import (
	"context"
	"slices"
	"strings"
	"testing"
)

// TestPrefetchBuildCacheNames2913: the Ranger Admin image's base and its
// cache mounts' ids, which name the build cache prefetch's builds make,
// are read from its Dockerfile: the pinned Maven image (not the
// Dockerfile's own stages) and only cloudburrow-* mounts.
func TestPrefetchBuildCacheNames2913(t *testing.T) {
	bases := dockerfileBases(rangerDockerfile())
	if len(bases) != 1 || !strings.HasPrefix(bases[0], "maven:3.9.") || !strings.Contains(bases[0], "@sha256:") {
		t.Errorf("the Ranger Dockerfile's bases = %v, want its one pinned Maven image", bases)
	}
	mounts := BuildCacheMounts()
	if len(mounts) == 0 || !slices.Contains(mounts, "cloudburrow-ranger-apt-lists") {
		t.Errorf("BuildCacheMounts = %v", mounts)
	}
	for _, m := range mounts {
		if !strings.HasPrefix(m, "cloudburrow-") {
			t.Errorf("cache mount id %q is not CloudBurrow's own", m)
		}
	}
	conn := func(context.Context) (string, error) { return "", nil }
	d := &Docker{Runtimes: map[string]Runtime{"1.2": {Image: "docker.io/apache/spark@sha256:r", Kernel: &KernelRuntime{}}},
		Clusters: map[string]Runtime{"2.2": {Image: "docker.io/apache/spark@sha256:c", RImage: "docker.io/apache/spark@sha256:cr", Connector: conn}}}
	got := d.BuildBases()
	for _, want := range []string{"docker.io/apache/spark@sha256:r", "docker.io/apache/spark@sha256:cr", bases[0]} {
		if !slices.Contains(got, want) {
			t.Errorf("BuildBases = %v, missing %s", got, want)
		}
	}
	if slices.Contains(got, "docker.io/apache/spark@sha256:c") {
		t.Errorf("BuildBases = %v names the cluster's image without R, which its builds do not start from", got)
	}
}
