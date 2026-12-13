package compute

import (
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"net"
	"net/netip"
	"sort"
	"strconv"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/vmrelay"
)

// A VM's connections to load balancers and Secure Web Proxy gateways at
// their VPC addresses (#2160), relayed with the VM's own identity
// (internal/vmrelay). Each guest is told, in its network configuration
// (vpc.go), the relay's port on this machine and every VPC address and
// port it may reach: the forwarding rules of the load balancers its
// network (or, for an external one, any network) has, and the Secure Web
// Proxy gateways of its network (Options.Gateways). Its nftables redirect
// each to a local relay, which opens a connection to the relay's port with
// a PROXY protocol version 2 header holding the instance's internal IP,
// the address it dialled, and its guest token. relayResolve trusts that
// header only when the token is a running instance's and the source is
// that instance's internal IP, and hands the connection to the rule's (or
// gateway's) listener as from that IP, which authorization policies'
// source resources and Secure Web Proxy's source.matchServiceAccount() and
// source.matchTag() map to the instance's service account and secure tags.

// RelayGateways are Secure Web Proxy's gateways as a VM's guest reaches
// them.
type RelayGateways interface {
	// RelayAddresses are the address:port pairs of the gateways on network
	// (projects/P/global/networks/N).
	RelayAddresses(network string) []netip.AddrPort
	// RelayInject hands c to the listener of the gateway on network at
	// dst; false when there is none.
	RelayInject(network string, dst netip.AddrPort, c net.Conn) bool
}

// UseGateways sets Options.Gateways after New, before Start.
func (s *Server) UseGateways(g RelayGateways) { s.opts.Gateways = g }

// RelayAddr is the relay's bound address (host:port), "" when it does not
// listen: the address this machine publishes to the cluster for it.
func (s *Server) RelayAddr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.relay == nil {
		return ""
	}
	return s.relay.Addr()
}

// UseRelayAddress sets how a guest reaches the relay: the in-cluster
// host:port this machine publishes it at, "" when unknown (the guest then
// uses its metadata host and the relay's port).
func (s *Server) UseRelayAddress(f func() string) {
	s.mu.Lock()
	s.relayAt = f
	s.mu.Unlock()
}

// relayLocalBase is the first local port a guest's relays listen on (at
// 127.0.0.1), one per VPC address and port.
const relayLocalBase = 47000

// maxRelays bounds how many VPC addresses and ports one guest relays.
const maxRelays = 256

// relayVIP is one VPC address, port and protocol a guest relays.
type relayVIP struct {
	dst   netip.AddrPort
	udp   bool
	local int
}

// relayVIPsLocked are the VPC addresses and ports self's guest relays,
// sorted, each with its local port: the load-balancing forwarding rules
// it reaches (TCP and, #2180, UDP), the Private Service Connect endpoints
// of its own network whose service attachment publishes a load balancer
// (endpoints are not reachable over peering), and the Secure Web Proxy
// gateways of its networks.
func (s *Server) relayVIPsLocked(self vmNet, reach map[string]bool) []relayVIP {
	type key struct {
		dst netip.AddrPort
		udp bool
	}
	seen := map[key]bool{}
	var vips []relayVIP
	add := func(a netip.AddrPort, udp bool) {
		k := key{a, udp}
		// An IPv6 address only for a dual-stack VM, an IPv4 one for one
		// with an IPv4 address (#2481).
		fam := (a.Addr().Is4() && self.ip != "") || (a.Addr().Is6() && self.ip6 != "")
		if !fam || a.Addr().IsLoopback() || a.Addr().IsUnspecified() || seen[k] {
			return
		}
		seen[k] = true
		vips = append(vips, relayVIP{dst: a, udp: udp})
	}
	for k, o := range s.res {
		if !strings.Contains(k, "/forwardingRules/") {
			continue
		}
		rule := o
		if o["_lb"] != true {
			if str(o, "network") != self.network {
				continue
			}
			var ok bool
			if rule, ok = s.pscProducerRuleLocked(o); !ok {
				continue
			}
		} else if !s.ruleReachableLocked(o, reach) {
			continue
		}
		kind := s.ruleKindLocked(rule)
		if kind == "" {
			continue
		}
		// An IPv6 rule's IPAddress is a /96 (ruleIPv6Locked).
		ip, err := netip.ParseAddr(strings.TrimSuffix(str(o, "IPAddress"), "/96"))
		if err != nil {
			continue
		}
		if o["_lb"] != true {
			for _, p := range rulePorts(rule) {
				add(netip.AddrPortFrom(ip, uint16(p)), kind == "udp")
			}
			continue
		}
		for _, p := range s.lbRulePortsLocked(k, rule) {
			add(netip.AddrPortFrom(ip, uint16(p.port)), p.udp)
		}
	}
	if g := s.opts.Gateways; g != nil {
		for n := range reach {
			for _, a := range g.RelayAddresses(n) {
				add(a, false)
			}
		}
	}
	// The relayed ports of Private Service Connect endpoints of its own
	// network: a Cloud SQL instance's 3307 (#2348).
	for _, ps := range s.pscEndpointsLocked(self.network, regionOfZone(self.zone)) {
		ip, err := netip.ParseAddr(ps.IP)
		if err != nil {
			continue
		}
		for _, f := range ps.Forwards {
			if f.Relay != nil && f.Port > 0 {
				add(netip.AddrPortFrom(ip, uint16(f.Port)), false)
			}
		}
	}
	// Cloud DNS's inbound entry points of its own network (#2350, round
	// 5), over UDP and TCP.
	for _, a := range s.dnsEntryPointsLocked(self.network) {
		add(netip.AddrPortFrom(a, 53), false)
		add(netip.AddrPortFrom(a, 53), true)
	}
	sort.Slice(vips, func(i, j int) bool {
		if c := vips[i].dst.Compare(vips[j].dst); c != 0 {
			return c < 0
		}
		return !vips[i].udp && vips[j].udp
	})
	if len(vips) > maxRelays {
		vips = vips[:maxRelays]
	}
	for i := range vips {
		vips[i].local = relayLocalBase + i
	}
	return vips
}

// startRelay opens the relay's listener beside the API's, on a port this
// machine chooses.
func (s *Server) startRelay() {
	if s.opts.VMs == nil || s.relay != nil {
		return
	}
	host := s.opts.RelayBind
	if host == "" {
		host = "127.0.0.1"
	}
	r, err := vmrelay.Listen(net.JoinHostPort(host, "0"), s.relayResolve)
	if err != nil {
		log.Printf("compute: the VM relay cannot listen: %v", err)
		return
	}
	r.Refused = func(err error) { log.Printf("compute: a VM's relayed connection was refused: %v", err) }
	s.mu.Lock()
	s.relay = r
	s.mu.Unlock()
}

func (s *Server) stopRelay() {
	s.mu.Lock()
	r := s.relay
	s.relay = nil
	s.mu.Unlock()
	if r != nil {
		_ = r.Close()
	}
}

// pscProducerRuleLocked is the load balancer's forwarding rule a Private
// Service Connect endpoint (a forwarding rule whose target is a service
// attachment) reaches: its attachment's targetService, while the
// endpoint's connection is ACCEPTED.
func (s *Server) pscProducerRuleLocked(endpoint obj) (obj, bool) {
	att := str(endpoint, "target")
	if !strings.Contains(att, "/serviceAttachments/") || str(endpoint, "pscConnectionStatus") != "ACCEPTED" {
		return nil, false
	}
	a, ok := s.res[att]
	if !ok {
		return nil, false
	}
	r, ok := s.res[str(a, "targetService")]
	if !ok || r["_lb"] != true {
		return nil, false
	}
	return r, true
}

// ruleReachableLocked is whether a VM on one of the reach networks reaches
// a load-balancing forwarding rule: an internal one on its own (or a
// peered) network, an external one from any.
func (s *Server) ruleReachableLocked(o obj, reach map[string]bool) bool {
	if o["isMirroringCollector"] == true {
		// A packet mirroring collector (#2562) takes mirrored traffic
		// only: "Any non-mirrored traffic that is sent to the load
		// balancer is dropped" (packet-mirroring).
		return false
	}
	if !strings.HasPrefix(str(o, "loadBalancingScheme"), "INTERNAL") {
		return true
	}
	n := str(o, "network")
	if n == "" {
		if sub, ok := s.res[str(o, "subnetwork")]; ok {
			n = str(sub, "network")
		}
	}
	return reach[n]
}

// relayConfigLocked is the relay's part of a guest's configuration: the
// relay's port, a "relay LOCAL ADDRESS PORT HEADER" line per VPC address
// and TCP port ("relayudp ..." per UDP port; HEADER the PROXY header,
// base64), and the nftables chain that redirects each to its local relay.
func (s *Server) relayConfigLocked(self vmNet, token string, reach map[string]bool) (text, nft string) {
	if s.relay == nil || token == "" {
		return "", ""
	}
	src, err := netip.ParseAddr(self.ip)
	if err != nil || !src.Is4() {
		src = netip.Addr{}
	}
	// A dual-stack VM's IPv6 rules are relayed from its IPv6 address
	// (#2481).
	src6, err := netip.ParseAddr(self.ip6)
	if err != nil || !src6.Is6() {
		src6 = netip.Addr{}
	}
	if !src.IsValid() && !src6.IsValid() {
		return "", ""
	}
	vips := s.relayVIPsLocked(self, reach)
	var b, n strings.Builder
	port, host := strconv.Itoa(s.relay.Port()), ""
	if s.relayAt != nil {
		if h, p, err := net.SplitHostPort(s.relayAt()); err == nil {
			host, port = h, p
		}
	}
	fmt.Fprintf(&b, "relayport %s\n", port)
	if host != "" {
		fmt.Fprintf(&b, "relayhost %s\n", host)
	}
	for _, v := range vips {
		from := src
		if v.dst.Addr().Is6() {
			from = src6
		}
		hdr := vmrelay.Encode(vmrelay.Header{Src: netip.AddrPortFrom(from, 0), Dst: v.dst, Token: token, UDP: v.udp})
		word := "relay"
		if v.udp {
			word = "relayudp"
		}
		fmt.Fprintf(&b, "%s %d %s %d %s\n", word, v.local, v.dst.Addr(), v.dst.Port(), base64.StdEncoding.EncodeToString(hdr))
	}
	n.WriteString("  chain relay {\n    type nat hook output priority -100; policy accept;\n")
	for _, v := range vips {
		proto := "tcp"
		if v.udp {
			proto = "udp"
		}
		// An IPv6 one is redirected to ::1, where its local relay listens
		// too (the guest's vpc agent, #2481).
		fam := "ip"
		if v.dst.Addr().Is6() {
			fam = "ip6"
		}
		fmt.Fprintf(&n, "    %s daddr %s %s dport %d redirect to :%d\n", fam, v.dst.Addr(), proto, v.dst.Port(), v.local)
	}
	n.WriteString("  }\n")
	return b.String(), n.String()
}

// relayResolve authenticates a relayed connection: its token must be a
// running instance's, its source that instance's internal IP, and its
// destination a forwarding rule, Private Service Connect endpoint or
// gateway the instance's network reaches over the header's protocol. The
// instance's egress firewall rules then decide it (relayfirewall.go).
func (s *Server) relayResolve(h vmrelay.Header) (netip.AddrPort, func(net.Conn) bool, error) {
	s.mu.Lock()
	var inst obj
	for k, o := range s.res {
		if strings.Contains(k, "/instances/") && str(o, "_guestToken") == h.Token {
			inst = o
			break
		}
	}
	var self vmNet
	if inst == nil {
		// An on-premises network's query to an inbound forwarding entry
		// point, through a Cloud VPN tunnel's endpoint (#2383, round 2,
		// vpnipsec.go).
		if sp, ok := s.speakerByTokenLocked(h.Token); ok && sp.Tunnel != "" && sp.IP == h.Src.Addr().String() {
			return s.relayVPNEntryPointLocked(sp, h)
		}
		// A Kubernetes Engine node's relay (gkenoderelay.go), for the
		// node or one of its pods.
		var err error
		if inst, self, err = s.gkeNodeRelayIdentityLocked(h.Token, h.Src.Addr()); err != nil {
			s.mu.Unlock()
			if errors.Is(err, errNoToken) {
				return netip.AddrPort{}, nil, errors.New("the guest token is no running instance's")
			}
			return netip.AddrPort{}, nil, err
		}
	} else {
		if str(inst, "status") != stRunning {
			s.mu.Unlock()
			return netip.AddrPort{}, nil, errors.New("the guest token is no running instance's")
		}
		var ok bool
		self, ok = vmNetOf(str(inst, "selfLink"), inst)
		// Its IPv6 address for an IPv6 destination (#2481).
		if !ok || (self.ip != h.Src.Addr().String() && (self.ip6 == "" || self.ip6 != h.Src.Addr().String())) {
			s.mu.Unlock()
			return netip.AddrPort{}, nil, fmt.Errorf("the source %s is not the instance's internal IP", h.Src.Addr())
		}
	}
	reach := map[string]bool{self.network: true}
	for _, n := range s.peeredNetworksLocked(self.network) {
		reach[n] = true
	}
	var rule string
	src := h.Src
	for k, o := range s.res {
		if !strings.Contains(k, "/forwardingRules/") || strings.TrimSuffix(str(o, "IPAddress"), "/96") != h.Dst.Addr().String() {
			continue
		}
		target, rk := o, k
		if o["_lb"] != true {
			// A Private Service Connect endpoint of the instance's own
			// network: the producer's load balancer sees the connection
			// from the endpoint's address in the attachment's NAT subnet.
			p, ok := s.pscProducerRuleLocked(o)
			if !ok || str(o, "network") != self.network {
				continue
			}
			nat, ok := s.pscNATAddressLocked(o, s.res[str(o, "target")])
			if !ok {
				continue
			}
			target, rk = p, str(p, "selfLink")
			if rk == "" {
				rk = str(s.res[str(o, "target")], "targetService")
			}
			if (s.ruleKindLocked(target) == "udp") != h.UDP {
				continue
			}
			for _, port := range rulePorts(target) {
				if port == int(h.Dst.Port()) {
					rule, src = rk, netip.AddrPortFrom(nat, h.Src.Port())
				}
			}
			continue
		}
		if !s.ruleReachableLocked(o, reach) {
			continue
		}
		for _, p := range s.lbRulePortsLocked(rk, target) {
			if p.port == int(h.Dst.Port()) && p.udp == h.UDP {
				rule, src = rk, h.Src
			}
		}
	}
	// A relayed port of a Private Service Connect endpoint of the
	// instance's own network (#2348): handed to its receiver once the
	// egress firewall allows it.
	var pscRelay func(net.Conn) bool
	if rule == "" && !h.UDP {
		for _, ps := range s.pscEndpointsLocked(self.network, regionOfZone(self.zone)) {
			if ps.IP != h.Dst.Addr().String() {
				continue
			}
			for _, f := range ps.Forwards {
				if f.Relay != nil && f.Port == int(h.Dst.Port()) {
					pscRelay, rule = f.Relay, ps.Name
				}
			}
		}
	}
	var gwNet string
	if rule == "" && !h.UDP {
		if g := s.opts.Gateways; g != nil {
			for n := range reach {
				for _, a := range g.RelayAddresses(n) {
					if a == h.Dst {
						gwNet = n
					}
				}
			}
		}
	}
	if rule == "" && gwNet == "" && h.Dst.Port() == 53 {
		for _, a := range s.dnsEntryPointsLocked(self.network) {
			if a == h.Dst.Addr() {
				return s.relayDNSEntryPointLocked(inst, self, h)
			}
		}
	}
	if rule == "" && gwNet == "" {
		s.mu.Unlock()
		return netip.AddrPort{}, nil, errors.New("nothing the instance reaches is at " + h.Dst.Addr().String() + ":" +
			strconv.Itoa(int(h.Dst.Port())) + "/" + h.Proto())
	}
	// A Kubernetes Engine node reaches the internet as its own traffic
	// does here (gkenodes.go: under its egress rules, whatever its
	// access configs), so only a VM needs an external IP or Cloud NAT.
	if nics := sliceOf(inst["networkInterfaces"]); len(nics) > 0 && !isGKENodeObj(inst) && !h.Dst.Addr().IsPrivate() && !inRanges(h.Dst.Addr(), PrivateRanges) {
		nic, _ := nics[0].(map[string]any)
		if h.Dst.Addr().Is6() {
			// An external IPv6 address is reached from the VM's own
			// external IPv6 address (ipv6AccessConfigs, #2481): Cloud
			// NAT and IPv4 access configs carry IPv4 only.
			if len(sliceOf(nic["ipv6AccessConfigs"])) == 0 {
				s.mu.Unlock()
				return netip.AddrPort{}, nil, fmt.Errorf("the instance has no external IPv6 address, so %s is not reachable", h.Dst)
			}
		} else if len(sliceOf(nic["accessConfigs"])) == 0 && !s.natInternetLocked(inst) {
			s.mu.Unlock()
			return netip.AddrPort{}, nil, fmt.Errorf("the instance has no external IP and no Cloud NAT, so %s is not reachable", h.Dst)
		}
	}
	fw := s.egressFirewallLocked(inst, self, h.Src, h.Dst, h.Proto())
	// Firewall policy rules that target an internal Application Load
	// Balancer's or internal proxy Network Load Balancer's forwarding rule
	// (#2359, fwpolicylb.go), once the client's egress allows it.
	var lb fpLBDecision
	if fr, ok := s.res[rule]; ok && fw.allow && !h.UDP && str(fr, "loadBalancingScheme") == "INTERNAL_MANAGED" && src == h.Src {
		lb = s.fpLBDecideLocked(fr, inst, self, h.Src, h.Dst)
	} else {
		lb.allow = true
	}
	s.mu.Unlock()
	s.writeFirewallLog(fw.log)
	s.writeFirewallLog(lb.log)
	if !lb.allow {
		return netip.AddrPort{}, nil, fmt.Errorf("the rule of priority %v of firewall policy %s denies %s %s to load balancer %s",
			lb.rule["priority"], fpLabel(lb.policy), self.name, h.Proto(), h.Dst)
	}
	if !fw.allow && fw.policy != nil {
		return netip.AddrPort{}, nil, fmt.Errorf("the rule of priority %v of firewall policy %s denies %s %s to %s",
			fw.rule["priority"], fpLabel(fw.policy), self.name, h.Proto(), h.Dst)
	}
	if !fw.allow {
		return netip.AddrPort{}, nil, fmt.Errorf("the egress firewall rule %s (priority %v) denies %s %s to %s",
			str(fw.rule, "name"), fw.rule["priority"], self.name, h.Proto(), h.Dst)
	}
	if pscRelay != nil {
		return src, pscRelay, nil
	}
	if gwNet != "" {
		g := s.opts.Gateways
		return src, func(c net.Conn) bool { return g.RelayInject(gwNet, h.Dst, c) }, nil
	}
	if h.UDP {
		port := int(h.Dst.Port())
		return src, func(c net.Conn) bool {
			go s.relayUDPFlow(rule, port, src, c)
			return true
		}, nil
	}
	p := s.lb
	p.mu.Lock()
	var inj *vmrelay.Listener
	if rl := p.listeners[rule]; rl != nil {
		for _, l := range rl.ls {
			if l.rulePort == int(h.Dst.Port()) && l.inj != nil {
				inj = l.inj
			}
		}
	}
	p.mu.Unlock()
	if inj == nil {
		return netip.AddrPort{}, nil, fmt.Errorf("forwarding rule %s does not listen on port %d", rule, h.Dst.Port())
	}
	return src, inj.Inject, nil
}

// inRanges is whether one of the CIDRs holds a.
func inRanges(a netip.Addr, cidrs []string) bool {
	for _, c := range cidrs {
		if p, err := netip.ParsePrefix(c); err == nil && p.Contains(a) {
			return true
		}
	}
	return false
}
