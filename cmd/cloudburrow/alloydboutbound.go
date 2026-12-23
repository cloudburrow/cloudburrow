package main

import (
	"context"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/hostdocker"
	"github.com/cloudburrow/cloudburrow/internal/service/alloydb"
)

// AlloyDB's outbound public IP in the cluster (#2573,
// internal/service/alloydb/outbound.go).
//
// A server whose instance has no outbound public IP has a NetworkPolicy
// that lets its pod's own connections reach only:
//   - DNS;
//   - every pod of the cluster: the other servers (a read pool's
//     primary, a secondary's), the tunnels and relays, the VMs;
//   - the kind network's addresses but its gateway, which is this
//     machine: the instance's network, where Database Migration Service's
//     sources and the VMs' containers are;
//   - the ports this machine publishes to the cluster (cloudburrow-host:
//     the model gateway, the search and BigQuery relays), Google's
//     services as they are served here, at any address, since the policy
//     may be applied before they are published.
//
// Anything else, the internet and this machine's other ports among it, is
// dropped (kindnet's NetworkPolicy enforcement), so the client waits for
// its connect timeout (dblink's and postgres_fdw's, which ignore
// connect_timeout, for TCP's SYN retries or a statement_timeout). With outbound public IP the policy is deleted and
// the pod's connections leave as any pod's do. The pod's own loopback (its
// PostgreSQL and its poolers) is never filtered.

var _ alloydb.Egress = (*alloyDBEngine)(nil)

// alloyDBOutboundPolicyName is the NetworkPolicy of server's pod while its
// instance has no outbound public IP.
func alloyDBOutboundPolicyName(server string) string { return server + "-outbound" }

// alloyDBEgress is what a server without outbound public IP may reach
// beyond the cluster's pods and DNS: the kind network's IPv4 subnet less
// its gateway, and this machine's published ports.
type alloyDBEgress struct {
	Network, Gateway string
	Ports            []int
}

// alloyDBOutboundPolicy is server's NetworkPolicy without outbound public
// IP.
func alloyDBOutboundPolicy(namespace, instance, server string, e alloyDBEgress) string {
	var b strings.Builder
	fmt.Fprintf(&b, `apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: %s
  namespace: %s
  labels:
    cloudburrow.dev/owned: "true"
    cloudburrow.dev/instance: %q
spec:
  podSelector:
    matchLabels:
      app: %s
  policyTypes: [Egress]
  egress:
    - ports:
        - protocol: UDP
          port: 53
        - protocol: TCP
          port: 53
    - to:
        - namespaceSelector: {}
`, alloyDBOutboundPolicyName(server), namespace, instance, server)
	if e.Network != "" {
		fmt.Fprintf(&b, "    - to:\n        - ipBlock:\n            cidr: %s\n", e.Network)
		if e.Gateway != "" {
			fmt.Fprintf(&b, "            except: [%s/32]\n", e.Gateway)
		}
	}
	if len(e.Ports) > 0 {
		b.WriteString("    - ports:\n")
		for _, p := range e.Ports {
			fmt.Fprintf(&b, "        - protocol: TCP\n          port: %d\n", p)
		}
	}
	return b.String()
}

// SetOutbound lets server's pod's own connections out to any address
// (open: its instance has outbound public IP), or only to its network and
// this machine's published ports.
func (e *alloyDBEngine) SetOutbound(ctx context.Context, server string, open bool) error {
	if open {
		_, err := e.inst.Kubectl(ctx, "-n", e.inst.Namespace, "delete", "networkpolicy/"+alloyDBOutboundPolicyName(server), "--ignore-not-found")
		return err
	}
	return e.inst.Apply(ctx, alloyDBOutboundPolicy(e.inst.Namespace, e.inst.Instance, server, e.egress(ctx)))
}

// egress is what a server without outbound public IP may reach: the kind
// network's (read once) and the published ports of the moment.
func (e *alloyDBEngine) egress(ctx context.Context) alloyDBEgress {
	e.egressMu.Lock()
	defer e.egressMu.Unlock()
	if e.kindNet == nil {
		inspect := e.inspectKindNetwork
		if inspect == nil {
			inspect = func(ctx context.Context) (string, error) {
				out, err := hostdocker.CommandContext(ctx, "docker", "network", "inspect", "kind",
					"--format", "{{range .IPAM.Config}}{{.Subnet}} {{.Gateway}} {{end}}").Output()
				return string(out), err
			}
		}
		out, err := inspect(ctx)
		if err != nil {
			e.logf("AlloyDB: the kind network, which servers without outbound public IP still reach: %v", err)
		} else {
			n, g := kindIPv4(out)
			e.kindNet = &[2]string{n, g}
		}
	}
	var out alloyDBEgress
	if e.kindNet != nil {
		out.Network, out.Gateway = e.kindNet[0], e.kindNet[1]
	}
	if e.publishedPorts != nil {
		out.Ports = e.publishedPorts()
	}
	return out
}

// kindIPv4 is the IPv4 subnet and gateway of `docker network inspect`'s
// "subnet gateway ..." pairs.
func kindIPv4(out string) (network, gateway string) {
	f := strings.Fields(out)
	for i := 0; i < len(f); i++ {
		ip, n, err := net.ParseCIDR(f[i])
		if err != nil || ip.To4() == nil {
			continue
		}
		network = n.String()
		if i+1 < len(f) {
			if g := net.ParseIP(f[i+1]); g != nil && g.To4() != nil && n.Contains(g) {
				gateway = g.String()
			}
		}
		return network, gateway
	}
	return "", ""
}

// PublishedPorts are the ports this machine publishes to the cluster
// (its services' bound ports, cloudburrow-host's endpoints' ports, which
// differ where a relay could not take the bound port on the gateway), from
// its services' addresses whether or not Start has published them yet.
func (h *clusterHost) PublishedPorts() []int {
	if h == nil {
		return nil
	}
	seen := map[int]bool{}
	h.mu.Lock()
	for _, p := range h.ports {
		seen[p] = true
	}
	// A relay's port where it is not the bound one (gatewayRelay).
	for _, p := range h.targets {
		seen[p] = true
	}
	h.mu.Unlock()
	if h.services != nil {
		for _, addr := range h.services() {
			if _, p, err := net.SplitHostPort(addr); err == nil {
				if port, _ := strconv.Atoi(p); port > 0 {
					seen[port] = true
				}
			}
		}
	}
	out := make([]int, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	sort.Ints(out)
	return out
}
