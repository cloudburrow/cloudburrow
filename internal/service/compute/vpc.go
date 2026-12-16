package compute

import (
	"crypto/sha256"
	"fmt"
	"hash/fnv"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

// VM networking (#1968). Each VPC network is one VXLAN segment, its VNI
// derived from the network's ID, built inside the VMs' own network
// namespaces: every VM's guest makes a vxlan device (vpc0) holding its
// internal IP, with an on-link route for each of its network's subnet
// ranges, and a static neighbour and forwarding entry for each peer VM on
// the same network, whose VXLAN packets travel over the pods' own network
// to the peer's pod IP. A VM on another network has another VNI and no
// forwarding entry, so its packets never arrive.
//
// Each VM's guest agent polls GuestPrefix TOKEN/cloudburrow/vpc every two
// seconds, reporting its pod IP, and applies what it reads: the segment,
// its peers, the /etc/hosts lines of the network's internal DNS names
// (INSTANCE.ZONE.c.PROJECT.internal) and the nftables ruleset of the VPC
// firewall rules that apply to it, compiled here.

// vpcSuffix is the guest path the network configuration is read from.
const vpcSuffix = "cloudburrow/vpc"

// podFresh is how long a reported pod IP is used without a new report.
const podFresh = 30 * time.Second

// ClusterCIDRs are the kind cluster's pod and Service ranges (kind's
// defaults, which CloudBurrow's cluster keeps): traffic a VM sends there
// over its pod interface (the metadata server, the cluster DNS, the VXLAN
// underlay) is exempt from egress rules, as Google always allows the
// metadata server.
var ClusterCIDRs = []string{"10.244.0.0/16", "10.96.0.0/12"}

// PrivateRanges are the addresses a VM with neither an external IP nor a
// Cloud NAT gateway still reaches over its pod interface: RFC 1918's and
// the shared address space, where this machine's Docker networks and
// CloudBurrow's endpoints are. Every other address is the internet's.
var PrivateRanges = []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10"}

type podSeen struct {
	ip   string
	seen time.Time
}

// vniOf is a network's VXLAN network identifier: 24 bits, never 0.
func vniOf(networkID string) uint32 {
	h := fnv.New32a()
	h.Write([]byte(networkID))
	v := h.Sum32() & 0xffffff
	if v == 0 {
		v = 1
	}
	return v
}

// macOf is the MAC address a VM's vpc0 device takes: 42:01 and its internal
// IP, as Compute Engine's guests see 42:01 addresses.
func macOf(ip string) string {
	v4 := net.ParseIP(ip).To4()
	if v4 == nil {
		return ""
	}
	return fmt.Sprintf("42:01:%02x:%02x:%02x:%02x", v4[0], v4[1], v4[2], v4[3])
}

// vmNet is one instance's place on its network.
type vmNet struct {
	rel, name, zone, project string
	network, ip, sa          string
	ip6                      string // the interface's IPv6 address, if dual-stack (ipv6.go)
	gateway                  bool   // a Cloud Run gateway (gateways.go), not a VM
	speaker                  bool   // a Cloud Router interface's BGP speaker (bgpspeakers.go)
	master                   bool   // a Kubernetes Engine control plane's private endpoint (gkemasters.go)
	hw                       string // its MAC when not its address's (an Autopilot node's second address)
	tags                     []string
	running                  bool
	// noInternet is a VM whose primary interface has no external IP and
	// that no Cloud NAT gateway translates (#2140): it has no route to the
	// internet, as on Google.
	noInternet bool
	// relay6 are the IPv6 internal forwarding rule addresses the VM
	// reaches through its relay (vpcservices.go), which its egress
	// firewall rules apply to on lo.
	relay6 []string
	// nic is the interface's index (#2838): 0 for nic0, whose device is
	// vpc0; an additional interface nicN is on vpcN.
	nic int
	// subnet is the interface's subnetwork.
	subnet string
	// others are the VM's additional interfaces' devices on the data
	// path (vpc1 ...), which nic0's firewall table leaves to theirs.
	others []string
}

// dev is the guest's device of the interface: vpc0 for nic0, vpcN for
// nicN.
func (v vmNet) dev() string { return "vpc" + strconv.Itoa(v.nic) }

func vmNetOf(rel string, o obj) (vmNet, bool) {
	return vmNetOfNIC(rel, o, 0)
}

// vmNetOfNIC is the instance's place on the network of its interface i.
func vmNetOfNIC(rel string, o obj, i int) (vmNet, bool) {
	nics, _ := o["networkInterfaces"].([]any)
	if len(nics) <= i {
		return vmNet{}, false
	}
	nic, _ := nics[i].(map[string]any)
	v := vmNet{rel: rel, name: str(o, "name"), zone: lastSeg(str(o, "zone")), project: strings.Split(rel, "/")[1],
		network: str(nic, "network"), ip: str(nic, "networkIP"), running: str(o, "status") == stRunning, ip6: str(nic, "ipv6Address"),
		nic: i, subnet: str(nic, "subnetwork")}
	for _, a := range listOf(nic["ipv6AccessConfigs"]) {
		if ac, ok := a.(map[string]any); ok && v.ip6 == "" {
			v.ip6 = str(ac, "externalIpv6")
		}
	}
	if t, ok := o["tags"].(map[string]any); ok {
		v.tags = strsAny(t["items"])
	}
	if sas, _ := o["serviceAccounts"].([]any); len(sas) > 0 {
		sa, _ := sas[0].(map[string]any)
		v.sa = str(sa, "email")
	}
	return v, v.network != "" && v.ip != ""
}

func (v vmNet) fqdn() string { return v.name + "." + v.zone + ".c." + v.project + ".internal" }

// vmNetAny is vmNetOf, also for an IPv6-only interface (ipv6.go), which
// has an IPv6 address and no IPv4 one.
func vmNetAny(rel string, o obj) (vmNet, bool) {
	v, _ := vmNetOf(rel, o)
	return v, v.network != "" && (v.ip != "" || v.ip6 != "")
}

// mac is the MAC address v's vpc0 takes: of its IPv4 address (macOf), or,
// IPv6-only, 42:02 and four bytes of a hash of its IPv6 address, apart
// from every IPv4-derived one.
func (v vmNet) mac() string {
	if v.hw != "" {
		return v.hw
	}
	if v.ip != "" {
		return macOf(v.ip)
	}
	h := sha256.Sum256([]byte(v.ip6))
	return fmt.Sprintf("42:02:%02x:%02x:%02x:%02x", h[0], h[1], h[2], h[3])
}

// dnsIP is the address v's internal DNS name resolves to on its network:
// its IPv4 address, or its IPv6 one when it has none.
func (v vmNet) dnsIP() string {
	if v.ip != "" {
		return v.ip
	}
	return v.ip6
}

// serveVPC answers a guest's poll for its network configuration.
func (s *Server) serveVPC(w http.ResponseWriter, r *http.Request, inst obj) {
	s.mu.Lock()
	text, ok := s.vpcConfigLocked(inst, r.URL.Query().Get("pod"))
	s.mu.Unlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Metadata-Flavor", "Google")
	w.Header().Set("Content-Type", "text/plain")
	_, _ = w.Write([]byte(text))
}

// vpcConfigLocked is the configuration text of inst's guest, recording its
// reported pod IP.
func (s *Server) vpcConfigLocked(inst obj, pod string) (string, bool) {
	rel := str(inst, "selfLink")
	self, ok := vmNetAny(rel, inst)
	if !ok {
		return "", false
	}
	if nics := sliceOf(inst["networkInterfaces"]); len(nics) > 0 {
		nic, _ := nics[0].(map[string]any)
		self.noInternet = len(sliceOf(nic["accessConfigs"])) == 0 && !s.natInternetLocked(inst)
	}
	if s.pods == nil {
		s.pods = map[string]podSeen{}
	}
	if ip := net.ParseIP(pod).To4(); ip != nil {
		s.pods[rel] = podSeen{ip: ip.String(), seen: s.opts.Now()}
	}
	nw, ok := s.res[self.network]
	if !ok {
		return "", false
	}
	// An ACTIVE peering (#2140) puts the peer network's VMs and subnet
	// ranges beside the network's own: its subnet routes are exchanged, as
	// Google always exchanges them, and every network of a peering group
	// shares one VXLAN segment. Peering is not transitive: only directly
	// peered networks' VMs get forwarding entries and routes, so a third
	// network peered with the peer stays unreachable. The network's own
	// firewall rules still decide, and their source tags and service
	// accounts select its own VMs only, as Google's do across a peering.
	peered := s.peeredNetworksLocked(self.network)
	reach := map[string]bool{self.network: true}
	for _, n := range peered {
		reach[n] = true
	}
	// The subnets on-link: the network's and its peers', then the ranges
	// it imports through a Network Connectivity Center hub (#2400,
	// ncc.go), as its spokes' export filters leave them; a hybrid spoke's
	// endpoint routes the ranges of the VPC spokes it carries routes for.
	subnets, subnets6 := s.vpcSubnetsLocked(self.network, reach)
	ncc4, ncc6 := s.nccImportedRangesLocked(self.network)
	subnets, subnets6 = append(subnets, ncc4...), append(subnets6, ncc6...)
	_, isSpeaker := inst["_speaker"].(string)
	if isSpeaker {
		subnets = append(subnets, s.nccHybridRangesLocked(self.network)...)
	}
	sort.Strings(subnets)
	sort.Strings(subnets6)
	// A hub's VPC spokes reach each other's VMs, as peers do.
	for _, n := range s.nccImportedNetworksLocked(self.network) {
		reach[n] = true
	}
	members, reachable := s.vpcPeersLocked(self.network, reach)
	_, isGateway := inst["_gateway"].(string)
	natKey, isNAT := inst["_natGateway"].(string)
	self.gateway = isGateway || isNAT
	self.speaker = isSpeaker
	// And the next hops of the hub's dynamic routes, or, on such a next
	// hop, the VMs it carries them for (ncc.go).
	for _, v := range s.nccHybridPeersLocked(self) {
		if !hasVMNet(reachable, v.rel) {
			reachable = append(reachable, v)
		}
	}
	mtu := 1460
	if v, ok := nw["mtu"].(float64); ok && v > 0 {
		mtu = int(v)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "vni %d\nmtu %d\n", vniOf(s.segmentIDLocked(self.network, str(nw, "id"))), mtu)
	if self.ip != "" {
		// An IPv6-only interface has no IPv4 address and no IPv4 route.
		fmt.Fprintf(&b, "addr %s\n", self.ip)
		for _, c := range subnets {
			fmt.Fprintf(&b, "route %s\n", c)
		}
		// Dynamic routes Cloud Router learned (bgpspeakers.go).
		b.WriteString(s.routeViaLocked(self))
		if isGateway && !isNAT {
			// A Cloud Run gateway (connector or Direct VPC egress) follows
			// them as a VM does (#2417), so what Cloud Run sends to a
			// learned prefix (GatewayRanges) reaches an on-premises site
			// through a tunnel or attachment, as its traffic does on Google.
			g := self
			g.gateway = false
			b.WriteString(s.routeViaLocked(g))
		}
		// Kubernetes Engine nodes' pod ranges (gkenodes.go).
		b.WriteString(s.gkePodRoutesLocked(self, reach, ""))
		// Policy-based routes (#2400, ncc.go).
		b.WriteString(s.pbrLinesLocked(self, inst))
	}
	fmt.Fprintf(&b, "mac %s\n", self.mac())
	selfGlobal := s.globalDNSLocked(self.project, inst)
	if s.internalDNS && !self.gateway && !self.speaker {
		// The search domains Google's DHCP gives a VM of zonal or global
		// DNS (compute/docs/internal-dns, read 2026-12-02; clouddns4.go).
		fmt.Fprintf(&b, "search %s\n", self.searchDomains(selfGlobal))
	}
	if self.ip6 != "" {
		// IPv6 on the same segment (ipv6.go): the guest's address, the
		// network's dual-stack /64s on-link, and each peer's address.
		fmt.Fprintf(&b, "addr6 %s\n", self.ip6)
		for _, c := range subnets6 {
			fmt.Fprintf(&b, "route6 %s\n", c)
		}
		// Dual-stack Kubernetes Engine nodes' IPv6 pod ranges (#2486).
		b.WriteString(s.gkePodRoutes6Locked(self, reach))
	}
	var peerPods []string
	now := s.opts.Now()
	for _, m := range reachable {
		// Internal DNS records are nic0's only ("Compute Engine creates
		// internal DNS A and PTR records only for the primary internal IPv4
		// address of nic0", multiple-interfaces-concepts, #2838).
		if m.network == self.network && m.nic == 0 && !m.gateway && !m.speaker && !m.master && (!s.internalDNS || m.rel == rel) {
			// Internal DNS names are the network's own: a peer's are not
			// shared without DNS peering, as on Google. With Cloud DNS
			// answering them (SetInternalDNS), only the VM's own name is
			// in /etc/hosts, as Google's guest environment writes it, so a
			// private zone of a peer's name wins, as on Google (#2350).
			names := m.fqdn() + " " + m.name
			if m.rel == rel && selfGlobal {
				// Global DNS: the guest's own name is its global one.
				names = m.globalFQDN() + " " + names
			}
			fmt.Fprintf(&b, "host %s %s\n", m.dnsIP(), names)
		}
		if m.rel == rel || !m.running {
			continue
		}
		if p, ok := s.pods[m.rel]; ok && now.Sub(p.seen) < podFresh {
			// Each family only where both ends have it; peer6 carries the
			// pod too, for an IPv6-only end's forwarding entry.
			if m.ip != "" && self.ip != "" {
				fmt.Fprintf(&b, "peer %s %s %s\n", m.ip, m.mac(), p.ip)
			}
			if m.ip6 != "" && self.ip6 != "" {
				fmt.Fprintf(&b, "peer6 %s %s %s\n", m.ip6, m.mac(), p.ip)
			}
			peerPods = append(peerPods, p.ip)
		}
	}
	relayText, relayChain := s.relayConfigLocked(self, str(inst, "_guestToken"), reach)
	b.WriteString(relayText)
	// What the VM relay (#2160) carries itself, with the VM's identity:
	// those stay out of the DNAT chain and relay6 (#2481), which keep the
	// rest.
	relayed := map[string]bool{}
	if relayChain != "" {
		for _, v := range s.relayVIPsLocked(self, reach) {
			if !v.udp {
				relayed[v.dst.String()] = true
			}
		}
	}
	hook := "output"
	var table, nicTables string
	var extras []vmNet
	if isNAT {
		// A Cloud NAT gateway's pod translates (natgateways.go).
		var lines string
		lines, table = s.natPodConfigLocked(natKey, peerPods)
		b.WriteString(lines)
		hook = ""
	} else if self.gateway {
		// A gateway forwards (gateways.go): what it carries leaves for the
		// internet only through Cloud NAT, as a VM without an external IP.
		g := s.gateways[inst["_gateway"].(string)]
		internet := g != nil && g.AllTraffic && s.natInternetLocked(obj{"zone": inst["zone"],
			"networkInterfaces": []any{obj{"network": g.Network, "subnetwork": g.Subnetwork}}})
		b.WriteString("forward\n")
		table = gatewayNFT(self, peerPods, internet)
		if g != nil && g.Worker {
			// A Dataflow job's workers (workergateways.go): the network's
			// egress rules that apply to them decide what they reach.
			table = workerGatewayNFT(self, members, peerPods, s.firewallsOfLocked(self.network))
		}
		hook = "prerouting"
	} else if vpn, _ := inst["_vpn"].(string); self.speaker && vpn != "" {
		// A Cloud VPN tunnel's endpoint (#2383, vpnpath.go).
		var lines string
		if sp, ok := s.speakerOfKeyLocked(vpn); ok {
			lines, table = s.vpnEndpointConfigLocked(sp, peerPods)
		} else {
			table = vpnEndpointNFT(peerPods, "")
		}
		b.WriteString(lines)
		hook = ""
	} else if self.speaker {
		table = speakerNFT(peerPods)
	} else {
		// Cloud NAT's route to the internet (natgateways.go): until its
		// gateway's pod runs, the VM has none, as without Cloud NAT.
		natConf := s.natVMConfigLocked(inst, self)
		if nics := sliceOf(inst["networkInterfaces"]); natConf == "" && len(nics) > 0 && len(sliceOf(objOf(nics[0])["accessConfigs"])) == 0 {
			self.noInternet = true
		}
		// IPv6 internal load balancers (vpcservices.go): through relay6.
		for _, v := range s.vpcServicesLocked(self, reach) {
			if v.v6 && self.ip6 != "" && !relayed[net.JoinHostPort(v.ip, strconv.Itoa(v.port))] {
				fmt.Fprintf(&b, "relay6 %s %d %s\n", v.ip, v.port, v.to)
				if !hasStr(self.relay6, v.ip) {
					self.relay6 = append(self.relay6, v.ip)
				}
			}
		}
		// Private services access and Cloud SQL's Private Service Connect
		// endpoints (#2141).
		var eps []PrivateService
		if s.opts.PrivateServices != nil {
			eps = s.opts.PrivateServices(self.network)
		}
		eps = append(eps, s.pscEndpointsLocked(self.network, regionOfZone(self.zone))...)
		// An IPv6 Private Service Connect endpoint (#2543): through relay6,
		// to its producer's IPv4 target, on a dual-stack VM; its address
		// on lo is subject to the egress rules below.
		for _, l := range pscRelay6(eps) {
			if self.ip6 == "" || relayed[net.JoinHostPort(l.ip, strconv.Itoa(l.port))] {
				continue
			}
			fmt.Fprintf(&b, "relay6 %s %d %s\n", l.ip, l.port, l.to)
			if !hasStr(self.relay6, l.ip) {
				self.relay6 = append(self.relay6, l.ip)
			}
		}
		// The VM's additional interfaces (#2838): each its own device,
		// segment, routes, peers and firewall table.
		var nicText string
		var nicPods []string
		extras = s.extraNICNetsLocked(rel, inst)
		for _, x := range extras {
			text, nt, pods := s.nicConfigLocked(x)
			nicText += text
			nicTables += nt
			self.others = append(self.others, x.dev())
			for _, p := range pods {
				if !hasStr(peerPods, p) && !hasStr(nicPods, p) {
					nicPods = append(nicPods, p)
				}
			}
		}
		b.WriteString(nicText)
		// The VPC firewall rules and the firewall policies (#2359,
		// fwpolicyeval.go), in Google's evaluation order; the pod interface
		// takes the underlay of every interface's peers.
		table = firewallStagesNFT(self, members, s.fwStagesLocked(self, "INGRESS", members),
			s.fwStagesLocked(self, "EGRESS", members), append(append([]string{}, peerPods...), nicPods...))
		table = withPrivateServices(table, eps, relayText != "")
		// The DNS records Cloud SQL's automation makes for its automatic
		// endpoints in the network (#2348), in the same /etc/hosts block
		// as the internal DNS names.
		// With Cloud DNS answering them (AutomatedPSCRecords, #2350 round
		// 4) they are its records, as on Google, and not the guest's.
		if !s.internalDNS {
			b.WriteString(endpointHosts(eps))
		}
		b.WriteString(natConf)
	}
	b.WriteString("nft\n")
	svcs := s.vpcServicesLocked(self, reach)
	if relayChain != "" {
		kept := svcs[:0]
		for _, sv := range svcs {
			if !relayed[net.JoinHostPort(sv.ip, strconv.Itoa(sv.port))] {
				kept = append(kept, sv)
			}
		}
		svcs = kept
	}
	if svc := servicesNFT(svcs, hook); hook != "" && svc != "" {
		// Internal load balancers and endpoints (vpcservices.go), in the
		// same table, before its closing brace.
		table = strings.TrimSuffix(table, "}\n") + svc + "}\n"
	}
	if relayChain != "" && hook == "output" {
		table = strings.TrimSuffix(table, "}\n") + relayChain + "}\n"
	}
	if !self.gateway && !self.speaker && !isNAT {
		// Packet Mirroring (#2562, packetmirroring.go): its own table,
		// after the firewall's, which the guest replaces with it.
		table += nicTables
		table += s.mirrorNFTLocked(self, inst, extras...)
	}
	b.WriteString(table)
	return b.String(), true
}

// nicConfigLocked is the guest's configuration of the VM's additional
// interface v (#2838): its "nic N VNI MTU ADDR MAC" line, its routes
// ("nicroute N CIDR") and peers ("nicpeer N IP MAC POD"), its firewall
// table (inet cloudburrow-nicN), and its peers' pod IPs.
//
// As on Google (vpc/docs/multiple-interfaces-concepts and
// troubleshoot-multiple-interfaces, read 2026-12-16), the interface is on
// its own network, with that network's firewall rules and policies; the
// default route stays nic0's ("The DHCP server programs a default route
// only on the primary interface"), and the interface gets the route of
// its own subnet only, so an address of its network outside that subnet
// is reached only through a route the guest adds ("From another subnet or
// a peered network, you may need to configure routes on the VM"): every
// peer of the network has its neighbour and forwarding entry for one.
func (s *Server) nicConfigLocked(v vmNet) (text, table string, pods []string) {
	nw := s.res[v.network]
	mtu := 1460
	if m, ok := nw["mtu"].(float64); ok && m > 0 {
		mtu = int(m)
	}
	reach := map[string]bool{v.network: true}
	for _, n := range s.peeredNetworksLocked(v.network) {
		reach[n] = true
	}
	members, reachable := s.vpcPeersLocked(v.network, reach)
	var b strings.Builder
	fmt.Fprintf(&b, "nic %d %d %d %s %s\n", v.nic, vniOf(s.segmentIDLocked(v.network, str(nw, "id"))), mtu, v.ip, v.mac())
	if c := str(s.res[v.subnet], "ipCidrRange"); c != "" {
		fmt.Fprintf(&b, "nicroute %d %s\n", v.nic, c)
	}
	now := s.opts.Now()
	for _, m := range reachable {
		if m.rel == v.rel || !m.running || m.ip == "" {
			continue
		}
		if p, ok := s.pods[m.rel]; ok && now.Sub(p.seen) < podFresh {
			fmt.Fprintf(&b, "nicpeer %d %s %s %s\n", v.nic, m.ip, m.mac(), p.ip)
			if !hasStr(pods, p.ip) {
				pods = append(pods, p.ip)
			}
		}
	}
	table = nicFirewallNFT(v, members, s.fwStagesLocked(v, "INGRESS", members), s.fwStagesLocked(v, "EGRESS", members))
	return b.String(), table, pods
}

// nicFirewallNFT is an additional interface's firewall table (#2838),
// table inet cloudburrow-nicN: the rules of its network that apply to the
// VM, in Google's order, on its device only ("Firewall rules are unique to
// each network interface"); nic0's table leaves the device to it.
func nicFirewallNFT(self vmNet, members []vmNet, inStages, egStages []fwStage) string {
	dev := strconv.Quote(self.dev())
	var b strings.Builder
	b.WriteString("table inet cloudburrow-nic" + strconv.Itoa(self.nic) + " {\n")
	fwPolicyChainsNFT(&b, self, inStages, egStages)
	b.WriteString("  chain ingress {\n    type filter hook input priority filter; policy accept;\n")
	b.WriteString("    iifname != " + dev + " accept\n    ct state established,related accept\n    ct state invalid drop\n")
	fwIngressNFT(&b, inStages, members)
	b.WriteString("    counter drop comment \"implied deny ingress\"\n  }\n")
	b.WriteString("  chain egress {\n    type filter hook output priority filter; policy accept;\n")
	b.WriteString("    oifname != " + dev + " accept\n    ct state established,related accept\n")
	fwEgressNFT(&b, self, egStages)
	b.WriteString("    accept comment \"implied allow egress\"\n  }\n}\n")
	return b.String()
}

// vpcPeersLocked are the members of network (its VMs, Cloud Run's
// gateways, Cloud Router's speakers, Cloud NAT's gateways' pods and
// Kubernetes Engine's nodes) and the members of every network of reach,
// each sorted by name.
func (s *Server) vpcPeersLocked(network string, reach map[string]bool) (members, reachable []vmNet) {
	for k, o := range s.res {
		if !strings.Contains(k, "/instances/") {
			continue
		}
		if v, ok := vmNetAny(k, o); ok && reach[v.network] {
			reachable = append(reachable, v)
			if v.network == network {
				members = append(members, v)
			}
		}
		// A VM's additional interfaces on the data path (#2838), each a
		// member of its own network.
		for _, v := range s.extraNICNetsLocked(k, o) {
			if reach[v.network] {
				reachable = append(reachable, v)
				if v.network == network {
					members = append(members, v)
				}
			}
		}
	}
	// Cloud Run's gateways (gateways.go) are members too, so are Cloud
	// Router's BGP speakers (bgpspeakers.go) and Kubernetes Engine's
	// nodes (gkenodes.go).
	for _, l := range [][]vmNet{s.gatewayVMNetsLocked(), s.speakerVMNetsLocked(), s.gkeNodeVMNetsLocked(), s.gkeMasterVMNetsLocked()} {
		for _, v := range l {
			if reach[v.network] {
				reachable = append(reachable, v)
				if v.network == network {
					members = append(members, v)
				}
			}
		}
	}
	// And Cloud NAT gateways' pods (natgateways.go), of their own network.
	for _, v := range s.natVMNetsLocked() {
		if v.network == network {
			reachable = append(reachable, v)
			members = append(members, v)
		}
	}
	byRel := func(l []vmNet) func(i, j int) bool {
		return func(i, j int) bool {
			if l[i].rel != l[j].rel {
				return l[i].rel < l[j].rel
			}
			return l[i].nic < l[j].nic
		}
	}
	sort.Slice(members, byRel(members))
	sort.Slice(reachable, byRel(reachable))
	return members, reachable
}

// extraNICNetsLocked are the VM o's additional interfaces (nic1 ...) on
// the VPC data path (#2838): each an IPv4 interface on a network that
// exists and whose VXLAN segment (segmentIDLocked) no lower interface of
// the VM is on. Google's multiple network interfaces
// (vpc/docs/multiple-interfaces-concepts, read 2026-12-16): "Each network
// interface must use a unique subnet in a VPC network", each with its own
// routes and firewall rules. Two interfaces of one VM on one segment (the
// same network, or networks peered or joined by a Network Connectivity
// Center hub, which share a segment) would need two VXLAN devices of one
// VNI, which Linux refuses on one port: the later interface stays off the
// data path (#3020).
func (s *Server) extraNICNetsLocked(rel string, o obj) []vmNet {
	nics := sliceOf(o["networkInterfaces"])
	if len(nics) < 2 {
		return nil
	}
	if _, isGateway := o["_gateway"]; isGateway {
		return nil
	}
	segs := map[string]bool{}
	var out []vmNet
	for i := range nics {
		v, ok := vmNetOfNIC(rel, o, i)
		if i == 0 && v.network == "" {
			return nil
		}
		if i > 0 && !ok {
			continue // an IPv6-only additional interface (#3020)
		}
		nw, ok := s.res[v.network]
		if !ok {
			continue
		}
		seg := s.segmentIDLocked(v.network, str(nw, "id"))
		if segs[seg] {
			continue
		}
		segs[seg] = true
		if i > 0 {
			out = append(out, v)
		}
	}
	return out
}

// vpcSubnetsLocked are the IPv4 ranges on-link on network (its and its
// ACTIVE peers' subnets', connectors' ranges no subnet holds) and its
// IPv6 ones (a peer's only over a dual-stack peering), sorted.
func (s *Server) vpcSubnetsLocked(network string, reach map[string]bool) (subnets, subnets6 []string) {
	for k, o := range s.res {
		if strings.Contains(k, "/subnetworks/") && reach[str(o, "network")] {
			if c := str(o, "ipCidrRange"); c != "" {
				subnets = append(subnets, c)
			}
			if c := str(o, "ipv6CidrRange"); c != "" && (str(o, "network") == network || s.dualStackPeeringLocked(network, str(o, "network"))) {
				// A peer network's IPv6 ranges only over a dual-stack peering.
				subnets6 = append(subnets6, c)
			}
		}
	}
	subnets = append(subnets, s.gatewayRangesLocked(reach)...)
	// Kubernetes Engine control planes' /28s, over GKE's peering.
	subnets = append(subnets, s.gkeMasterRangesLocked(reach)...)
	sort.Strings(subnets)
	sort.Strings(subnets6)
	return subnets, subnets6
}

// peeredNetworksLocked are the networks network has an ACTIVE peering
// with (#2140), sorted.
func (s *Server) peeredNetworksLocked(network string) []string {
	o, ok := s.res[network]
	if !ok {
		return nil
	}
	var out []string
	for _, e := range s.peeringsLocked(o) {
		if m, _ := e.(map[string]any); str(m, "state") == "ACTIVE" && !isGooglePeering(m) {
			out = append(out, Rel(str(m, "network"), ""))
		}
	}
	sort.Strings(out)
	return out
}

// segmentIDLocked is the ID the VXLAN segment of network's peering group
// (with the networks of its Network Connectivity Center hub, #2400) is
// numbered by: the network's own when it has no ACTIVE peering, else
// that of the group's first network by name, so every network of the group
// shares one segment.
func (s *Server) segmentIDLocked(network, own string) string {
	seen := map[string]bool{network: true}
	queue := []string{network}
	for len(queue) > 0 {
		n := queue[0]
		queue = queue[1:]
		for _, p := range append(s.peeredNetworksLocked(n), s.nccHubNeighborsLocked(n)...) {
			if !seen[p] {
				if _, ok := s.res[p]; ok {
					seen[p] = true
					queue = append(queue, p)
				}
			}
		}
	}
	if len(seen) == 1 {
		return own
	}
	first := ""
	for n := range seen {
		if first == "" || n < first {
			first = n
		}
	}
	return str(s.res[first], "id")
}

// firewallsOfLocked is the network's enabled firewall rules.
func (s *Server) firewallsOfLocked(network string) []obj {
	var out []obj
	for k, o := range s.res {
		if strings.Contains(k, "/global/firewalls/") && str(o, "network") == network && o["disabled"] != true {
			out = append(out, o)
		}
	}
	return out
}

// fwRule is a firewall rule as the compiler orders it.
type fwRule struct {
	o    obj
	prio int
	deny bool
	// logSet is the nftables set a Kubernetes Engine node notes the rule's
	// TCP and UDP connections in, for Firewall Rules Logging
	// (gkenodes.go); "" for none.
	logSet string
}

// appliesTo is whether the rule's targets include v: every instance when
// it names no target tags or service accounts.
func appliesTo(o obj, v vmNet) bool {
	tt, ts := strsAny(o["targetTags"]), strsAny(o["targetServiceAccounts"])
	if len(tt) == 0 && len(ts) == 0 {
		return true
	}
	for _, t := range tt {
		if hasStr(v.tags, t) {
			return true
		}
	}
	return v.sa != "" && hasStr(ts, v.sa)
}

// nftDevs is a list of devices as an nftables anonymous set of names.
func nftDevs(l []string) string {
	q := make([]string, len(l))
	for i, d := range l {
		q[i] = strconv.Quote(d)
	}
	return nftSet(q)
}

// nftSet is a list of addresses or ports as an nftables anonymous set.
func nftSet(l []string) string { return "{ " + strings.Join(l, ", ") + " }" }

// protoMatch is an allowed or denied entry as an nftables match: "" for
// all protocols.
func protoMatch(e map[string]any) string {
	p := strings.ToLower(str(e, "IPProtocol"))
	num := map[string]string{"tcp": "tcp", "udp": "udp", "icmp": "icmp", "esp": "esp", "ah": "ah", "sctp": "sctp", "ipip": "4",
		"6": "tcp", "17": "udp", "1": "icmp", "132": "sctp"}
	if p == "all" {
		return ""
	}
	name, ok := num[p]
	if !ok {
		if n, err := strconv.Atoi(p); err == nil {
			name = strconv.Itoa(n)
		} else {
			return "meta l4proto 255"
		}
	}
	m := "meta l4proto " + name
	if ports := strsAny(e["ports"]); len(ports) > 0 {
		m += " th dport " + nftSet(ports)
	}
	return m
}

// firewallNFT compiles the rules that apply to self into an nftables
// ruleset, as https://docs.cloud.google.com/firewall/docs/firewalls
// evaluates them: stateful (replies of an allowed connection pass), the
// rule of the lowest priority number deciding, a deny winning over an
// allow of the same priority, an ingress rule's sources the union of its
// sourceRanges and the primary internal IPs of the instances its source
// tags or service accounts select, and the implied rules at the end: deny
// every other ingress, allow every other egress. Ingress is filtered on
// vpc0, the VPC interface; the pod interface accepts only the VXLAN
// underlay from the network's peers (so a VM cannot be reached around its
// firewall at its pod IP). Egress is filtered on vpc0 and on the pod
// interface, except to the cluster's own ranges.
func firewallNFT(self vmNet, members []vmNet, rules []obj, peerPods []string) string {
	in := []fwStage{{vpc: vpcRulesFor(self, rules, "INGRESS")}}
	eg := []fwStage{{vpc: vpcRulesFor(self, rules, "EGRESS")}}
	return firewallStagesNFT(self, members, in, eg, peerPods)
}

// vpcRulesFor are the VPC firewall rules of direction dir that apply to
// self, in their evaluation order: priority, a deny before an allow of the
// same priority, then name.
func vpcRulesFor(self vmNet, rules []obj, dir string) []fwRule {
	var out []fwRule
	for _, o := range rules {
		if (str(o, "direction") == "EGRESS") != (dir == "EGRESS") || !appliesTo(o, self) {
			continue
		}
		p, _ := o["priority"].(float64)
		out = append(out, fwRule{o: o, prio: int(p), deny: len(sliceOf(o["denied"])) > 0})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].prio != out[j].prio {
			return out[i].prio < out[j].prio
		}
		if out[i].deny != out[j].deny {
			return out[i].deny
		}
		return str(out[i].o, "name") < str(out[j].o, "name")
	})
	return out
}

// firewallStagesNFT is the guest's firewall table: the ingress and egress
// steps in their evaluation order (fwpolicyeval.go), the VPC firewall
// rules inline and each firewall policy a chain of its own that the base
// chain jumps to.
func firewallStagesNFT(self vmNet, members []vmNet, inStages, egStages []fwStage, peerPods []string) string {
	var b strings.Builder
	b.WriteString("table inet cloudburrow {\n")
	fwPolicyChainsNFT(&b, self, inStages, egStages)
	b.WriteString("  chain ingress {\n    type filter hook input priority filter; policy accept;\n")
	b.WriteString("    iifname \"lo\" accept\n")
	if len(self.others) > 0 {
		// The additional interfaces' own tables filter them (#2838).
		b.WriteString("    iifname " + nftDevs(self.others) + " accept\n")
	}
	b.WriteString("    ct state established,related accept\n    ct state invalid drop\n")
	if len(peerPods) > 0 {
		b.WriteString("    iifname != \"vpc0\" ip saddr " + nftSet(peerPods) + " udp dport 4789 accept\n")
	}
	b.WriteString("    iifname != \"vpc0\" drop\n")
	fwIngressNFT(&b, inStages, members)
	b.WriteString("    counter drop comment \"implied deny ingress\"\n  }\n")
	b.WriteString("  chain egress {\n    type filter hook output priority filter; policy accept;\n")
	if len(self.relay6) > 0 {
		// An IPv6 internal load balancer's address is on lo (relay6): the
		// egress rules below apply to it as to any VPC destination.
		// (An ip6 match never matches IPv4, which lo still accepts.)
		b.WriteString("    oifname \"lo\" meta nfproto ipv4 accept\n")
		b.WriteString("    oifname \"lo\" ip6 daddr != " + nftSet(self.relay6) + " accept\n")
	} else {
		b.WriteString("    oifname \"lo\" accept\n")
	}
	if len(self.others) > 0 {
		b.WriteString("    oifname " + nftDevs(self.others) + " accept\n")
	}
	b.WriteString("    ct state established,related accept\n")
	b.WriteString("    oifname != \"vpc0\" ip daddr " + nftSet(append([]string{"169.254.169.254"}, ClusterCIDRs...)) + " accept\n")
	if len(peerPods) > 0 {
		// The VXLAN underlay to the peers outside the cluster's pod range
		// (Kubernetes Engine's nodes, gkenodes.go) is the network's own.
		b.WriteString("    oifname != \"vpc0\" ip daddr " + nftSet(peerPods) + " udp dport 4789 accept\n")
	}
	if self.noInternet {
		// No external IP and no Cloud NAT (#2140): nothing but private
		// addresses (this machine's own networks, where CloudBurrow's APIs
		// are served) is reachable, whatever the egress rules allow.
		b.WriteString("    oifname != \"vpc0\" ip daddr != " + nftSet(PrivateRanges) + " counter drop comment \"no external IP and no Cloud NAT\"\n")
	}
	fwEgressNFT(&b, self, egStages)
	b.WriteString("    accept comment \"implied allow egress\"\n  }\n}\n")
	return b.String()
}

// fwPolicyChainsNFT writes the firewall policies' chains of the ingress
// and egress steps.
func fwPolicyChainsNFT(b *strings.Builder, self vmNet, inStages, egStages []fwStage) {
	b.WriteString(fpLogSetsNFT(self, append(append([]fwStage{}, inStages...), egStages...)))
	for i, st := range inStages {
		if st.policy != nil {
			b.WriteString(fpChainNFT(self, st, "INGRESS", fpChainName("INGRESS", i)))
		}
	}
	for i, st := range egStages {
		if st.policy != nil {
			b.WriteString(fpChainNFT(self, st, "EGRESS", fpChainName("EGRESS", i)))
		}
	}
}

// fwIngressNFT writes the ingress steps in their order: a jump to each
// policy's chain, the VPC firewall rules inline.
func fwIngressNFT(b *strings.Builder, inStages []fwStage, members []vmNet) {
	for i, st := range inStages {
		if st.policy != nil {
			b.WriteString("    jump " + fpChainName("INGRESS", i) + "\n")
			continue
		}
		vpcIngressNFT(b, st.vpc, members)
	}
}

// fwEgressNFT writes the egress steps in their order.
func fwEgressNFT(b *strings.Builder, self vmNet, egStages []fwStage) {
	for i, st := range egStages {
		if st.policy != nil {
			b.WriteString("    jump " + fpChainName("EGRESS", i) + "\n")
			continue
		}
		vpcEgressNFT(b, self, st.vpc)
	}
}

// vpcEgressNFT writes the egress VPC firewall rules' lines.
func vpcEgressNFT(b *strings.Builder, self vmNet, eg []fwRule) {
	writeEgressRules(b, self, eg, "")
}

// vpcIngressNFT writes the ingress VPC firewall rules' lines.
func vpcIngressNFT(b *strings.Builder, in []fwRule, members []vmNet) {
	writeIngressRules(b, members, in, "", false)
}

// fwRulesFor are the ingress and egress VPC firewall rules that apply to
// self, each in the order they are evaluated (vpcRulesFor).
func fwRulesFor(self vmNet, rules []obj) (in, eg []fwRule) {
	return vpcRulesFor(self, rules, "INGRESS"), vpcRulesFor(self, rules, "EGRESS")
}

// writeIngressRules writes the ingress rules in (vpcRulesFor's) as
// nftables rules, each match after prefix: their sourceRanges, and the
// addresses of members with their sourceTags or sourceServiceAccounts;
// with original, destinationRanges match the connection's destination
// before a gateway's DNAT (workerGatewayNFT).
func writeIngressRules(b *strings.Builder, members []vmNet, in []fwRule, prefix string, original bool) {
	for _, r := range in {
		src := strsAny(r.o["sourceRanges"])
		tags, sas := strsAny(r.o["sourceTags"]), strsAny(r.o["sourceServiceAccounts"])
		for _, m := range members {
			if (len(tags) > 0 && anyIn(m.tags, tags)) || (len(sas) > 0 && m.sa != "" && hasStr(sas, m.sa)) {
				if m.ip != "" {
					src = append(src, m.ip)
				}
				if m.ip6 != "" {
					src = append(src, m.ip6)
				}
			}
		}
		if len(src) == 0 {
			continue // source tags no instance has: matches nothing
		}
		// Each family's ranges match that family's packets only (ipv6.go).
		dst := strsAny(r.o["destinationRanges"])
		for _, fam := range []bool{false, true} {
			fsrc, fdst := byFamily(src, fam), byFamily(dst, fam)
			if len(fsrc) == 0 || (len(dst) > 0 && len(fdst) == 0) {
				continue
			}
			kw := map[bool]string{false: "ip", true: "ip6"}[fam]
			match := kw + " saddr " + nftSet(fsrc)
			if len(fdst) > 0 {
				if original {
					match += " ct original " + kw + " daddr " + nftSet(fdst)
				} else {
					match += " " + kw + " daddr " + nftSet(fdst)
				}
			}
			writeEntries(b, r, prefix+match)
		}
	}
}

// writeEgressRules writes the egress rules eg (fwRulesFor's) of self as
// nftables rules, each match after prefix.
func writeEgressRules(b *strings.Builder, self vmNet, eg []fwRule, prefix string) {
	for _, r := range eg {
		dst := strsAny(r.o["destinationRanges"])
		src := strsAny(r.o["sourceRanges"])
		for _, fam := range []bool{false, true} {
			fdst, fsrc := byFamily(dst, fam), byFamily(src, fam)
			kw := map[bool]string{false: "ip", true: "ip6"}[fam]
			switch {
			case len(dst) == 0 && fam && self.ip6 == "":
				continue // no IPv6 here to send from
			case len(dst) == 0:
				fdst = []string{map[bool]string{false: "0.0.0.0/0", true: "::/0"}[fam]}
			case len(fdst) == 0:
				continue
			}
			if len(src) > 0 && len(fsrc) == 0 {
				continue
			}
			// The original destination: an internal load balancer's or
			// endpoint's address, before vpcservices.go's rewrite.
			match := prefix + "ct original " + kw + " daddr " + nftSet(fdst)
			if len(fsrc) > 0 {
				match += " " + kw + " saddr " + nftSet(fsrc)
			}
			writeEntries(b, r, match)
		}
	}
}

// withPrivateServices adds the private services access endpoints to the
// guest's ruleset (#2141): a connection to an endpoint's address and port
// is sent on to its target, over the VM's pod interface, before the
// firewall's egress chain sees it.
//
// With relayed set (the guest has the VM relay), a forward with a Relay is
// left to the relay's chain (relayVIPsLocked) and not translated here.
func withPrivateServices(fw string, eps []PrivateService, relayed bool) string {
	var lines []string
	targets := map[string]bool{}
	for _, e := range eps {
		if net.ParseIP(e.IP).To4() == nil || net.ParseIP(e.TargetIP).To4() == nil || e.Port <= 0 || e.TargetPort <= 0 {
			continue
		}
		lines = append(lines, fmt.Sprintf("    ip daddr %s tcp dport %d dnat ip to %s:%d comment %q\n", e.IP, e.Port, e.TargetIP, e.TargetPort, e.Name))
		for _, x := range e.ExtraPorts {
			if x > 0 {
				lines = append(lines, fmt.Sprintf("    ip daddr %s tcp dport %d dnat ip to %s:%d comment %q\n", e.IP, x, e.TargetIP, x, e.Name))
			}
		}
		targets[e.TargetIP] = true
		for _, f := range e.Forwards {
			if f.Port <= 0 || f.TargetPort <= 0 || net.ParseIP(f.TargetIP).To4() == nil || (relayed && f.Relay != nil) {
				continue
			}
			lines = append(lines, fmt.Sprintf("    ip daddr %s tcp dport %d dnat ip to %s:%d comment %q\n", e.IP, f.Port, f.TargetIP, f.TargetPort, e.Name))
			targets[f.TargetIP] = true
		}
	}
	if len(lines) == 0 {
		return fw
	}
	end := strings.LastIndex(fw, "}")
	if end < 0 {
		return fw
	}
	// An endpoint in one of the VM's own subnets is first routed out its
	// VPC interface, from its VPC address, which the cluster cannot answer:
	// once sent on to the cluster, the connection leaves from the pod's.
	var ts []string
	for t := range targets {
		ts = append(ts, t)
	}
	sort.Strings(ts)
	return fw[:end] + "  chain private-services {\n    type nat hook output priority -100; policy accept;\n" +
		strings.Join(lines, "") + "  }\n" +
		"  chain private-services-source {\n    type nat hook postrouting priority 100; policy accept;\n" +
		"    ip daddr { " + strings.Join(ts, ", ") + " } ct status dnat masquerade\n  }\n" + fw[end:]
}

// pscRelay6 are the address, port and IPv4 target of each IPv6 endpoint
// of eps (#2543), its main port, extra ports and forwards, for the
// guest's relay6: nftables cannot rewrite an IPv6 destination to an IPv4
// one, so withPrivateServices leaves them out.
func pscRelay6(eps []PrivateService) []vpcService {
	var out []vpcService
	add := func(e PrivateService, port int, ip string, to int) {
		if port > 0 && to > 0 && net.ParseIP(ip).To4() != nil {
			out = append(out, vpcService{ip: e.IP, port: port, to: net.JoinHostPort(ip, strconv.Itoa(to)), what: e.Name, v6: true})
		}
	}
	for _, e := range eps {
		if ip := net.ParseIP(e.IP); ip == nil || ip.To4() != nil {
			continue
		}
		add(e, e.Port, e.TargetIP, e.TargetPort)
		for _, x := range e.ExtraPorts {
			add(e, x, e.TargetIP, x)
		}
		for _, f := range e.Forwards {
			add(e, f.Port, f.TargetIP, f.TargetPort)
		}
	}
	return out
}

// endpointHosts are the guest's host lines for the endpoints' DNS names.
func endpointHosts(eps []PrivateService) string {
	var b strings.Builder
	for _, e := range eps {
		if net.ParseIP(e.IP) == nil || len(e.DNSNames) == 0 {
			continue
		}
		fmt.Fprintf(&b, "host %s %s\n", e.IP, strings.Join(e.DNSNames, " "))
	}
	return b.String()
}

func writeEntries(b *strings.Builder, r fwRule, match string) {
	entries, verdict := sliceOf(r.o["allowed"]), "accept"
	if r.deny {
		entries, verdict = sliceOf(r.o["denied"]), "drop"
	}
	comment := str(r.o, "name") + " priority " + strconv.Itoa(r.prio)
	for _, e := range entries {
		em, _ := e.(map[string]any)
		line := match
		pm := protoMatch(em)
		if pm != "" {
			line += " " + pm
		}
		if r.logSet != "" && !strings.HasPrefix(strings.TrimPrefix(match, "ct original "), "ip6 ") && !strings.Contains(match, " ip6 ") {
			// Firewall Rules Logging records TCP and UDP connections only.
			note := " add @" + r.logSet + " { ip saddr . th sport . ip daddr . th dport . meta l4proto }"
			switch p := strings.ToLower(str(em, "IPProtocol")); {
			case pm == "":
				fmt.Fprintf(b, "    %s meta l4proto { tcp, udp }%s %s comment %q\n", line, note, verdict, comment)
			case p == "tcp" || p == "udp" || p == "6" || p == "17":
				line += note
			}
		}
		fmt.Fprintf(b, "    %s %s comment %q\n", line, verdict, comment)
	}
}

func sliceOf(v any) []any {
	l, _ := v.([]any)
	return l
}

func anyIn(have, want []string) bool {
	for _, w := range want {
		if hasStr(have, w) {
			return true
		}
	}
	return false
}

// VMAddress is a running VM's internal IP on its network and the pod IP
// its guest last reported (#2194): Filestore makes the VM's NFS traffic
// arrive from its internal IP, so export options' ip_ranges match it.
type VMAddress struct {
	Network, InternalIP, PodIP string
}

// VMAddresses are the running VMs whose guests reported their pod IP
// recently.
func (s *Server) VMAddresses() []VMAddress {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.opts.Now()
	var out []VMAddress
	for k, o := range s.res {
		if !strings.Contains(k, "/instances/") {
			continue
		}
		v, ok := vmNetOf(k, o)
		if !ok || !v.running {
			continue
		}
		if p, ok := s.pods[k]; ok && now.Sub(p.seen) < podFresh {
			out = append(out, VMAddress{Network: v.network, InternalIP: v.ip, PodIP: p.ip})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PodIP < out[j].PodIP })
	return out
}

// hasVMNet is whether l has the member rel.
func hasVMNet(l []vmNet, rel string) bool {
	for _, v := range l {
		if v.rel == rel {
			return true
		}
	}
	return false
}
