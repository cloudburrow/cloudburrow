package compute

import (
	"fmt"
	"net"
	"sort"
	"strings"
)

// Network Connectivity Center (#2400) on the VPC data plane. The Network
// Connectivity API (internal/service/networkconnectivity) works out what
// each hub's spokes exchange and sets it here (SetNCC); Compute Engine
// never calls it back. What it sets:
//
//   - each VPC spoke's imports: the other spokes' networks whose subnet
//     ranges reach it through the hub's route tables, after their export
//     filters (concepts/vpc-spokes-overview, spoke-filters-overview,
//     re-read 2026-12-02). A VM of the spoke gets an on-link route for each
//     imported range and a forwarding entry for each VM of those networks,
//     as an ACTIVE peering gives (vpc.go), and every network of a hub
//     shares one VXLAN segment, as a peering group does;
//   - each VPC spoke's hybrid spokes: the routing VPC networks whose Cloud
//     Routers learn routes over the spokes' tunnels, VLAN attachments and
//     router appliances. Those routes are the spoke's Network Connectivity
//     Center dynamic routes (concepts/dynamic-route-exchange-with-vpc-
//     spokes): programmed in the hybrid spoke's region, or every region
//     when the routing network's dynamic routing mode is GLOBAL, through
//     the tunnel's or attachment's endpoint on the routing network, which
//     in turn reaches the spoke's VMs;
//   - each hybrid spoke link's advertisements: the hub's subnet ranges its
//     include import ranges admit, which its Cloud Router advertises to the
//     peer beside its own network's subnets.

// NCCState is what Network Connectivity Center's hubs exchange.
type NCCState struct {
	// Imports are, by VPC spoke network, the networks it reaches through
	// its hub and the ranges of each it imports.
	Imports map[string][]NCCImport
	// Hybrid are, by VPC spoke network, the hybrid spokes whose dynamic
	// routes it imports.
	Hybrid map[string][]NCCHybrid
	// Advertise are, by hybrid spoke link (a VPN tunnel's, VLAN
	// attachment's or router appliance instance's relative name), the
	// hub's subnet ranges the link's Cloud Router advertises.
	Advertise map[string][]string
	// Hub is, by network (a VPC spoke's or a hybrid spoke's routing
	// network), the hub it is connected to.
	Hub map[string]string
}

// NCCImport is a network a VPC spoke reaches through its hub.
type NCCImport struct {
	Network string
	Ranges  []string
}

// NCCHybrid is a hybrid spoke as a VPC spoke imports its routes.
type NCCHybrid struct {
	// Network is the routing VPC network the links are in.
	Network string
	// Links are the spoke's VPN tunnels or VLAN attachments.
	Links []string
	// Appliances are its router appliance instances' addresses.
	Appliances []string
}

// SetNCC replaces the Network Connectivity Center state.
func (s *Server) SetNCC(st NCCState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ncc = st
}

// nccImportedNetworksLocked are the networks network reaches through its
// hub.
func (s *Server) nccImportedNetworksLocked(network string) []string {
	var out []string
	for _, im := range s.ncc.Imports[network] {
		if _, ok := s.res[im.Network]; ok {
			out = append(out, im.Network)
		}
	}
	return out
}

// nccImportedRangesLocked are the IPv4 and IPv6 ranges network imports
// through its hub, sorted.
func (s *Server) nccImportedRangesLocked(network string) (v4, v6 []string) {
	for _, im := range s.ncc.Imports[network] {
		if _, ok := s.res[im.Network]; !ok {
			continue
		}
		for _, r := range im.Ranges {
			if strings.Contains(r, ":") {
				v6 = append(v6, r)
			} else {
				v4 = append(v4, r)
			}
		}
	}
	sort.Strings(v4)
	sort.Strings(v6)
	return v4, v6
}

// nccHubNeighborsLocked are the other networks connected to network's
// hub (its VPC spokes' and hybrid spokes' routing networks), which share
// its VXLAN segment.
func (s *Server) nccHubNeighborsLocked(network string) []string {
	hub := s.ncc.Hub[network]
	if hub == "" {
		return nil
	}
	var out []string
	for n, h := range s.ncc.Hub {
		if h == hub && n != network {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}

// nccHybridPeersLocked are the members self reaches for its hub's
// dynamic routes: on a VPC spoke, the endpoints (speakers) of its hybrid
// spokes' routing networks and their router appliances; on a routing
// network's endpoint, the VMs of the VPC spokes that import its routes.
func (s *Server) nccHybridPeersLocked(self vmNet) []vmNet {
	var out []vmNet
	if !self.speaker {
		routing := map[string]bool{}
		appliances := map[string]bool{}
		for _, h := range s.ncc.Hybrid[self.network] {
			routing[h.Network] = true
			for _, a := range h.Appliances {
				appliances[h.Network+" "+a] = true
			}
		}
		if len(routing) == 0 {
			return nil
		}
		for _, v := range s.speakerVMNetsLocked() {
			if routing[v.network] {
				out = append(out, v)
			}
		}
		for k, o := range s.res {
			if !strings.Contains(k, "/instances/") {
				continue
			}
			if v, ok := vmNetOf(k, o); ok && appliances[v.network+" "+v.ip] {
				out = append(out, v)
			}
		}
		return out
	}
	spokes := s.nccSpokesImportingLocked(self.network)
	if len(spokes) == 0 {
		return nil
	}
	for k, o := range s.res {
		if !strings.Contains(k, "/instances/") {
			continue
		}
		if v, ok := vmNetAny(k, o); ok && spokes[v.network] {
			out = append(out, v)
		}
	}
	return out
}

// nccSpokesImportingLocked are the VPC spoke networks importing routing
// network's hybrid spokes' routes.
func (s *Server) nccSpokesImportingLocked(routing string) map[string]bool {
	out := map[string]bool{}
	for n, hs := range s.ncc.Hybrid {
		for _, h := range hs {
			if h.Network == routing && n != routing {
				out[n] = true
			}
		}
	}
	return out
}

// nccHybridRangesLocked are the subnet ranges of the VPC spokes importing
// routing network's hybrid routes: a routing network's endpoint routes
// them on the segment.
func (s *Server) nccHybridRangesLocked(routing string) []string {
	spokes := s.nccSpokesImportingLocked(routing)
	var out []string
	for k, o := range s.res {
		if strings.Contains(k, "/subnetworks/") && spokes[str(o, "network")] {
			if c := str(o, "ipCidrRange"); c != "" {
				out = append(out, c)
			}
		}
	}
	sort.Strings(out)
	return out
}

// nccRouteViaLocked are self's Network Connectivity Center dynamic routes,
// as `routevia PREFIX NEXTHOP` lines, those of done left out: the best
// route to each prefix learned over its hybrid spokes' links, in self's
// region or, when the routing network's dynamic routing mode is GLOBAL,
// any region; a prefix within one of self's network's subnet ranges is
// left out, as a subnet route always wins.
func (s *Server) nccRouteViaLocked(self vmNet, done map[string]bool) string {
	if self.gateway || self.speaker || self.ip == "" {
		return ""
	}
	var own []*net.IPNet
	for k, o := range s.res {
		if strings.Contains(k, "/subnetworks/") && str(o, "network") == self.network {
			if _, n, err := net.ParseCIDR(str(o, "ipCidrRange")); err == nil {
				own = append(own, n)
			}
		}
	}
	var b strings.Builder
	for _, lr := range s.nccDynamicLocked(self.network, regionOfZone(self.zone)) {
		if done[lr.Prefix] || lr.hop == "" {
			continue
		}
		if _, pn, err := net.ParseCIDR(lr.Prefix); err == nil && cidrWithin(pn, own) {
			continue
		}
		fmt.Fprintf(&b, "routevia %s %s\n", lr.Prefix, lr.hop)
		done[lr.Prefix] = true
	}
	return b.String()
}

// cidrWithin is whether n equals or falls within one of nets.
func cidrWithin(n *net.IPNet, nets []*net.IPNet) bool {
	ones, _ := n.Mask.Size()
	for _, sn := range nets {
		if so, _ := sn.Mask.Size(); so <= ones && sn.Contains(n.IP) {
			return true
		}
	}
	return false
}

// nccDynamicLocked are network's best hub dynamic routes for region, each
// with hop set to its next hop on the segment.
func (s *Server) nccDynamicLocked(network, region string) []learnedRoute {
	var all []learnedRoute
	for _, h := range s.ncc.Hybrid[network] {
		global := false
		if rc, ok := s.res[h.Network]["routingConfig"].(map[string]any); ok && str(rc, "routingMode") == "GLOBAL" {
			global = true
		}
		for _, lr := range s.hybridLearnedLocked(h) {
			if !global && lr.region != region {
				continue
			}
			all = append(all, lr)
		}
	}
	sort.SliceStable(all, func(i, j int) bool {
		if all[i].Prefix != all[j].Prefix {
			return all[i].Prefix < all[j].Prefix
		}
		return all[i].priority < all[j].priority
	})
	seen := map[string]bool{}
	var out []learnedRoute
	for _, lr := range all {
		if !seen[lr.Prefix] {
			seen[lr.Prefix] = true
			out = append(out, lr)
		}
	}
	return out
}

// hybridLearnedLocked are the routes learned over h's links, hop set to
// the next hop a VPC spoke's VM sends to: a tunnel's or attachment's
// endpoint, or a running router appliance that forwards IP.
func (s *Server) hybridLearnedLocked(h NCCHybrid) []learnedRoute {
	links := map[string]bool{}
	for _, l := range h.Links {
		links[l] = true
	}
	appl := map[string]bool{}
	for _, a := range h.Appliances {
		appl[a] = true
	}
	var out []learnedRoute
	for _, lr := range s.learnedLocked(h.Network) {
		switch {
		case lr.tunnel != "" && links[lr.tunnel]:
		case lr.tunnel == "" && appl[lr.NextHop] && s.forwarderLocked(h.Network, lr.NextHop):
			lr.hop = lr.NextHop
		default:
			continue
		}
		out = append(out, lr)
	}
	return out
}

// nccAdvertisedLocked are the hub ranges router r advertises for its
// hybrid spokes' links: a link is r's when it is a tunnel or attachment r
// serves, or a router appliance one of r's peers names.
func (s *Server) nccAdvertisedLocked(r obj) []string {
	if len(s.ncc.Advertise) == 0 {
		return nil
	}
	rel := Rel(str(r, "selfLink"), "")
	seen := map[string]bool{}
	var out []string
	for link, ranges := range s.ncc.Advertise {
		mine := false
		switch {
		case strings.Contains(link, "/vpnTunnels/"), strings.Contains(link, "/interconnectAttachments/"):
			if t, ok := s.res[link]; ok {
				mine = Rel(str(t, "router"), "") == rel
				if !mine && strings.Contains(link, "/vpnTunnels/") {
					_, router := s.tunnelInterfaceLocked(link, t)
					mine = router == rel
				}
			}
		case strings.Contains(link, "/instances/"):
			for _, pe := range sliceOf(r["bgpPeers"]) {
				if Rel(str(objOf(pe), "routerApplianceInstance"), "") == link {
					mine = true
				}
			}
		}
		if !mine {
			continue
		}
		for _, c := range ranges {
			if !seen[c] {
				seen[c] = true
				out = append(out, c)
			}
		}
	}
	sort.Strings(out)
	return out
}

// NetworkInfo is a network as the Network Connectivity API checks it.
type NetworkInfo struct {
	// Rel is its relative name, ID its numeric ID.
	Rel, ID string
	// AutoMode is whether it makes its subnets itself.
	AutoMode bool
	// RoutingMode is REGIONAL or GLOBAL.
	RoutingMode string
	// Peerings are its peerings: name, peer network and state.
	Peerings []PeeringInfo
}

// PeeringInfo is one of a network's peerings.
type PeeringInfo struct{ Name, Network, State string }

// NetworkInfo describes the network ref (a relative name or URL).
func (s *Server) NetworkInfo(ref string) (NetworkInfo, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rel := Rel(ref, "")
	o, ok := s.res[rel]
	if !ok || !strings.Contains(rel, "/global/networks/") {
		return NetworkInfo{}, false
	}
	ni := NetworkInfo{Rel: rel, ID: str(o, "id"), AutoMode: o["autoCreateSubnetworks"] == true, RoutingMode: "REGIONAL"}
	if rc, ok := o["routingConfig"].(map[string]any); ok && str(rc, "routingMode") != "" {
		ni.RoutingMode = str(rc, "routingMode")
	}
	for _, e := range s.peeringsLocked(o) {
		m, _ := e.(map[string]any)
		ni.Peerings = append(ni.Peerings, PeeringInfo{Name: str(m, "name"), Network: Rel(str(m, "network"), ""), State: str(m, "state")})
	}
	return ni, true
}

// HybridLink is a hybrid spoke's link as the Network Connectivity API
// checks it: a VPN tunnel, a VLAN attachment or an instance.
type HybridLink struct {
	// Rel is its relative name, Network the network it is in and Region
	// its region (an instance's zone's).
	Rel, Network, Region string
	// IP is an instance's primary internal address.
	IP string
	// CanIPForward is an instance's canIpForward.
	CanIPForward bool
	// HA is whether a tunnel is an HA VPN tunnel (it has a vpnGateway).
	HA bool
}

// HybridLinkInfo describes the tunnel, attachment or instance ref.
func (s *Server) HybridLinkInfo(ref string) (HybridLink, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rel := Rel(ref, "")
	o, ok := s.res[rel]
	if !ok {
		return HybridLink{}, false
	}
	l := HybridLink{Rel: rel}
	switch {
	case strings.Contains(rel, "/vpnTunnels/"):
		l.Network, l.Region, l.HA = s.tunnelNetworkLocked(o), regionOfScope(scopeOf(rel)), str(o, "vpnGateway") != ""
	case strings.Contains(rel, "/interconnectAttachments/"):
		l.Region = regionOfScope(scopeOf(rel))
		if r, ok := s.res[Rel(str(o, "router"), "")]; ok {
			l.Network = Rel(str(r, "network"), "")
		}
	case strings.Contains(rel, "/instances/"):
		v, ok := vmNetOf(rel, o)
		if !ok {
			return HybridLink{}, false
		}
		l.Network, l.Region, l.IP, l.CanIPForward = v.network, regionOfZone(v.zone), v.ip, o["canIpForward"] == true
	default:
		return HybridLink{}, false
	}
	return l, true
}

// LearnedRoute is a route a Cloud Router learned over a hybrid link.
type LearnedRoute struct {
	Prefix, Region string
	// Link is the tunnel or attachment it was learned over, "" for a
	// router appliance's; NextHop is the BGP next hop (the appliance's
	// address for one).
	Link, NextHop string
	Priority      int64
}

// LearnedRoutes are the routes network's Cloud Routers learned over their
// established sessions, sorted by prefix and priority.
func (s *Server) LearnedRoutes(network string) []LearnedRoute {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []LearnedRoute
	for _, lr := range s.learnedLocked(Rel(network, "")) {
		out = append(out, LearnedRoute{Prefix: lr.Prefix, Region: lr.region, Link: lr.tunnel, NextHop: lr.NextHop, Priority: lr.priority})
	}
	return out
}

// InternalRange is a Network Connectivity API internal range as subnet
// creation checks it (vpc/docs/internal-ranges, re-read 2026-12-02): a
// subnet may take its addresses from a FOR_VPC range only by naming it
// (reservedInternalRange); a subnet overlapping a range that does not
// allow overlapping existing subnets, without naming it, is refused.
type InternalRange struct {
	// Name is projects/P/locations/global/internalRanges/R.
	Name, Network, CIDR string
	// Usage and Peering are the range's.
	Usage, Peering string
	// OverlapSubnets is OVERLAP_EXISTING_SUBNET_RANGE.
	OverlapSubnets bool
}

// SetInternalRanges replaces the internal ranges subnets are checked
// against.
func (s *Server) SetInternalRanges(l []InternalRange) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.internalRanges = l
}

// internalRangeRel is an internal range reference's relative name.
func internalRangeRel(ref string) string {
	if i := strings.Index(ref, "projects/"); i >= 0 {
		return ref[i:]
	}
	return ref
}

// subnetInternalRangeLocked checks a new subnet of network against the
// internal ranges: with reservedInternalRange, the range must be a FOR_VPC
// range of the network (and not FOR_PEER), and gives the subnet its
// ipCidrRange when it has none, else must hold it. Its answer is the
// range's URL, for the subnet, or "".
func (s *Server) subnetInternalRangeLocked(network string, b obj) (string, error) {
	ref := str(b, "reservedInternalRange")
	if ref == "" {
		return "", nil
	}
	rel := internalRangeRel(ref)
	for _, r := range s.internalRanges {
		if r.Name != rel {
			continue
		}
		if r.Network != network {
			return "", invalid("Invalid value for field 'resource.reservedInternalRange': '%s'. The internal range is of the network '%s', not '%s'.", ref, r.Network, network)
		}
		if r.Usage != "FOR_VPC" || r.Peering == "FOR_PEER" {
			return "", invalid("Invalid value for field 'resource.reservedInternalRange': '%s'. The internal range's usage is %s and peering %s: a subnet can use only a FOR_VPC range that is not FOR_PEER.", ref, r.Usage, r.Peering)
		}
		_, rn, err := net.ParseCIDR(r.CIDR)
		if err != nil {
			return "", invalid("Invalid value for field 'resource.reservedInternalRange': '%s'. The internal range has no IP range yet.", ref)
		}
		if str(b, "ipCidrRange") == "" {
			b["ipCidrRange"] = rn.String()
		} else if _, sn, err := net.ParseCIDR(str(b, "ipCidrRange")); err != nil || !cidrWithin(sn, []*net.IPNet{rn}) {
			return "", invalid("Invalid value for field 'resource.ipCidrRange': '%s'. It must be within the reserved internal range %s (%s).", str(b, "ipCidrRange"), ref, r.CIDR)
		}
		return "https://networkconnectivity.googleapis.com/v1/" + rel, nil
	}
	return "", invalid("Invalid value for field 'resource.reservedInternalRange': '%s'. The internal range was not found.", ref)
}

// checkInternalRangesLocked refuses a subnet range n of network that
// overlaps an internal range it does not name, unless the range allows
// overlapping existing subnets.
func (s *Server) checkInternalRangesLocked(network string, n *net.IPNet, named string) error {
	for _, r := range s.internalRanges {
		if r.Network != network || r.OverlapSubnets || r.Peering == "FOR_PEER" || (named != "" && internalRangeRel(named) == r.Name) {
			continue
		}
		if _, rn, err := net.ParseCIDR(r.CIDR); err == nil && Overlaps(n, rn) {
			return invalid("Invalid IPCidrRange: %s conflicts with the internal range %s (%s), which reserves it: name it in reservedInternalRange to use it.", n, r.Name, r.CIDR)
		}
	}
	return nil
}

// PolicyRoute is a Network Connectivity API policy-based route as a VM's
// guest, or a Cloud VPN tunnel's or VLAN attachment's endpoint, applies it
// (#2400): its matching traffic, by priority (the lowest first), goes to
// the internal passthrough Network Load Balancer at NextHopILB, which
// hashes it to one of its backends (ilbHopsLocked), which must forward
// IP; or, DefaultRouting, follows the other routes, past the
// lower-priority policy-based routes. A route of the whole network
// (AllVMs and Hybrid) applies to its VMs, VPN tunnels and VLAN
// attachments; one with Tags to its VMs with one of them; one with
// AttachmentRegion to its VLAN attachments in that region, or in every
// region when it is "all".
type PolicyRoute struct {
	Name, Network      string
	Priority           int
	Protocol, Src, Dst string
	Tags               []string
	AllVMs             bool
	Hybrid             bool
	AttachmentRegion   string
	NextHopILB         string
	DefaultRouting     bool
}

// SetPolicyRoutes replaces the policy-based routes, sorted by priority.
func (s *Server) SetPolicyRoutes(l []PolicyRoute) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.policyRoutes = l
}

// InternalLB is whether ip is an internal passthrough Network Load
// Balancer's forwarding rule address on network.
func (s *Server) InternalLB(network, ip string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.ilbRuleLocked(Rel(network, ""), ip)
	return ok
}

// ilbRuleLocked is network's internal passthrough load balancer's
// forwarding rule at ip.
func (s *Server) ilbRuleLocked(network, ip string) (obj, bool) {
	for k, o := range s.res {
		if strings.Contains(k, "/forwardingRules/") && str(o, "loadBalancingScheme") == "INTERNAL" &&
			Rel(str(o, "network"), "") == network && str(o, "IPAddress") == ip && str(o, "backendService") != "" {
			return o, true
		}
	}
	return nil, false
}

// ilbHopsLocked are the backends network's internal passthrough load
// balancer at ip distributes a policy-based route's traffic to, and the
// fields of its hash. As load-balancing/docs/internal (Traffic
// distribution, re-read 2026-12-03) describes it, the load balancer
// sends a new connection to an eligible backend chosen by a hash of the
// fields its session affinity names: NONE and CLIENT_IP_PORT_PROTO the
// 5-tuple, CLIENT_IP_PROTO the 3-tuple, CLIENT_IP the 2-tuple,
// CLIENT_IP_NO_DESTINATION the source address. The eligible backends
// are the healthy ones, or all of them when none is healthy; with
// failover backends (backends[].failover), those failover-overview
// (re-read 2026-12-03) lists: no healthy primary, the healthy failover
// ones; no healthy failover, the healthy primary ones; failoverRatio
// 0, the healthy primary ones; the healthy primary share at least the
// ratio, the healthy primary ones; else the healthy failover ones. With
// none healthy at all, the unhealthy primary ones, or none (drop is
// true) when failoverPolicy.dropTrafficIfUnhealthy is set. The guest
// hashes each route on its own fields (pbrRulesLocked): src_ip 0x1,
// dst_ip 0x2, ip_proto 0x4, src_port 0x10, dst_port 0x20. The hops are
// the backends' VPC addresses, sorted.
func (s *Server) ilbHopsLocked(network, ip string) (hops []string, fields string, drop bool) {
	fr, ok := s.ilbRuleLocked(network, ip)
	if !ok {
		return nil, "", false
	}
	set, ok := s.backendSetLocked(Rel(str(fr, "backendService"), ""))
	if !ok {
		return nil, "", false
	}
	var primary, primaryHealthy, failover, failoverHealthy []string
	seen := map[string]bool{}
	for _, g := range set.groups {
		fo, _ := g.backend["failover"].(bool)
		for _, ep := range g.endpoints {
			if !ep.hasVM || !ep.running || ep.vmNet.network != network || ep.vmNet.ip == "" || seen[ep.vmNet.ip] {
				continue
			}
			seen[ep.vmNet.ip] = true
			healthy := s.endpointHealthyLocked(set, ep)
			switch {
			case fo && healthy:
				failover, failoverHealthy = append(failover, ep.vmNet.ip), append(failoverHealthy, ep.vmNet.ip)
			case fo:
				failover = append(failover, ep.vmNet.ip)
			case healthy:
				primary, primaryHealthy = append(primary, ep.vmNet.ip), append(primaryHealthy, ep.vmNet.ip)
			default:
				primary = append(primary, ep.vmNet.ip)
			}
		}
	}
	policy := objOf(set.bs["failoverPolicy"])
	hops, drop = pbrEligible(primary, primaryHealthy, failover, failoverHealthy, numOr(policy, "failoverRatio", 0), policy["dropTrafficIfUnhealthy"] == true)
	sort.Strings(hops)
	return hops, pbrHashFields(str(set.bs, "sessionAffinity")), drop
}

// pbrEligible is the eligible backends of failover-overview's rules
// (ilbHopsLocked), drop when there are none by dropTrafficIfUnhealthy.
// Without failover backends it is the healthy ones, else every one.
func pbrEligible(primary, primaryHealthy, failover, failoverHealthy []string, ratio float64, dropUnhealthy bool) ([]string, bool) {
	if len(failover) == 0 {
		if len(primaryHealthy) > 0 {
			return append([]string{}, primaryHealthy...), false
		}
		return append([]string{}, primary...), false
	}
	switch {
	case len(primaryHealthy) == 0 && len(failoverHealthy) == 0:
		if dropUnhealthy {
			return nil, true
		}
		return append([]string{}, primary...), false
	case len(primaryHealthy) == 0:
		return append([]string{}, failoverHealthy...), false
	case len(failoverHealthy) == 0, ratio == 0, float64(len(primaryHealthy))/float64(len(primary)) >= ratio:
		return append([]string{}, primaryHealthy...), false
	}
	return append([]string{}, failoverHealthy...), false
}

// pbrHashFields are the kernel's multipath hash fields of a session
// affinity (ilbHopsLocked).
func pbrHashFields(affinity string) string {
	switch affinity {
	case "CLIENT_IP_NO_DESTINATION":
		return "0x1"
	case "CLIENT_IP":
		return "0x3"
	case "CLIENT_IP_PROTO":
		return "0x7"
	}
	return "0x37"
}

// pbrKeep is what policy-based routes never take: the cluster's ranges
// and the metadata server's address.
func pbrKeep() []string {
	return append(append([]string{}, ClusterCIDRs...), "169.254.169.254/32")
}

// pbrLinesLocked are the policy-based routes inst's guest applies, as
// `pbr PREF PROTO SRC DST HOPS any HASH` lines (HOPS the next hops'
// addresses on the segment, comma-separated, "default", or "blackhole"
// when the load balancer drops; HASH the fields its session affinity
// hashes, or "-"), and `pbrkeep CIDR` for what they never take. A range
// holding the VM's own address is "all": the guest's own traffic is
// chosen its source after the routing rules.
func (s *Server) pbrLinesLocked(self vmNet, inst obj) string {
	if self.gateway || self.speaker || self.ip == "" || len(s.policyRoutes) == 0 {
		return ""
	}
	tags := strsAny(objOf(inst["tags"])["items"])
	return s.pbrRulesLocked(self.network, self.ip, "any", func(pr PolicyRoute) bool {
		return pr.AllVMs || (len(pr.Tags) > 0 && anyIn(tags, pr.Tags))
	})
}

// pbrEndpointLinesLocked are the policy-based routes a Cloud VPN tunnel's
// or VLAN attachment's endpoint applies to what arrives over its link
// (vpn0): the network's routes for every VM, VPN and Interconnect, and,
// on an attachment's, the routes of its region's VLAN attachments.
func (s *Server) pbrEndpointLinesLocked(sp BGPSpeaker) string {
	if len(s.policyRoutes) == 0 {
		return ""
	}
	return s.pbrRulesLocked(Rel(sp.Network, ""), "", "vpn0", func(pr PolicyRoute) bool {
		return pr.Hybrid || (sp.Attachment && pr.AttachmentRegion != "" && (pr.AttachmentRegion == "all" || pr.AttachmentRegion == sp.Region))
	})
}

// pbrRulesLocked are the pbr lines of network's routes that applies
// takes, for traffic arriving on iif ("any" for a VM's own); selfIP, when
// set, is never a next hop, and a source range holding it is "all".
func (s *Server) pbrRulesLocked(network, selfIP, iif string, applies func(PolicyRoute) bool) string {
	var b strings.Builder
	n := 0
	for _, pr := range s.policyRoutes {
		if pr.Network != network || !applies(pr) {
			continue
		}
		hop, hash := "default", "-"
		if !pr.DefaultRouting {
			hops, fields, drop := s.ilbHopsLocked(network, pr.NextHopILB)
			var l []string
			for _, h := range hops {
				if h != selfIP {
					l = append(l, h)
				}
			}
			switch {
			case drop:
				hop = "blackhole"
			case len(l) == 0:
				continue
			default:
				hop, hash = strings.Join(l, ","), fields
			}
		}
		src, dst := pr.Src, pr.Dst
		if _, sn, err := net.ParseCIDR(src); err == nil && (src == "0.0.0.0/0" || (selfIP != "" && sn.Contains(net.ParseIP(selfIP)))) {
			src = "all"
		}
		if dst == "0.0.0.0/0" {
			dst = "all"
		}
		fmt.Fprintf(&b, "pbr %d %s %s %s %s %s %s\n", 20000+n, pr.Protocol, src, dst, hop, iif, hash)
		n++
	}
	if n == 0 {
		return ""
	}
	for _, c := range pbrKeep() {
		fmt.Fprintf(&b, "pbrkeep %s\n", c)
	}
	return b.String()
}
