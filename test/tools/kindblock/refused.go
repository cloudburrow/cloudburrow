package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The filter table's refusals, attributed (#2756). An NFLOG rule before
// each of the filter table's REJECTs (nflogRule) copies the refused
// packet's headers to nflogGroup, which the node's sink reads and logs as
// "refused-<protocol> <destination> packets N [dns NAME] from SRC" lines
// (test/compat/testdata/egress/sink/refused.go). As tail copies such a
// line to the host, it names the pod whose address SRC is, from the node's
// containerd (podsScript): "pod NAMESPACE/NAME container C", or
// "containers A,B" for a pod of several (they share its address), or "the
// node" for the node's own address, IPv4 or IPv6 (its processes and
// hostNetwork pods; the sink has named the process, or the kernel for an
// ICMP error, before it: "process kubelet[812] the node").
// keep still counts the REJECT rules' packets, and reports the ones no
// line named, so a lost NFLOG message is still a BLOCKED line.

// nflogGroup is the NFLOG group of the filter table's refusals.
const nflogGroup = 2390

// nflogRule is the NFLOG rule before a REJECT of the IPv4 (cmd iptables)
// or IPv6 (ip6tables) filter chain, matching what it matches.
func nflogRule(cmd, chain, match string) string {
	return fmt.Sprintf("%s -A %s %s-j NFLOG --nflog-group %d --nflog-prefix %s --nflog-size 128", cmd, chain, match, nflogGroup, chain)
}

// podsScript prints, for each pod sandbox on the node, "P IPS STATE
// NAMESPACE NAME ID" (IPS comma-separated), then a line "---" and crictl's
// containers as JSON.
const podsScript = `for id in $(crictl pods -q 2>/dev/null); do
  crictl inspectp -o go-template --template 'P {{.status.network.ip}}{{range .status.network.additionalIps}},{{.ip}}{{end}} {{.status.state}} {{.status.metadata.namespace}} {{.status.metadata.name}} {{.status.id}}{{"\n"}}' "$id" 2>/dev/null
done
echo ---
crictl ps -a -o json 2>/dev/null`

// pod is a sandbox on the node: its namespace, name and containers.
type pod struct {
	ns, name   string
	ready      bool
	containers []string
}

// pods are the node's pod sandboxes by address, read again (at most every
// two seconds) when an address is not among them.
type pods struct {
	mu   sync.Mutex
	byIP map[string]pod
	read time.Time
}

// parsePods reads podsScript's output.
func parsePods(out string) map[string]pod {
	byID := map[string]*pod{}
	ips := map[string][]string{}
	head, js, _ := strings.Cut(out, "\n---")
	for _, l := range strings.Split(head, "\n") {
		f := strings.Fields(l)
		if len(f) != 6 || f[0] != "P" {
			continue
		}
		p := &pod{ns: f[3], name: f[4], ready: f[2] == "SANDBOX_READY"}
		byID[f[5]] = p
		for _, ip := range strings.Split(f[1], ",") {
			if ip != "" && ip != "<no" {
				ips[f[5]] = append(ips[f[5]], ip)
			}
		}
	}
	var cs struct {
		Containers []struct {
			PodSandboxID string `json:"podSandboxId"`
			Metadata     struct {
				Name string `json:"name"`
			} `json:"metadata"`
		} `json:"containers"`
	}
	_ = json.Unmarshal([]byte(strings.TrimSpace(js)), &cs)
	for _, c := range cs.Containers {
		if p := byID[c.PodSandboxID]; p != nil && !contains(p.containers, c.Metadata.Name) {
			p.containers = append(p.containers, c.Metadata.Name)
		}
	}
	out2 := map[string]pod{}
	for id, p := range byID {
		sort.Strings(p.containers)
		for _, ip := range ips[id] {
			// A ready sandbox over one gone that held the address before.
			if q, ok := out2[ip]; !ok || (!q.ready && p.ready) {
				out2[ip] = *p
			}
		}
	}
	return out2
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

// describe names the pod: "pod NS/NAME container C" or "pod NS/NAME
// containers A,B".
func (p pod) describe() string {
	s := "pod " + p.ns + "/" + p.name
	switch len(p.containers) {
	case 0:
	case 1:
		s += " container " + p.containers[0]
	default:
		s += " containers " + strings.Join(p.containers, ",")
	}
	return s
}

// source names what sent from ip on the node: its pod, the node itself,
// or "pod ?" when no sandbox on the node holds the address (one deleted
// meanwhile).
func (n *node_) source(ctx context.Context, ip string) string {
	if n.isNode(ip) {
		return "the node"
	}
	n.pods.mu.Lock()
	defer n.pods.mu.Unlock()
	if p, ok := n.pods.byIP[ip]; ok {
		return p.describe()
	}
	if time.Since(n.pods.read) >= 2*time.Second {
		n.pods.read = time.Now()
		if out, err := n.exec(ctx, podsScript); err == nil {
			n.pods.byIP = parsePods(out)
		}
		if p, ok := n.pods.byIP[ip]; ok {
			return p.describe()
		}
	}
	return "pod ?"
}

// attribute is a sink line with its source named, and the packets it
// counts (0 for a line that is not a refusal): a refused-* line's
// " from SRC" gets " SOURCE" before it.
func attribute(line string, source func(ip string) string) (string, int) {
	f := strings.Fields(line)
	if len(f) < 3 || f[0] != "EGRESS" || !strings.HasPrefix(f[1], "refused-") || f[1] == "refused-lost" {
		return line, 0
	}
	packets := 0
	for i := 2; i+1 < len(f); i++ {
		if f[i] == "packets" {
			packets, _ = strconv.Atoi(f[i+1])
			break
		}
	}
	if len(f) >= 2 && f[len(f)-2] == "from" {
		src := f[len(f)-1]
		head := strings.TrimSuffix(line, " from "+src)
		return head + " " + source(src) + " from " + src, packets
	}
	return line, packets
}

// isNode reports whether ip is one of the node's own addresses on the kind
// network, IPv4 or IPv6 (a Kubernetes Engine node's kubelet dials its
// control plane from its IPv6 address too: "pod ?" before, #2756).
func (n *node_) isNode(ip string) bool {
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return false
	}
	a = a.Unmap()
	if n.addr.IsValid() && a == n.addr.Addr() {
		return true
	}
	for _, p := range n.net6 {
		if a == p.Addr() {
			return true
		}
	}
	return false
}

// globalPrefixes6 reads `ip -6 -o addr show scope global`'s addresses, one
// ADDR/BITS a line.
func globalPrefixes6(out string) []netip.Prefix {
	var ps []netip.Prefix
	for _, l := range strings.Fields(out) {
		if p, err := netip.ParsePrefix(l); err == nil && p.Addr().Is6() && !p.Addr().Is4In6() && !p.Addr().IsLinkLocalUnicast() {
			ps = append(ps, p)
		}
	}
	return ps
}
