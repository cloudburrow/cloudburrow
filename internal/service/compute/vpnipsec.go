package compute

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/vmrelay"
)

// Cloud VPN over IPsec (#2383, round 2). An IKEv2 tunnel's endpoint pod
// runs cbvpnd (internal/ipsec, built into the GoBGP image by
// cmd/cloudburrow/computebgp.go) beside its vpc agent and gobgpd: IKEv2
// with the tunnel's shared secret, then ESP in UDP on port 4500 carrying
// the tunnel's packets, encrypted, through vpn0, a TUN device the daemon
// makes. The agent gives vpn0 the tunnel's address and routes through it
// what the network sends over the tunnel. Two kinds of peer:
//
//   - another tunnel of this instance (an HA tunnel naming the other's
//     gateway, or a Classic one the other's address): the endpoint of the
//     lower tunnel name initiates to the other's pod, the other answers;
//   - an on-premises site (UseOnPremSites, cmd/cloudburrow/onprem.go): a
//     container on its own Docker network that is the site's VPN router,
//     reached at its address on the kind network, whose interfaces'
//     addresses an external VPN gateway (or a Classic tunnel's peerIp)
//     names. The endpoint initiates; the site answers, and speaks BGP with
//     the router's peers over the tunnel.
//
// Each side's identity is its gateway interface's address
// (ID_IPV4_ADDR), as Google's is its public address. The tunnel's status
// is the daemon's: ESTABLISHED once IKE_AUTH made the ESP SAs,
// AUTHORIZATION_ERROR when either side's AUTH payload did not verify,
// NEGOTIATION_FAILURE when no proposal or traffic selector was agreed, and
// FIRST_HANDSHAKE while the peer does not answer. An IKEv1 tunnel between
// two of the instance's networks keeps round 1's VXLAN link (vpnpath.go),
// unencrypted; one to an on-premises site stays FIRST_HANDSHAKE, as its
// router speaks IKEv2 only (docs/gaps.md, "Cloud VPN").

// OnPremSite is an on-premises site's VPN router as Compute Engine sees
// it: its interfaces' public addresses, which an external VPN gateway's
// interfaces name, and where the tunnel endpoints reach it (its address
// on the kind cluster's Docker network; "" while it is not running).
type OnPremSite struct {
	Name      string
	PublicIPs []string
	Addr      string
	// CrossConnects are the Dedicated Interconnect connections whose
	// links reach the site's router (#2383, round 3, interconnectpath.go),
	// and Attachments the VLAN attachments the router is the customer
	// (on-premises) router of, as relative names.
	CrossConnects, Attachments []string
}

// UseOnPremSites sets where the on-premises sites come from. f is called
// with the server's lock held, so it must not call back into the server.
func (s *Server) UseOnPremSites(f func() []OnPremSite) {
	s.mu.Lock()
	s.onPremSites = f
	s.mu.Unlock()
}

// siteOfIPLocked is the on-premises site one of whose interfaces is ip.
func (s *Server) siteOfIPLocked(ip string) (OnPremSite, bool) {
	if s.onPremSites == nil || ip == "" {
		return OnPremSite{}, false
	}
	for _, site := range s.onPremSites() {
		for _, p := range site.PublicIPs {
			if p == ip {
				return site, true
			}
		}
	}
	return OnPremSite{}, false
}

// IKEState is what a tunnel endpoint's IKE daemon reported (internal/ipsec
// TunnelState), with when.
type IKEState struct {
	Status, Detail, Remote, IKE, ESP         string
	InPackets, OutPackets, InBytes, OutBytes uint64
	Seen                                     time.Time
}

// SetIKEState records tunnel's endpoint's IKE daemon's report.
func (s *Server) SetIKEState(tunnel string, st IKEState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ikeStates == nil {
		s.ikeStates = map[string]IKEState{}
	}
	if st.Seen.IsZero() {
		st.Seen = s.opts.Now()
	}
	s.ikeStates[tunnel] = st
}

// ikeStateLocked is tunnel's endpoint's last report, if it is recent and
// its pod still reports.
func (s *Server) ikeStateLocked(tunnel string) (IKEState, bool) {
	st, ok := s.ikeStates[tunnel]
	if !ok || s.opts.Now().Sub(st.Seen) > podFresh || !s.endpointFreshLocked(tunnel) {
		return IKEState{}, false
	}
	return st, true
}

// ikeDetail is the detailedStatus of an IKE daemon's status.
func ikeDetail(status string) string {
	switch status {
	case "ESTABLISHED":
		return detailEstablished
	case "AUTHORIZATION_ERROR":
		return detailAuth
	case "NEGOTIATION_FAILURE":
		return detailNegotiation
	}
	return detailHandshake
}

// tunnelIPsec is whether tunnel t is carried over IPsec: IKEv2.
func tunnelIPsec(t obj) bool { return numOr(t, "ikeVersion", 2) == 2 }

// tunnelLocalIDLocked is tunnel rel's own address: its HA gateway
// interface's, or its Classic gateway's.
func (s *Server) tunnelLocalIDLocked(t obj) string {
	if gw := str(t, "targetVpnGateway"); gw != "" {
		return s.classicGatewayIPLocked(gw)
	}
	g := s.res[str(t, "vpnGateway")]
	want := numOr(t, "vpnGatewayInterface", 0)
	for _, e := range sliceOf(g["vpnInterfaces"]) {
		if m := objOf(e); numOr(m, "id", 0) == want {
			return str(m, "ipAddress")
		}
	}
	return ""
}

// dnsSourceNet is where Cloud DNS's queries to forwarding targets come
// from, "35.199.192.0/19" (dns/docs/zones/forwarding-zones, read
// 2026-12-02).
var dnsSourceNet = cidrs("35.199.192.0/19")[0]

// tunnelDNSSource is the address of 35.199.192.0/19 tunnel's endpoint
// sends Cloud DNS's queries to on-premises targets from: one each, so the
// answer, which the site may route back through another tunnel of the
// network, finds its way (that tunnel's endpoint routes it on to this
// one over the segment).
func tunnelDNSSource(tunnel string) string {
	size := rangeSize(dnsSourceNet)
	return fromU32(ip4(dnsSourceNet.IP) + 1 + hash32("dns:"+tunnel)%(size-2)).String()
}

// googleCipher is the proposal-string fragment of each of Google's
// cipherSuite names that cbvpnd speaks (vpn/docs/concepts/supported-ike-ciphers,
// read 2026-12-02). The others are not served (docs/gaps.md).
var googleCipher = map[string]string{
	"AES-GCM-16-128": "aes128gcm16", "AES-GCM-16-256": "aes256gcm16", "AES-CBC-128": "aes128", "AES-CBC-256": "aes256",
	"PRF-HMAC-SHA2-256": "sha256", "PRF-HMAC-SHA2-384": "sha384", "HMAC-SHA2-256-128": "sha256",
	"Group-14": "modp2048", "Group-19": "ecp256", "Group-20": "ecp384", "Group-31": "x25519",
}

// ikeProposals are the IKE SA proposals of a tunnel's cipherSuite.phase1,
// in its order; nil (the daemon's defaults) when it has none; a single
// proposal no daemon knows when none of its ciphers is served, so the
// tunnel fails negotiation as it would against a peer of no common one.
func ikeProposals(cs obj) []string {
	p1 := objOf(cs["phase1"])
	if len(p1) == 0 {
		return nil
	}
	pick := func(k string, def ...string) []string {
		if l := strsAny(p1[k]); len(l) > 0 {
			return l
		}
		return def
	}
	var out []string
	for _, enc := range pick("encryption", "AES-GCM-16-256", "AES-GCM-16-128", "AES-CBC-256", "AES-CBC-128") {
		e, ok := googleCipher[enc]
		if !ok {
			continue
		}
		gcm := strings.Contains(e, "gcm")
		for _, prf := range pick("prf", "PRF-HMAC-SHA2-256") {
			pr, ok := googleCipher[prf]
			if !ok || (!gcm && pr != "sha256") {
				continue
			}
			if !gcm && !hasStr(pick("integrity", "HMAC-SHA2-256-128"), "HMAC-SHA2-256-128") {
				continue
			}
			for _, dh := range pick("dh", "Group-19", "Group-14") {
				g, ok := googleCipher[dh]
				if !ok || strings.HasPrefix(dh, "HMAC") || strings.HasPrefix(dh, "PRF") {
					continue
				}
				if gcm {
					out = append(out, e+"-prf"+pr+"-"+g)
				} else {
					out = append(out, e+"-sha256-"+g)
				}
			}
		}
	}
	if len(out) == 0 {
		return []string{"unserved-cipher-suite"}
	}
	return out
}

// espProposals are the CHILD SA proposals of cipherSuite.phase2, as
// ikeProposals.
func espProposals(cs obj) []string {
	p2 := objOf(cs["phase2"])
	if len(p2) == 0 {
		return nil
	}
	encs := strsAny(p2["encryption"])
	if len(encs) == 0 {
		encs = []string{"AES-GCM-16-256", "AES-GCM-16-128", "AES-CBC-256", "AES-CBC-128"}
	}
	integ := strsAny(p2["integrity"])
	var out []string
	for _, enc := range encs {
		e, ok := googleCipher[enc]
		if !ok {
			continue
		}
		if strings.Contains(e, "gcm") {
			out = append(out, e)
		} else if len(integ) == 0 || hasStr(integ, "HMAC-SHA2-256-128") {
			out = append(out, e+"-sha256")
		}
	}
	if len(out) == 0 {
		return []string{"unserved-cipher-suite"}
	}
	return out
}

// ikeTunnelConfig is one tunnel of cbvpnd's configuration (internal/ipsec
// TunnelConfig's JSON).
type ikeTunnelConfig struct {
	Name      string   `json:"name"`
	Initiator bool     `json:"initiator"`
	LocalID   string   `json:"localId"`
	RemoteID  string   `json:"remoteId"`
	Remote    string   `json:"remote,omitempty"`
	PSK       string   `json:"psk"`
	Device    string   `json:"device"`
	MTU       int      `json:"mtu,omitempty"`
	IKE       []string `json:"ike,omitempty"`
	ESP       []string `json:"esp,omitempty"`
	LocalTS   []string `json:"localTs,omitempty"`
	RemoteTS  []string `json:"remoteTs,omitempty"`
}

// vpnTunnelMTU is vpn0's MTU: Cloud VPN's 1460 less the ESP-in-UDP
// overhead (vpn/docs/concepts/mtu-considerations, read 2026-12-02: "the
// MTU of Cloud VPN tunnels is 1460 bytes"; the packets carried are those
// minus about 60 bytes of encapsulation).
const vpnTunnelMTU = 1400

// ipsecEndpointConfigLocked is the IPsec part of tunnel endpoint sp's
// configuration: the daemon's (ipsecconf, base64 JSON), vpn0's address
// (ipsec), the peer's address to keep on eth0 (ipsecpeer), its DNS
// source address (localaddr) and the other endpoints' of the network on
// the segment (routevia), and its table.
func (s *Server) ipsecEndpointConfigLocked(sp BGPSpeaker, peerPods []string) (string, string) {
	t := s.res[sp.Tunnel]
	tc := ikeTunnelConfig{Name: lastSeg(sp.Tunnel), LocalID: s.tunnelLocalIDLocked(t), PSK: str(t, "_sharedSecret"),
		Device: "vpn0", MTU: vpnTunnelMTU, IKE: ikeProposals(objOf(t["cipherSuite"])), ESP: espProposals(objOf(t["cipherSuite"]))}
	if l := strsAny(t["localTrafficSelector"]); len(l) > 0 {
		tc.LocalTS = l
	}
	if l := strsAny(t["remoteTrafficSelector"]); len(l) > 0 {
		tc.RemoteTS = l
	}
	peerAddr := ""
	// overIC is the encrypted attachment a tunnel's IKE and ESP ride
	// (#2419, interconnectipsec.go); gwIPs the gateway addresses an
	// encrypted attachment's endpoint forwards for.
	overIC := ""
	var gwIPs []string
	if sp.Attachment {
		// A VLAN attachment's emulated cross-connect (interconnectpath.go).
		tc, peerAddr = s.attachmentIKEConfigLocked(sp)
		if encryptedAttachment(t) {
			gwIPs = []string{}
		}
	} else if sp.Site != "" {
		tc.RemoteID, tc.Initiator = str(t, "peerIp"), true
		if att := s.tunnelAttachmentLocked(t); att != "" {
			// The site's VPN device, at its address over the attachment.
			overIC, peerAddr, tc.MTU = att, tc.RemoteID, vpnOverInterconnectMTU
		} else if site, ok := s.siteOfIPLocked(tc.RemoteID); ok {
			peerAddr = site.Addr
		}
	} else {
		u := s.res[sp.PeerTunnel]
		tc.RemoteID = s.tunnelLocalIDLocked(u)
		// The lower tunnel name initiates; the other answers whoever
		// proves the secret.
		tc.Initiator = sp.Tunnel < sp.PeerTunnel
		peerAddr = s.endpointPodLocked(sp.PeerTunnel)
		if len(tc.LocalTS) == 0 && len(tc.RemoteTS) == 0 {
			tc.LocalTS, tc.RemoteTS = strsAny(u["remoteTrafficSelector"]), strsAny(u["localTrafficSelector"])
		}
	}
	if tc.Initiator {
		tc.Remote = peerAddr
	}
	raw, _ := json.Marshal(map[string]any{"tunnels": []ikeTunnelConfig{tc}})
	var b strings.Builder
	fmt.Fprintf(&b, "ipsec %s\nipsecconf %s\n", sp.Local, base64.StdEncoding.EncodeToString(raw))
	hops := s.vpnHopsLocked()
	switch {
	case overIC != "":
		// From the gateway interface's address, through the attachment's
		// endpoint on the segment.
		fmt.Fprintf(&b, "localaddr %s/32\n", tc.LocalID)
		if hops[overIC] != "" {
			// A bare address: the agent keeps a vpc0 route whose "ip
			// route show" form starts its routevia line.
			fmt.Fprintf(&b, "routevia %s %s %s\n", peerAddr, hops[overIC], tc.LocalID)
		}
	case gwIPs != nil:
		var lines string
		lines, gwIPs = s.encryptedLinkRoutesLocked(sp, hops)
		b.WriteString(lines)
	case peerAddr != "":
		fmt.Fprintf(&b, "ipsecpeer %s\n", peerAddr)
	}
	for _, p := range s.tunnelRoutesLocked(sp.Network, sp.Tunnel) {
		if _, n, err := net.ParseCIDR(p); overIC != "" && err == nil && n.Contains(net.ParseIP(peerAddr)) {
			// Never the tunnel's own outer packets into the tunnel.
			continue
		}
		fmt.Fprintf(&b, "tunroute %s\n", p)
	}
	own := tunnelDNSSource(sp.Tunnel)
	fmt.Fprintf(&b, "localaddr %s/32\n", own)
	for _, o := range s.vpnSpeakersLocked() {
		if o.Tunnel != sp.Tunnel && o.Network == sp.Network && o.IPsec {
			// A bare address: the agent keeps a vpc0 route whose "ip
			// route show" form starts its routevia line.
			fmt.Fprintf(&b, "routevia %s %s\n", tunnelDNSSource(o.Tunnel), o.IP)
		}
	}
	relayText, prerouting := s.vpnEntryRelaysLocked(sp)
	b.WriteString(relayText)
	nft := ipsecEndpointNFT(peerPods, peerAddr, prerouting)
	if overIC != "" {
		nft = strings.Replace(nft, "    iifname != { \"vpc0\", \"vpn0\" } ip saddr "+peerAddr,
			"    iifname { \"vpc0\", \"lo\" } ip saddr "+peerAddr, 1)
	}
	if gwIPs != nil {
		// An encrypted attachment carries the gateways' packets only.
		only := "0.0.0.0/32"
		if len(gwIPs) > 0 {
			only = nftSet(gwIPs)
		}
		nft = strings.Replace(nft, "    iifname \"vpc0\" oifname \"vpn0\" accept\n    iifname \"vpn0\" oifname \"vpc0\" accept\n",
			"    iifname \"vpc0\" oifname \"vpn0\" ip saddr "+only+" accept\n    iifname \"vpn0\" oifname \"vpc0\" ip daddr "+only+" accept\n", 1)
	}
	return b.String(), nft
}

// vpnEntryPointsLocked are the inbound forwarding entry points an
// on-premises network reaches through tunnel endpoint sp: its network's,
// in its region ("queries ... through a Cloud VPN tunnel or VLAN
// attachment in the same region as the entry point",
// dns/docs/server-policies-overview, read 2026-12-02).
func (s *Server) vpnEntryPointsLocked(sp BGPSpeaker) []netip.Addr {
	var out []netip.Addr
	for _, a := range s.dnsEntryPointsLocked(sp.Network) {
		for k, o := range s.res {
			if strings.Contains(k, "/addresses/") && str(o, "address") == a.String() && regionOfScope(scopeOf(k)) == sp.Region {
				out = append(out, a)
				break
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Less(out[j]) })
	return out
}

// vpnEntryRelaysLocked are a tunnel endpoint's relays of on-premises DNS
// queries to its network's entry points (vpnEntryPointsLocked), as a VM's
// (vmrelay.go): a "relay"/"relayudp" line each, and the nat chain that
// sends what arrives on vpn0 for one of them to its local relay.
func (s *Server) vpnEntryRelaysLocked(sp BGPSpeaker) (text, nft string) {
	eps := s.vpnEntryPointsLocked(sp)
	if s.relay == nil || len(eps) == 0 {
		return "", ""
	}
	src, err := netip.ParseAddr(sp.IP)
	if err != nil {
		return "", ""
	}
	var b, n strings.Builder
	port := strconv.Itoa(s.relay.Port())
	if s.relayAt != nil {
		if h, p, err := net.SplitHostPort(s.relayAt()); err == nil {
			port = p
			fmt.Fprintf(&b, "relayhost %s\n", h)
		}
	}
	fmt.Fprintf(&b, "relayport %s\n", port)
	n.WriteString("  chain entry-points {\n    type nat hook prerouting priority -100; policy accept;\n")
	local := relayLocalBase
	for _, a := range eps {
		for _, udp := range []bool{false, true} {
			dst := netip.AddrPortFrom(a, 53)
			hdr := vmrelay.Encode(vmrelay.Header{Src: netip.AddrPortFrom(src, 0), Dst: dst, Token: sp.Token, UDP: udp})
			word, proto := "relay", "tcp"
			if udp {
				word, proto = "relayudp", "udp"
			}
			fmt.Fprintf(&b, "%s %d %s 53 %s\n", word, local, a, base64.StdEncoding.EncodeToString(hdr))
			fmt.Fprintf(&n, "    iifname \"vpn0\" ip daddr %s %s dport 53 dnat to 127.0.0.1:%d\n", a, proto, local)
			local++
		}
	}
	n.WriteString("  }\n")
	return b.String(), n.String()
}

// relayVPNEntryPointLocked is relayResolve's answer for a query an
// on-premises network sent through tunnel endpoint sp to an inbound
// entry point. It releases s.mu.
func (s *Server) relayVPNEntryPointLocked(sp BGPSpeaker, h vmrelay.Header) (netip.AddrPort, func(net.Conn) bool, error) {
	ok := false
	for _, a := range s.vpnEntryPointsLocked(sp) {
		ok = ok || a == h.Dst.Addr()
	}
	inbound := s.dnsInbound
	s.mu.Unlock()
	if !ok || h.Dst.Port() != 53 {
		return netip.AddrPort{}, nil, fmt.Errorf("%s is no inbound forwarding entry point of %s in %s", h.Dst, lastSeg(sp.Network), sp.Region)
	}
	addr := inbound(sp.Network)
	if addr == "" {
		return netip.AddrPort{}, nil, errors.New("no inbound forwarding listens for " + sp.Network)
	}
	udp := h.UDP
	return h.Src, func(c net.Conn) bool {
		go relayDNSQueries(addr, udp, c)
		return true
	}, nil
}

// ipsecEndpointNFT is an IPsec tunnel endpoint's table: from the cluster
// network it takes the segment's VXLAN and IKE and ESP in UDP (500, 4500)
// from its peer (an endpoint pod or a site; the initiator's answers are
// established anyway); from vpn0 BGP, ping and the entry points' relays
// (dnat'ed); it forwards between the segment and the tunnel, clamping
// TCP's MSS to vpn0's MTU.
func ipsecEndpointNFT(peerPods []string, peer, prerouting string) string {
	var b strings.Builder
	b.WriteString("table inet cloudburrow {\n")
	b.WriteString("  chain ingress {\n    type filter hook input priority filter; policy accept;\n")
	b.WriteString("    iifname \"lo\" accept\n    ct state established,related accept\n    ct state invalid drop\n")
	if len(peerPods) > 0 {
		b.WriteString("    iifname != { \"vpc0\", \"vpn0\" } ip saddr " + nftSet(peerPods) + " udp dport 4789 accept\n")
	}
	if peer != "" {
		b.WriteString("    iifname != { \"vpc0\", \"vpn0\" } ip saddr " + peer + " udp dport { 500, 4500 } accept comment \"IKE and ESP in UDP\"\n")
	}
	b.WriteString("    iifname \"vpn0\" tcp dport 179 accept comment \"BGP\"\n")
	b.WriteString("    iifname \"vpn0\" ct status dnat accept comment \"the entry points' relays\"\n")
	b.WriteString("    iifname { \"vpc0\", \"vpn0\" } icmp type echo-request accept\n")
	b.WriteString("    counter drop comment \"a Cloud VPN tunnel endpoint takes its tunnel, BGP and ping only\"\n  }\n")
	b.WriteString("  chain forward {\n    type filter hook forward priority filter; policy drop;\n")
	b.WriteString("    oifname \"vpn0\" tcp flags syn / syn,rst tcp option maxseg size set rt mtu\n")
	b.WriteString("    iifname \"vpc0\" oifname \"vpn0\" accept\n    iifname \"vpn0\" oifname \"vpc0\" accept\n  }\n")
	b.WriteString(prerouting)
	b.WriteString("}\n")
	return b.String()
}

// UseEndpointDial sets how a connection is opened from inside a tunnel's
// endpoint pod, from source (an address the endpoint holds) to addr.
func (s *Server) UseEndpointDial(f func(ctx context.Context, tunnel, source, addr string) (net.Conn, error)) {
	s.mu.Lock()
	s.endpointDial = f
	s.mu.Unlock()
}

// vpnSiteTargetLocked is the tunnel of network through which a Cloud DNS
// forwarding target ip on an on-premises network is reached: an
// ESTABLISHED IPsec tunnel to a site that the network routes ip through
// (a route its Cloud Router learned over the tunnel, or a static one).
// Whether the answer comes back is the site's business: it must route
// 35.199.192.0/19 through a tunnel of the network, as Google requires.
func (s *Server) vpnSiteTargetLocked(network, ip string) (string, bool) {
	for _, k := range s.sortedKeysLocked("/vpnTunnels/") {
		t := s.res[k]
		if s.tunnelNetworkLocked(t) != network || !tunnelIPsec(t) {
			continue
		}
		st := s.tunnelStateLocked(k, t)
		if st.status == "ESTABLISHED" && st.external && s.tunnelCarriesLocked(network, k, ip) {
			return k, true
		}
	}
	// Or a VLAN attachment whose link to the site is up (#2383, round 3),
	// but not an encrypted one, which carries its HA VPN gateways' IPsec
	// only (#2451): such a target is reached over the tunnels above.
	for _, k := range s.linkAttachmentsLocked() {
		if encryptedAttachment(s.res[k]) {
			continue
		}
		if s.linkNetworkLocked(k) == network && s.attachmentLinkUpLocked(k) && s.tunnelCarriesLocked(network, k, ip) {
			return k, true
		}
	}
	return "", false
}

// dialSiteTarget connects to port 53 of an on-premises forwarding target
// through tunnel's endpoint, from the endpoint's address of
// 35.199.192.0/19.
func (s *Server) dialSiteTarget(ctx context.Context, tunnel, ip string) (net.Conn, error) {
	s.mu.Lock()
	dial := s.endpointDial
	s.mu.Unlock()
	if dial == nil {
		return nil, errors.New("tunnel endpoints are not reachable here")
	}
	return dial(ctx, tunnel, tunnelDNSSource(tunnel), net.JoinHostPort(ip, "53"))
}
