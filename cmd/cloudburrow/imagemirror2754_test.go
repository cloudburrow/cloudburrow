package main

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/prefetch"
)

type psRunner struct{ out string }

func (r psRunner) Run(context.Context, string, ...string) (string, error) { return r.out, nil }

// TestImageMirrorCoversEveryNodeAndRegistry2754: the mirror's hosts.toml
// goes to every node of the instance's cluster and of its Kubernetes
// Engine clusters, and no other instance's; it covers Docker Hub,
// registry.k8s.io, ghcr.io, gcr.io, quay.io and mcr.microsoft.com, and
// Artifact Registry's hosts are the instance's registry's while it serves
// one, the mirror's otherwise.
func TestImageMirrorCoversEveryNodeAndRegistry2754(t *testing.T) {
	ps := "cloudburrow-w1-control-plane cloudburrow-w1\n" +
		"cloudburrow-w1-gke-a1-control-plane cloudburrow-w1-gke-a1\n" +
		"cloudburrow-w1-gke-a1-3f2a-1 cloudburrow-w1-gke-a1\n" +
		"cloudburrow-w10-control-plane cloudburrow-w10\n" +
		"cloudburrow-demo-control-plane cloudburrow-demo\n"
	nodes, err := instanceNodes(context.Background(), psRunner{ps}, "cloudburrow-w1")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"cloudburrow-w1-control-plane", "cloudburrow-w1-gke-a1-control-plane", "cloudburrow-w1-gke-a1-3f2a-1"}
	if !reflect.DeepEqual(nodes, want) {
		t.Fatalf("nodes = %v, want %v", nodes, want)
	}

	hosts := mirrorHosts("172.18.0.1:20500", true, "")
	for _, reg := range []string{"docker.io", "registry.k8s.io", "ghcr.io", "gcr.io", "quay.io", "mcr.microsoft.com", "us-central1-docker.pkg.dev"} {
		if hosts[reg] != prefetch.MirrorHostsTOML("172.18.0.1:20500", true) {
			t.Errorf("%s: %q", reg, hosts[reg])
		}
	}
	hosts = mirrorHosts("172.18.0.1:20500", false, "172.18.0.1:20400")
	if got := hosts["europe-west1-docker.pkg.dev"]; got != registryMirrorHosts("172.18.0.1:20400") {
		t.Errorf("Artifact Registry's host with a registry: %q", got)
	}
	if got := hosts["docker.io"]; strings.Contains(got, "server") {
		t.Errorf("docker.io without local pulls has the mirror as its server: %q", got)
	}
}
