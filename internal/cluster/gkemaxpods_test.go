package cluster

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// maxPodsRunner is a cluster whose control plane has the range outside
// the cluster's and whose nodes have the ranges of have (name -> range).
type maxPodsRunner struct {
	mu      sync.Mutex
	have    map[string]string
	patches []string // the podCIDR patches, "node patch"
	kubelet string   // the kubelet merge patch written into the node
	removed bool
	deleted bool
}

func (f *maxPodsRunner) Run(_ context.Context, name string, args ...string) (string, error) {
	cmd := name + " " + strings.Join(args, " ")
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case strings.HasPrefix(cmd, "docker ps"):
		return "", nil
	case strings.Contains(cmd, "systemctl is-system-running"):
		return "running\n", nil
	case strings.Contains(cmd, "kubeadm token create"):
		return "abcdef.0123456789abcdef\n", nil
	case strings.HasPrefix(cmd, "docker inspect"):
		return "172.18.0.9\n", nil
	case strings.HasPrefix(cmd, "docker rm"):
		f.removed = true
		return "", nil
	case strings.HasPrefix(cmd, "docker exec") && strings.Contains(cmd, "kubeletconfiguration+merge.json"):
		f.kubelet = args[len(args)-1]
		return "", nil
	case strings.HasPrefix(cmd, "kubectl") && strings.Contains(cmd, " delete node "):
		f.deleted = true
		return "", nil
	case strings.HasPrefix(cmd, "kubectl") && strings.Contains(cmd, " patch node "):
		f.patches = append(f.patches, args[4]+" "+args[len(args)-1])
		return "", nil
	case strings.HasPrefix(cmd, "kubectl") && strings.Contains(cmd, " get nodes ") && strings.Contains(cmd, "|"):
		var b strings.Builder
		for n, r := range f.have {
			b.WriteString(n + "|" + r + "\n")
		}
		// The joining node, registered with no range yet.
		b.WriteString(poolNodeName(OwnerPrefix+"-gke-m", "small", 2) + "|\n")
		return b.String(), nil
	case strings.HasPrefix(cmd, "kubectl") && strings.Contains(cmd, " get nodes "):
		// routePodRanges' listing: the joined node with its range.
		k := OwnerPrefix + "-gke-m"
		return k + "-control-plane 10.111.255.0/24 172.18.0.2\n" + poolNodeName(k, "small", 2) + " 10.61.0.16/28 172.18.0.9\n", nil
	case strings.HasPrefix(cmd, "kubectl") && strings.Contains(cmd, " get node "):
		return "True", nil
	}
	return "", nil
}

// TestNodePodRangesOfThePoolsSize2575: an IPv4 cluster made since #2575
// has the node IPAM off; a pool's node takes the first free range of its
// pool's size (a /28 for 8 pods), its kubelet the pool's maxPods; with no
// free range left the node is not made, with GKE's exhausted IP space.
func TestNodePodRangesOfThePoolsSize2575(t *testing.T) {
	k := OwnerPrefix + "-gke-m"
	r := &maxPodsRunner{have: map[string]string{k + "-control-plane": "10.111.255.0/24", poolNodeName(k, "small", 1): "10.61.0.0/28"}}
	g := &GKE{Dir: t.TempDir(), Runner: r}
	path, err := WriteConfigOptions(filepath.Join(g.Dir, k), ConfigOptions{PodSubnet: "10.61.0.0/27", NodePodRanges: true})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	if !strings.Contains(string(b), nodePodRangesArg) || !strings.Contains(string(b), `podSubnet: "10.61.0.0/27"`) {
		t.Fatalf("config:\n%s", b)
	}
	if !g.AssignsPodRanges(k) {
		t.Fatal("the cluster's nodes do not take their ranges from CloudBurrow")
	}
	if err := g.ConfigurePodsPerNode(context.Background(), k, "small", 8, 28); err != nil {
		t.Fatal(err)
	}
	node := poolNodeName(k, "small", 2)
	if err := g.join(context.Background(), k, "kindest/node:v0", "small", node); err != nil {
		t.Fatalf("join: %v", err)
	}
	if len(r.patches) != 1 || r.patches[0] != node+` {"spec":{"podCIDR":"10.61.0.16/28","podCIDRs":["10.61.0.16/28"]}}` {
		t.Errorf("patches %q", r.patches)
	}
	if !strings.Contains(r.kubelet, `"maxPods":8`) {
		t.Errorf("the kubelet's settings %q", r.kubelet)
	}

	// The /27 full: the node goes, with GKE's message.
	r.patches = nil
	r.have[poolNodeName(k, "small", 3)] = "10.61.0.16/28"
	err = g.join(context.Background(), k, "kindest/node:v0", "small", node)
	if err == nil || !strings.Contains(err.Error(), "Instance "+node+" creation failed: IP space of 10.61.0.0/27 is exhausted") {
		t.Fatalf("join into a full range: %v", err)
	}
	if !r.removed || !r.deleted || len(r.patches) != 0 {
		t.Errorf("the node without a range: container removed %v, Node deleted %v, patches %q", r.removed, r.deleted, r.patches)
	}
}

// TestFreeIPv4PodRangeOf2575: ranges of any size are aligned blocks of the
// cluster's range, skipping any a used range overlaps.
func TestFreeIPv4PodRangeOf2575(t *testing.T) {
	for _, c := range []struct {
		cluster string
		used    []string
		bits    int
		want    string
	}{
		{"10.0.0.0/24", nil, 28, "10.0.0.0/28"},
		{"10.0.0.0/24", []string{"10.0.0.0/28"}, 26, "10.0.0.64/26"},
		{"10.0.0.0/24", []string{"10.0.0.64/26"}, 28, "10.0.0.0/28"},
		{"10.0.0.0/21", []string{"10.0.0.0/24"}, 23, "10.0.2.0/23"},
		{"10.0.0.0/14", []string{"10.0.0.0/24", "2600::/112"}, 24, "10.0.1.0/24"},
	} {
		if got, err := freeIPv4PodRangeOf(c.cluster, c.used, c.bits); err != nil || got != c.want {
			t.Errorf("a /%d of %s, %v used: %q %v, want %s", c.bits, c.cluster, c.used, got, err, c.want)
		}
	}
	for _, c := range []struct {
		cluster string
		used    []string
		bits    int
	}{{"10.0.0.0/26", nil, 24}, {"10.0.0.0/28", []string{"10.0.0.0/28"}, 28}} {
		if _, err := freeIPv4PodRangeOf(c.cluster, c.used, c.bits); err == nil || !strings.Contains(err.Error(), "IP space of "+c.cluster+" is exhausted") {
			t.Errorf("a /%d of %s: %v, want exhausted", c.bits, c.cluster, err)
		}
	}
}
