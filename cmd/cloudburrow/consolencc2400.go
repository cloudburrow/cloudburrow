package main

// Network Connectivity Center (#2400), as Google's console has it
// (https://docs.cloud.google.com/network-connectivity/docs/network-connectivity-center/how-to/working-with-hubs-spokes,
// re-read 2026-12-02): the Network Connectivity Center page
// (/hybrid/hubs/list) lists hubs, with a Spokes tab; Create hub (Hub name,
// Description, Private Service Connect connection propagation, the
// topology) ending in Create; Add spokes (Spoke name, Description, Spoke
// type, Spoke group, Associated VPC network and the VPC spoke filter's
// include and exclude export ranges, or the hybrid spoke's region,
// Site-to-site data transfer, VPC network, its VPN tunnels, VLAN
// attachments or instances and the hybrid spoke filter) ending in
// Create; a hub's page with its Spokes, Route tables and Groups, Edit hub
// ending in Save, Delete hub; a spoke's page with Accept spoke and Reject
// spoke for a proposal. VPC network's Internal ranges page
// (vpc/docs/create-use-internal-ranges) and the Routes page's
// policy-based routes (vpc/docs/policy-based-routes) take the rest. The
// lists' columns, the hub page's tabs past Spokes, the Spokes tab's path
// and the pages' paths of internal ranges and policy-based routes are not
// in the docs (UNVERIFIED, re-read 2026-12-02: the same pages).

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"sort"
	"strconv"
	"strings"

	ncpb "cloud.google.com/go/networkconnectivity/apiv1/networkconnectivitypb"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/locations"
	"github.com/cloudburrow/cloudburrow/internal/service/networkconnectivity"
)

func nccGlobal(project string) string { return "projects/" + project + "/locations/global" }

func nccTitle(e fmt.Stringer) string { return vpcTitle(e.String()) }

func nccList(s string) []string {
	var out []string
	for _, v := range strings.Split(s, ",") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// --- Hubs ---

type nccHubsProvider struct{ computeScreen }

func (nccHubsProvider) ID() string    { return "ncc-hubs" }
func (nccHubsProvider) Title() string { return "Network Connectivity Center" }

func (p nccHubsProvider) nc() *networkconnectivity.Server { return p.svc.NetworkConnectivity() }

const nccHubNote = "A hub connects VPC networks and on-premises networks, through spokes, so that they reach each other."

func (p nccHubsProvider) List(ctx context.Context, project string) (console.Listing, error) {
	listing := console.Listing{Columns: []string{"Topology", "Spokes", "Route tables", "Description"}, NameColumn: "Hub name",
		Noun: "hubs", Note: nccHubNote}
	nc := p.nc()
	if nc == nil {
		return listing, errors.New(ncNotStarted)
	}
	if project == "" {
		listing.Prompt = "Hubs are listed per project. Choose one in the toolbar."
		return listing, nil
	}
	resp, err := nc.ListHubs(ctx, &ncpb.ListHubsRequest{Parent: nccGlobal(project), PageSize: 1000})
	if err != nil {
		return listing, err
	}
	for _, h := range resp.GetHubs() {
		n := 0
		for _, c := range h.GetSpokeSummary().GetSpokeTypeCounts() {
			n += int(c.GetCount())
		}
		listing.Items = append(listing.Items, console.Resource{Name: vpcLast(h.GetName()), Fields: map[string]string{"Hub name": vpcLast(h.GetName()),
			"Topology": nccTitle(h.GetPresetTopology()), "Spokes": strconv.Itoa(n), "Route tables": strconv.Itoa(len(h.GetRouteTables())),
			"Description": vpcDash(h.GetDescription())}})
	}
	listing.Total = len(listing.Items)
	return listing, nil
}

func (nccHubsProvider) CreateForm() (string, []console.Field) {
	return "Create hub", []console.Field{
		{Name: "name", Label: "Hub name", Type: "text", Required: true, Pattern: computeNamePattern, Help: computeNameHelp, Section: "Basic configuration"},
		{Name: "description", Label: "Description", Type: "text", Section: "Basic configuration"},
		{Name: "exportPsc", Label: "Private Service Connect connection propagation", Type: "checkbox", Section: "Basic configuration",
			Help: "Propagate the Private Service Connect endpoints of each VPC spoke to the hub's other spokes."},
		{Name: "topology", Label: "Topology", Type: "radio", Default: "MESH", Options: []string{"MESH", "STAR"},
			OptionLabels: map[string]string{"MESH": "Mesh: every spoke reaches every other spoke", "STAR": "Star: edge spokes reach center spokes only"},
			Section:      "Topology", Help: "The topology can't be changed once the hub is created."},
	}
}

func (nccHubsProvider) CreateTitle() string  { return "Create hub" }
func (nccHubsProvider) CreateSubmit() string { return "Create" }

func (p nccHubsProvider) Create(ctx context.Context, project string, v map[string]string) (string, error) {
	nc := p.nc()
	if nc == nil {
		return "", errors.New(ncNotStarted)
	}
	name := strings.TrimSpace(v["name"])
	topo := ncpb.PresetTopology_MESH
	if v["topology"] == "STAR" {
		topo = ncpb.PresetTopology_STAR
	}
	_, err := nc.CreateHub(ctx, &ncpb.CreateHubRequest{Parent: nccGlobal(project), HubId: name, Hub: &ncpb.Hub{
		Description: strings.TrimSpace(v["description"]), PresetTopology: topo, ExportPsc: proto.Bool(v["exportPsc"] == "true")}})
	return name, err
}

func (p nccHubsProvider) hubName(project, id string) string {
	return nccGlobal(project) + "/hubs/" + id
}

func (p nccHubsProvider) Detail(ctx context.Context, project string, path []string) (console.Detail, error) {
	nc := p.nc()
	if nc == nil {
		return console.Detail{Unavailable: ncNotStarted}, nil
	}
	if len(path) != 1 {
		return console.DeeperThan(1, path), nil
	}
	hub := p.hubName(project, path[0])
	h, err := nc.GetHub(ctx, &ncpb.GetHubRequest{Name: hub})
	if err != nil {
		return console.Detail{}, err
	}
	spokes, err := nc.ListHubSpokes(ctx, &ncpb.ListHubSpokesRequest{Name: hub, PageSize: 1000, View: ncpb.ListHubSpokesRequest_DETAILED})
	if err != nil {
		return console.Detail{}, err
	}
	sl := console.Listing{Columns: nccSpokeColumns(), NameColumn: "Spoke name", Noun: "spokes",
		Note: "Spokes of other projects are proposals until you accept them on the spoke's page."}
	for _, sp := range spokes.GetSpokes() {
		row := nccSpokeRow(sp)
		row.Target, row.Opens = nil, nil
		sl.Items = append(sl.Items, row)
	}
	sl.Total = len(sl.Items)
	routes := console.Listing{Columns: []string{"Route table", "Type", "Next hop", "Spoke", "Location", "State"}, NameColumn: "IP range",
		Noun: "routes", Note: "Each spoke group's routes: the subnets of its VPC spokes and the dynamic routes of its hybrid spokes the topology lets in."}
	tables, err := nc.ListRouteTables(ctx, &ncpb.ListRouteTablesRequest{Parent: hub, PageSize: 1000})
	if err != nil {
		return console.Detail{}, err
	}
	for _, t := range tables.GetRouteTables() {
		rl, err := nc.ListRoutes(ctx, &ncpb.ListRoutesRequest{Parent: t.GetName(), PageSize: 1000})
		if err != nil {
			return console.Detail{}, err
		}
		for _, r := range rl.GetRoutes() {
			hop := r.GetNextHopVpcNetwork().GetUri()
			switch {
			case r.GetNextHopVpnTunnel() != nil:
				hop = r.GetNextHopVpnTunnel().GetUri()
			case r.GetNextHopInterconnectAttachment() != nil:
				hop = r.GetNextHopInterconnectAttachment().GetUri()
			case r.GetNextHopRouterApplianceInstance() != nil:
				hop = r.GetNextHopRouterApplianceInstance().GetUri()
			}
			routes.Items = append(routes.Items, console.Resource{Name: r.GetIpCidrRange(), Fields: map[string]string{
				"Route table": vpcLast(t.GetName()), "IP range": r.GetIpCidrRange(), "Type": nccTitle(r.GetType()), "Next hop": vpcLast(hop),
				"Spoke": vpcLast(r.GetSpoke()), "Location": r.GetLocation(), "State": nccTitle(r.GetState())}})
		}
	}
	routes.Total = len(routes.Items)
	groups := console.Listing{Columns: []string{"Route table", "Auto-accepted projects"}, NameColumn: "Group", Noun: "spoke groups"}
	gl, err := nc.ListGroups(ctx, &ncpb.ListGroupsRequest{Parent: hub, PageSize: 1000})
	if err != nil {
		return console.Detail{}, err
	}
	for _, g := range gl.GetGroups() {
		groups.Items = append(groups.Items, console.Resource{Name: vpcLast(g.GetName()), Fields: map[string]string{"Group": vpcLast(g.GetName()),
			"Route table": vpcLast(g.GetRouteTable()), "Auto-accepted projects": vpcDash(strings.Join(g.GetAutoAccept().GetAutoAcceptProjects(), ", "))}})
	}
	groups.Total = len(groups.Items)
	vpcs := make([]string, 0, len(h.GetRoutingVpcs()))
	for _, r := range h.GetRoutingVpcs() {
		vpcs = append(vpcs, vpcLast(r.GetUri()))
	}
	psc := "Off"
	if h.GetExportPsc() {
		psc = "On"
	}
	edit := []console.Field{
		{Name: "description", Label: "Description", Type: "text", Default: h.GetDescription()},
		{Name: "exportPsc", Label: "Private Service Connect connection propagation", Type: "checkbox", Default: strconv.FormatBool(h.GetExportPsc())},
		{Name: "autoAccept", Label: "Auto-accept spokes from projects", Type: "text",
			Help: "Project IDs, separated by commas, whose spokes join the hub's default (or edge) group without review."},
	}
	return console.Detail{
		Summary: []console.Property{{Label: "Hub name", Value: vpcLast(h.GetName())}, {Label: "Topology", Value: nccTitle(h.GetPresetTopology())}},
		Sections: []console.Section{
			{ID: "details", Label: "Details", Kind: console.KindProperties, Groups: []console.PropertyGroup{{Heading: "Hub", Properties: []console.Property{
				{Label: "Description", Value: vpcDash(h.GetDescription())}, {Label: "Unique ID", Value: h.GetUniqueId()},
				{Label: "State", Value: nccTitle(h.GetState())}, {Label: "Policy mode", Value: nccTitle(h.GetPolicyMode())},
				{Label: "Private Service Connect connection propagation", Value: psc},
				{Label: "Routing VPC networks", Value: vpcDash(strings.Join(vpcs, ", "))}}}}},
			{ID: "spokes", Label: "Spokes", Listing: sl},
			{ID: "routes", Label: "Route tables", Listing: routes},
			{ID: "groups", Label: "Groups", Listing: groups},
		},
		Edit: &console.EditForm{Label: "Edit hub", Title: "Edit hub", Submit: "Save", Fields: edit,
			Note: "A hub's topology can't be changed: create another hub for another topology."},
	}, nil
}

func (p nccHubsProvider) Edit(ctx context.Context, project string, path []string, v map[string]string) error {
	nc := p.nc()
	if nc == nil {
		return errors.New(ncNotStarted)
	}
	if len(path) != 1 {
		return errors.New("only a hub can be edited")
	}
	hub := p.hubName(project, path[0])
	if _, err := nc.UpdateHub(ctx, &ncpb.UpdateHubRequest{Hub: &ncpb.Hub{Name: hub, Description: strings.TrimSpace(v["description"]),
		ExportPsc: proto.Bool(v["exportPsc"] == "true")}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"description", "export_psc"}}}); err != nil {
		return err
	}
	if projects := nccList(v["autoAccept"]); len(projects) > 0 {
		h, err := nc.GetHub(ctx, &ncpb.GetHubRequest{Name: hub})
		if err != nil {
			return err
		}
		g := "default"
		if h.GetPresetTopology() == ncpb.PresetTopology_STAR {
			g = "edge"
		}
		_, err = nc.UpdateGroup(ctx, &ncpb.UpdateGroupRequest{Group: &ncpb.Group{Name: hub + "/groups/" + g,
			AutoAccept: &ncpb.AutoAccept{AutoAcceptProjects: projects}}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"auto_accept"}}})
		return err
	}
	return nil
}

func (nccHubsProvider) DeleteLabel() string { return "Delete hub" }

func (p nccHubsProvider) Delete(ctx context.Context, project, row string) error {
	nc := p.nc()
	if nc == nil {
		return errors.New(ncNotStarted)
	}
	_, err := nc.DeleteHub(ctx, &ncpb.DeleteHubRequest{Name: p.hubName(project, row)})
	return err
}

// --- Spokes ---

type nccSpokesProvider struct{ computeScreen }

func (nccSpokesProvider) ID() string    { return "ncc-spokes" }
func (nccSpokesProvider) Title() string { return "Network Connectivity Center" }

func (p nccSpokesProvider) nc() *networkconnectivity.Server { return p.svc.NetworkConnectivity() }

func nccSpokeColumns() []string {
	return []string{"Hub", "Spoke type", "Group", "Location", "Resources", "State"}
}

// nccSpokeResources are what a spoke links.
func nccSpokeResources(sp *ncpb.Spoke) string {
	var l []string
	switch {
	case sp.GetLinkedVpcNetwork() != nil:
		l = []string{sp.GetLinkedVpcNetwork().GetUri()}
	case sp.GetLinkedProducerVpcNetwork() != nil:
		l = []string{sp.GetLinkedProducerVpcNetwork().GetProducerNetwork()}
	case sp.GetLinkedVpnTunnels() != nil:
		l = sp.GetLinkedVpnTunnels().GetUris()
	case sp.GetLinkedInterconnectAttachments() != nil:
		l = sp.GetLinkedInterconnectAttachments().GetUris()
	case sp.GetLinkedRouterApplianceInstances() != nil:
		for _, i := range sp.GetLinkedRouterApplianceInstances().GetInstances() {
			l = append(l, i.GetVirtualMachine())
		}
	case sp.GetGateway() != nil:
		for _, r := range sp.GetGateway().GetIpRangeReservations() {
			l = append(l, r.GetIpRange())
		}
	}
	out := make([]string, 0, len(l))
	for _, v := range l {
		out = append(out, vpcLast(v))
	}
	return strings.Join(out, ", ")
}

// nccSpokeState is a spoke's state, naming a proposal's review.
func nccSpokeState(sp *ncpb.Spoke) string {
	for _, r := range sp.GetReasons() {
		switch r.GetCode() {
		case ncpb.Spoke_StateReason_PENDING_REVIEW:
			return "Pending review"
		case ncpb.Spoke_StateReason_REJECTED:
			return "Rejected"
		case ncpb.Spoke_StateReason_UPDATE_PENDING_REVIEW:
			return "Update pending review"
		}
	}
	return nccTitle(sp.GetState())
}

func nccSpokeRow(sp *ncpb.Spoke) console.Resource {
	p := strings.Split(sp.GetName(), "/")
	loc, id := p[3], p[5]
	return console.Resource{Name: id, Target: []string{p[1], loc, id}, Opens: []string{p[1], loc, id}, Fields: map[string]string{
		"Spoke name": id, "Hub": vpcLast(sp.GetHub()), "Spoke type": nccTitle(sp.GetSpokeType()), "Group": vpcLast(sp.GetGroup()),
		"Location": loc, "Resources": vpcDash(nccSpokeResources(sp)), "State": nccSpokeState(sp)}}
}

func (p nccSpokesProvider) List(ctx context.Context, project string) (console.Listing, error) {
	listing := console.Listing{Columns: nccSpokeColumns(), NameColumn: "Spoke name", Noun: "spokes", Note: nccHubNote}
	nc := p.nc()
	if nc == nil {
		return listing, errors.New(ncNotStarted)
	}
	if project == "" {
		listing.Prompt = "Spokes are listed per project. Choose one in the toolbar."
		return listing, nil
	}
	resp, err := nc.ListSpokes(ctx, &ncpb.ListSpokesRequest{Parent: "projects/" + project + "/locations/-", PageSize: 1000})
	if err != nil {
		return listing, err
	}
	for _, sp := range resp.GetSpokes() {
		listing.Items = append(listing.Items, nccSpokeRow(sp))
	}
	listing.Total = len(listing.Items)
	return listing, nil
}

var nccSpokeTypes = []string{"vpc", "vpn", "vlan", "appliance", "gateway"}

func nccSpokeFields(nets, hubs []string) []console.Field {
	if len(nets) == 0 {
		nets = []string{"default"}
	}
	hybrid := map[string]string{"type": "vpn|vlan|appliance"}
	regional := map[string]string{"type": "vpn|vlan|appliance|gateway"}
	gateway := map[string]string{"type": "gateway"}
	return []console.Field{
		{Name: "hub", Label: "Hub name", Type: "text", Required: true, Section: "Select hub", Options: hubs,
			Help: "A hub of this project, or projects/PROJECT_ID/locations/global/hubs/HUB for a hub of another project: its administrator then reviews the spoke."},
		{Name: "name", Label: "Spoke name", Type: "text", Required: true, Pattern: computeNamePattern, Help: computeNameHelp, Section: "Spoke"},
		{Name: "description", Label: "Description", Type: "text", Section: "Spoke"},
		{Name: "type", Label: "Spoke type", Type: "select", Required: true, Default: "vpc", Options: nccSpokeTypes, Section: "Spoke",
			OptionLabels: map[string]string{"vpc": "VPC network", "vpn": "VPN tunnel", "vlan": "VLAN attachment", "appliance": "Router appliance",
				"gateway": "NCC Gateway"}},
		{Name: "group", Label: "Spoke group", Type: "select", Default: "", Options: []string{"", "default", "center", "edge"}, Section: "Spoke",
			OptionLabels: map[string]string{"": "The hub's default", "default": "Default", "center": "Center", "edge": "Edge"},
			Help:         "A star hub's spokes are in Center or Edge; a mesh hub's in Default."},
		{Name: "network", Label: "Associated VPC network", Type: "select", Default: nets[0], Options: nets, Section: "Spoke",
			VisibleWhen: map[string]string{"type": "vpc"}},
		{Name: "include", Label: "Include export ranges", Type: "text", Section: "VPC spoke filter", VisibleWhen: map[string]string{"type": "vpc"},
			Help: "CIDR ranges, separated by commas, or ALL_PRIVATE_IPV4_RANGES (the default), ALL_IPV4_RANGES or ALL_IPV6_RANGES."},
		{Name: "exclude", Label: "Exclude export ranges", Type: "text", Section: "VPC spoke filter", VisibleWhen: map[string]string{"type": "vpc"},
			Help: "CIDR ranges, separated by commas, within the include ranges, that the spoke does not export."},
		{Name: "region", Label: "Region", Type: "select", Default: "us-central1", Options: locations.Regions, Section: "Spoke", VisibleWhen: regional},
		// An NCC Gateway spoke (#2771; gcloud beta network-connectivity spokes
		// gateways create: --capacity, --ip-range-reservations).
		{Name: "capacity", Label: "Capacity", Type: "select", Default: "10g", Options: []string{"1g", "10g"}, Section: "Spoke", VisibleWhen: gateway,
			OptionLabels: map[string]string{"1g": "1 Gbps", "10g": "10 Gbps"}},
		{Name: "reservations", Label: "IP range reservations", Type: "text", Section: "Spoke", VisibleWhen: gateway,
			Help: "CIDR ranges, separated by commas, reserved for the gateway's internal infrastructure."},
		{Name: "resources", Label: "Resources", Type: "text", Section: "Spoke", VisibleWhen: hybrid,
			Help: "The HA VPN tunnels, VLAN attachments, or router appliance instances as NAME=IP_ADDRESS, of the region, separated by commas."},
		{Name: "s2s", Label: "Site-to-site data transfer", Type: "checkbox", Section: "Spoke", VisibleWhen: hybrid},
		{Name: "importRanges", Label: "Include import ranges", Type: "text", Default: "ALL_IPV4_RANGES", Section: "Hybrid spoke filter", VisibleWhen: hybrid,
			Help: "ALL_IPV4_RANGES (and ALL_IPV6_RANGES) lets the hub's VPC spokes' routes reach this spoke's Cloud Router; empty imports none."},
	}
}

func (nccSpokesProvider) CreateForm() (string, []console.Field) {
	return "Add spokes", nccSpokeFields(nil, nil)
}

func (p nccSpokesProvider) CreateFormFor(ctx context.Context, project string) []console.Field {
	var hubs []string
	if nc := p.nc(); nc != nil && project != "" {
		if resp, err := nc.ListHubs(ctx, &ncpb.ListHubsRequest{Parent: nccGlobal(project), PageSize: 1000}); err == nil {
			for _, h := range resp.GetHubs() {
				hubs = append(hubs, vpcLast(h.GetName()))
			}
		}
	}
	return nccSpokeFields(p.networkNames(ctx, project), hubs)
}

func (nccSpokesProvider) CreateTitle() string  { return "Add spokes" }
func (nccSpokesProvider) CreateSubmit() string { return "Create" }

func (p nccSpokesProvider) Create(ctx context.Context, project string, v map[string]string) (string, error) {
	nc := p.nc()
	if nc == nil {
		return "", errors.New(ncNotStarted)
	}
	name, hub := strings.TrimSpace(v["name"]), strings.TrimSpace(v["hub"])
	if !strings.Contains(hub, "/") {
		hub = nccGlobal(project) + "/hubs/" + hub
	}
	sp := &ncpb.Spoke{Hub: hub, Description: strings.TrimSpace(v["description"]), Group: strings.TrimSpace(v["group"])}
	loc, region := "global", strings.TrimSpace(v["region"])
	s2s := v["s2s"] == "true"
	imports := nccList(v["importRanges"])
	links := nccList(v["resources"])
	rel := func(kind, n string) string {
		if strings.Contains(n, "/") {
			return n
		}
		return "projects/" + project + "/regions/" + region + "/" + kind + "/" + n
	}
	switch v["type"] {
	case "", "vpc":
		sp.LinkedVpcNetwork = &ncpb.LinkedVpcNetwork{Uri: "projects/" + project + "/global/networks/" + strings.TrimSpace(v["network"]),
			IncludeExportRanges: nccList(v["include"]), ExcludeExportRanges: nccList(v["exclude"])}
	case "vpn":
		loc = region
		l := &ncpb.LinkedVpnTunnels{SiteToSiteDataTransfer: s2s, IncludeImportRanges: imports}
		for _, n := range links {
			l.Uris = append(l.Uris, rel("vpnTunnels", n))
		}
		sp.LinkedVpnTunnels = l
	case "vlan":
		loc = region
		l := &ncpb.LinkedInterconnectAttachments{SiteToSiteDataTransfer: s2s, IncludeImportRanges: imports}
		for _, n := range links {
			l.Uris = append(l.Uris, rel("interconnectAttachments", n))
		}
		sp.LinkedInterconnectAttachments = l
	case "appliance":
		loc = region
		l := &ncpb.LinkedRouterApplianceInstances{SiteToSiteDataTransfer: s2s, IncludeImportRanges: imports}
		for _, n := range links {
			vm, ip, ok := strings.Cut(n, "=")
			if !ok {
				return "", fmt.Errorf("a router appliance instance is NAME=IP_ADDRESS (zones/ZONE/instances/NAME or a URL for its name): %q", n)
			}
			if !strings.Contains(vm, "/") {
				vm = "projects/" + project + "/zones/" + region + "-a/instances/" + vm
			}
			l.Instances = append(l.Instances, &ncpb.RouterApplianceInstance{VirtualMachine: vm, IpAddress: ip})
		}
		sp.LinkedRouterApplianceInstances = l
	case "gateway":
		loc = region
		g := &ncpb.Gateway{Capacity: ncpb.Gateway_CAPACITY_10_GBPS}
		if v["capacity"] == "1g" {
			g.Capacity = ncpb.Gateway_CAPACITY_1_GBPS
		}
		for _, r := range nccList(v["reservations"]) {
			g.IpRangeReservations = append(g.IpRangeReservations, &ncpb.Gateway_IpRangeReservation{IpRange: r})
		}
		sp.Gateway = g
	default:
		return "", fmt.Errorf("unknown spoke type %q", v["type"])
	}
	if _, err := nc.CreateSpoke(ctx, &ncpb.CreateSpokeRequest{Parent: "projects/" + project + "/locations/" + loc, SpokeId: name, Spoke: sp}); err != nil {
		return "", err
	}
	return name, nil
}

// spokeName is the spoke at a path: PROJECT/LOCATION/ID, or a row name
// LOCATION/ID or ID of the project's.
func (p nccSpokesProvider) spokeName(ctx context.Context, project string, path []string) (string, error) {
	switch len(path) {
	case 3:
		return "projects/" + path[0] + "/locations/" + path[1] + "/spokes/" + path[2], nil
	case 2:
		return "projects/" + project + "/locations/" + path[0] + "/spokes/" + path[1], nil
	case 1:
		nc := p.nc()
		resp, err := nc.ListSpokes(ctx, &ncpb.ListSpokesRequest{Parent: "projects/" + project + "/locations/-", PageSize: 1000})
		if err != nil {
			return "", err
		}
		for _, sp := range resp.GetSpokes() {
			if vpcLast(sp.GetName()) == path[0] {
				return sp.GetName(), nil
			}
		}
		return "", fmt.Errorf("spoke %s not found", path[0])
	}
	return "", errors.New("a spoke is PROJECT/LOCATION/NAME")
}

func (p nccSpokesProvider) Detail(ctx context.Context, project string, path []string) (console.Detail, error) {
	nc := p.nc()
	if nc == nil {
		return console.Detail{Unavailable: ncNotStarted}, nil
	}
	if len(path) > 3 {
		return console.DeeperThan(3, path), nil
	}
	name, err := p.spokeName(ctx, project, path)
	if err != nil {
		return console.Detail{}, err
	}
	sp, err := nc.GetSpoke(ctx, &ncpb.GetSpokeRequest{Name: name})
	if err != nil {
		return console.Detail{}, err
	}
	props := []console.Property{{Label: "Hub", Value: sp.GetHub()}, {Label: "Spoke group", Value: vpcLast(sp.GetGroup())},
		{Label: "Spoke type", Value: nccTitle(sp.GetSpokeType())}, {Label: "State", Value: nccSpokeState(sp)},
		{Label: "Description", Value: vpcDash(sp.GetDescription())}, {Label: "Unique ID", Value: sp.GetUniqueId()},
		{Label: "Resources", Value: vpcDash(nccSpokeResources(sp))}}
	for _, r := range sp.GetReasons() {
		props = append(props, console.Property{Label: "Reason", Value: nccTitle(r.GetCode()) + ": " + r.GetMessage() + " " + r.GetUserDetails()})
	}
	if l := sp.GetLinkedVpcNetwork(); l != nil {
		props = append(props, console.Property{Label: "Include export ranges", Value: vpcDash(strings.Join(l.GetIncludeExportRanges(), ", "))},
			console.Property{Label: "Exclude export ranges", Value: vpcDash(strings.Join(l.GetExcludeExportRanges(), ", "))})
	}
	edit := []console.Field{{Name: "description", Label: "Description", Type: "text", Default: sp.GetDescription()}}
	if l := sp.GetLinkedVpcNetwork(); l != nil {
		edit = append(edit, console.Field{Name: "include", Label: "Include export ranges", Type: "text", Default: strings.Join(l.GetIncludeExportRanges(), ", ")},
			console.Field{Name: "exclude", Label: "Exclude export ranges", Type: "text", Default: strings.Join(l.GetExcludeExportRanges(), ", "),
				Help: "A change to a spoke of another project's hub is a proposal its administrator reviews."})
	} else if imp, _ := nccImports(sp); imp != "" {
		edit = append(edit, console.Field{Name: "importRanges", Label: "Include import ranges", Type: "text", Default: strings.Join(nccImportsOf(sp), ", ")})
	}
	sections := []console.Section{{ID: "details", Label: "Details", Kind: console.KindProperties, Groups: []console.PropertyGroup{{Heading: "Spoke", Properties: props}}}}
	if g := sp.GetGateway(); g != nil {
		props = append(props, console.Property{Label: "Capacity", Value: map[string]string{"1g": "1 Gbps", "10g": "10 Gbps"}[nccCapacity(g.GetCapacity())]})
		sections[0].Groups[0].Properties = props
		edit = append(edit, console.Field{Name: "capacity", Label: "Capacity", Type: "select", Default: nccCapacity(g.GetCapacity()), Options: []string{"1g", "10g"},
			OptionLabels: map[string]string{"1g": "1 Gbps", "10g": "10 Gbps"}})
		routes, err := p.advertisedRoutes(ctx, name)
		if err != nil {
			return console.Detail{}, err
		}
		sections = append(sections, console.Section{ID: "advertisedRoutes", Label: "Advertised routes", Listing: *routes})
	}
	return console.Detail{
		Summary:  []console.Property{{Label: "Spoke name", Value: vpcLast(sp.GetName())}, {Label: "Location", Value: strings.Split(sp.GetName(), "/")[3]}},
		Sections: sections,
		Edit:     &console.EditForm{Label: "Edit", Title: "Edit spoke", Submit: "Save", Fields: edit},
	}, nil
}

// nccCapacity is a gateway capacity as the form's option.
func nccCapacity(c ncpb.Gateway_GatewayCapacity) string {
	if c == ncpb.Gateway_CAPACITY_1_GBPS {
		return "1g"
	}
	return "10g"
}

// advertisedRoutes is a gateway spoke's Advertised routes table (#2771:
// "list ... the console (Spoke details page)", ncc-gateway/
// create-manage-advertised-routes).
func (p nccSpokesProvider) advertisedRoutes(ctx context.Context, spoke string) (*console.Listing, error) {
	l := &console.Listing{Columns: []string{"IP range", "Priority", "Recipient", "State"}, NameColumn: "Name", Noun: "advertised routes",
		Note: "Routes the gateway advertises to its hub. Google installs them in the hub's route table once an SSE gateway is active; this instance models none."}
	resp, err := p.nc().ListGatewayAdvertisedRoutes(ctx, &ncpb.ListGatewayAdvertisedRoutesRequest{Parent: spoke, PageSize: 1000})
	if err != nil {
		return nil, err
	}
	for _, r := range resp.GetGatewayAdvertisedRoutes() {
		recipient := "-"
		if r.GetRecipient() == ncpb.GatewayAdvertisedRoute_ADVERTISE_TO_HUB {
			recipient = "Advertise to hub"
		}
		l.Items = append(l.Items, console.Resource{Name: vpcLast(r.GetName()), Fields: map[string]string{"Name": vpcLast(r.GetName()),
			"IP range": r.GetIpRange(), "Priority": fmt.Sprint(r.GetPriority()), "Recipient": recipient, "State": nccTitle(r.GetState())}})
	}
	l.Total = len(l.Items)
	return l, nil
}

// routeNames are a gateway spoke's advertised routes' IDs.
func (p nccSpokesProvider) routeNames(ctx context.Context, spoke string) []string {
	var out []string
	if resp, err := p.nc().ListGatewayAdvertisedRoutes(ctx, &ncpb.ListGatewayAdvertisedRoutesRequest{Parent: spoke, PageSize: 1000}); err == nil {
		for _, r := range resp.GetGatewayAdvertisedRoutes() {
			out = append(out, vpcLast(r.GetName()))
		}
	}
	return out
}

// nccImports is a hybrid spoke's include_import_ranges update path, and
// whether it is one.
func nccImports(sp *ncpb.Spoke) (string, bool) {
	switch {
	case sp.GetLinkedVpnTunnels() != nil:
		return "linked_vpn_tunnels.include_import_ranges", true
	case sp.GetLinkedInterconnectAttachments() != nil:
		return "linked_interconnect_attachments.include_import_ranges", true
	case sp.GetLinkedRouterApplianceInstances() != nil:
		return "linked_router_appliance_instances.include_import_ranges", true
	}
	return "", false
}

func nccImportsOf(sp *ncpb.Spoke) []string {
	switch {
	case sp.GetLinkedVpnTunnels() != nil:
		return sp.GetLinkedVpnTunnels().GetIncludeImportRanges()
	case sp.GetLinkedInterconnectAttachments() != nil:
		return sp.GetLinkedInterconnectAttachments().GetIncludeImportRanges()
	}
	return sp.GetLinkedRouterApplianceInstances().GetIncludeImportRanges()
}

func (p nccSpokesProvider) Edit(ctx context.Context, project string, path []string, v map[string]string) error {
	nc := p.nc()
	if nc == nil {
		return errors.New(ncNotStarted)
	}
	name, err := p.spokeName(ctx, project, path)
	if err != nil {
		return err
	}
	cur, err := nc.GetSpoke(ctx, &ncpb.GetSpokeRequest{Name: name})
	if err != nil {
		return err
	}
	in := &ncpb.Spoke{Name: name, Description: strings.TrimSpace(v["description"])}
	paths := []string{"description"}
	if cur.GetGateway() != nil && v["capacity"] != "" && v["capacity"] != nccCapacity(cur.GetGateway().GetCapacity()) {
		in.Gateway = &ncpb.Gateway{Capacity: ncpb.Gateway_CAPACITY_10_GBPS}
		if v["capacity"] == "1g" {
			in.Gateway.Capacity = ncpb.Gateway_CAPACITY_1_GBPS
		}
		paths = append(paths, "gateway.capacity")
	}
	if cur.GetLinkedVpcNetwork() != nil {
		inc, exc := nccList(v["include"]), nccList(v["exclude"])
		in.LinkedVpcNetwork = &ncpb.LinkedVpcNetwork{IncludeExportRanges: inc, ExcludeExportRanges: exc}
		if strings.Join(inc, ",") != strings.Join(cur.GetLinkedVpcNetwork().GetIncludeExportRanges(), ",") {
			paths = append(paths, "linked_vpc_network.include_export_ranges")
		}
		if strings.Join(exc, ",") != strings.Join(cur.GetLinkedVpcNetwork().GetExcludeExportRanges(), ",") {
			paths = append(paths, "linked_vpc_network.exclude_export_ranges")
		}
	} else if mask, ok := nccImports(cur); ok {
		imp := nccList(v["importRanges"])
		switch {
		case cur.GetLinkedVpnTunnels() != nil:
			in.LinkedVpnTunnels = &ncpb.LinkedVpnTunnels{IncludeImportRanges: imp}
		case cur.GetLinkedInterconnectAttachments() != nil:
			in.LinkedInterconnectAttachments = &ncpb.LinkedInterconnectAttachments{IncludeImportRanges: imp}
		default:
			in.LinkedRouterApplianceInstances = &ncpb.LinkedRouterApplianceInstances{IncludeImportRanges: imp}
		}
		paths = append(paths, mask)
	}
	_, err = nc.UpdateSpoke(ctx, &ncpb.UpdateSpokeRequest{Spoke: in, UpdateMask: &fieldmaskpb.FieldMask{Paths: paths}})
	return err
}

func (p nccSpokesProvider) DetailActions(ctx context.Context, project string, path []string) []console.Action {
	nc := p.nc()
	if nc == nil {
		return nil
	}
	name, err := p.spokeName(ctx, project, path)
	if err != nil {
		return nil
	}
	sp, err := nc.GetSpoke(ctx, &ncpb.GetSpokeRequest{Name: name})
	if err != nil {
		return nil
	}
	var out []console.Action
	if nccSpokeState(sp) == "Pending review" || nccSpokeState(sp) == "Rejected" {
		out = append(out, console.Action{ID: "accept", Label: "Accept spoke",
			Confirm: "Accept spoke " + vpcLast(name) + "? Its routes join the hub's route tables."})
	}
	if nccSpokeState(sp) == "Update pending review" {
		out = append(out, console.Action{ID: "acceptUpdate", Label: "Accept update",
			Confirm: "Accept the proposed export ranges of spoke " + vpcLast(name) + "?"},
			console.Action{ID: "rejectUpdate", Label: "Reject update", Fields: []console.Field{{Name: "details", Label: "Details", Type: "text"}}})
	}
	if sp.GetState() == ncpb.State_ACTIVE || nccSpokeState(sp) == "Pending review" {
		out = append(out, console.Action{ID: "reject", Label: "Reject spoke", Fields: []console.Field{{Name: "details", Label: "Details", Type: "text",
			Help: "Why the spoke is rejected: its owner sees this."}}})
	}
	if sp.GetGateway() != nil {
		// Google's Spoke details page: Add routes (several at once, one per
		// line here), and Delete routes on the ones selected (#2771).
		routes := p.routeNames(ctx, name)
		out = append(out, console.Action{ID: "addRoutes", Label: "Add routes", Fields: []console.Field{
			{Name: "routes", Label: "Routes", Type: "textarea", Required: true,
				Help: "One route per line: NAME IP_RANGE [PRIORITY], for example route-1 10.10.0.0/16 100. Priority is 0 to 65335; omitted, it is 100."},
			{Name: "advertiseToHub", Label: "Advertise to hub", Type: "checkbox", Default: "true"}}})
		if len(routes) > 0 {
			out = append(out, console.Action{ID: "editRoute", Label: "Edit route", Fields: []console.Field{
				{Name: "route", Label: "Route", Type: "select", Required: true, Options: routes, Default: routes[0]},
				{Name: "priority", Label: "Priority", Type: "number", Required: true, Help: "0 to 65335. Only the priority of an advertised route can be changed."}}},
				console.Action{ID: "deleteRoutes", Label: "Delete routes", Destructive: true, ConfirmStyle: console.DeleteConfirmClick, Fields: []console.Field{
					{Name: "routes", Label: "Routes", Type: "text", Required: true, Help: "The routes to delete, separated by commas: " + strings.Join(routes, ", ")}}})
		}
	}
	out = append(out, console.Action{ID: "delete", Label: "Delete", Destructive: true, ConfirmStyle: console.DeleteConfirmClick, Leaves: true,
		Confirm: "Delete spoke " + vpcLast(name) + "? Its network leaves the hub."})
	return out
}

func (p nccSpokesProvider) ActAt(ctx context.Context, project string, path []string, action string, values map[string]string) error {
	nc := p.nc()
	if nc == nil {
		return errors.New(ncNotStarted)
	}
	name, err := p.spokeName(ctx, project, path)
	if err != nil {
		return err
	}
	sp, err := nc.GetSpoke(ctx, &ncpb.GetSpokeRequest{Name: name})
	if err != nil {
		return err
	}
	switch action {
	case "accept":
		_, err = nc.AcceptHubSpoke(ctx, &ncpb.AcceptHubSpokeRequest{Name: sp.GetHub(), SpokeUri: name})
	case "reject":
		_, err = nc.RejectHubSpoke(ctx, &ncpb.RejectHubSpokeRequest{Name: sp.GetHub(), SpokeUri: name, Details: values["details"]})
	case "acceptUpdate":
		_, err = nc.AcceptSpokeUpdate(ctx, &ncpb.AcceptSpokeUpdateRequest{Name: sp.GetHub(), SpokeUri: name, SpokeEtag: sp.GetEtag()})
	case "rejectUpdate":
		_, err = nc.RejectSpokeUpdate(ctx, &ncpb.RejectSpokeUpdateRequest{Name: sp.GetHub(), SpokeUri: name, SpokeEtag: sp.GetEtag(), Details: values["details"]})
	case "addRoutes":
		err = nccAddRoutes(ctx, nc, name, values["routes"], values["advertiseToHub"] == "true")
	case "editRoute":
		var pr int64
		if pr, err = strconv.ParseInt(strings.TrimSpace(values["priority"]), 10, 32); err != nil {
			return fmt.Errorf("priority %q is not a number", values["priority"])
		}
		_, err = nc.UpdateGatewayAdvertisedRoute(ctx, &ncpb.UpdateGatewayAdvertisedRouteRequest{
			GatewayAdvertisedRoute: &ncpb.GatewayAdvertisedRoute{Name: name + "/gatewayAdvertisedRoutes/" + strings.TrimSpace(values["route"]), Priority: proto.Int32(int32(pr))},
			UpdateMask:             &fieldmaskpb.FieldMask{Paths: []string{"priority"}}})
	case "deleteRoutes":
		for _, r := range nccList(values["routes"]) {
			if _, err = nc.DeleteGatewayAdvertisedRoute(ctx, &ncpb.DeleteGatewayAdvertisedRouteRequest{Name: name + "/gatewayAdvertisedRoutes/" + r}); err != nil {
				return err
			}
		}
	case "delete":
		_, err = nc.DeleteSpoke(ctx, &ncpb.DeleteSpokeRequest{Name: name})
	default:
		err = fmt.Errorf("%s is not available here", action)
	}
	return err
}

// nccAddRoutes makes the advertised routes of Add routes' lines, NAME
// IP_RANGE [PRIORITY], stopping at the first refused.
func nccAddRoutes(ctx context.Context, nc *networkconnectivity.Server, spoke, lines string, toHub bool) error {
	n := 0
	for _, line := range strings.Split(lines, "\n") {
		f := strings.Fields(strings.ReplaceAll(line, ",", " "))
		if len(f) == 0 {
			continue
		}
		if len(f) < 2 || len(f) > 3 {
			return fmt.Errorf("a route is NAME IP_RANGE [PRIORITY]: %q", line)
		}
		r := &ncpb.GatewayAdvertisedRoute{IpRange: f[1]}
		if len(f) == 3 {
			pr, err := strconv.ParseInt(f[2], 10, 32)
			if err != nil {
				return fmt.Errorf("priority %q is not a number", f[2])
			}
			r.Priority = proto.Int32(int32(pr))
		}
		if toHub {
			r.Recipient = ncpb.GatewayAdvertisedRoute_ADVERTISE_TO_HUB
		}
		if _, err := nc.CreateGatewayAdvertisedRoute(ctx, &ncpb.CreateGatewayAdvertisedRouteRequest{Parent: spoke, GatewayAdvertisedRouteId: f[0],
			GatewayAdvertisedRoute: r}); err != nil {
			return fmt.Errorf("route %s: %w", f[0], err)
		}
		n++
	}
	if n == 0 {
		return errors.New("add at least one route")
	}
	return nil
}

func (p nccSpokesProvider) Delete(ctx context.Context, project, row string) error {
	return p.ActAt(ctx, project, strings.Split(row, "/"), "delete", nil)
}

// --- Internal ranges ---

type nccRangesProvider struct{ computeScreen }

func (nccRangesProvider) ID() string    { return "vpc-internal-ranges" }
func (nccRangesProvider) Title() string { return "Internal ranges" }

func (p nccRangesProvider) nc() *networkconnectivity.Server { return p.svc.NetworkConnectivity() }

func (p nccRangesProvider) List(ctx context.Context, project string) (console.Listing, error) {
	listing := console.Listing{Columns: []string{"Network", "IP range", "Usage", "Peering", "Overlaps", "Immutable", "Users"}, NameColumn: "Name",
		Noun: "internal ranges", Note: "An internal range reserves a block of a VPC network's internal IP addresses: subnets take addresses in it only by naming it."}
	nc := p.nc()
	if nc == nil {
		return listing, errors.New(ncNotStarted)
	}
	if project == "" {
		listing.Prompt = "Internal ranges are listed per project. Choose one in the toolbar."
		return listing, nil
	}
	resp, err := nc.ListInternalRanges(ctx, &ncpb.ListInternalRangesRequest{Parent: nccGlobal(project), PageSize: 1000})
	if err != nil {
		return listing, err
	}
	for _, r := range resp.GetInternalRanges() {
		var ov []string
		for _, o := range r.GetOverlaps() {
			ov = append(ov, nccTitle(o))
		}
		listing.Items = append(listing.Items, console.Resource{Name: vpcLast(r.GetName()), Fields: map[string]string{"Name": vpcLast(r.GetName()),
			"Network": vpcLast(r.GetNetwork()), "IP range": r.GetIpCidrRange(), "Usage": nccTitle(r.GetUsage()), "Peering": nccTitle(r.GetPeering()),
			"Overlaps": vpcDash(strings.Join(ov, ", ")), "Immutable": vpcYesNo(r.GetImmutable()), "Users": strconv.Itoa(len(r.GetUsers()))}})
	}
	listing.Total = len(listing.Items)
	return listing, nil
}

func vpcYesNo(b bool) string {
	if b {
		return "Yes"
	}
	return "No"
}

func nccRangeFields(nets []string) []console.Field {
	if len(nets) == 0 {
		nets = []string{"default"}
	}
	manual, auto := map[string]string{"reservation": "manual"}, map[string]string{"reservation": "auto"}
	return []console.Field{
		{Name: "name", Label: "Name", Type: "text", Required: true, Pattern: computeNamePattern, Help: computeNameHelp},
		{Name: "description", Label: "Description", Type: "text"},
		{Name: "network", Label: "Network", Type: "select", Required: true, Default: nets[0], Options: nets},
		{Name: "reservation", Label: "IP range reservation", Type: "radio", Default: "manual", Options: []string{"manual", "auto"},
			OptionLabels: map[string]string{"manual": "Manual: enter the range", "auto": "Automatic: find a free range of a size"}},
		{Name: "ipCidrRange", Label: "IP range", Type: "text", VisibleWhen: manual, Help: "For example 10.0.0.0/16."},
		{Name: "prefixLength", Label: "Prefix length", Type: "number", VisibleWhen: auto, Help: "The size of the range to find, 8 to 30."},
		{Name: "targets", Label: "Target CIDR ranges", Type: "text", VisibleWhen: auto,
			Help: "Where to look, separated by commas. Empty is 10.0.0.0/8, 172.16.0.0/12 and 192.168.0.0/16."},
		{Name: "strategy", Label: "Allocation strategy", Type: "select", VisibleWhen: auto, Default: "RANDOM",
			Options: []string{"RANDOM", "FIRST_AVAILABLE", "RANDOM_FIRST_N_AVAILABLE", "FIRST_SMALLEST_FITTING"}},
		{Name: "lookup", Label: "First available ranges lookup size", Type: "number", VisibleWhen: map[string]string{"strategy": "RANDOM_FIRST_N_AVAILABLE"}},
		{Name: "usage", Label: "Usage", Type: "select", Default: "FOR_VPC", Options: []string{"FOR_VPC", "EXTERNAL_TO_VPC", "FOR_MIGRATION"}},
		{Name: "peering", Label: "Peering", Type: "select", Default: "FOR_SELF", Options: []string{"FOR_SELF", "FOR_PEER", "NOT_SHARED"}},
		{Name: "overlapSubnets", Label: "Allow overlap with existing subnet ranges", Type: "checkbox"},
		{Name: "overlapRoutes", Label: "Allow overlap with route ranges", Type: "checkbox"},
		{Name: "migrationSource", Label: "Migration source", Type: "text", VisibleWhen: map[string]string{"usage": "FOR_MIGRATION"},
			Help: "The subnet migrated: projects/PROJECT/regions/REGION/subnetworks/NAME."},
		{Name: "migrationTarget", Label: "Migration target", Type: "text", VisibleWhen: map[string]string{"usage": "FOR_MIGRATION"},
			Help: "The subnet it becomes, which needn't exist yet."},
		{Name: "immutable", Label: "Immutable", Type: "checkbox", Help: "An immutable range's labels and description alone can change."},
	}
}

func (nccRangesProvider) CreateForm() (string, []console.Field) {
	return "Reserve internal range", nccRangeFields(nil)
}

func (p nccRangesProvider) CreateFormFor(ctx context.Context, project string) []console.Field {
	return nccRangeFields(p.networkNames(ctx, project))
}

func (nccRangesProvider) CreateTitle() string  { return "Reserve internal range" }
func (nccRangesProvider) CreateSubmit() string { return "Reserve" }

func (p nccRangesProvider) Create(ctx context.Context, project string, v map[string]string) (string, error) {
	nc := p.nc()
	if nc == nil {
		return "", errors.New(ncNotStarted)
	}
	name := strings.TrimSpace(v["name"])
	r := &ncpb.InternalRange{Description: strings.TrimSpace(v["description"]),
		Network: "projects/" + project + "/global/networks/" + strings.TrimSpace(v["network"]),
		Usage:   ncpb.InternalRange_Usage(ncpb.InternalRange_Usage_value[v["usage"]]), Peering: ncpb.InternalRange_Peering(ncpb.InternalRange_Peering_value[v["peering"]]),
		Immutable: v["immutable"] == "true"}
	if v["reservation"] == "auto" {
		n, err := strconv.Atoi(strings.TrimSpace(v["prefixLength"]))
		if err != nil {
			return "", errors.New("Prefix length must be a whole number")
		}
		r.PrefixLength = int32(n)
		r.TargetCidrRange = nccList(v["targets"])
		if s := v["strategy"]; s != "" {
			r.AllocationOptions = &ncpb.InternalRange_AllocationOptions{AllocationStrategy: ncpb.InternalRange_AllocationStrategy(ncpb.InternalRange_AllocationStrategy_value[s])}
			if l, err := strconv.Atoi(strings.TrimSpace(v["lookup"])); err == nil {
				r.AllocationOptions.FirstAvailableRangesLookupSize = int32(l)
			}
		}
	} else {
		r.IpCidrRange = strings.TrimSpace(v["ipCidrRange"])
	}
	if v["overlapSubnets"] == "true" {
		r.Overlaps = append(r.Overlaps, ncpb.InternalRange_OVERLAP_EXISTING_SUBNET_RANGE)
	}
	if v["overlapRoutes"] == "true" {
		r.Overlaps = append(r.Overlaps, ncpb.InternalRange_OVERLAP_ROUTE_RANGE)
	}
	if r.Usage == ncpb.InternalRange_FOR_MIGRATION {
		r.Migration = &ncpb.InternalRange_Migration{Source: strings.TrimSpace(v["migrationSource"]), Target: strings.TrimSpace(v["migrationTarget"])}
	}
	_, err := nc.CreateInternalRange(ctx, &ncpb.CreateInternalRangeRequest{Parent: nccGlobal(project), InternalRangeId: name, InternalRange: r})
	return name, err
}

func (p nccRangesProvider) Detail(ctx context.Context, project string, path []string) (console.Detail, error) {
	nc := p.nc()
	if nc == nil {
		return console.Detail{Unavailable: ncNotStarted}, nil
	}
	if len(path) != 1 {
		return console.DeeperThan(1, path), nil
	}
	r, err := nc.GetInternalRange(ctx, &ncpb.GetInternalRangeRequest{Name: nccGlobal(project) + "/internalRanges/" + path[0]})
	if err != nil {
		return console.Detail{}, err
	}
	users := console.Listing{NameColumn: "User", Noun: "users", Note: "The subnets that take their range from this internal range."}
	for _, u := range r.GetUsers() {
		users.Items = append(users.Items, console.Resource{Name: vpcLast(u), Fields: map[string]string{"User": strings.TrimPrefix(u, "https://www.googleapis.com/compute/v1/")}})
	}
	users.Total = len(users.Items)
	edit := []console.Field{{Name: "description", Label: "Description", Type: "text", Default: r.GetDescription()}}
	if !r.GetImmutable() {
		edit = append(edit, console.Field{Name: "ipCidrRange", Label: "IP range", Type: "text", Default: r.GetIpCidrRange(),
			Help: "A new range must still hold its users' subnets."})
	}
	return console.Detail{
		Summary: []console.Property{{Label: "Name", Value: vpcLast(r.GetName())}, {Label: "IP range", Value: r.GetIpCidrRange()}},
		Sections: []console.Section{
			{ID: "details", Label: "Details", Kind: console.KindProperties, Groups: []console.PropertyGroup{{Heading: "Internal range", Properties: []console.Property{
				{Label: "Description", Value: vpcDash(r.GetDescription())}, {Label: "Network", Value: vpcLast(r.GetNetwork())},
				{Label: "IP range", Value: r.GetIpCidrRange()}, {Label: "Prefix length", Value: nccPrefixLength(r)},
				{Label: "Usage", Value: nccTitle(r.GetUsage())}, {Label: "Peering", Value: nccTitle(r.GetPeering())},
				{Label: "Immutable", Value: vpcYesNo(r.GetImmutable())}}}}},
			{ID: "users", Label: "Users", Listing: users},
		},
		Edit: &console.EditForm{Label: "Edit", Title: "Edit internal range", Submit: "Save", Fields: edit},
	}, nil
}

func (p nccRangesProvider) Edit(ctx context.Context, project string, path []string, v map[string]string) error {
	nc := p.nc()
	if nc == nil {
		return errors.New(ncNotStarted)
	}
	if len(path) != 1 {
		return errors.New("only an internal range can be edited")
	}
	r := &ncpb.InternalRange{Name: nccGlobal(project) + "/internalRanges/" + path[0], Description: strings.TrimSpace(v["description"])}
	paths := []string{"description"}
	if c, ok := v["ipCidrRange"]; ok {
		cur, err := nc.GetInternalRange(ctx, &ncpb.GetInternalRangeRequest{Name: r.Name})
		if err != nil {
			return err
		}
		if c = strings.TrimSpace(c); c != cur.GetIpCidrRange() {
			r.IpCidrRange = c
			paths = append(paths, "ip_cidr_range")
		}
	}
	_, err := nc.UpdateInternalRange(ctx, &ncpb.UpdateInternalRangeRequest{InternalRange: r, UpdateMask: &fieldmaskpb.FieldMask{Paths: paths}})
	return err
}

func (p nccRangesProvider) Delete(ctx context.Context, project, row string) error {
	nc := p.nc()
	if nc == nil {
		return errors.New(ncNotStarted)
	}
	_, err := nc.DeleteInternalRange(ctx, &ncpb.DeleteInternalRangeRequest{Name: nccGlobal(project) + "/internalRanges/" + row})
	return err
}

// --- Policy-based routes ---

type nccPBRProvider struct{ computeScreen }

func (nccPBRProvider) ID() string    { return "vpc-routes-pbr" }
func (nccPBRProvider) Title() string { return "Policy-based routes" }

func (p nccPBRProvider) nc() *networkconnectivity.Server { return p.svc.NetworkConnectivity() }

func (p nccPBRProvider) List(ctx context.Context, project string) (console.Listing, error) {
	listing := console.Listing{Columns: []string{"Network", "Priority", "Applies to", "Protocol", "Source range", "Destination range", "Next hop", "Warnings"},
		NameColumn: "Name", Noun: "policy-based routes",
		Note: "A policy-based route sends the traffic it matches, by protocol, source and destination, to an internal passthrough Network Load Balancer, ahead of the VPC's other routes."}
	nc := p.nc()
	if nc == nil {
		return listing, errors.New(ncNotStarted)
	}
	if project == "" {
		listing.Prompt = "Policy-based routes are listed per project. Choose one in the toolbar."
		return listing, nil
	}
	resp, err := nc.ListPolicyBasedRoutes(ctx, &ncpb.ListPolicyBasedRoutesRequest{Parent: nccGlobal(project), PageSize: 1000})
	if err != nil {
		return listing, err
	}
	for _, r := range resp.GetPolicyBasedRoutes() {
		listing.Items = append(listing.Items, console.Resource{Name: vpcLast(r.GetName()), Fields: nccPBRFields(r)})
	}
	sort.Slice(listing.Items, func(i, j int) bool { return listing.Items[i].Name < listing.Items[j].Name })
	listing.Total = len(listing.Items)
	return listing, nil
}

func nccPBRFields(r *ncpb.PolicyBasedRoute) map[string]string {
	applies := "All instances, VPN tunnels and VLAN attachments"
	switch {
	case r.GetVirtualMachine() != nil:
		applies = "Instances with network tags " + strings.Join(r.GetVirtualMachine().GetTags(), ", ")
	case r.GetInterconnectAttachment() != nil:
		applies = "VLAN attachments in " + r.GetInterconnectAttachment().GetRegion()
	}
	hop := r.GetNextHopIlbIp()
	if hop == "" {
		hop = "Default routing"
	}
	var warn []string
	for _, w := range r.GetWarnings() {
		warn = append(warn, w.GetWarningMessage())
	}
	return map[string]string{"Name": vpcLast(r.GetName()), "Network": vpcLast(r.GetNetwork()), "Priority": strconv.Itoa(int(r.GetPriority())),
		"Applies to": applies, "Protocol": r.GetFilter().GetIpProtocol(), "Source range": r.GetFilter().GetSrcRange(),
		"Destination range": r.GetFilter().GetDestRange(), "Next hop": hop, "Warnings": vpcDash(strings.Join(warn, " "))}
}

func nccPBRForm(nets []string) []console.Field {
	if len(nets) == 0 {
		nets = []string{"default"}
	}
	return []console.Field{
		{Name: "name", Label: "Name", Type: "text", Required: true, Pattern: computeNamePattern, Help: computeNameHelp},
		{Name: "description", Label: "Description", Type: "text"},
		{Name: "network", Label: "Network", Type: "select", Required: true, Default: nets[0], Options: nets},
		{Name: "priority", Label: "Priority", Type: "number", Default: "1000", Help: "1 to 65535: the lowest wins."},
		{Name: "scope", Label: "Applies to", Type: "radio", Default: "all", Options: []string{"all", "tags", "vlan"},
			OptionLabels: map[string]string{"all": "All instances", "tags": "Instances with network tags", "vlan": "VLAN attachments"}},
		{Name: "tags", Label: "Network tags", Type: "text", VisibleWhen: map[string]string{"scope": "tags"}, Help: "Separated by commas."},
		{Name: "vlanRegion", Label: "Region", Type: "text", VisibleWhen: map[string]string{"scope": "vlan"}, Default: "all",
			Help: "The region of the VLAN attachments, or all."},
		{Name: "protocol", Label: "Protocol", Type: "select", Default: "ALL", Options: []string{"ALL", "TCP", "UDP"}, Section: "Classification criteria"},
		{Name: "src", Label: "Source range", Type: "text", Default: "0.0.0.0/0", Section: "Classification criteria"},
		{Name: "dst", Label: "Destination range", Type: "text", Default: "0.0.0.0/0", Section: "Classification criteria"},
		{Name: "hop", Label: "Next hop", Type: "radio", Default: "ilb", Options: []string{"ilb", "default"}, Section: "Next hop",
			OptionLabels: map[string]string{"ilb": "Internal passthrough Network Load Balancer", "default": "Default routing (skip other policy-based routes)"}},
		{Name: "ilb", Label: "Load balancer IP address", Type: "text", VisibleWhen: map[string]string{"hop": "ilb"}, Section: "Next hop"},
	}
}

func (nccPBRProvider) CreateForm() (string, []console.Field) {
	return "Create a policy-based route", nccPBRForm(nil)
}

func (p nccPBRProvider) CreateFormFor(ctx context.Context, project string) []console.Field {
	return nccPBRForm(p.networkNames(ctx, project))
}

func (nccPBRProvider) CreateTitle() string  { return "Create a policy-based route" }
func (nccPBRProvider) CreateSubmit() string { return "Create" }

func (p nccPBRProvider) Create(ctx context.Context, project string, v map[string]string) (string, error) {
	nc := p.nc()
	if nc == nil {
		return "", errors.New(ncNotStarted)
	}
	name := strings.TrimSpace(v["name"])
	r := &ncpb.PolicyBasedRoute{Description: strings.TrimSpace(v["description"]), Network: "projects/" + project + "/global/networks/" + strings.TrimSpace(v["network"]),
		Filter: &ncpb.PolicyBasedRoute_Filter{ProtocolVersion: ncpb.PolicyBasedRoute_Filter_IPV4, IpProtocol: v["protocol"],
			SrcRange: strings.TrimSpace(v["src"]), DestRange: strings.TrimSpace(v["dst"])}}
	if s := strings.TrimSpace(v["priority"]); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil {
			return "", errors.New("Priority must be a whole number")
		}
		r.Priority = int32(n)
	}
	switch v["scope"] {
	case "tags":
		r.Target = &ncpb.PolicyBasedRoute_VirtualMachine_{VirtualMachine: &ncpb.PolicyBasedRoute_VirtualMachine{Tags: nccList(v["tags"])}}
	case "vlan":
		r.Target = &ncpb.PolicyBasedRoute_InterconnectAttachment_{InterconnectAttachment: &ncpb.PolicyBasedRoute_InterconnectAttachment{Region: strings.TrimSpace(v["vlanRegion"])}}
	}
	if v["hop"] == "default" {
		r.NextHop = &ncpb.PolicyBasedRoute_NextHopOtherRoutes{NextHopOtherRoutes: ncpb.PolicyBasedRoute_DEFAULT_ROUTING}
	} else {
		r.NextHop = &ncpb.PolicyBasedRoute_NextHopIlbIp{NextHopIlbIp: strings.TrimSpace(v["ilb"])}
	}
	_, err := nc.CreatePolicyBasedRoute(ctx, &ncpb.CreatePolicyBasedRouteRequest{Parent: nccGlobal(project), PolicyBasedRouteId: name, PolicyBasedRoute: r})
	return name, err
}

func (p nccPBRProvider) Detail(ctx context.Context, project string, path []string) (console.Detail, error) {
	nc := p.nc()
	if nc == nil {
		return console.Detail{Unavailable: ncNotStarted}, nil
	}
	if len(path) != 1 {
		return console.DeeperThan(1, path), nil
	}
	r, err := nc.GetPolicyBasedRoute(ctx, &ncpb.GetPolicyBasedRouteRequest{Name: nccGlobal(project) + "/policyBasedRoutes/" + path[0]})
	if err != nil {
		return console.Detail{}, err
	}
	f := nccPBRFields(r)
	var props []console.Property
	for _, k := range []string{"Network", "Priority", "Applies to", "Protocol", "Source range", "Destination range", "Next hop", "Warnings"} {
		props = append(props, console.Property{Label: k, Value: f[k]})
	}
	props = append(props, console.Property{Label: "Description", Value: vpcDash(r.GetDescription())})
	return console.Detail{
		Summary:  []console.Property{{Label: "Name", Value: vpcLast(r.GetName())}},
		Sections: []console.Section{{ID: "details", Label: "Details", Kind: console.KindProperties, Groups: []console.PropertyGroup{{Heading: "Policy-based route", Properties: props}}}},
	}, nil
}

func (p nccPBRProvider) Delete(ctx context.Context, project, row string) error {
	nc := p.nc()
	if nc == nil {
		return errors.New(ncNotStarted)
	}
	_, err := nc.DeletePolicyBasedRoute(ctx, &ncpb.DeletePolicyBasedRouteRequest{Name: nccGlobal(project) + "/policyBasedRoutes/" + row})
	return err
}

// nccPrefixLength is a range's prefix length: prefix_length when it was
// allocated, else its ip_cidr_range's.
func nccPrefixLength(r *ncpb.InternalRange) string {
	if p, err := netip.ParsePrefix(r.GetIpCidrRange()); err == nil {
		return strconv.Itoa(p.Bits())
	}
	if r.GetPrefixLength() != 0 {
		return strconv.Itoa(int(r.GetPrefixLength()))
	}
	return "—"
}
