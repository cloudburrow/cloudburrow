package cluster

import (
	"context"
	"errors"
	"testing"
)

// kind's own subnet for its network "kind" (docker network inspect kind on
// a network kind v0.33.0 made).
func TestKindULASubnet(t *testing.T) {
	if got := kindULASubnet("kind", 0); got != "fc00:f853:ccd:e793::/64" {
		t.Fatalf("kindULASubnet(kind, 0) = %s", got)
	}
}

func newKindNetworkCluster(t *testing.T, r *fakeRunner) *Cluster {
	t.Helper()
	t.Setenv("KIND_EXPERIMENTAL_DOCKER_NETWORK", "")
	c, err := New(Options{Name: OwnerPrefix + "n", NodeImage: "kindest/node:v1", Kubeconfig: t.TempDir() + "/kc", Runner: r,
		LookPath: func(string) (string, error) { return "/usr/bin/docker", nil }})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// A missing network is made with the jumbo MTU and kind's IPv6 subnet;
// without IPv6 when Docker's is off; one that exists is kept (#2423).
func TestEnsureKindNetwork(t *testing.T) {
	const create = "docker network create -d=bridge -o com.docker.network.bridge.enable_ip_masquerade=true -o com.docker.network.driver.mtu=65535"

	r := newRunner().script("docker network inspect", "", errors.New("no such network"))
	newKindNetworkCluster(t, r).ensureKindNetwork(context.Background())
	if !r.ran(create+" --ipv6 --subnet fc00:f853:ccd:e793::/64 kind") || r.callsContaining("network create") != 1 {
		t.Fatalf("calls: %q", r.calls)
	}

	r = newRunner().script("docker network inspect", "", errors.New("no such network")).
		script(create+" --ipv6", "", errors.New("Error response from daemon: Cannot read IPv6 setup for bridge"))
	newKindNetworkCluster(t, r).ensureKindNetwork(context.Background())
	if r.callsContaining("network create") != 2 || r.calls[len(r.calls)-1] != create+" kind" {
		t.Fatalf("calls: %q", r.calls)
	}

	r = newRunner().script("docker network inspect", "kind", nil)
	newKindNetworkCluster(t, r).ensureKindNetwork(context.Background())
	if r.ran("network create") {
		t.Fatalf("an existing network was made again: %q", r.calls)
	}
}
