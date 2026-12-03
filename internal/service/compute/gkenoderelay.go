package compute

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"strconv"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/vmrelay"
)

// errNoToken is a relay token that is no node's.
var errNoToken = errors.New("the relay token is no node's")

// Kubernetes Engine nodes' and pods' connections to load balancers
// (#2365, round 5). On Google a node is a VM of its network, so its pods
// reach any internal passthrough load balancer of the network (another
// cluster's internal LoadBalancer Service among them) at its address, as
// a VM does, and the backends see the pod's address (a VPC-native pod's
// own) as the client (kubernetes-engine/docs/concepts/service-load-balancer,
// load-balancing/docs/internal, read 2026-12-02).
//
// Here the load balancers' listeners are on this machine (lbplane.go),
// so a node relays to them as a VM's guest does (vmrelay.go): its table
// sends each VPC address and port the node reaches to a local relay at
// the node's own address (noderelay lines; a UDP reply then leaves from
// the address its flow was sent to), for the node's own connections
// (output) and its pods' (prerouting), after kube-proxy, which keeps its own cluster's
// Services' addresses for itself as GKE's kube-proxy does. The relay
// opens a connection to this machine's relay and begins it with the PROXY
// header CloudBurrow gave for it, its source set to the client's address
// and port (the pod's or the node's), and the node's relay token.
// relayResolve trusts the header only with a node's token and a source
// that is the node's address or of its pod range, and the node's egress
// firewall decides it as a VM's.

// UseNodeRelayAddress sets the relay's address (host:port) as a
// Kubernetes Engine node reaches it, "" when it does not.
func (s *Server) UseNodeRelayAddress(f func() string) {
	s.mu.Lock()
	s.nodeRelayAt = f
	s.mu.Unlock()
}

// newRelayToken is a node's relay token.
func newRelayToken() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// gkeNodeRelayLocked is the node relay's part of node n's configuration:
// "relayhost HOST", "relayport PORT" and a "noderelay LOCAL PROTO HEADER"
// line per VPC address and port (HEADER the PROXY header, hex, its source
// 0.0.0.0:0 for the relay to fill), and the nftables chains that send
// each to its local relay. Both are "" when the relay is not reachable
// from the nodes.
func (s *Server) gkeNodeRelayLocked(n *gkeNode, self vmNet, reach map[string]bool) (string, string) {
	if s.relay == nil || s.nodeRelayAt == nil || n.token == "" {
		return "", ""
	}
	host, port, err := splitHostPortNonEmpty(s.nodeRelayAt())
	if err != nil {
		return "", ""
	}
	addr, err := netip.ParseAddr(self.ip)
	if err != nil || !addr.Is4() {
		return "", ""
	}
	vips := s.relayVIPsLocked(self, reach)
	if len(vips) == 0 {
		return "", ""
	}
	var b, out, pre strings.Builder
	fmt.Fprintf(&b, "relayhost %s\nrelayport %s\n", host, port)
	for _, v := range vips {
		// An IPv6 rule (a dual-stack cluster's node, #2483): its relay
		// listens at the node's IPv6 address, and the header's source is
		// IPv6 (:: for the relay to fill).
		src, fam, at := netip.IPv4Unspecified(), "ip", self.ip
		if v.dst.Addr().Is6() {
			src, fam, at = netip.IPv6Unspecified(), "ip6", "["+self.ip6+"]"
		}
		hdr := vmrelay.Encode(vmrelay.Header{Src: netip.AddrPortFrom(src, 0), Dst: v.dst, Token: n.token, UDP: v.udp})
		proto := "tcp"
		if v.udp {
			proto = "udp"
		}
		if v.dst.Addr().Is6() {
			fmt.Fprintf(&b, "noderelay %d %s %s %s\n", v.local, proto, hex.EncodeToString(hdr), self.ip6)
		} else {
			fmt.Fprintf(&b, "noderelay %d %s %s\n", v.local, proto, hex.EncodeToString(hdr))
		}
		fmt.Fprintf(&out, "    %s daddr %s %s dport %d dnat %s to %s:%d\n", fam, v.dst.Addr(), proto, v.dst.Port(), fam, at, v.local)
		fmt.Fprintf(&pre, "    %s daddr %s %s dport %d dnat %s to %s:%d\n", fam, v.dst.Addr(), proto, v.dst.Port(), fam, at, v.local)
	}
	// After kube-proxy's NAT (-100): a Service of the node's own cluster
	// is already sent to its endpoints.
	nft := "  chain relay-out {\n    type nat hook output priority -90; policy accept;\n" + out.String() + "  }\n" +
		"  chain relay-pre {\n    type nat hook prerouting priority -90; policy accept;\n    iifname { \"eth0\", \"vpc0\" } return\n" +
		pre.String() + "  }\n"
	return b.String(), nft
}

// splitHostPortNonEmpty is host:port's parts, an error for either empty.
func splitHostPortNonEmpty(hp string) (string, string, error) {
	i := strings.LastIndex(hp, ":")
	if i <= 0 || i == len(hp)-1 {
		return "", "", fmt.Errorf("no host:port in %q", hp)
	}
	if _, err := strconv.Atoi(hp[i+1:]); err != nil {
		return "", "", err
	}
	return strings.Trim(hp[:i], "[]"), hp[i+1:], nil
}

// gkeNodeRelayIdentityLocked is the node whose relay token is token, its
// instance and its member record, when src is the node's address or an
// address of its pod range.
func (s *Server) gkeNodeRelayIdentityLocked(token string, src netip.Addr) (obj, vmNet, error) {
	for rel, n := range s.gkeNodes {
		if n.token == "" || n.token != token {
			continue
		}
		inst := s.gkeNodeObjLocked(n)
		self, ok := vmNetOf(rel, inst)
		if !ok {
			return nil, vmNet{}, fmt.Errorf("node %s is not on its network", n.Name)
		}
		if src.String() == n.IP || gkeNodeOwnsV6(n, src) {
			return inst, self, nil
		}
		if p, err := netip.ParsePrefix(n.PodRange); err == nil && p.Contains(src) {
			return inst, self, nil
		}
		return nil, vmNet{}, fmt.Errorf("the source %s is neither node %s's address nor of its pod range", src, n.Name)
	}
	return nil, vmNet{}, errNoToken
}
