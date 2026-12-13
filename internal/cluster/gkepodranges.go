package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Additional pod ranges and shared pod ranges (#2665,
// internal/service/gke/podranges2665.go). A node pool with a range of its
// own (discontiguous multi-Pod CIDR) gives each of its nodes, as it
// registers, the first free range of its pool's size of that range
// (assignNodePodRanges' within), not of the cluster's. The pods keep their
// addresses between all the cluster's ranges, as "The effective set of
// non-masquerade CIDRs must include all Pod IPv4 address ranges used by
// your cluster (and its node pools)" (kubernetes-engine/docs/how-to/
// multi-pod-cidr, read 2026-12-13): kindnet's no-masquerade ranges
// (its POD_SUBNET) are every range, and kube-proxy tells a pod's traffic by
// its node's range (detectLocalMode NodeCIDR) rather than the cluster's
// first range, so a Service reached from a pod of another range keeps the
// pod's address and NetworkPolicy sees it.
//
// A user-managed range shared by clusters ("each Pod still gets a unique
// IP address", concepts/alias-ips) has one allocator: a node of any of
// them takes a range no node of the others has (sharedPodCIDRs, under
// assignMu, which every cluster's nodes share).

// podRangesFile keeps the cluster's pod ranges beside kind's configuration.
const podRangesFile = "pod-ranges"

// ConfigurePoolPodRange is the range pool's nodes take their ranges of
// from now on ("" for the cluster's).
func (g *GKE) ConfigurePoolPodRange(_ context.Context, kind, pool, cidr string) error {
	if !strings.HasPrefix(kind, OwnerPrefix) {
		return fmt.Errorf("%w: %q", ErrNotOwned, kind)
	}
	if cidr != "" {
		if p, err := netip.ParsePrefix(cidr); err != nil || !p.Addr().Is4() {
			return fmt.Errorf("pool %s: pod range %q is no IPv4 range", pool, cidr)
		}
	}
	zoneMu.Lock()
	defer zoneMu.Unlock()
	pz := g.readZones(kind, pool)
	pz.PodRange = cidr
	return g.writeZones(kind, pool, pz)
}

// poolPodRange is pool's own pod range, "" for the cluster's.
func (g *GKE) poolPodRange(kind, pool string) string {
	zoneMu.Lock()
	defer zoneMu.Unlock()
	return g.readZones(kind, pool).PodRange
}

// SetClusterPodRanges makes every pod range of kind's cluster one its
// pods keep their addresses between: kindnet's no-masquerade ranges and
// kube-proxy's local traffic by node range. A cluster of one range keeps
// kind's own settings.
func (g *GKE) SetClusterPodRanges(ctx context.Context, kind string, ranges []string) error {
	if !strings.HasPrefix(kind, OwnerPrefix) {
		return fmt.Errorf("%w: %q", ErrNotOwned, kind)
	}
	for _, r := range ranges {
		if p, err := netip.ParsePrefix(r); err != nil || !p.Addr().Is4() {
			return fmt.Errorf("pod range %q is no IPv4 range", r)
		}
	}
	if err := os.WriteFile(filepath.Join(g.Dir, kind, podRangesFile), []byte(strings.Join(ranges, "\n")+"\n"), 0o600); err != nil {
		return fmt.Errorf("record the cluster's pod ranges: %w", err)
	}
	if len(ranges) < 2 {
		return nil
	}
	r := g.runner()
	kc := g.kubeconfig(kind)
	cur, err := r.Run(ctx, "kubectl", "--kubeconfig", kc, "-n", "kube-system", "get", "daemonset", "kindnet", "-o",
		`jsonpath={.spec.template.spec.containers[0].env[?(@.name=="POD_SUBNET")].value}`)
	if err != nil {
		return fmt.Errorf("read kindnet's pod ranges: %w", err)
	}
	if want := kindnetPodSubnets(strings.TrimSpace(cur), ranges); want != strings.TrimSpace(cur) {
		if _, err := r.Run(ctx, "kubectl", "--kubeconfig", kc, "-n", "kube-system", "set", "env", "daemonset/kindnet", "POD_SUBNET="+want); err != nil {
			return fmt.Errorf("set kindnet's pod ranges: %w", err)
		}
		if _, err := r.Run(ctx, "kubectl", "--kubeconfig", kc, "-n", "kube-system", "rollout", "status", "daemonset", "kindnet", "--timeout=180s"); err != nil {
			return fmt.Errorf("kindnet did not roll out: %w", err)
		}
		if err := g.orderKindnetMasq(ctx, kind, want); err != nil {
			return err
		}
	}
	conf, err := r.Run(ctx, "kubectl", "--kubeconfig", kc, "-n", "kube-system", "get", "configmap", "kube-proxy", "-o", `jsonpath={.data.config\.conf}`)
	if err != nil {
		return fmt.Errorf("read kube-proxy's configuration: %w", err)
	}
	next, changed := nodeCIDRLocal(conf)
	if !changed {
		return nil
	}
	data, _ := json.Marshal(map[string]any{"data": map[string]string{"config.conf": next}})
	if _, err := r.Run(ctx, "kubectl", "--kubeconfig", kc, "-n", "kube-system", "patch", "configmap", "kube-proxy", "--type", "merge", "-p", string(data)); err != nil {
		return fmt.Errorf("set kube-proxy's local traffic by node range: %w", err)
	}
	if _, err := r.Run(ctx, "kubectl", "--kubeconfig", kc, "-n", "kube-system", "rollout", "restart", "daemonset", "kube-proxy"); err != nil {
		return fmt.Errorf("restart kube-proxy: %w", err)
	}
	if _, err := r.Run(ctx, "kubectl", "--kubeconfig", kc, "-n", "kube-system", "rollout", "status", "daemonset", "kube-proxy", "--timeout=180s"); err != nil {
		return fmt.Errorf("kube-proxy did not roll out: %w", err)
	}
	return nil
}

// kindnetMasqChain is kindnet's masquerade chain (kind's ip-masq-agent):
// a RETURN for each of POD_SUBNET's ranges, then MASQUERADE.
const kindnetMasqChain = "KIND-MASQ-AGENT"

// orderKindnetMasq rewrites kindnet's masquerade chain on each node of
// kind's cluster in kindnet's own order for podSubnet (a POD_SUBNET).
// kindnet only appends the rules it misses, so on a node that ran it
// before a range was added, the new range's RETURN lands after the
// chain's MASQUERADE and a pod's traffic to that range leaves from the
// node's address (found by TestGKEAdditionalPodRanges2665 on a live
// cluster, 2026-12-13). The chain is replaced at once (iptables-restore
// --noflush flushes only the chains it declares), with kindnet's rule
// specs and comments, so kindnet's next sync finds every rule and adds
// none.
func (g *GKE) orderKindnetMasq(ctx context.Context, kind, podSubnet string) error {
	r := g.runner()
	out, err := r.Run(ctx, "kubectl", "--kubeconfig", g.kubeconfig(kind), "get", "nodes", "-o", "jsonpath={.items[*].metadata.name}")
	if err != nil {
		return fmt.Errorf("list the cluster's nodes: %w", err)
	}
	rules := kindnetMasqRules(podSubnet)
	for _, node := range strings.Fields(out) {
		if !strings.HasPrefix(node, kind+"-") {
			continue
		}
		if _, err := r.Run(ctx, "docker", "exec", node, "sh", "-c", `printf '%s' "$1" | iptables-restore --noflush`, "sh", rules); err != nil {
			return fmt.Errorf("order kindnet's masquerade on %s: %w", node, err)
		}
	}
	return nil
}

// kindnetMasqRules is kindnet's IPv4 masquerade chain for podSubnet, as
// iptables-restore input.
func kindnetMasqRules(podSubnet string) string {
	var b strings.Builder
	b.WriteString("*nat\n:" + kindnetMasqChain + " - [0:0]\n")
	for _, r := range strings.Split(podSubnet, ",") {
		if r = strings.TrimSpace(r); r != "" && !strings.Contains(r, ":") {
			fmt.Fprintf(&b, "-A %s -d %s -m comment --comment \"kind-masq-agent: local traffic is not subject to MASQUERADE\" -j RETURN\n", kindnetMasqChain, r)
		}
	}
	fmt.Fprintf(&b, "-A %s -m comment --comment \"kind-masq-agent: outbound traffic is subject to MASQUERADE (must be last in chain)\" -j MASQUERADE\nCOMMIT\n", kindnetMasqChain)
	return b.String()
}

// kindnetPodSubnets is kindnet's POD_SUBNET cur with every IPv4 range of
// ranges: cur's IPv6 range (a dual-stack cluster's) is kept, last.
func kindnetPodSubnets(cur string, ranges []string) string {
	seen := map[string]bool{}
	var v4, v6 []string
	for _, r := range append(strings.Split(cur, ","), ranges...) {
		r = strings.TrimSpace(r)
		if r == "" || seen[r] {
			continue
		}
		seen[r] = true
		if strings.Contains(r, ":") {
			v6 = append(v6, r)
		} else {
			v4 = append(v4, r)
		}
	}
	return strings.Join(append(v4, v6...), ",")
}

var detectLocalRE = regexp.MustCompile(`(?m)^detectLocalMode:.*$`)

// nodeCIDRLocal is kube-proxy's configuration conf with detectLocalMode
// NodeCIDR, and whether that changed it.
func nodeCIDRLocal(conf string) (string, bool) {
	const want = "detectLocalMode: NodeCIDR"
	if detectLocalRE.MatchString(conf) {
		next := detectLocalRE.ReplaceAllString(conf, want)
		return next, next != conf
	}
	if strings.TrimSpace(conf) == "" {
		return conf, false
	}
	return strings.TrimRight(conf, "\n") + "\n" + want + "\n", true
}

// sharedPodCIDRs are the pod ranges of the nodes of the other clusters
// whose pod range overlaps rng (a user-managed range shared with them).
func (g *GKE) sharedPodCIDRs(ctx context.Context, kind, rng string) []string {
	p, err := netip.ParsePrefix(rng)
	if err != nil {
		return nil
	}
	ents, err := os.ReadDir(g.Dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range ents {
		o := e.Name()
		if !e.IsDir() || o == kind || !strings.HasPrefix(o, OwnerPrefix) {
			continue
		}
		v4, _, ok := g.assignsPodRanges(o)
		q, err := netip.ParsePrefix(v4)
		if !ok || err != nil || !q.Overlaps(p) {
			continue
		}
		got, err := g.runner().Run(ctx, "kubectl", "--kubeconfig", g.kubeconfig(o), "get", "nodes", "-o", `jsonpath={.items[*].spec.podCIDRs[*]}`)
		if err != nil {
			continue
		}
		out = append(out, strings.Fields(got)...)
	}
	return out
}
