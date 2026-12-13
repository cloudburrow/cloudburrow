package cluster

import (
	"context"
	"fmt"
	"math/big"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Each dual-stack node's pods take a /112 of the node's own /96 (#2485), as
// on GKE: "the node's IPv6 address and all Pod IPv6 addresses originate
// from the node's designated /96 IPv6 address range"
// (kubernetes-engine/docs/concepts/alias-ips, read 2026-12-03).
//
// kind's controller manager hands every node a range of one cluster
// range, at most 16 bits longer than it, so it cannot spread the nodes'
// /112s over their own /96s. A dual-stack cluster made with
// NodeIPv6Range set is therefore made with the controller manager's node
// IPAM off (allocate-node-cidrs false, kindconfig.go) and CloudBurrow
// gives each node its podCIDRs as it registers (an unset podCIDRs may be
// set once): the next free IPv4 /24 of the cluster's IPv4 range, and a
// /112 of the /96 NodeIPv6Range reserves for the node in the subnet
// (Compute Engine's, so no address, VM or other node takes it). The
// control plane, no Compute Engine node of a Standard cluster, takes the
// first /112 of the cluster's own reserved /96; an Autopilot cluster's
// control plane, its one node, a /112 of its own reserved /96 as any
// node (#2495). The cluster's IPv6 pod range (kind's podSubnet, and so
// kindnet's no-masquerade range) is the subnet's /64, which holds every
// node's /96.
//
// A node's /96 lives as long as its node (#2495): a failed join, a resize
// down and RemoveNode (an upgrade's or rollback's old node) free it, a
// cluster's deletion frees all of them; RepairNode, which makes the node
// again under its name, keeps it, and the node asks for its IPv4 /24
// again.
//
// A cluster made before #2485 keeps kind's node IPAM (its configuration
// has no nodePodRangesArg): its nodes' pods keep their /112s of the
// cluster's /96, and its nodes reserve no /96 here. Their pod ranges are
// immutable on their Node objects and kindnet masquerades what leaves
// the cluster's podSubnet, so such a cluster is not migrated in place;
// Compute Engine keeps each of its nodes' IPv6 addresses for the node's
// life instead (docs/gaps.md). A cluster made again takes GKE's layout.

// nodePodRangesArg marks a kind configuration whose nodes CloudBurrow
// gives their pod ranges.
const nodePodRangesArg = "        - name: allocate-node-cidrs\n          value: \"false\"\n"

// assignsPodRanges is whether kind's cluster gives its nodes their pod
// ranges itself (its configuration turns the node IPAM off), and its
// IPv4 and IPv6 pod ranges as kind's configuration has them.
func (g *GKE) assignsPodRanges(kind string) (v4, v6 string, ok bool) {
	b, err := os.ReadFile(filepath.Join(g.Dir, kind, ConfigFileName))
	if err != nil || !strings.Contains(string(b), nodePodRangesArg) {
		return "", "", false
	}
	for _, l := range strings.Split(string(b), "\n") {
		if r, found := strings.CutPrefix(strings.TrimSpace(l), "podSubnet: "); found {
			v4, v6, _ = strings.Cut(strings.Trim(r, `"`), ",")
		}
	}
	// An IPv4 cluster's nodes take theirs from CloudBurrow too (#2575):
	// each node a range of its pool's size (gkemaxpods.go).
	return v4, v6, v4 != "" && !strings.Contains(v4, ":")
}

// clusterPodIPv6 is the cluster's own reserved /96 (the pod range kind
// was asked for, before kindconfig.go widened it to the subnet's /64).
func (g *GKE) clusterPodIPv6(kind string) string {
	b, err := os.ReadFile(filepath.Join(g.Dir, kind, clusterPodIPv6File))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// clusterPodIPv6File keeps the cluster's /96 beside kind's configuration.
const clusterPodIPv6File = "pod-ipv6"

// nodePodIPv6 is the /112 a node's pods take of its /96: the second, the
// first holding the node's own address.
func nodePodIPv6(r96 string) (string, error) {
	p, err := netip.ParsePrefix(r96)
	if err != nil || !p.Addr().Is6() || p.Bits() != 96 {
		return "", fmt.Errorf("node IPv6 range %q is no /96", r96)
	}
	return netip.PrefixFrom(addV6(p.Masked().Addr(), 1<<16), 112).String(), nil
}

// addV6 is a plus n.
func addV6(a netip.Addr, n uint64) netip.Addr {
	b := a.As16()
	v := new(big.Int).SetBytes(b[:])
	v.Add(v, new(big.Int).SetUint64(n))
	v.FillBytes(b[:])
	return netip.AddrFrom16(b)
}

// freeIPv4PodRange is the first /24 of cluster (an IPv4 range) no range
// of used overlaps.
func freeIPv4PodRange(cluster string, used []string) (string, error) {
	return freeIPv4PodRangeOf(cluster, used, 24)
}

// freeIPv4PodRangeOf is the first /bits of cluster (an IPv4 range) no
// range of used overlaps: a node's range, /bits by its pool's maximum
// pods per node (#2575). With none free, the error is GKE's for a node
// it cannot make: "Instance [node name] creation failed: IP space of
// [cluster subnet] is exhausted" (kubernetes-engine/docs/concepts/
// alias-ips, read 2026-12-07), the caller naming the node.
func freeIPv4PodRangeOf(cluster string, used []string, bits int) (string, error) {
	p, err := netip.ParsePrefix(cluster)
	if err != nil || !p.Addr().Is4() || bits < 1 || bits > 32 {
		return "", fmt.Errorf("pod range %q holds no /%d", cluster, bits)
	}
	if p.Bits() > bits {
		return "", fmt.Errorf("IP space of %s is exhausted", p.Masked())
	}
	var taken []netip.Prefix
	for _, u := range used {
		if q, err := netip.ParsePrefix(u); err == nil && q.Addr().Is4() {
			taken = append(taken, q)
		}
	}
	a := p.Masked().Addr().As4()
	base := uint32(a[0])<<24 | uint32(a[1])<<16 | uint32(a[2])<<8 | uint32(a[3])
	n := uint64(1) << (bits - p.Bits())
	for i := uint64(0); i < n; i++ {
		v := base + uint32(i<<(32-bits))
		c := netip.PrefixFrom(netip.AddrFrom4([4]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)}), bits)
		free := true
		for _, t := range taken {
			if t.Overlaps(c) {
				free = false
				break
			}
		}
		if free {
			return c.String(), nil
		}
	}
	return "", fmt.Errorf("IP space of %s is exhausted", p.Masked())
}

// controlPlaneIPv6PodRange is the /112 a new cluster's control plane's
// pods take: an Autopilot cluster's, its one node, of the /96 Compute
// Engine reserves for it as for any node (#2495); a Standard cluster's,
// no Compute Engine node, the first of the cluster's /96.
func (g *GKE) controlPlaneIPv6PodRange(kind, cluster96 string, standard bool) (string, error) {
	if !standard && g.NodeIPv6Range != nil {
		r96, err := g.NodeIPv6Range(kind, kind+"-control-plane")
		if err != nil {
			return "", fmt.Errorf("reserve the Autopilot node's IPv6 range: %w", err)
		}
		if r96 != "" {
			return nodePodIPv6(r96)
		}
	}
	return controlPlanePodIPv6(cluster96)
}

// releaseNodeIPv6 frees a removed node's /96.
func (g *GKE) releaseNodeIPv6(kind, node string) {
	if g.ReleaseNodeIPv6Range != nil {
		g.ReleaseNodeIPv6Range(kind, node)
	}
}

// preferPodRange keeps the IPv4 /24 of node, of a cluster whose nodes take
// their pod ranges from CloudBurrow, for the node made again under its
// name.
func (g *GKE) preferPodRange(ctx context.Context, kind, node string) {
	if _, _, ok := g.assignsPodRanges(kind); !ok {
		return
	}
	out, err := g.runner().Run(ctx, "kubectl", "--kubeconfig", g.kubeconfig(kind), "get", "node", node, "-o", `jsonpath={.spec.podCIDRs[*]}`)
	if err != nil {
		return
	}
	for _, c := range strings.Fields(out) {
		if p, err := netip.ParsePrefix(c); err == nil && p.Addr().Is4() {
			g.assignMu.Lock()
			if g.preferV4 == nil {
				g.preferV4 = map[string]string{}
			}
			g.preferV4[node] = p.String()
			g.assignMu.Unlock()
		}
	}
}

// pickIPv4PodRange is want when it is a free /24 of cluster, else the
// first free one.
func pickIPv4PodRange(cluster, want string, used []string) (string, error) {
	return pickIPv4PodRangeOf(cluster, want, used, 24)
}

// pickIPv4PodRangeOf is want when it is a free /bits of cluster, else the
// first free one.
func pickIPv4PodRangeOf(cluster, want string, used []string, bits int) (string, error) {
	if w, err := netip.ParsePrefix(want); err == nil && w.Addr().Is4() && w.Bits() == bits {
		if c, err := netip.ParsePrefix(cluster); err == nil && c.Contains(w.Addr()) {
			free := true
			for _, u := range used {
				if q, err := netip.ParsePrefix(u); err == nil && q.Overlaps(w) {
					free = false
				}
			}
			if free {
				return w.String(), nil
			}
		}
	}
	return freeIPv4PodRangeOf(cluster, used, bits)
}

// assignNodePodRanges gives node of kind's cluster, once it has
// registered, its podCIDRs when the cluster's nodes take theirs from
// CloudBurrow: v4 when given (a Standard control plane's, outside the
// cluster's range, gkemaxpods.go), else a free /bits of the cluster's
// IPv4 range (its pool's size, #2575); v6 its /112 (the control plane's
// of the cluster's /96), none for an IPv4 cluster. A node that already
// has them keeps them.
//
// within, when given, is the node's pool's own range (#2665,
// gkepodranges.go), which its range is of instead of the cluster's. The
// ranges other clusters' nodes have of a range shared with them (one
// user-managed range of the subnet) are taken too.
func (g *GKE) assignNodePodRanges(ctx context.Context, kind, node, v4, v6 string, bits int, within string, deadline time.Time) error {
	v4range, _, ok := g.assignsPodRanges(kind)
	if !ok {
		return nil
	}
	if within != "" {
		v4range = within
	}
	g.assignMu.Lock()
	defer g.assignMu.Unlock()
	r := g.runner()
	kc := g.kubeconfig(kind)
	for {
		out, err := r.Run(ctx, "kubectl", "--kubeconfig", kc, "get", "nodes", "-o",
			`jsonpath={range .items[*]}{.metadata.name}|{.spec.podCIDRs[*]}{"\n"}{end}`)
		if err == nil {
			var used []string
			found, has := false, false
			for _, l := range strings.Split(out, "\n") {
				name, cidrs, _ := strings.Cut(strings.TrimSpace(l), "|")
				used = append(used, strings.Fields(cidrs)...)
				if name == node {
					found, has = true, strings.TrimSpace(cidrs) != ""
				}
			}
			if has {
				return nil
			}
			if found {
				if v4 == "" {
					used = append(used, g.sharedPodCIDRs(ctx, kind, v4range)...)
					var err error
					if v4, err = pickIPv4PodRangeOf(v4range, g.preferV4[node], used, bits); err != nil {
						return fmt.Errorf("Instance %s creation failed: %w", node, err)
					}
				}
				delete(g.preferV4, node)
				patch := fmt.Sprintf(`{"spec":{"podCIDR":%q,"podCIDRs":[%q]}}`, v4, v4)
				if v6 != "" {
					patch = fmt.Sprintf(`{"spec":{"podCIDR":%q,"podCIDRs":[%q,%q]}}`, v4, v4, v6)
				}
				if _, err := r.Run(ctx, "kubectl", "--kubeconfig", kc, "patch", "node", node, "--type", "merge", "-p", patch); err != nil {
					return fmt.Errorf("give node %s its pod ranges: %w", node, err)
				}
				return nil
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("node %s did not register (%v)", node, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// nodeIPv6PodRange is the /112 a joining node's pods take: of the /96
// NodeIPv6Range reserves for it, or "" when its cluster's nodes do not
// take their ranges from CloudBurrow. Without a reservation (no Compute
// Engine) it is a free /112 of the cluster's own /96, as kind's
// controller manager would give it.
func (g *GKE) nodeIPv6PodRange(ctx context.Context, kind, node string) (string, error) {
	if _, v6, ok := g.assignsPodRanges(kind); !ok || v6 == "" {
		return "", nil
	}
	if g.NodeIPv6Range != nil {
		r96, err := g.NodeIPv6Range(kind, node)
		if err != nil {
			return "", fmt.Errorf("reserve node %s's IPv6 range: %w", node, err)
		}
		if r96 != "" {
			return nodePodIPv6(r96)
		}
	}
	out, err := g.runner().Run(ctx, "kubectl", "--kubeconfig", g.kubeconfig(kind), "get", "nodes", "-o", `jsonpath={.items[*].spec.podCIDRs[*]}`)
	if err != nil {
		return "", fmt.Errorf("read the nodes' pod ranges: %w", err)
	}
	return freeIPv6PodRange(g.clusterPodIPv6(kind), strings.Fields(out))
}

// freeIPv6PodRange is the first /112 of r96 after its control plane's
// that no range of used overlaps.
func freeIPv6PodRange(r96 string, used []string) (string, error) {
	p, err := netip.ParsePrefix(r96)
	if err != nil || !p.Addr().Is6() || p.Bits() > 112 {
		return "", fmt.Errorf("cluster IPv6 pod range %q holds no /112", r96)
	}
	for i := uint64(1); i < 1<<(112-p.Bits()); i++ {
		c := netip.PrefixFrom(addV6(p.Masked().Addr(), i<<16), 112)
		free := true
		for _, u := range used {
			if q, err := netip.ParsePrefix(u); err == nil && q.Overlaps(c) {
				free = false
				break
			}
		}
		if free {
			return c.String(), nil
		}
	}
	return "", fmt.Errorf("cluster IPv6 pod range %s has no free /112", r96)
}

// controlPlanePodIPv6 is the control plane's /112: the first of the
// cluster's /96.
func controlPlanePodIPv6(r96 string) (string, error) {
	p, err := netip.ParsePrefix(r96)
	if err != nil || !p.Addr().Is6() || p.Bits() > 112 {
		return "", fmt.Errorf("cluster IPv6 pod range %q holds no /112", r96)
	}
	return netip.PrefixFrom(p.Masked().Addr(), 112).String(), nil
}

// subnet64 is the /64 holding the /96 r96.
func subnet64(r96 string) string {
	p, err := netip.ParsePrefix(r96)
	if err != nil || !p.Addr().Is6() || p.Bits() < 64 {
		return r96
	}
	q, _ := p.Addr().Prefix(64)
	return q.String()
}
