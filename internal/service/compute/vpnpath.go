package compute

import (
	"fmt"
	"hash/fnv"
	"net"
	"sort"
	"strings"
)

// Cloud VPN's data path (#2383). Two tunnels of this instance are a pair
// when they name each other: an HA VPN tunnel whose peerGcpGateway is the
// other's vpnGateway, on the same interface number, and back; or a Classic
// VPN tunnel whose peerIp is the other's gateway's address (its ESP, UDP
// 500 and UDP 4500 forwarding rules' address), and back. A pair whose
// shared secrets differ fails authentication (AUTHORIZATION_ERROR); one
// whose IKE versions differ fails negotiation (NEGOTIATION_FAILURE); a
// tunnel with no peer keeps trying its first handshake. No IKE or IPsec is
// spoken: the checks are made here, and the tunnel itself carries its
// packets unencrypted, over the instance's own cluster network, which
// never leaves this machine (docs/gaps.md, "Cloud VPN").
//
// Each tunnel of a pair has an endpoint: a pod beside Cloud Router's BGP
// speakers (bgpspeakers.go, cmd/cloudburrow/computebgp.go) running the VM
// image's vpc agent and GoBGP's gobgpd. The agent joins the tunnel's
// network's VXLAN segment at a link-local address of 169.254.128.0/17
// chosen for the tunnel (vpnHopsLocked), which the network's VMs route
// through, and makes vpn0: a point-to-point VXLAN device on UDP 4500 to
// the peer endpoint's pod, holding the tunnel's address (the Cloud Router
// interface's ipRange that links the tunnel, else one of a /30 derived
// from the pair) and forwarding between vpc0 and vpn0. gobgpd speaks for
// the router's BGP peers on that interface, over vpn0, so each network's
// Cloud Router learns the other's routes over a real BGP session; the
// tunnel is ESTABLISHED once both endpoints run.
//
// What crosses: each network's VMs route what their Cloud Router learned
// over the tunnel (and static routes whose next hop is the tunnel) to the
// endpoint, which sends it through vpn0 to the peer endpoint, which puts
// it on its own segment. Addresses are kept, as Google keeps them, so the
// receiving VM's ingress firewall rules see the sending VM's internal
// address and decide.

// Google's detailedStatus messages (how-to/checking-vpn-status, read
// 2026-12-02), and CloudBurrow's own for the states that page gives none
// (UNVERIFIED wording, re-read 2026-12-02).
const (
	detailAllocating  = "Allocating resources. VPN tunnel will start soon."
	detailEstablished = "Tunnel is up and running."
	detailHandshake   = "Handshake with peer broken for unknown reason. Trying again soon."
	detailAuth        = "Authentication with the peer failed: the shared secrets do not match."
	detailNegotiation = "Negotiation with the peer failed: no proposal chosen (the IKE versions do not match)."
	detailStopped     = "Forwarding rules not configured for the gateway: it needs ESP, UDP 500 and UDP 4500 forwarding rules."
)

// vpnHopNet is where the endpoints' segment addresses are chosen.
var vpnHopNet = cidrs("169.254.128.0/17")[0]

// vpnTransferNet is where a pair's tunnel addresses are derived from when
// no Cloud Router interface links the tunnel.
var vpnTransferNet = cidrs("169.254.64.0/18")[0]

// tunnelState is a tunnel's status as computed now.
type tunnelState struct {
	status, detail string
	// peer is the paired tunnel, when paired.
	peer   string
	paired bool
	// external is set when the peer is an on-premises site (vpnipsec.go),
	// site its name.
	external bool
	site     string
}

// tunnelNetworkLocked is a tunnel's network: its gateway's.
func (s *Server) tunnelNetworkLocked(t obj) string {
	gw := str(t, "vpnGateway")
	if gw == "" {
		gw = str(t, "targetVpnGateway")
	}
	return str(s.res[gw], "network")
}

// tunnelPairLocked is whether tunnel rel has a peer that agrees with it.
func (s *Server) tunnelPairLocked(rel string, t obj) tunnelState {
	hs := tunnelState{status: "FIRST_HANDSHAKE", detail: detailHandshake}
	peer := ""
	if gw := str(t, "targetVpnGateway"); gw != "" {
		own := s.classicGatewayIPLocked(gw)
		if own == "" {
			return tunnelState{status: "STOPPED", detail: detailStopped}
		}
		for _, k := range s.sortedKeysLocked("/vpnTunnels/") {
			u := s.res[k]
			ug := str(u, "targetVpnGateway")
			if k == rel || ug == "" || ug == gw {
				continue
			}
			if str(u, "peerIp") == own && s.classicGatewayIPLocked(ug) == str(t, "peerIp") {
				peer = k
				break
			}
		}
		if peer == "" {
			// An on-premises site's router at peerIp (#2383, round 2).
			if site, ok := s.siteOfIPLocked(str(t, "peerIp")); ok {
				return tunnelState{status: "FIRST_HANDSHAKE", detail: detailHandshake, external: true, site: site.Name}
			}
		}
	} else if str(t, "peerExternalGateway") != "" {
		// An on-premises site's router at the external gateway
		// interface's address (#2383, round 2, vpnipsec.go).
		if site, ok := s.siteOfIPLocked(str(t, "peerIp")); ok {
			return tunnelState{status: "FIRST_HANDSHAKE", detail: detailHandshake, external: true, site: site.Name}
		}
	} else if pg := str(t, "peerGcpGateway"); pg != "" {
		for _, k := range s.sortedKeysLocked("/vpnTunnels/") {
			u := s.res[k]
			if k != rel && str(u, "vpnGateway") == pg && str(u, "peerGcpGateway") == str(t, "vpnGateway") &&
				numOr(u, "vpnGatewayInterface", 0) == numOr(t, "vpnGatewayInterface", 0) {
				peer = k
				break
			}
		}
	}
	if peer == "" {
		return hs
	}
	u := s.res[peer]
	if numOr(u, "ikeVersion", 2) != numOr(t, "ikeVersion", 2) {
		return tunnelState{status: "NEGOTIATION_FAILURE", detail: detailNegotiation}
	}
	if str(u, "_sharedSecret") != str(t, "_sharedSecret") {
		return tunnelState{status: "AUTHORIZATION_ERROR", detail: detailAuth}
	}
	return tunnelState{paired: true, peer: peer}
}

// tunnelStateLocked is tunnel rel's status: a pair is ESTABLISHED once
// both its endpoints run (at once when this instance runs no VMs, so has
// no data path), ALLOCATING_RESOURCES until then.
func (s *Server) tunnelStateLocked(rel string, t obj) tunnelState {
	st := s.tunnelPairLocked(rel, t)
	if st.external {
		// What the endpoint's IKE daemon found (vpnipsec.go); an IKEv1
		// tunnel finds no IKEv1 peer at a site.
		if ike, ok := s.ikeStateLocked(rel); ok && tunnelIPsec(t) {
			st.status, st.detail = ike.Status, ikeDetail(ike.Status)
		}
		return st
	}
	if !st.paired {
		return st
	}
	switch {
	case s.opts.VMs == nil:
		st.status, st.detail = "ESTABLISHED", detailEstablished
	case !s.endpointFreshLocked(rel) || !s.endpointFreshLocked(st.peer):
		st.status, st.detail = "ALLOCATING_RESOURCES", detailAllocating
	case !tunnelIPsec(t):
		// IKEv1: round 1's VXLAN link, up once both endpoints run.
		st.status, st.detail = "ESTABLISHED", detailEstablished
	default:
		// IKEv2: up once both daemons have their SAs.
		st.status, st.detail = "FIRST_HANDSHAKE", detailHandshake
		a, okA := s.ikeStateLocked(rel)
		b, okB := s.ikeStateLocked(st.peer)
		if okA && okB && a.Status == "ESTABLISHED" && b.Status == "ESTABLISHED" {
			st.status, st.detail = "ESTABLISHED", detailEstablished
		} else if okA && a.Status != "ESTABLISHED" && a.Status != "FIRST_HANDSHAKE" {
			st.status, st.detail = a.Status, ikeDetail(a.Status)
		}
	}
	return st
}

// endpointFreshLocked is whether tunnel rel's endpoint pod reported lately.
func (s *Server) endpointFreshLocked(rel string) bool {
	p, ok := s.pods[bgpRel(rel)]
	return ok && s.opts.Now().Sub(p.seen) < podFresh
}

// endpointPodLocked is tunnel rel's endpoint's pod IP, "" when it has not
// reported lately.
func (s *Server) endpointPodLocked(rel string) string {
	if !s.endpointFreshLocked(rel) {
		return ""
	}
	return s.pods[bgpRel(rel)].ip
}

func hash32(v string) uint32 {
	h := fnv.New32a()
	h.Write([]byte(v))
	return h.Sum32()
}

// vpnHopsLocked are the endpoints' segment addresses, by tunnel: one of
// vpnHopNet for each, by the tunnel's hash, the next free one when two
// tunnels of a network collide; never 169.254.169.254 (the metadata
// server's) nor an address ending in .0 or .255.
func (s *Server) vpnHopsLocked() map[string]string {
	out := map[string]string{}
	taken := map[string]bool{} // network + " " + ip
	size := rangeSize(vpnHopNet)
	lo := ip4(vpnHopNet.IP)
	// VLAN attachments' endpoints too (#2383, round 3, interconnectpath.go).
	for _, k := range append(s.sortedKeysLocked("/vpnTunnels/"), s.linkAttachmentsLocked()...) {
		nw := s.linkNetworkLocked(k)
		v := hash32(k) % size
		for i := uint32(0); i < size; i++ {
			ip := fromU32(lo + (v+i)%size)
			if ip[3] == 0 || ip[3] == 255 || ip.String() == "169.254.169.254" || taken[nw+" "+ip.String()] {
				continue
			}
			taken[nw+" "+ip.String()] = true
			out[k] = ip.String()
			break
		}
	}
	return out
}

// tunnelInterfaceLocked is the Cloud Router interface that links tunnel
// rel, and its router's relative name.
func (s *Server) tunnelInterfaceLocked(rel string, t obj) (iface obj, router string) {
	router = str(t, "router")
	r, ok := s.res[router]
	if !ok {
		return nil, ""
	}
	for _, e := range sliceOf(r["interfaces"]) {
		if m := objOf(e); str(m, "linkedVpnTunnel") == rel {
			return m, router
		}
	}
	return nil, router
}

// tunnelAddrLocked is the address (with its prefix) vpn0 of tunnel rel's
// endpoint holds: the linking interface's ipRange, else one of the pair's
// derived /30 (the lower tunnel name .1, the other .2).
func (s *Server) tunnelAddrLocked(rel, peer string) string {
	if iface, _ := s.tunnelInterfaceLocked(rel, s.res[rel]); iface != nil && str(iface, "ipRange") != "" {
		return str(iface, "ipRange")
	}
	a, b := rel, peer
	if b < a && b != "" {
		a, b = b, a
	}
	base := ip4(vpnTransferNet.IP) + (hash32(a+"|"+b)%(rangeSize(vpnTransferNet)/4))*4
	if rel == a {
		return fromU32(base+1).String() + "/30"
	}
	return fromU32(base+2).String() + "/30"
}

// vpnSpeakersLocked are the endpoints of the paired tunnels, as BGP
// speakers: each with its router's BGP peers on the interface linking the
// tunnel, if any.
func (s *Server) vpnSpeakersLocked() []BGPSpeaker {
	var out []BGPSpeaker
	hops := s.vpnHopsLocked()
	for _, k := range s.sortedKeysLocked("/vpnTunnels/") {
		t := s.res[k]
		st := s.tunnelPairLocked(k, t)
		if (!st.paired && !st.external) || hops[k] == "" {
			continue
		}
		sp := BGPSpeaker{Key: k, Tunnel: k, PeerTunnel: st.peer, Network: s.tunnelNetworkLocked(t),
			Region: regionOfScope(scopeOf(k)), IP: hops[k], Token: bgpToken(k), ASN: 64512, Peers: map[string]string{},
			Site: st.site, IPsec: tunnelIPsec(t)}
		if st.paired && !tunnelIPsec(s.res[st.peer]) {
			sp.IPsec = false
		}
		sp.Local = s.tunnelAddrLocked(k, st.peer)
		if ip, _, err := net.ParseCIDR(sp.Local); err == nil {
			sp.NextHop = ip.String()
		}
		iface, router := s.tunnelInterfaceLocked(k, t)
		r := s.res[router]
		var peers []obj
		keys := map[string]string{}
		var adv []string
		if r != nil {
			if b, ok := r["bgp"].(map[string]any); ok {
				if asn, _ := b["asn"].(float64); asn > 0 {
					sp.ASN = uint32(asn)
				}
			}
			adv = s.advertisedLocked(r)
			for _, e := range sliceOf(r["md5AuthenticationKeys"]) {
				keys[str(objOf(e), "name")] = str(objOf(e), "_key")
			}
			if iface != nil {
				sp.Router, sp.Interface = router, str(iface, "name")
				for _, pe := range sliceOf(r["bgpPeers"]) {
					if p := objOf(pe); str(p, "interfaceName") == sp.Interface && str(p, "peerIpAddress") != "" {
						peers = append(peers, p)
					}
				}
			}
		}
		sp.Config, sp.Advertise = gobgpdConfig(sp, r, peers, keys, adv)
		mode := "VXLAN"
		if sp.IPsec {
			mode = "IPsec"
		}
		peerName := st.peer
		if st.external {
			peerName = "on-premises site " + st.site
		}
		sp.Config = "# Cloud VPN tunnel " + k + " (peer " + peerName + ", vpn0 " + sp.Local + ", " + mode + ")\n" + sp.Config
		for _, p := range peers {
			sp.Peers[str(p, "name")] = str(p, "peerIpAddress")
		}
		out = append(out, sp)
	}
	// VLAN attachments' endpoints (#2383, round 3).
	return append(out, s.attachmentSpeakersLocked(hops)...)
}

// tunnelRoutesLocked are the prefixes network routes through tunnel:
// what its Cloud Router learned over the tunnel's sessions, and the
// destinations of its static routes whose next hop is the tunnel.
func (s *Server) tunnelRoutesLocked(network, tunnel string) []string {
	seen := map[string]bool{}
	var out []string
	for _, lr := range s.learnedLocked(network) {
		if lr.tunnel == tunnel && !seen[lr.Prefix] {
			seen[lr.Prefix] = true
			out = append(out, lr.Prefix)
		}
	}
	for _, r := range s.vpnStaticRoutesLocked(network) {
		if str(r, "nextHopVpnTunnel") == tunnel && !seen[str(r, "destRange")] {
			seen[str(r, "destRange")] = true
			out = append(out, str(r, "destRange"))
		}
	}
	sort.Strings(out)
	return out
}

// vpnStaticRoutesLocked are network's static routes through VPN tunnels.
func (s *Server) vpnStaticRoutesLocked(network string) []obj {
	var out []obj
	for _, k := range s.sortedKeysLocked("/global/routes/") {
		if r := s.res[k]; str(r, "network") == network && str(r, "nextHopVpnTunnel") != "" {
			out = append(out, r)
		}
	}
	return out
}

// vpnEndpointConfigLocked is the part of a tunnel endpoint's configuration
// that is its own (after its segment's): forwarding, vpn0 once the peer
// endpoint's pod is known, and the routes through it; and the endpoint's
// table.
func (s *Server) vpnEndpointConfigLocked(sp BGPSpeaker, peerPods []string) (string, string) {
	var b strings.Builder
	b.WriteString("forward\n")
	// Policy-based routes of its network's VPN tunnels and VLAN
	// attachments (#2400, ncc.go), on what arrives over the link.
	b.WriteString(s.pbrEndpointLinesLocked(sp))
	if sp.IPsec {
		// IKEv2 and ESP (vpnipsec.go).
		lines, table := s.ipsecEndpointConfigLocked(sp, peerPods)
		return b.String() + lines, table
	}
	peerPod := s.endpointPodLocked(sp.PeerTunnel)
	if peerPod != "" {
		a, c := sp.Tunnel, sp.PeerTunnel
		if c < a {
			a, c = c, a
		}
		peerAddr := s.tunnelAddrLocked(sp.PeerTunnel, sp.Tunnel)
		if ip, _, err := net.ParseCIDR(peerAddr); err == nil {
			fmt.Fprintf(&b, "tunnel %d %s %s %s\n", vniOf("vpn:"+a+"|"+c), peerPod, sp.Local, ip)
			for _, p := range s.tunnelRoutesLocked(sp.Network, sp.Tunnel) {
				fmt.Fprintf(&b, "tunroute %s\n", p)
			}
		}
	}
	return b.String(), vpnEndpointNFT(peerPods, peerPod)
}

// vpnEndpointNFT is a tunnel endpoint's table: from the cluster network it
// takes the segment's VXLAN and the tunnel's (UDP 4500, from the peer
// endpoint's pod only); from vpn0 BGP and ping; it forwards between the
// segment and the tunnel, and nothing else.
func vpnEndpointNFT(peerPods []string, tunnelPod string) string {
	var b strings.Builder
	b.WriteString("table inet cloudburrow {\n")
	b.WriteString("  chain ingress {\n    type filter hook input priority filter; policy accept;\n")
	b.WriteString("    iifname \"lo\" accept\n    ct state established,related accept\n    ct state invalid drop\n")
	if len(peerPods) > 0 {
		b.WriteString("    iifname != { \"vpc0\", \"vpn0\" } ip saddr " + nftSet(peerPods) + " udp dport 4789 accept\n")
	}
	if tunnelPod != "" {
		b.WriteString("    iifname != { \"vpc0\", \"vpn0\" } ip saddr " + tunnelPod + " udp dport 4500 accept comment \"the tunnel\"\n")
	}
	b.WriteString("    iifname \"vpn0\" tcp dport 179 accept comment \"BGP\"\n")
	b.WriteString("    iifname { \"vpc0\", \"vpn0\" } icmp type echo-request accept\n")
	b.WriteString("    counter drop comment \"a Cloud VPN tunnel endpoint takes its tunnel, BGP and ping only\"\n  }\n")
	b.WriteString("  chain forward {\n    type filter hook forward priority filter; policy drop;\n")
	b.WriteString("    iifname \"vpc0\" oifname \"vpn0\" accept\n    iifname \"vpn0\" oifname \"vpc0\" accept\n  }\n}\n")
	return b.String()
}

// speakerOfKeyLocked is the speaker of key.
func (s *Server) speakerOfKeyLocked(key string) (BGPSpeaker, bool) {
	for _, sp := range s.speakersLocked() {
		if sp.Key == key {
			return sp, true
		}
	}
	return BGPSpeaker{}, false
}

// vpnRouteViaLocked are self's static routes through ESTABLISHED tunnels,
// as routevia lines, for the prefixes not in done: the route's tags, if
// any, must include one of self's.
func (s *Server) vpnRouteViaLocked(self vmNet, done map[string]bool) string {
	var b strings.Builder
	hops := s.vpnHopsLocked()
	best := map[string]obj{}
	for _, r := range s.vpnStaticRoutesLocked(self.network) {
		d := str(r, "destRange")
		if done[d] {
			continue
		}
		if tags := strsAny(r["tags"]); len(tags) > 0 && !anyIn(self.tags, tags) {
			continue
		}
		t := str(r, "nextHopVpnTunnel")
		to, ok := s.res[t]
		if !ok || hops[t] == "" || s.tunnelStateLocked(t, to).status != "ESTABLISHED" {
			continue
		}
		if cur, ok := best[d]; !ok || numOr(r, "priority", 1000) < numOr(cur, "priority", 1000) {
			best[d] = r
		}
	}
	var ds []string
	for d := range best {
		ds = append(ds, d)
	}
	sort.Strings(ds)
	for _, d := range ds {
		fmt.Fprintf(&b, "routevia %s %s\n", d, hops[str(best[d], "nextHopVpnTunnel")])
	}
	return b.String()
}

// tunnelCarriesLocked is whether network routes ip through tunnel.
func (s *Server) tunnelCarriesLocked(network, tunnel, ip string) bool {
	a := net.ParseIP(ip)
	for _, p := range s.tunnelRoutesLocked(network, tunnel) {
		if _, n, err := net.ParseCIDR(p); err == nil && n.Contains(a) {
			return true
		}
	}
	return false
}

// vpnTargetNetworkLocked is the network, across an ESTABLISHED tunnel of
// network, whose VM ip a Cloud DNS forwarding target can be (#2350): one
// network routes ip through the tunnel, and the peer network routes
// 35.199.192.0/19, where Cloud DNS's queries come from, back through the
// paired tunnel, as dns/docs/zones/forwarding-zones requires of an
// on-premises network ("routes to 35.199.192.0/19 ... through Cloud VPN
// tunnels or VLAN attachments in the same VPC network", read 2026-12-02).
func (s *Server) vpnTargetNetworkLocked(network, ip string) (string, bool) {
	for _, k := range s.sortedKeysLocked("/vpnTunnels/") {
		t := s.res[k]
		if s.tunnelNetworkLocked(t) != network {
			continue
		}
		st := s.tunnelStateLocked(k, t)
		if st.status != "ESTABLISHED" {
			continue
		}
		pnw := s.tunnelNetworkLocked(s.res[st.peer])
		if s.tunnelCarriesLocked(network, k, ip) && s.tunnelCarriesLocked(pnw, st.peer, DNSForwardingSource) {
			return pnw, true
		}
	}
	return "", false
}
