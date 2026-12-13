package main

import (
	"context"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/cluster"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/prefetch"
)

// Every image a kind node may pull, of an instance of every service on
// either architecture with every on-demand group, is from a registry the
// instance's image mirror answers for (#2696, #2754). The importer that
// follows the nodes' containerd logs starts only once `up` is ready, so
// an on-demand node image something `up` itself applies (NVIDIA's device
// plugin, on a GPU host: cluster.SetupGPU) comes from the mirror alone:
// from a registry it does not cover (nvcr.io), the node asks the registry
// itself, which `up --offline` cannot reach, and the GPU setup waits out
// its timeout instead of reading the cache.
func TestEveryNodeImageRegistryIsMirrored2696(t *testing.T) {
	cfg, err := config.Load(config.Options{Args: []string{"--state-dir", t.TempDir(), "--name", "plan-2696",
		"--services", strings.Join(knownServiceNames(), ",")}, Output: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	refs := map[string]bool{}
	for _, arch := range []string{"amd64", "arm64"} {
		plan := offlinePlan(context.Background(), cfg, fixedArchRunner(arch))
		refs[plan.Terminal] = true
		for ref := range plan.Images {
			refs[ref] = true
		}
		for _, ref := range plan.Releases {
			refs[ref] = true
		}
		for _, group := range plan.OnDemand {
			for _, ref := range group {
				refs[ref] = true
			}
		}
	}
	if !refs[cluster.DevicePluginImage] {
		t.Fatalf("the offline plan lacks NVIDIA's device plugin %s (the gpu group)", cluster.DevicePluginImage)
	}
	for ref := range refs {
		if ref == "" || strings.HasPrefix(ref, "localhost") || strings.HasPrefix(ref, "cloudburrow.local/") || !strings.Contains(ref, "@sha256:") {
			continue // built by this CLI and imported, never pulled
		}
		reg, _, _ := strings.Cut(prefetch.CanonicalName(ref), "/")
		if strings.HasSuffix(reg, "-docker.pkg.dev") {
			continue // the instance's Artifact Registry's, or the mirror's (mirrorHosts)
		}
		if !slices.Contains(prefetch.MirroredRegistries, reg) {
			t.Errorf("%s is a node image of the offline plan from %s, which the image mirror does not answer for: "+
				"add it to prefetch.MirroredRegistries", ref, reg)
		}
	}
}

// A GPU node offline: NVIDIA's container toolkit, which the node installs
// from NVIDIA's apt repository the first time, cannot be downloaded, so
// the node's script refuses at once, saying why, rather than wait on apt
// (#2696); with the toolkit installed (a warm start) it goes on.
func TestGPUNodeScriptOffline2696(t *testing.T) {
	online, offline := cluster.GPUNodeScript(false), cluster.GPUNodeScript(true)
	if strings.Contains(online, "up --offline") {
		t.Error("the online script refuses offline")
	}
	i, j := strings.Index(offline, "up --offline"), strings.Index(offline, "apt-get update")
	if i < 0 || j < 0 || i > j {
		t.Fatalf("the offline script does not refuse before apt-get:\n%s", offline)
	}
	if !strings.Contains(offline, "nvidia-smi --query-gpu") {
		t.Error("the offline script no longer reads the GPUs once the toolkit is installed")
	}
}
