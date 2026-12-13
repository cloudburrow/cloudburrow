package networkconnectivity

import (
	"context"
	"strings"
	"time"

	longrunningpb "cloud.google.com/go/longrunning/autogen/longrunningpb"
	ncpb "cloud.google.com/go/networkconnectivity/apiv1/networkconnectivitypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// Spokes (#2400). A spoke links one kind of resource to a hub
// (how-to/working-with-hubs-spokes, concepts/vpc-spokes-overview,
// concepts/dynamic-route-exchange-with-vpc-spokes, re-read 2026-12-02):
//
//   - a VPC spoke (linked_vpc_network) is global; its network may not be
//     an auto mode network, may be a spoke of one hub only, and may not be
//     peered with another VPC spoke of the same hub; a network that was a
//     spoke of another hub may join a new one only 10 minutes after it
//     left ("at least 10 minutes"; the refusal's code and wording are
//     UNVERIFIED, re-read 2026-12-02);
//   - a producer VPC spoke (linked_producer_vpc_network) names a VPC
//     spoke's network and one of its peerings, whose peer is the producer
//     network;
//   - a hybrid spoke (linked_vpn_tunnels, linked_interconnect_attachments,
//     linked_router_appliance_instances) is in the region of its tunnels,
//     attachments or instances, all of one network, in the hub's project
//     ("Routing VPC networks and their hybrid spoke resources must be in
//     the same project as the NCC hub"); tunnels must be HA VPN tunnels,
//     and a router appliance instance must forward IP and be named by its
//     internal address. A resource is in one spoke only.
//
// A spoke of the hub's project, or of a project its group auto-accepts,
// is ACTIVE at once; a VPC spoke of another project is a proposal,
// INACTIVE with the reason PENDING_REVIEW, until the hub's administrator
// accepts it (AcceptHubSpoke) or rejects it (RejectHubSpoke: INACTIVE,
// REJECTED). A proposal's update of a cross-project spoke's export ranges
// waits the same way: the new ranges are proposed_*, the reason
// UPDATE_PENDING_REVIEW, until AcceptSpokeUpdate or RejectSpokeUpdate.
// In a star hub a spoke's group is required; one with site-to-site data
// transfer must be in the center group. Only VPC spokes may be in another
// project than the hub's.

const spokesColl = "spokes"

// spokeCooldown is how long a network that left a hub waits before it
// joins another (vpc-spokes-overview, re-read 2026-12-02).
const spokeCooldown = 10 * time.Minute

// left is when a network stopped being a spoke of hub.
type left struct {
	Hub  string    `json:"hub"`
	When time.Time `json:"when"`
}

// spokeParent splits a spoke's parent: projects/P/locations/L, L global
// or a region.
func spokeParent(field, name string) (project, location string, err error) {
	m := parentRE.FindStringSubmatch(name)
	if m == nil {
		return "", "", apierror.InvalidArgument("%s %q must be projects/{project}/locations/{location}", field, name)
	}
	if m[2] != "global" && !validRegion(m[2]) {
		return "", "", apierror.InvalidArgument("location %q is not global or a region", m[2])
	}
	return m[1], m[2], nil
}

func spokeName(name string) (parentName, project, location string, err error) {
	i := strings.LastIndex(name, "/spokes/")
	if i < 0 || strings.Contains(name[i+8:], "/") || name[i+8:] == "" {
		return "", "", "", apierror.InvalidArgument("name %q must be projects/{project}/locations/{location}/spokes/{spoke}", name)
	}
	project, location, err = spokeParent("name", name[:i])
	return name[:i], project, location, err
}

func (s *Server) CreateSpoke(_ context.Context, req *ncpb.CreateSpokeRequest) (*longrunningpb.Operation, error) {
	project, location, err := spokeParent("parent", req.GetParent())
	if err != nil {
		return nil, err
	}
	if err := checkID("spoke_id", req.GetSpokeId()); err != nil {
		return nil, err
	}
	in := req.GetSpoke()
	if in == nil {
		return nil, apierror.InvalidArgument("spoke is required")
	}
	sp := clone(in)
	sp.Name = req.GetParent() + "/" + spokesColl + "/" + req.GetSpokeId()
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.spokes[sp.Name]; ok {
		return nil, apierror.AlreadyExists("Resource '%s' already exists", sp.Name)
	}
	if err := s.checkSpokeLocked(sp, project, location); err != nil {
		return nil, err
	}
	if err := s.checkNewSpokeQuotasLocked(sp, project, location, s.autoAcceptedLocked(sp)); err != nil {
		return nil, err
	}
	now := timestamppb.New(s.now())
	sp.CreateTime, sp.UpdateTime = now, now
	sp.UniqueId = newUUID()
	sp.Etag = randomHex(8)
	sp.Reasons, sp.FieldPathsPendingUpdate = nil, nil
	if s.autoAcceptedLocked(sp) {
		sp.State = ncpb.State_ACTIVE
	} else {
		sp.State = ncpb.State_INACTIVE
		sp.Reasons = []*ncpb.Spoke_StateReason{{Code: ncpb.Spoke_StateReason_PENDING_REVIEW,
			Message: "Spoke is pending review by the hub administrator."}}
	}
	s.spokes[sp.Name] = sp
	s.syncLocked()
	return s.opLocked(req.GetParent(), sp.Name, "create", clone(sp))
}

// autoAcceptedLocked is whether sp is accepted without review: of the
// hub's project, or of a project its group auto-accepts.
func (s *Server) autoAcceptedLocked(sp *ncpb.Spoke) bool {
	project := strings.Split(sp.GetName(), "/")[1]
	hubProject := strings.Split(sp.GetHub(), "/")[1]
	if project == hubProject {
		return true
	}
	if g, ok := s.groups[sp.GetGroup()]; ok && hasString(g.GetAutoAccept().GetAutoAcceptProjects(), project) {
		return true
	}
	return false
}

// checkSpokeLocked checks a new spoke and fills in what it derives: its
// hub's and group's full names, its type, its producer network.
func (s *Server) checkSpokeLocked(sp *ncpb.Spoke, project, location string) error {
	if sp.GetHub() == "" {
		return apierror.InvalidArgument("spoke.hub is required")
	}
	sp.Hub = hubRel(sp.GetHub())
	// A bare hub ID is a hub of the spoke's project, as gcloud's --hub=HUB
	// sends it (gcloud network-connectivity spokes linked-vpc-network
	// create, re-read 2026-12-02).
	if !strings.Contains(sp.Hub, "/") {
		sp.Hub = "projects/" + project + "/locations/global/hubs/" + sp.Hub
	}
	hub, ok := s.hubs[sp.Hub]
	if !ok {
		if !hubNameRE.MatchString(sp.Hub) {
			return apierror.InvalidArgument("spoke.hub %q must be projects/{project}/locations/global/hubs/{hub}", sp.GetHub())
		}
		return apierror.NotFound("The hub %s was not found", sp.Hub)
	}
	hubProject := strings.Split(sp.Hub, "/")[1]
	links := 0
	for _, set := range []bool{sp.GetLinkedVpcNetwork() != nil, sp.GetLinkedProducerVpcNetwork() != nil, sp.GetLinkedVpnTunnels() != nil,
		sp.GetLinkedInterconnectAttachments() != nil, sp.GetLinkedRouterApplianceInstances() != nil, sp.GetGateway() != nil} {
		if set {
			links++
		}
	}
	if links != 1 {
		return apierror.InvalidArgument("a spoke links exactly one of linked_vpc_network, linked_producer_vpc_network, linked_vpn_tunnels, " +
			"linked_interconnect_attachments, linked_router_appliance_instances or gateway")
	}
	// The group.
	if sp.GetGroup() == "" {
		if hub.GetPresetTopology() == ncpb.PresetTopology_STAR {
			return apierror.InvalidArgument("spoke.group is required for a spoke of a hub with the STAR topology: center or edge")
		}
		sp.Group = sp.Hub + "/groups/default"
	} else if !strings.Contains(sp.GetGroup(), "/") {
		sp.Group = sp.Hub + "/groups/" + sp.GetGroup()
	} else {
		sp.Group = hubRel(sp.GetGroup())
	}
	if _, ok := s.groups[sp.Group]; !ok || !strings.HasPrefix(sp.Group, sp.Hub+"/groups/") {
		return apierror.InvalidArgument("spoke.group %s is not a group of the hub %s", sp.GetGroup(), sp.Hub)
	}
	c := s.computeAPI()
	hc := s.hubCompute()
	switch {
	case sp.GetLinkedVpcNetwork() != nil:
		sp.SpokeType = ncpb.SpokeType_VPC_NETWORK
		if location != "global" {
			return apierror.InvalidArgument("VPC spokes are global: create the spoke in projects/%s/locations/global", project)
		}
		l := sp.GetLinkedVpcNetwork()
		net, ok := networkRel(spokeNetworkRef(l.GetUri(), project))
		if !ok {
			return apierror.InvalidArgument("linked_vpc_network.uri %q must be projects/{project}/global/networks/{network}", l.GetUri())
		}
		if np := strings.Split(net, "/")[1]; np != project {
			return apierror.InvalidArgument("linked_vpc_network.uri %s must be a network of the spoke's project, %s", net, project)
		}
		l.Uri = net
		l.ProposedIncludeExportRanges, l.ProposedExcludeExportRanges, l.ProducerVpcSpokes = nil, nil, nil
		if hc != nil {
			ni, ok := hc.Network(net)
			if !ok {
				return apierror.InvalidArgument("The network %s was not found", net)
			}
			if ni.AutoMode {
				return apierror.InvalidArgument("The network %s is an auto mode network: auto mode VPC networks aren't supported as VPC spokes; "+
					"switch it to custom mode first", net)
			}
			if err := s.checkNetworkFreeLocked(net, sp.Hub); err != nil {
				return err
			}
			for _, p := range ni.Peerings {
				for _, o := range s.hubSpokesLocked(sp.Hub) {
					if o.GetLinkedVpcNetwork().GetUri() == p.Network {
						return apierror.FailedPrecondition("The network %s is peered with %s, a VPC spoke of the same hub (%s): "+
							"VPC Network Peering can't be used between two VPC spokes of one hub", net, p.Network, o.GetName())
					}
				}
			}
			if err := checkExportFilters(l.GetIncludeExportRanges(), l.GetExcludeExportRanges(), s.rangesOfLocked(net)); err != nil {
				return err
			}
		} else if c != nil && !c.HasNetwork(net, project) {
			return apierror.InvalidArgument("The network %s was not found", net)
		}
	case sp.GetLinkedProducerVpcNetwork() != nil:
		sp.SpokeType = ncpb.SpokeType_PRODUCER_VPC_NETWORK
		if location != "global" {
			return apierror.InvalidArgument("producer VPC spokes are global: create the spoke in projects/%s/locations/global", project)
		}
		l := sp.GetLinkedProducerVpcNetwork()
		net, ok := networkRel(spokeNetworkRef(l.GetNetwork(), project))
		if !ok {
			return apierror.InvalidArgument("linked_producer_vpc_network.network %q must be projects/{project}/global/networks/{network}", l.GetNetwork())
		}
		l.Network = net
		if l.GetPeering() == "" {
			return apierror.InvalidArgument("linked_producer_vpc_network.peering is required")
		}
		var consumer *ncpb.Spoke
		for _, o := range s.hubSpokesLocked(sp.Hub) {
			if o.GetLinkedVpcNetwork().GetUri() == net {
				consumer = o
			}
		}
		if consumer == nil {
			return apierror.FailedPrecondition("The network %s is not a VPC spoke of the hub %s: add it as a VPC spoke before its producer VPC spoke", net, sp.Hub)
		}
		l.ServiceConsumerVpcSpoke = consumer.GetName()
		if hc != nil {
			ni, _ := hc.Network(net)
			found := false
			for _, p := range ni.Peerings {
				if p.Name == l.GetPeering() {
					found = true
					if p.State != "ACTIVE" {
						return apierror.FailedPrecondition("The peering %s of %s is %s: it must be ACTIVE", p.Name, net, p.State)
					}
					l.ProducerNetwork = p.Network
				}
			}
			if !found {
				return apierror.InvalidArgument("The network %s has no peering %s", net, l.GetPeering())
			}
			if err := s.checkNetworkFreeLocked(l.GetProducerNetwork(), sp.Hub); err != nil {
				return err
			}
			if err := checkExportFilters(l.GetIncludeExportRanges(), l.GetExcludeExportRanges(), s.rangesOfLocked(l.GetProducerNetwork())); err != nil {
				return err
			}
		}
		l.ProposedIncludeExportRanges, l.ProposedExcludeExportRanges = nil, nil
	case sp.GetGateway() != nil:
		// An NCC Gateway spoke (#2771): regional, of the hub's project.
		if project != hubProject {
			return apierror.InvalidArgument("gateway spokes must be in the hub's project, %s", hubProject)
		}
		if err := checkGatewaySpoke(sp, location); err != nil {
			return err
		}
	default:
		if project != hubProject {
			return apierror.InvalidArgument("hybrid spokes must be in the hub's project, %s: their routing VPC network and resources are in it", hubProject)
		}
		if location == "global" {
			return apierror.InvalidArgument("hybrid spokes are regional: create the spoke in the region of its resources")
		}
		if err := s.checkHybridLocked(sp, location); err != nil {
			return err
		}
		if _, _, _, s2s := hybridOf(sp); s2s && hub.GetPresetTopology() == ncpb.PresetTopology_STAR && groupID(sp.Group) != "center" {
			return apierror.InvalidArgument("Hybrid spokes with site-to-site data transfer enabled must be in the center spoke group")
		}
	}
	if project != hubProject && sp.GetLinkedVpcNetwork() == nil && sp.GetLinkedProducerVpcNetwork() == nil {
		return apierror.InvalidArgument("only VPC spokes may be in a project other than the hub's")
	}
	return nil
}

// checkNetworkFreeLocked refuses a network that is already a spoke, or
// left another hub less than spokeCooldown ago.
func (s *Server) checkNetworkFreeLocked(net, hub string) error {
	for _, o := range s.spokes {
		if spokeNetwork(o) == net && isVPCSpoke(o) {
			return apierror.AlreadyExists("The network %s is already a spoke (%s) of the hub %s: a VPC network can connect to one hub at a time", net, o.GetName(), o.GetHub())
		}
	}
	if l, ok := s.left[net]; ok && l.Hub != hub {
		if wait := l.When.Add(spokeCooldown).Sub(s.now()); wait > 0 {
			return apierror.FailedPrecondition("The network %s left the hub %s less than 10 minutes ago: it can be added to another hub in %s",
				net, l.Hub, wait.Round(time.Second))
		}
	}
	return nil
}

// checkHybridLocked checks a hybrid spoke's resources and fills in their
// network.
func (s *Server) checkHybridLocked(sp *ncpb.Spoke, region string) error {
	hc := s.hubCompute()
	var refs []string
	var field string
	var network *string
	var include []string
	keywords := []string{"ALL_IPV4_RANGES", "ALL_IPV6_RANGES"}
	switch {
	case sp.GetLinkedVpnTunnels() != nil:
		sp.SpokeType, field = ncpb.SpokeType_VPN_TUNNEL, "linked_vpn_tunnels.uris"
		l := sp.GetLinkedVpnTunnels()
		refs, network, include = l.GetUris(), &l.VpcNetwork, l.GetIncludeImportRanges()
	case sp.GetLinkedInterconnectAttachments() != nil:
		sp.SpokeType, field = ncpb.SpokeType_INTERCONNECT_ATTACHMENT, "linked_interconnect_attachments.uris"
		l := sp.GetLinkedInterconnectAttachments()
		refs, network, include = l.GetUris(), &l.VpcNetwork, l.GetIncludeImportRanges()
	case sp.GetLinkedRouterApplianceInstances() != nil:
		sp.SpokeType, field = ncpb.SpokeType_ROUTER_APPLIANCE, "linked_router_appliance_instances.instances"
		l := sp.GetLinkedRouterApplianceInstances()
		for _, i := range l.GetInstances() {
			refs = append(refs, i.GetVirtualMachine())
		}
		network, include = &l.VpcNetwork, l.GetIncludeImportRanges()
		keywords = []string{"ALL_IPV4_RANGES"}
	}
	if len(refs) == 0 {
		return apierror.InvalidArgument("%s is required", field)
	}
	if err := checkLinkLimit(sp.GetSpokeType(), field, len(refs)); err != nil {
		return err
	}
	if err := checkRangeListMax("include_import_ranges", include, maxHybridFilterRanges, keywords...); err != nil {
		return err
	}
	seen := map[string]bool{}
	for i, ref := range refs {
		rel := computeRel(ref)
		if seen[rel] {
			return apierror.InvalidArgument("%s[%d] %s is listed twice", field, i, rel)
		}
		seen[rel] = true
		for _, o := range s.spokes {
			_, links, appl, _ := hybridOf(o)
			for _, vm := range appl {
				links = append(links, vm)
			}
			for _, l := range links {
				if computeRel(l) == rel {
					return apierror.AlreadyExists("%s is already linked to the spoke %s", rel, o.GetName())
				}
			}
		}
		switch sp.GetSpokeType() {
		case ncpb.SpokeType_ROUTER_APPLIANCE:
			sp.GetLinkedRouterApplianceInstances().GetInstances()[i].VirtualMachine = rel
		case ncpb.SpokeType_VPN_TUNNEL:
			sp.GetLinkedVpnTunnels().Uris[i] = rel
		default:
			sp.GetLinkedInterconnectAttachments().Uris[i] = rel
		}
		if hc == nil {
			continue
		}
		lk, ok := hc.Link(rel)
		if !ok {
			return apierror.InvalidArgument("%s[%d]: the resource %s was not found", field, i, rel)
		}
		if lk.Region != region {
			return apierror.InvalidArgument("%s[%d] %s is in %s: a hybrid spoke is in the region of its resources, %s", field, i, rel, lk.Region, region)
		}
		if *network == "" {
			*network = lk.Network
		} else if computeRel(*network) != lk.Network {
			return apierror.InvalidArgument("%s[%d] %s is in the network %s; the spoke's resources must all be in %s", field, i, rel, lk.Network, computeRel(*network))
		}
		switch sp.GetSpokeType() {
		case ncpb.SpokeType_VPN_TUNNEL:
			if !lk.HA {
				return apierror.InvalidArgument("%s is a Classic VPN tunnel: only HA VPN tunnels can be linked to a spoke", rel)
			}
		case ncpb.SpokeType_ROUTER_APPLIANCE:
			inst := sp.GetLinkedRouterApplianceInstances().GetInstances()[i]
			if inst.GetIpAddress() != lk.IP {
				return apierror.InvalidArgument("linked_router_appliance_instances.instances[%d].ip_address %q is not the internal IP address of %s (%s)", i, inst.GetIpAddress(), rel, lk.IP)
			}
			if !lk.CanIPForward {
				return apierror.InvalidArgument("The instance %s must have IP forwarding (canIpForward) enabled to be a router appliance", rel)
			}
		}
	}
	*network = computeRel(*network)
	return nil
}

func (s *Server) GetSpoke(_ context.Context, req *ncpb.GetSpokeRequest) (*ncpb.Spoke, error) {
	if _, _, _, err := spokeName(req.GetName()); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sp, ok := s.spokes[req.GetName()]
	if !ok {
		return nil, s.hubNotFound(req.GetName())
	}
	return clone(sp), nil
}

func (s *Server) ListSpokes(_ context.Context, req *ncpb.ListSpokesRequest) (*ncpb.ListSpokesResponse, error) {
	project, location, err := spokeParent("parent", req.GetParent())
	if err != nil && !strings.HasSuffix(req.GetParent(), "/locations/-") {
		return nil, err
	}
	if strings.HasSuffix(req.GetParent(), "/locations/-") {
		project, location = strings.Split(req.GetParent(), "/")[1], "-"
	}
	s.mu.Lock()
	all := []*ncpb.Spoke{}
	for _, k := range sortedKeys(s.spokes, "projects/"+project+"/locations/") {
		if location == "-" || strings.Split(k, "/")[3] == location {
			all = append(all, clone(s.spokes[k]))
		}
	}
	s.mu.Unlock()
	out, next, err := listPage("spokes:"+req.GetParent(), all, req.GetFilter(), req.GetOrderBy(), req.GetPageToken(), req.GetPageSize(),
		func(sp *ncpb.Spoke) string { return sp.GetName() })
	if err != nil {
		return nil, err
	}
	return &ncpb.ListSpokesResponse{Spokes: out, NextPageToken: next}, nil
}

// UpdateSpoke changes a spoke's description, labels, export or import
// ranges. A VPC spoke of a project other than its hub's, unless its group
// auto-accepts the project, proposes new export ranges for review.
func (s *Server) UpdateSpoke(_ context.Context, req *ncpb.UpdateSpokeRequest) (*longrunningpb.Operation, error) {
	in := req.GetSpoke()
	if in == nil {
		return nil, apierror.InvalidArgument("spoke is required")
	}
	parentName, _, _, err := spokeName(in.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.spokes[in.GetName()]
	if !ok {
		return nil, s.hubNotFound(in.GetName())
	}
	if in.GetEtag() != "" && in.GetEtag() != cur.GetEtag() {
		return nil, apierror.Aborted("the etag %q is not the spoke's current etag: read it again and retry", in.GetEtag())
	}
	next := clone(cur)
	paths := req.GetUpdateMask().GetPaths()
	if len(paths) == 0 {
		paths = []string{"description", "labels"}
	}
	var exportPaths []string
	for _, p := range paths {
		switch p {
		case "description":
			next.Description = in.GetDescription()
		case "labels":
			next.Labels = in.GetLabels()
		case "linked_vpc_network.include_export_ranges", "linkedVpcNetwork.includeExportRanges",
			"linked_vpc_network.exclude_export_ranges", "linkedVpcNetwork.excludeExportRanges":
			if next.GetLinkedVpcNetwork() == nil {
				return nil, apierror.InvalidArgument("%s: the spoke is not a VPC spoke", p)
			}
			exportPaths = append(exportPaths, p)
		case "linked_vpn_tunnels.include_import_ranges", "linkedVpnTunnels.includeImportRanges",
			"linked_interconnect_attachments.include_import_ranges", "linkedInterconnectAttachments.includeImportRanges",
			"linked_router_appliance_instances.include_import_ranges", "linkedRouterApplianceInstances.includeImportRanges":
			var inc []string
			kw := []string{"ALL_IPV4_RANGES", "ALL_IPV6_RANGES"}
			switch {
			case next.GetLinkedVpnTunnels() != nil && strings.Contains(strings.ToLower(p), "vpn"):
				inc = in.GetLinkedVpnTunnels().GetIncludeImportRanges()
				next.LinkedVpnTunnels.IncludeImportRanges = inc
			case next.GetLinkedInterconnectAttachments() != nil && strings.Contains(strings.ToLower(p), "interconnect"):
				inc = in.GetLinkedInterconnectAttachments().GetIncludeImportRanges()
				next.LinkedInterconnectAttachments.IncludeImportRanges = inc
			case next.GetLinkedRouterApplianceInstances() != nil && strings.Contains(strings.ToLower(p), "router"):
				inc = in.GetLinkedRouterApplianceInstances().GetIncludeImportRanges()
				next.LinkedRouterApplianceInstances.IncludeImportRanges = inc
				kw = kw[:1]
			default:
				return nil, apierror.InvalidArgument("%s is not a field of this spoke", p)
			}
			if err := checkRangeListMax("include_import_ranges", inc, maxHybridFilterRanges, kw...); err != nil {
				return nil, err
			}
		case "gateway.capacity":
			// "Spoke capacity can be updated after creation" (ncc-gateway/setup-overview).
			if next.GetGateway() == nil {
				return nil, apierror.InvalidArgument("%s: the spoke is not a gateway spoke", p)
			}
			if in.GetGateway().GetCapacity() == ncpb.Gateway_GATEWAY_CAPACITY_UNSPECIFIED {
				return nil, apierror.InvalidArgument("gateway.capacity is required")
			}
			next.Gateway.Capacity = in.GetGateway().GetCapacity()
		case "hub", "group", "gateway", "gateway.ip_range_reservations", "gateway.ipRangeReservations", "linked_vpc_network", "linkedVpcNetwork", "linked_vpc_network.uri", "linkedVpcNetwork.uri",
			"linked_vpn_tunnels", "linkedVpnTunnels", "linked_interconnect_attachments", "linkedInterconnectAttachments",
			"linked_router_appliance_instances", "linkedRouterApplianceInstances", "linked_producer_vpc_network", "linkedProducerVpcNetwork":
			return nil, apierror.InvalidArgument("%s cannot be updated: delete the spoke and create a new one", p)
		default:
			return nil, apierror.InvalidArgument("update_mask path %q is not a field of Spoke that can be updated", p)
		}
	}
	if len(exportPaths) > 0 {
		inc, exc := next.GetLinkedVpcNetwork().GetIncludeExportRanges(), next.GetLinkedVpcNetwork().GetExcludeExportRanges()
		for _, p := range exportPaths {
			if strings.Contains(strings.ToLower(p), "include") {
				inc = in.GetLinkedVpcNetwork().GetIncludeExportRanges()
			} else {
				exc = in.GetLinkedVpcNetwork().GetExcludeExportRanges()
			}
		}
		if err := checkExportFilters(inc, exc, s.rangesOfLocked(next.GetLinkedVpcNetwork().GetUri())); err != nil {
			return nil, err
		}
		if s.autoAcceptedLocked(next) {
			next.LinkedVpcNetwork.IncludeExportRanges, next.LinkedVpcNetwork.ExcludeExportRanges = inc, exc
		} else {
			// A proposal: the hub's administrator reviews it.
			next.LinkedVpcNetwork.ProposedIncludeExportRanges, next.LinkedVpcNetwork.ProposedExcludeExportRanges = inc, exc
			next.FieldPathsPendingUpdate = []string{"linked_vpc_network.include_export_ranges", "linked_vpc_network.exclude_export_ranges"}
			next.Reasons = append(dropReason(next.Reasons, ncpb.Spoke_StateReason_UPDATE_REJECTED), &ncpb.Spoke_StateReason{
				Code: ncpb.Spoke_StateReason_UPDATE_PENDING_REVIEW, Message: "Spoke update is pending review by the hub administrator."})
		}
	}
	next.UpdateTime = timestamppb.New(s.now())
	next.Etag = randomHex(8)
	s.spokes[next.Name] = next
	s.syncLocked()
	return s.opLocked(parentName, next.Name, "update", clone(next))
}

func dropReason(l []*ncpb.Spoke_StateReason, codes ...ncpb.Spoke_StateReason_Code) []*ncpb.Spoke_StateReason {
	var out []*ncpb.Spoke_StateReason
	for _, r := range l {
		drop := false
		for _, c := range codes {
			drop = drop || r.GetCode() == c
		}
		if !drop {
			out = append(out, r)
		}
	}
	return out
}

func (s *Server) DeleteSpoke(_ context.Context, req *ncpb.DeleteSpokeRequest) (*longrunningpb.Operation, error) {
	parentName, _, _, err := spokeName(req.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sp, ok := s.spokes[req.GetName()]
	if !ok {
		return nil, s.hubNotFound(req.GetName())
	}
	for _, o := range s.spokes {
		if o.GetLinkedProducerVpcNetwork().GetServiceConsumerVpcSpoke() == sp.GetName() {
			return nil, apierror.FailedPrecondition("The spoke %s is the consumer VPC spoke of the producer VPC spoke %s: delete that first", sp.GetName(), o.GetName())
		}
	}
	if isVPCSpoke(sp) && sp.GetState() == ncpb.State_ACTIVE {
		s.left[spokeNetwork(sp)] = left{Hub: sp.GetHub(), When: s.now()}
	}
	delete(s.spokes, req.GetName())
	s.dropGatewayRoutesLocked(req.GetName())
	s.syncLocked()
	return s.opLocked(parentName, req.GetName(), "delete", nil)
}

// reviewLocked finds the hub's spoke spokeURI for AcceptHubSpoke and its
// siblings.
func (s *Server) reviewLocked(hub, spokeURI string) (*ncpb.Spoke, error) {
	if !hubNameRE.MatchString(hub) {
		return nil, apierror.InvalidArgument("name %q must be projects/{project}/locations/global/hubs/{hub}", hub)
	}
	if _, ok := s.hubs[hub]; !ok {
		return nil, s.hubNotFound(hub)
	}
	if spokeURI == "" {
		return nil, apierror.InvalidArgument("spoke_uri is required")
	}
	sp, ok := s.spokes[hubRel(spokeURI)]
	if !ok || sp.GetHub() != hub {
		return nil, apierror.NotFound("The spoke %s is not a spoke of the hub %s", spokeURI, hub)
	}
	return sp, nil
}

// AcceptHubSpoke accepts a proposed or rejected spoke: it is ACTIVE.
func (s *Server) AcceptHubSpoke(_ context.Context, req *ncpb.AcceptHubSpokeRequest) (*longrunningpb.Operation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sp, err := s.reviewLocked(req.GetName(), req.GetSpokeUri())
	if err != nil {
		return nil, err
	}
	if sp.GetState() == ncpb.State_ACTIVE {
		return nil, apierror.FailedPrecondition("The spoke %s is already ACTIVE in the hub %s", sp.GetName(), sp.GetHub())
	}
	if isVPCSpoke(sp) {
		if err := s.checkNetworkFreeLocked2(sp); err != nil {
			return nil, err
		}
		if err := s.checkActiveVPCSpokesLocked(sp.GetHub()); err != nil {
			return nil, err
		}
		if err := s.checkSubnetRoutesLocked(sp); err != nil {
			return nil, err
		}
	}
	sp.State = ncpb.State_ACTIVE
	sp.Reasons = dropReason(sp.Reasons, ncpb.Spoke_StateReason_PENDING_REVIEW, ncpb.Spoke_StateReason_REJECTED)
	sp.UpdateTime = timestamppb.New(s.now())
	sp.Etag = randomHex(8)
	s.syncLocked()
	return s.opLocked(hubParent(req.GetName()), req.GetName(), "accept", &ncpb.AcceptHubSpokeResponse{Spoke: clone(sp)})
}

// checkNetworkFreeLocked2 is checkNetworkFreeLocked for a spoke that
// exists: only another spoke of its network counts.
func (s *Server) checkNetworkFreeLocked2(sp *ncpb.Spoke) error {
	for _, o := range s.spokes {
		if o.GetName() != sp.GetName() && isVPCSpoke(o) && o.GetState() == ncpb.State_ACTIVE && spokeNetwork(o) == spokeNetwork(sp) {
			return apierror.FailedPrecondition("The network %s is already an active spoke (%s)", spokeNetwork(sp), o.GetName())
		}
	}
	return nil
}

func hubParent(hub string) string { return strings.Join(strings.Split(hub, "/")[:4], "/") }

// RejectHubSpoke rejects a proposed or ACTIVE spoke: it is INACTIVE,
// REJECTED, with the details given, and exchanges no routes.
func (s *Server) RejectHubSpoke(_ context.Context, req *ncpb.RejectHubSpokeRequest) (*longrunningpb.Operation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sp, err := s.reviewLocked(req.GetName(), req.GetSpokeUri())
	if err != nil {
		return nil, err
	}
	for _, r := range sp.GetReasons() {
		if r.GetCode() == ncpb.Spoke_StateReason_REJECTED {
			return nil, apierror.FailedPrecondition("The spoke %s is already rejected", sp.GetName())
		}
	}
	if sp.GetState() == ncpb.State_ACTIVE && isVPCSpoke(sp) {
		s.left[spokeNetwork(sp)] = left{Hub: sp.GetHub(), When: s.now()}
	}
	sp.State = ncpb.State_INACTIVE
	// A rejected spoke's earlier reviews are moot: its pending update, if
	// any, goes with them.
	if l := sp.GetLinkedVpcNetwork(); l != nil {
		l.ProposedIncludeExportRanges, l.ProposedExcludeExportRanges = nil, nil
	}
	sp.FieldPathsPendingUpdate = nil
	sp.Reasons = append(dropReason(sp.Reasons, ncpb.Spoke_StateReason_PENDING_REVIEW, ncpb.Spoke_StateReason_UPDATE_PENDING_REVIEW,
		ncpb.Spoke_StateReason_UPDATE_REJECTED), &ncpb.Spoke_StateReason{
		Code: ncpb.Spoke_StateReason_REJECTED, Message: "Spoke was rejected by the hub administrator.", UserDetails: req.GetDetails()})
	sp.UpdateTime = timestamppb.New(s.now())
	sp.Etag = randomHex(8)
	s.syncLocked()
	return s.opLocked(hubParent(req.GetName()), req.GetName(), "reject", &ncpb.RejectHubSpokeResponse{Spoke: clone(sp)})
}

// pendingUpdateLocked is the spoke whose proposed update is reviewed,
// checking its etag.
func (s *Server) pendingUpdateLocked(hub, spokeURI, etag string) (*ncpb.Spoke, error) {
	sp, err := s.reviewLocked(hub, spokeURI)
	if err != nil {
		return nil, err
	}
	if etag == "" {
		return nil, apierror.InvalidArgument("spoke_etag is required")
	}
	if etag != sp.GetEtag() {
		return nil, apierror.Aborted("the spoke_etag %q is not the spoke's current etag: read it again and retry", etag)
	}
	if len(sp.GetFieldPathsPendingUpdate()) == 0 {
		return nil, apierror.FailedPrecondition("The spoke %s has no update pending review", sp.GetName())
	}
	return sp, nil
}

// AcceptSpokeUpdate applies a spoke's proposed export ranges.
func (s *Server) AcceptSpokeUpdate(_ context.Context, req *ncpb.AcceptSpokeUpdateRequest) (*longrunningpb.Operation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sp, err := s.pendingUpdateLocked(req.GetName(), req.GetSpokeUri(), req.GetSpokeEtag())
	if err != nil {
		return nil, err
	}
	l := sp.GetLinkedVpcNetwork()
	l.IncludeExportRanges, l.ExcludeExportRanges = l.GetProposedIncludeExportRanges(), l.GetProposedExcludeExportRanges()
	l.ProposedIncludeExportRanges, l.ProposedExcludeExportRanges = nil, nil
	sp.FieldPathsPendingUpdate = nil
	sp.Reasons = dropReason(sp.Reasons, ncpb.Spoke_StateReason_UPDATE_PENDING_REVIEW, ncpb.Spoke_StateReason_UPDATE_REJECTED)
	sp.UpdateTime = timestamppb.New(s.now())
	sp.Etag = randomHex(8)
	s.syncLocked()
	return s.opLocked(hubParent(req.GetName()), req.GetName(), "acceptSpokeUpdate", &ncpb.AcceptSpokeUpdateResponse{Spoke: clone(sp)})
}

// RejectSpokeUpdate drops a spoke's proposed export ranges: the reason is
// UPDATE_REJECTED, with the details given.
func (s *Server) RejectSpokeUpdate(_ context.Context, req *ncpb.RejectSpokeUpdateRequest) (*longrunningpb.Operation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sp, err := s.pendingUpdateLocked(req.GetName(), req.GetSpokeUri(), req.GetSpokeEtag())
	if err != nil {
		return nil, err
	}
	l := sp.GetLinkedVpcNetwork()
	l.ProposedIncludeExportRanges, l.ProposedExcludeExportRanges = nil, nil
	sp.FieldPathsPendingUpdate = nil
	sp.Reasons = append(dropReason(sp.Reasons, ncpb.Spoke_StateReason_UPDATE_PENDING_REVIEW), &ncpb.Spoke_StateReason{
		Code: ncpb.Spoke_StateReason_UPDATE_REJECTED, Message: "Spoke update was rejected by the hub administrator.", UserDetails: req.GetDetails()})
	sp.UpdateTime = timestamppb.New(s.now())
	sp.Etag = randomHex(8)
	s.syncLocked()
	return s.opLocked(hubParent(req.GetName()), req.GetName(), "rejectSpokeUpdate", &ncpb.RejectSpokeUpdateResponse{Spoke: clone(sp)})
}

// spokeNetworkRef is a network reference with a bare name taken as a
// network of the spoke's project, as gcloud's --vpc-network=NETWORK sends
// it (gcloud network-connectivity spokes linked-vpc-network create,
// re-read 2026-12-02).
func spokeNetworkRef(ref, project string) string {
	if r := strings.TrimSpace(ref); r != "" && !strings.Contains(r, "/") {
		return "projects/" + project + "/global/networks/" + r
	}
	return ref
}
