package networkconnectivity

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"

	ncpb "cloud.google.com/go/networkconnectivity/apiv1/networkconnectivitypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// HubCompute is what Network Connectivity Center (#2400) asks Compute
// Engine for, beside Compute. It is called with the server's lock held,
// and must not call back into it.
type HubCompute interface {
	// Network describes a network, by relative name or URL.
	Network(ref string) (Network, bool)
	// Subnets are the network's subnetworks' ranges.
	Subnets(network string) []Subnet
	// Link describes a VPN tunnel, VLAN attachment or instance.
	Link(ref string) (Link, bool)
	// Learned are the routes the network's Cloud Routers learned.
	Learned(network string) []Learned
	// SetDataPlane programs what the hubs exchange.
	SetDataPlane(DataPlane)
	// SetInternalRanges gives the internal ranges subnets are checked
	// against.
	SetInternalRanges([]RangeInfo)
}

// Network is a VPC network.
type Network struct {
	Rel, ID     string
	AutoMode    bool
	RoutingMode string
	Peerings    []Peering
}

// Peering is one of a network's peerings.
type Peering struct{ Name, Network, State string }

// Subnet is a subnetwork's ranges.
type Subnet struct {
	// Name is its relative name, Region its region.
	Name, Region string
	// Range is its primary range, Secondary its secondary ranges, IPv6
	// its internal or external IPv6 range ("" for none).
	Range     string
	Secondary []string
	IPv6      string
	// Purpose is "" or PRIVATE for a regular subnet.
	Purpose string
	// ReservedInternalRange is the internal range it names, "" for none.
	ReservedInternalRange string
}

// Link is a hybrid spoke's VPN tunnel, VLAN attachment or instance.
type Link struct {
	Rel, Network, Region, IP string
	CanIPForward, HA         bool
}

// Learned is a route a Cloud Router learned.
type Learned struct {
	Prefix, Region, Link, NextHop string
	Priority                      int64
}

// DataPlane is what the hubs exchange, as Compute Engine programs it
// (compute.NCCState).
type DataPlane struct {
	Imports   map[string][]Import
	Hybrid    map[string][]Hybrid
	Advertise map[string][]string
	Hub       map[string]string
}

// Import is a network a VPC spoke reaches through its hub, with the
// ranges it imports.
type Import struct {
	Network string
	Ranges  []string
}

// Hybrid is a hybrid spoke whose routes a VPC spoke imports.
type Hybrid struct {
	Network    string
	Links      []string
	Appliances []string
}

// hubCompute is Compute Engine's Network Connectivity Center side, or nil.
func (s *Server) hubCompute() HubCompute {
	h, _ := s.computeAPI().(HubCompute)
	return h
}

// subnetRange is one range of a network, as a hub route has it.
type subnetRange struct {
	cidr, region, subnet string
	typ                  ncpb.RouteType
}

// rangesOfLocked are network's subnet ranges: primary, secondary and IPv6.
func (s *Server) rangesOfLocked(network string) []subnetRange {
	hc := s.hubCompute()
	if hc == nil {
		return nil
	}
	var out []subnetRange
	for _, sn := range hc.Subnets(network) {
		if sn.Purpose != "" && sn.Purpose != "PRIVATE" {
			continue
		}
		if sn.Range != "" {
			out = append(out, subnetRange{cidr: sn.Range, region: sn.Region, subnet: sn.Name, typ: ncpb.RouteType_VPC_PRIMARY_SUBNET})
		}
		for _, c := range sn.Secondary {
			out = append(out, subnetRange{cidr: c, region: sn.Region, subnet: sn.Name, typ: ncpb.RouteType_VPC_SECONDARY_SUBNET})
		}
		if sn.IPv6 != "" {
			out = append(out, subnetRange{cidr: sn.IPv6, region: sn.Region, subnet: sn.Name, typ: ncpb.RouteType_VPC_PRIMARY_SUBNET})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].cidr < out[j].cidr })
	return out
}

// exportsInto is whether a spoke of group from exports its routes into the
// route table of group to: in a mesh hub every spoke's routes are in its
// one table; in a star hub the center's are in both tables and the
// edge's in the center's only (concepts/connectivity-topologies, re-read
// 2026-12-02).
func exportsInto(from, to string) bool {
	f, t := groupID(from), groupID(to)
	switch {
	case f == "edge" && t == "edge":
		// "NCC prohibits routes in the edge spoke group route table" from
		// edge spokes: edge spokes never reach each other.
		return false
	case from == to:
		return true
	}
	return (f == "center" && t == "edge") || (f == "edge" && t == "center")
}

// groupID is a group's ID, the last part of its name.
func groupID(g string) string { return g[strings.LastIndex(g, "/")+1:] }

// hubRoute is a route of a route table, before it is a Route.
type hubRoute struct {
	spoke, network, cidr, region string
	typ                          ncpb.RouteType
	priority                     int64
	link                         string // a dynamic route's tunnel or attachment
	linkKind                     string // vpnTunnels, interconnectAttachments, instances
	siteToSite                   bool
}

// spokeRoutesLocked are the routes an ACTIVE spoke puts in its hub's
// tables: a VPC spoke's exported subnet ranges, a producer VPC spoke's
// producer network's, a hybrid spoke's learned routes.
func (s *Server) spokeRoutesLocked(sp *ncpb.Spoke) []hubRoute {
	hc := s.hubCompute()
	if hc == nil || sp.GetState() != ncpb.State_ACTIVE {
		return nil
	}
	var out []hubRoute
	switch {
	case sp.GetLinkedVpcNetwork() != nil:
		l := sp.GetLinkedVpcNetwork()
		for _, r := range s.rangesOfLocked(l.GetUri()) {
			if exported(r.cidr, l.GetIncludeExportRanges(), l.GetExcludeExportRanges()) {
				out = append(out, hubRoute{spoke: sp.GetName(), network: l.GetUri(), cidr: r.cidr, region: r.region, typ: r.typ})
			}
		}
	case sp.GetLinkedProducerVpcNetwork() != nil:
		l := sp.GetLinkedProducerVpcNetwork()
		for _, r := range s.rangesOfLocked(l.GetProducerNetwork()) {
			if exported(r.cidr, l.GetIncludeExportRanges(), l.GetExcludeExportRanges()) {
				out = append(out, hubRoute{spoke: sp.GetName(), network: l.GetProducerNetwork(), cidr: r.cidr, region: r.region, typ: r.typ})
			}
		}
	default:
		network, links, appliances, s2s := hybridOf(sp)
		if network == "" {
			return nil
		}
		for _, lr := range hc.Learned(network) {
			switch {
			case lr.Link != "" && hasString(links, lr.Link):
				kind := "vpnTunnels"
				if strings.Contains(lr.Link, "/interconnectAttachments/") {
					kind = "interconnectAttachments"
				}
				out = append(out, hubRoute{spoke: sp.GetName(), network: network, cidr: lr.Prefix, region: lr.Region,
					typ: ncpb.RouteType_DYNAMIC_ROUTE, priority: lr.Priority, link: lr.Link, linkKind: kind, siteToSite: s2s})
			case lr.Link == "" && appliances[lr.NextHop] != "":
				out = append(out, hubRoute{spoke: sp.GetName(), network: network, cidr: lr.Prefix, region: lr.Region,
					typ: ncpb.RouteType_DYNAMIC_ROUTE, priority: lr.Priority, link: appliances[lr.NextHop], linkKind: "instances", siteToSite: s2s})
			}
		}
	}
	return out
}

// hybridOf is a hybrid spoke's routing network, its tunnels or
// attachments, its router appliances (by address) and its site-to-site
// data transfer.
func hybridOf(sp *ncpb.Spoke) (network string, links []string, appliances map[string]string, s2s bool) {
	appliances = map[string]string{}
	switch {
	case sp.GetLinkedVpnTunnels() != nil:
		l := sp.GetLinkedVpnTunnels()
		return l.GetVpcNetwork(), l.GetUris(), appliances, l.GetSiteToSiteDataTransfer()
	case sp.GetLinkedInterconnectAttachments() != nil:
		l := sp.GetLinkedInterconnectAttachments()
		return l.GetVpcNetwork(), l.GetUris(), appliances, l.GetSiteToSiteDataTransfer()
	case sp.GetLinkedRouterApplianceInstances() != nil:
		l := sp.GetLinkedRouterApplianceInstances()
		for _, i := range l.GetInstances() {
			appliances[i.GetIpAddress()] = i.GetVirtualMachine()
		}
		return l.GetVpcNetwork(), nil, appliances, l.GetSiteToSiteDataTransfer()
	}
	return "", nil, appliances, false
}

// includeImports is a hybrid spoke's include import ranges.
func includeImports(sp *ncpb.Spoke) []string {
	switch {
	case sp.GetLinkedVpnTunnels() != nil:
		return sp.GetLinkedVpnTunnels().GetIncludeImportRanges()
	case sp.GetLinkedInterconnectAttachments() != nil:
		return sp.GetLinkedInterconnectAttachments().GetIncludeImportRanges()
	case sp.GetLinkedRouterApplianceInstances() != nil:
		return sp.GetLinkedRouterApplianceInstances().GetIncludeImportRanges()
	}
	return nil
}

// spokeNetwork is the network a spoke connects: a VPC spoke's, a
// producer VPC spoke's producer network, a hybrid spoke's routing network.
func spokeNetwork(sp *ncpb.Spoke) string {
	switch {
	case sp.GetLinkedVpcNetwork() != nil:
		return sp.GetLinkedVpcNetwork().GetUri()
	case sp.GetLinkedProducerVpcNetwork() != nil:
		return sp.GetLinkedProducerVpcNetwork().GetProducerNetwork()
	}
	n, _, _, _ := hybridOf(sp)
	return n
}

// isVPCSpoke is whether sp imports the hub's routes into a network of its
// own: a VPC or producer VPC spoke.
func isVPCSpoke(sp *ncpb.Spoke) bool {
	return sp.GetLinkedVpcNetwork() != nil || sp.GetLinkedProducerVpcNetwork() != nil
}

// hubSpokesLocked are hub's spokes, by name, sorted.
func (s *Server) hubSpokesLocked(hub string) []*ncpb.Spoke {
	var out []*ncpb.Spoke
	for _, k := range sortedKeys(s.spokes, "") {
		if s.spokes[k].GetHub() == hub {
			out = append(out, s.spokes[k])
		}
	}
	return out
}

// tableRoutesLocked are the routes of hub's route table of group: those
// of every ACTIVE spoke whose group exports into it.
func (s *Server) tableRoutesLocked(hub, group string) []hubRoute {
	var out []hubRoute
	for _, sp := range s.hubSpokesLocked(hub) {
		if exportsInto(sp.GetGroup(), group) {
			out = append(out, s.spokeRoutesLocked(sp)...)
		}
	}
	return out
}

// routeID is a route's ID: stable for its spoke, range and next hop.
func routeID(r hubRoute) string {
	h := sha256.Sum256([]byte(r.spoke + "|" + r.cidr + "|" + r.link))
	return hex.EncodeToString(h[:8])
}

// routeOf is the Route r is in table.
func (s *Server) routeOf(table string, r hubRoute) *ncpb.Route {
	name := table + "/routes/" + routeID(r)
	meta, ok := s.routeMeta[name]
	if !ok {
		meta = routeMeta{UID: newUUID(), Created: s.now().UTC()}
		s.routeMeta[name] = meta
	}
	project := strings.Split(r.spoke, "/")[1]
	out := &ncpb.Route{Name: name, CreateTime: timestamppb.New(meta.Created), UpdateTime: timestamppb.New(meta.Created),
		IpCidrRange: r.cidr, Type: r.typ, Uid: meta.UID, State: ncpb.State_ACTIVE, Spoke: r.spoke,
		Location: "projects/" + project + "/locations/" + r.region, Priority: r.priority}
	switch r.linkKind {
	case "":
		out.NextHopVpcNetwork = &ncpb.NextHopVpcNetwork{Uri: r.network}
	case "vpnTunnels":
		out.NextHopVpnTunnel = &ncpb.NextHopVPNTunnel{Uri: r.link, VpcNetwork: r.network, SiteToSiteDataTransfer: r.siteToSite}
	case "interconnectAttachments":
		out.NextHopInterconnectAttachment = &ncpb.NextHopInterconnectAttachment{Uri: r.link, VpcNetwork: r.network, SiteToSiteDataTransfer: r.siteToSite}
	case "instances":
		out.NextHopRouterApplianceInstance = &ncpb.NextHopRouterApplianceInstance{Uri: r.link, VpcNetwork: r.network, SiteToSiteDataTransfer: r.siteToSite}
	}
	return out
}

// dataPlaneLocked is what every hub's ACTIVE spokes exchange.
func (s *Server) dataPlaneLocked() DataPlane {
	dp := DataPlane{Imports: map[string][]Import{}, Hybrid: map[string][]Hybrid{}, Advertise: map[string][]string{}, Hub: map[string]string{}}
	for _, hub := range sortedKeys(s.hubs, "") {
		spokes := s.hubSpokesLocked(hub)
		routes := map[string][]hubRoute{} // by spoke
		for _, sp := range spokes {
			if sp.GetState() != ncpb.State_ACTIVE {
				continue
			}
			routes[sp.GetName()] = s.spokeRoutesLocked(sp)
			if n := spokeNetwork(sp); n != "" {
				dp.Hub[n] = hub
			}
		}
		for _, sp := range spokes {
			if sp.GetState() != ncpb.State_ACTIVE {
				continue
			}
			own := spokeNetwork(sp)
			if isVPCSpoke(sp) {
				byNet := map[string][]string{}
				var nets []string
				for _, from := range spokes {
					if from.GetName() == sp.GetName() || from.GetState() != ncpb.State_ACTIVE || !exportsInto(from.GetGroup(), sp.GetGroup()) {
						continue
					}
					if producerPair(sp, from) {
						continue
					}
					if isVPCSpoke(from) {
						n := spokeNetwork(from)
						if n == own {
							continue
						}
						if _, ok := byNet[n]; !ok {
							nets = append(nets, n)
						}
						for _, r := range routes[from.GetName()] {
							byNet[n] = append(byNet[n], r.cidr)
						}
						continue
					}
					network, links, appl, _ := hybridOf(from)
					if network == own || network == "" {
						continue
					}
					h := Hybrid{Network: network, Links: links}
					for ip := range appl {
						h.Appliances = append(h.Appliances, ip)
					}
					sort.Strings(h.Appliances)
					dp.Hybrid[own] = append(dp.Hybrid[own], h)
				}
				for _, n := range nets {
					if len(byNet[n]) > 0 {
						dp.Imports[own] = append(dp.Imports[own], Import{Network: n, Ranges: byNet[n]})
					}
				}
				continue
			}
			// A hybrid spoke's Cloud Router advertises the VPC spokes'
			// IPv4 routes of its table its include import ranges admit.
			var adv []string
			include := includeImports(sp)
			for _, from := range spokes {
				if from.GetState() != ncpb.State_ACTIVE || !isVPCSpoke(from) || !exportsInto(from.GetGroup(), sp.GetGroup()) || spokeNetwork(from) == own {
					continue
				}
				for _, r := range routes[from.GetName()] {
					if !strings.Contains(r.cidr, ":") && imported(r.cidr, include) {
						adv = append(adv, r.cidr)
					}
				}
			}
			sort.Strings(adv)
			if len(adv) == 0 {
				continue
			}
			_, links, appl, _ := hybridOf(sp)
			for _, l := range links {
				dp.Advertise[l] = adv
			}
			for _, vm := range appl {
				dp.Advertise[computeRel(vm)] = adv
			}
		}
	}
	return dp
}

// producerPair is whether a and b are a producer VPC spoke and the VPC
// spoke of the network it is peered with, which exchange nothing through
// the hub (vpc-spokes-overview: "a peered producer VPC spoke has no NCC
// connectivity to its peered spoke", re-read 2026-12-02).
func producerPair(a, b *ncpb.Spoke) bool {
	pair := func(p, v *ncpb.Spoke) bool {
		return p.GetLinkedProducerVpcNetwork() != nil && v.GetLinkedVpcNetwork() != nil &&
			p.GetLinkedProducerVpcNetwork().GetNetwork() == v.GetLinkedVpcNetwork().GetUri()
	}
	return pair(a, b) || pair(b, a)
}

// SyncDataPlane programs Compute Engine with what the hubs exchange now:
// the spokes' subnets and Cloud Routers' learned routes change without
// this API being called, so it is called every few seconds.
func (s *Server) SyncDataPlane() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.syncLocked()
	s.syncRangesLocked()
	s.syncPBRLocked()
}

func (s *Server) syncLocked() {
	if hc := s.hubCompute(); hc != nil {
		hc.SetDataPlane(s.dataPlaneLocked())
	}
}

func newUUID() string {
	b := randomHex(16)
	return fmt.Sprintf("%s-%s-4%s-a%s-%s", b[:8], b[8:12], b[13:16], b[17:20], b[20:32])
}
