package cluster

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestNodeNetsAndPodSubnet (#2365): a Kubernetes Engine cluster's kind
// configuration carries its pod range, and its pool nodes are read with
// their pool, zone, pod range and address (the control plane, of no
// pool, left out).
func TestNodeNetsAndPodSubnet(t *testing.T) {
	dir := t.TempDir()
	path, err := WriteConfigPods(dir, nil, "10.4.0.0/14")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	if !strings.Contains(string(b), "networking:\n  podSubnet: \"10.4.0.0/14\"\nnodes:\n") {
		t.Errorf("kind configuration:\n%s", b)
	}
	plain, _ := WriteConfig(filepath.Join(dir, "x"), nil)
	if b, _ := os.ReadFile(plain); strings.Contains(string(b), "podSubnet") {
		t.Errorf("a configuration without a pod range has one:\n%s", b)
	}
	got := parseNodeNets("k-control-plane|||10.4.0.0/24|172.18.0.2\nk-a-1|default-pool|us-central1-a|10.4.1.0/24|172.18.0.3\n")
	if len(got) != 2 || got[1] != (NodeNet{Name: "k-a-1", Pool: "default-pool", Zone: "us-central1-a", PodCIDR: "10.4.1.0/24", IP: "172.18.0.3"}) ||
		!got[0].ControlPlane() || got[1].ControlPlane() || got[0].IP != "172.18.0.2" {
		t.Errorf("nodes %+v", got)
	}
	if got := parseNodeNets("k-b-1||us-central1-a|10.4.2.0/24|172.18.0.4\n"); len(got) != 0 {
		t.Errorf("a worker without a pool was kept: %+v", got)
	}
}
