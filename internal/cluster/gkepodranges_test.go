package cluster

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// peerRunner is maxPodsRunner, with another cluster sharing the range
// (peer, whose nodes have peerRanges) and the kubectl calls recorded.
type peerRunner struct {
	*maxPodsRunner
	peer       string
	peerRanges string
	mu         sync.Mutex
	calls      []string
	kindnet    string
	proxyConf  string
}

func (f *peerRunner) Run(ctx context.Context, name string, args ...string) (string, error) {
	cmd := name + " " + strings.Join(args, " ")
	f.mu.Lock()
	f.calls = append(f.calls, cmd)
	f.mu.Unlock()
	switch {
	case f.peer != "" && strings.Contains(cmd, filepath.Join(f.peer, "kubeconfig")) && strings.Contains(cmd, " get nodes "):
		return f.peerRanges, nil
	case strings.Contains(cmd, "get daemonset kindnet"):
		return f.kindnet, nil
	case strings.Contains(cmd, "get configmap kube-proxy"):
		return f.proxyConf, nil
	case strings.Contains(cmd, "get nodes -o jsonpath={.items[*].metadata.name}"):
		return OwnerPrefix + "-gke-m-control-plane " + OwnerPrefix + "-gke-m-5044-1", nil
	}
	return f.maxPodsRunner.Run(ctx, name, args...)
}

// TestPoolPodRangeAndSharedRange2665: a node of a pool with a range of its
// own takes its range of that range, not the cluster's; a node of a
// cluster sharing its range with another takes a range none of the other
// cluster's nodes has.
func TestPoolPodRangeAndSharedRange2665(t *testing.T) {
	ctx := context.Background()
	k := OwnerPrefix + "-gke-m"
	node := poolNodeName(k, "small", 2)

	// The pool's own range.
	r := &peerRunner{maxPodsRunner: &maxPodsRunner{have: map[string]string{k + "-control-plane": "10.111.255.0/24", poolNodeName(k, "small", 1): "10.61.0.0/28"}}}
	g := &GKE{Dir: t.TempDir(), Runner: r}
	if _, err := WriteConfigOptions(filepath.Join(g.Dir, k), ConfigOptions{PodSubnet: "10.61.0.0/27", NodePodRanges: true}); err != nil {
		t.Fatal(err)
	}
	if err := g.ConfigurePodsPerNode(ctx, k, "small", 8, 28); err != nil {
		t.Fatal(err)
	}
	if err := g.ConfigurePoolPodRange(ctx, k, "small", "10.70.0.0/24"); err != nil {
		t.Fatal(err)
	}
	if err := g.join(ctx, k, "kindest/node:v0", "small", node); err != nil {
		t.Fatalf("join: %v", err)
	}
	if len(r.patches) != 1 || r.patches[0] != node+` {"spec":{"podCIDR":"10.70.0.0/28","podCIDRs":["10.70.0.0/28"]}}` {
		t.Errorf("a node of a pool of its own range: patches %q", r.patches)
	}
	if err := g.ConfigurePoolPodRange(ctx, k, "small", "fe80::/64"); err == nil {
		t.Error("an IPv6 pool range was taken")
	}

	// A range shared with another cluster, whose node has 10.61.0.16/28.
	peer := OwnerPrefix + "-gke-other"
	r2 := &peerRunner{maxPodsRunner: &maxPodsRunner{have: map[string]string{k + "-control-plane": "10.111.255.0/24", poolNodeName(k, "small", 1): "10.61.0.0/28"}},
		peer: peer, peerRanges: "10.61.0.16/28 10.110.255.0/24"}
	g2 := &GKE{Dir: t.TempDir(), Runner: r2}
	for _, kd := range []string{k, peer} {
		if _, err := WriteConfigOptions(filepath.Join(g2.Dir, kd), ConfigOptions{PodSubnet: "10.61.0.0/26", NodePodRanges: true}); err != nil {
			t.Fatal(err)
		}
	}
	if err := g2.ConfigurePodsPerNode(ctx, k, "small", 8, 28); err != nil {
		t.Fatal(err)
	}
	if err := g2.join(ctx, k, "kindest/node:v0", "small", node); err != nil {
		t.Fatalf("join on a shared range: %v", err)
	}
	if len(r2.patches) != 1 || r2.patches[0] != node+` {"spec":{"podCIDR":"10.61.0.32/28","podCIDRs":["10.61.0.32/28"]}}` {
		t.Errorf("a node of a shared range: patches %q", r2.patches)
	}
}

// TestSetClusterPodRanges2665: every range of the cluster becomes
// kindnet's no-masquerade range, and kube-proxy tells local traffic by
// node range; one range changes nothing.
func TestSetClusterPodRanges2665(t *testing.T) {
	ctx := context.Background()
	k := OwnerPrefix + "-gke-m"
	r := &peerRunner{maxPodsRunner: &maxPodsRunner{have: map[string]string{}}, kindnet: "10.61.0.0/20,fd00::/64",
		proxyConf: "apiVersion: kubeproxy.config.k8s.io/v1alpha1\nclusterCIDR: 10.61.0.0/20\ndetectLocalMode: \"\"\nkind: KubeProxyConfiguration\n"}
	g := &GKE{Dir: t.TempDir(), Runner: r}
	if _, err := WriteConfigOptions(filepath.Join(g.Dir, k), ConfigOptions{PodSubnet: "10.61.0.0/20", NodePodRanges: true}); err != nil {
		t.Fatal(err)
	}
	if err := g.SetClusterPodRanges(ctx, k, []string{"10.61.0.0/20"}); err != nil {
		t.Fatal(err)
	}
	if len(r.calls) != 0 {
		t.Errorf("one range ran %q", r.calls)
	}
	if err := g.SetClusterPodRanges(ctx, k, []string{"10.61.0.0/20", "10.70.0.0/22"}); err != nil {
		t.Fatal(err)
	}
	all := strings.Join(r.calls, "\n")
	for _, want := range []string{"set env daemonset/kindnet POD_SUBNET=10.61.0.0/20,10.70.0.0/22,fd00::/64",
		`"config.conf":"apiVersion: kubeproxy.config.k8s.io/v1alpha1\nclusterCIDR: 10.61.0.0/20\ndetectLocalMode: NodeCIDR\nkind: KubeProxyConfiguration\n"`,
		"rollout restart daemonset kube-proxy",
		// kindnet's masquerade chain in order on every node: each range's
		// RETURN before the MASQUERADE.
		"docker exec " + k + "-control-plane sh -c",
		"docker exec " + k + "-5044-1 sh -c"} {
		if !strings.Contains(all, want) {
			t.Errorf("no %q in\n%s", want, all)
		}
	}
	rules := kindnetMasqRules("10.61.0.0/20,10.70.0.0/22,fd00::/64")
	if !strings.HasPrefix(rules, "*nat\n:KIND-MASQ-AGENT - [0:0]\n-A KIND-MASQ-AGENT -d 10.61.0.0/20 ") ||
		strings.Index(rules, "-d 10.70.0.0/22") > strings.Index(rules, "-j MASQUERADE") || strings.Contains(rules, "fd00") ||
		!strings.HasSuffix(rules, "(must be last in chain)\" -j MASQUERADE\nCOMMIT\n") || !strings.Contains(all, rules) {
		t.Errorf("kindnet's masquerade chain:\n%s", rules)
	}
	if s, ch := nodeCIDRLocal("detectLocalMode: NodeCIDR\n"); ch || s != "detectLocalMode: NodeCIDR\n" {
		t.Errorf("NodeCIDR again changed: %q", s)
	}
	if got := kindnetPodSubnets("10.1.0.0/16", []string{"10.1.0.0/16", "10.2.0.0/16"}); got != "10.1.0.0/16,10.2.0.0/16" {
		t.Errorf("kindnet ranges %q", got)
	}
	if err := g.SetClusterPodRanges(ctx, "other", nil); err == nil {
		t.Error("a cluster not CloudBurrow's was changed")
	}
}
