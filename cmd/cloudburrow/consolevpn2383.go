package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/console"
)

// Cloud VPN and Cloud Interconnect (#2383), over the Compute Engine API's
// vpnTunnels, vpnGateways, targetVpnGateways, externalVpnGateways,
// interconnects and interconnectAttachments: Network Connectivity's VPN
// page, its Cloud VPN tunnels, Cloud VPN gateways and Peer VPN gateways
// tabs (network-connectivity/docs/vpn/how-to/creating-ha-vpn2,
// viewing-tunnel-details, read 2026-12-02), and its Interconnect page,
// Physical connections and VLAN attachments (network-connectivity/docs/
// interconnect/how-to/partner/creating-vlan-attachments, read 2026-12-02).
// The paths /hybrid/vpn/list/... and /hybrid/interconnects/list/... are
// UNVERIFIED (re-read 2026-12-02: network-connectivity/docs/vpn/how-to/viewing-tunnel-details).

const vpnNote = "A tunnel between two of this instance's networks comes up once both sides' tunnels name each other with the same shared secret and IKE version; " +
	"its BGP sessions and VM traffic then run over it, each network's firewall rules deciding. IKEv2 tunnels are IPsec, and traffic stays on this machine. " +
	"A tunnel to a peer VPN gateway comes up when the gateway's interface is an on-premises site's (Instance > On-premises sites); any other never does."

const interconnectNote = "A Dedicated connection is provisioned while an on-premises site (Instance > On-premises sites) is cross-connected to it, and stays Unprovisioned otherwise. " +
	"A VLAN attachment carries traffic to the on-premises site that names it with its VLAN ID; an encrypted (IPsec) one carries only its HA VPN gateway's tunnels. " +
	"A Partner attachment's pairing key is completed by a Partner provider attachment (made through the API, in any project), and then activated here."

// resRegion is a regional resource's region.
func resRegion(o map[string]any) string { return vpcLast(vpcStr(o, "region")) }

// regionalItems are aggregated coll's items, sorted by region and name.
func (c computeScreen) regionalItems(project, coll string) ([]map[string]any, error) {
	m, err := c.call("GET", project, "aggregated/"+coll, nil, nil)
	if err != nil {
		return nil, err
	}
	out := aggregatedItems(m, coll)
	sort.Slice(out, func(i, j int) bool {
		return resRegion(out[i])+"/"+vpcStr(out[i], "name") < resRegion(out[j])+"/"+vpcStr(out[j], "name")
	})
	return out, nil
}

// regionalNames are coll's items as REGION/NAME.
func (c computeScreen) regionalNames(project, coll string) []string {
	items, err := c.regionalItems(project, coll)
	if err != nil {
		return nil
	}
	var out []string
	for _, o := range items {
		out = append(out, resRegion(o)+"/"+vpcStr(o, "name"))
	}
	return out
}

func regionalPath(path []string, what string) error {
	if len(path) != 2 {
		return fmt.Errorf("a %s is addressed by its region and name, not %v", what, path)
	}
	return nil
}

// splitRegional is a REGION/NAME choice.
func splitRegional(v, what string) (string, string, error) {
	region, name, ok := strings.Cut(strings.TrimSpace(v), "/")
	if !ok || region == "" || name == "" {
		return "", "", fmt.Errorf("%s: choose one (REGION/NAME)", what)
	}
	return region, name, nil
}

func tunnelStatusText(s string) string {
	return map[string]string{"ESTABLISHED": "Established", "FIRST_HANDSHAKE": "First handshake", "ALLOCATING_RESOURCES": "Allocating resources",
		"AUTHORIZATION_ERROR": "Authorization error", "NEGOTIATION_FAILURE": "Negotiation failure", "STOPPED": "Stopped",
		"WAITING_FOR_FULL_CONFIG": "Waiting for full config", "PROVISIONING": "Provisioning", "NO_INCOMING_PACKETS": "No incoming packets",
		"DEPROVISIONING": "Deprovisioning", "FAILED": "Failed", "NETWORK_ERROR": "Network error", "REJECTED": "Rejected",
		"PEER_IDENTITY_MISMATCH": "Peer identity mismatch", "TS_NARROWING_NOT_ALLOWED": "TS narrowing not allowed"}[s]
}

// --- Cloud VPN tunnels ------------------------------------------------------

type computeVPNTunnelsProvider struct{ computeScreen }

func (computeVPNTunnelsProvider) ID() string    { return "hybrid-vpn-tunnels" }
func (computeVPNTunnelsProvider) Title() string { return "VPN" }

func vpnTunnelColumns() []string {
	return []string{"Region", "Cloud VPN gateway", "Peer VPN gateway", "Peer IP address", "Cloud Router", "VPN tunnel status", "BGP session status"}
}

func tunnelGateway(tu map[string]any) string {
	if g := vpcStr(tu, "vpnGateway"); g != "" {
		return vpcLast(g) + " (interface " + vpcOr(vpcStr(tu, "vpnGatewayInterface"), "0") + ")"
	}
	return vpcLast(vpcStr(tu, "targetVpnGateway")) + " (Classic)"
}

func tunnelPeer(tu map[string]any) string {
	if g := vpcStr(tu, "peerGcpGateway"); g != "" {
		return vpcLast(g)
	}
	if g := vpcStr(tu, "peerExternalGateway"); g != "" {
		return vpcLast(g) + " (peer VPN gateway)"
	}
	return "—"
}

// bgpByTunnel is each tunnel's BGP session status from its router's
// getRouterStatus: "BGP established" when every session over it is up.
func (c computeScreen) bgpByTunnel(project string, tunnels []map[string]any) map[string]string {
	out := map[string]string{}
	seen := map[string]bool{}
	for _, tu := range tunnels {
		r := vpcStr(tu, "router")
		if r == "" || seen[r] {
			continue
		}
		seen[r] = true
		st, err := c.call("GET", project, "regions/"+resRegion(tu)+"/routers/"+vpcLast(r)+"/getRouterStatus", nil, nil)
		if err != nil {
			continue
		}
		res, _ := st["result"].(map[string]any)
		for _, ps := range vmMaps(res, "bgpPeerStatus") {
			key := vpcLast(vpcStr(ps, "linkedVpnTunnel"))
			if key == "" {
				continue
			}
			s := "BGP established"
			if vpcStr(ps, "status") != "UP" {
				s = "BGP not established"
			}
			if out[key] == "" || s != "BGP established" {
				out[key] = s
			}
		}
	}
	return out
}

func tunnelRow(tu map[string]any, bgp map[string]string) console.Resource {
	target := []string{resRegion(tu), vpcStr(tu, "name")}
	b := bgp[vpcStr(tu, "name")]
	if b == "" {
		b = "BGP not configured"
		if vpcStr(tu, "targetVpnGateway") != "" {
			b = "—"
		}
	}
	return console.Resource{Name: vpcStr(tu, "name"), Opens: target, Target: target, Status: tunnelStatusText(vpcStr(tu, "status")),
		Actions: []console.Action{tunnelDelete(target)},
		Fields: map[string]string{"Region": target[0], "Cloud VPN gateway": tunnelGateway(tu), "Peer VPN gateway": tunnelPeer(tu),
			"Peer IP address": vpcDash(vpcStr(tu, "peerIp")), "Cloud Router": vpcDash(vpcLast(vpcStr(tu, "router"))),
			"VPN tunnel status": tunnelStatusText(vpcStr(tu, "status")), "BGP session status": b}}
}

func tunnelDelete(path []string) console.Action {
	return console.Action{ID: "delete", Label: "Delete", Destructive: true, ConfirmStyle: console.DeleteConfirmClick,
		Confirm: "Delete VPN tunnel " + path[1] + "? Traffic over it stops."}
}

func (p computeVPNTunnelsProvider) List(ctx context.Context, project string) (console.Listing, error) {
	listing := console.Listing{Columns: vpnTunnelColumns(), Noun: "VPN tunnels", Note: vpnNote, AlwaysStatus: true}
	if p.api() == nil {
		return listing, errors.New(computeNotStarted)
	}
	if project == "" {
		listing.Prompt = "VPN tunnels are listed per project. Choose one in the toolbar."
		return listing, nil
	}
	tus, err := p.regionalItems(project, "vpnTunnels")
	if err != nil {
		return listing, err
	}
	bgp := p.bgpByTunnel(project, tus)
	for _, tu := range tus {
		listing.Items = append(listing.Items, tunnelRow(tu, bgp))
	}
	listing.Total = len(listing.Items)
	return listing, nil
}

func (computeVPNTunnelsProvider) CreateOnPage() bool   { return true }
func (computeVPNTunnelsProvider) CreateTitle() string  { return "Create a VPN" }
func (computeVPNTunnelsProvider) CreateSubmit() string { return "Create" }

func (computeVPNTunnelsProvider) CreateForm() (string, []console.Field) {
	return "Create VPN connection", vpnTunnelFields(nil, nil, nil, nil, nil)
}

func (p computeVPNTunnelsProvider) CreateFormFor(ctx context.Context, project string) []console.Field {
	ext := []string{}
	if l, err := p.list(project, "global/externalVpnGateways"); err == nil {
		for _, e := range l {
			ext = append(ext, vpcStr(e, "name"))
		}
	}
	return vpnTunnelFields(p.regionalNames(project, "vpnGateways"), p.regionalNames(project, "targetVpnGateways"), ext,
		p.regionalNames(project, "routers"), p.regionalNames(project, "vpnGateways"))
}

// vpnTunnelFields are Create a VPN's tunnel step: the VPN options (High
// availability or Classic), the Cloud VPN gateway, its interface, the peer
// (a Google Cloud gateway, a peer VPN gateway, or Classic's remote peer IP
// address), the Cloud Router (HA), the IKE version and the IKE pre-shared
// key.
func vpnTunnelFields(ha, classic, external, routers, peers []string) []console.Field {
	sel := func(f console.Field, opts []string) console.Field {
		f.Type, f.Options = "select", opts
		if opts == nil {
			f.Type = "text"
		}
		return f
	}
	haOnly := map[string]string{"vpnType": "HA"}
	return []console.Field{
		{Name: "vpnType", Label: "VPN options", Type: "radio", Default: "HA", Options: []string{"HA", "CLASSIC"},
			OptionLabels: map[string]string{"HA": "High-availability (HA) VPN", "CLASSIC": "Classic VPN"}},
		{Name: "name", Label: "Name", Type: "text", Required: true, Pattern: computeNamePattern, Help: computeNameHelp},
		{Name: "description", Label: "Description", Type: "text"},
		sel(console.Field{Name: "gateway", Label: "Cloud VPN gateway", Required: true, VisibleWhen: haOnly, Help: "As REGION/NAME."}, ha),
		{Name: "interface", Label: "Cloud VPN gateway interface", Type: "select", Default: "0", Options: []string{"0", "1"}, VisibleWhen: haOnly},
		{Name: "peerType", Label: "Peer VPN gateway", Type: "radio", Default: "gcp", Options: []string{"gcp", "external"}, VisibleWhen: haOnly,
			OptionLabels: map[string]string{"gcp": "Google Cloud", "external": "On-prem or Non Google Cloud"}},
		sel(console.Field{Name: "peerGcpGateway", Label: "Google Cloud VPN gateway", Required: true, VisibleWhen: map[string]string{"vpnType": "HA", "peerType": "gcp"}}, peers),
		sel(console.Field{Name: "peerExternalGateway", Label: "Peer VPN gateway name", Required: true, VisibleWhen: map[string]string{"vpnType": "HA", "peerType": "external"}}, external),
		{Name: "peerExternalGatewayInterface", Label: "Peer VPN gateway interface", Type: "select", Default: "0", Options: []string{"0", "1", "2", "3"},
			VisibleWhen: map[string]string{"vpnType": "HA", "peerType": "external"}},
		sel(console.Field{Name: "router", Label: "Cloud Router", Required: true, VisibleWhen: haOnly, Help: "A router of the gateway's region and network, as REGION/NAME."}, routers),
		sel(console.Field{Name: "targetVpnGateway", Label: "Cloud VPN gateway", Required: true, VisibleWhen: map[string]string{"vpnType": "CLASSIC"},
			Help: "A Classic VPN gateway, as REGION/NAME, with its ESP, UDP 500 and UDP 4500 forwarding rules."}, classic),
		{Name: "peerIp", Label: "Remote peer IP address", Type: "text", Required: true, VisibleWhen: map[string]string{"vpnType": "CLASSIC"}},
		{Name: "ikeVersion", Label: "IKE version", Type: "select", Default: "2", Options: []string{"2", "1"}, OptionLabels: map[string]string{"2": "IKEv2", "1": "IKEv1"}},
		{Name: "sharedSecret", Label: "IKE pre-shared key", Type: "password", Required: true,
			Help: "The same key on both sides of the tunnel. It is never shown again."},
	}
}

func vpnTunnelBody(project string, values map[string]string) (string, map[string]any, error) {
	name := strings.TrimSpace(values["name"])
	b := map[string]any{"name": name, "sharedSecret": values["sharedSecret"]}
	if d := strings.TrimSpace(values["description"]); d != "" {
		b["description"] = d
	}
	if v, err := strconv.Atoi(vpcOr(values["ikeVersion"], "2")); err == nil {
		b["ikeVersion"] = float64(v)
	}
	if values["vpnType"] == "CLASSIC" {
		region, gw, err := splitRegional(values["targetVpnGateway"], "Cloud VPN gateway")
		if err != nil {
			return "", nil, err
		}
		b["targetVpnGateway"] = "regions/" + region + "/targetVpnGateways/" + gw
		b["peerIp"] = strings.TrimSpace(values["peerIp"])
		return region, b, nil
	}
	region, gw, err := splitRegional(values["gateway"], "Cloud VPN gateway")
	if err != nil {
		return "", nil, err
	}
	b["vpnGateway"] = "regions/" + region + "/vpnGateways/" + gw
	iface, _ := strconv.Atoi(vpcOr(values["interface"], "0"))
	b["vpnGatewayInterface"] = float64(iface)
	if values["peerType"] == "external" {
		b["peerExternalGateway"] = "global/externalVpnGateways/" + strings.TrimSpace(values["peerExternalGateway"])
		pi, _ := strconv.Atoi(vpcOr(values["peerExternalGatewayInterface"], "0"))
		b["peerExternalGatewayInterface"] = float64(pi)
	} else {
		pr, pg, err := splitRegional(values["peerGcpGateway"], "Google Cloud VPN gateway")
		if err != nil {
			return "", nil, err
		}
		b["peerGcpGateway"] = "projects/" + project + "/regions/" + pr + "/vpnGateways/" + pg
	}
	rr, rn, err := splitRegional(values["router"], "Cloud Router")
	if err != nil {
		return "", nil, err
	}
	if rr != region {
		return "", nil, fmt.Errorf("Cloud Router: %s is in %s, the gateway in %s", rn, rr, region)
	}
	b["router"] = "regions/" + rr + "/routers/" + rn
	return region, b, nil
}

func (p computeVPNTunnelsProvider) Create(ctx context.Context, project string, values map[string]string) (string, error) {
	region, b, err := vpnTunnelBody(project, values)
	if err != nil {
		return "", err
	}
	if _, err := p.call("POST", project, "regions/"+region+"/vpnTunnels", nil, b); err != nil {
		return "", err
	}
	return vpcStr(b, "name"), nil
}

func (p computeVPNTunnelsProvider) tunnel(project string, path []string) (map[string]any, error) {
	if err := regionalPath(path, "VPN tunnel"); err != nil {
		return nil, err
	}
	return p.call("GET", project, "regions/"+path[0]+"/vpnTunnels/"+path[1], nil, nil)
}

func (p computeVPNTunnelsProvider) Detail(ctx context.Context, project string, path []string) (console.Detail, error) {
	if p.api() == nil {
		return console.Detail{Unavailable: computeNotStarted}, nil
	}
	tu, err := p.tunnel(project, path)
	if err != nil {
		return console.Detail{Unavailable: err.Error()}, nil
	}
	bgp := p.bgpByTunnel(project, []map[string]any{tu})
	row := tunnelRow(tu, bgp)
	props := []console.Property{{Label: "Name", Value: path[1]}, {Label: "Description", Value: vpcDash(vpcStr(tu, "description"))}}
	for _, c := range vpnTunnelColumns() {
		props = append(props, console.Property{Label: c, Value: row.Fields[c]})
	}
	props = append(props,
		console.Property{Label: "Detailed status", Value: vpcDash(vpcStr(tu, "detailedStatus"))},
		console.Property{Label: "IKE version", Value: "IKEv" + vpcOr(vpcStr(tu, "ikeVersion"), "2")},
		console.Property{Label: "Local traffic selector", Value: vpcDash(strings.Join(vpcStrs(tu, "localTrafficSelector"), ", "))},
		console.Property{Label: "Remote traffic selector", Value: vpcDash(strings.Join(vpcStrs(tu, "remoteTrafficSelector"), ", "))})
	return console.Detail{Title: path[1], Heading: "VPN tunnel details",
		Sections: []console.Section{{ID: "details", Label: "Details", Kind: console.KindProperties, Groups: []console.PropertyGroup{{Properties: props}}}}}, nil
}

// bgpAction is a tunnel's Configure BGP session: an interface on the
// tunnel's router linking it, and a BGP peer on that interface.
func bgpAction(tu map[string]any) console.Action {
	return console.Action{ID: "configureBgp", Label: "Configure BGP session", Title: "Configure BGP session", Submit: "Save and continue",
		Fields: []console.Field{
			{Name: "peerName", Label: "Name", Type: "text", Required: true, Pattern: computeNamePattern, Default: "bgp-" + vpcStr(tu, "name")},
			{Name: "peerAsn", Label: "Peer ASN", Type: "text", Required: true, Pattern: `^[0-9]+$`},
			{Name: "ipAddress", Label: "Cloud Router BGP IPv4 address", Type: "text",
				Help: "A link-local address of 169.254.0.0/16; blank allocates a /30 automatically."},
			{Name: "peerIpAddress", Label: "BGP peer IPv4 address", Type: "text", Help: "Blank: the /30's other address."},
			{Name: "priority", Label: "Advertised route priority (MED)", Type: "text", Default: "100", Pattern: `^[0-9]+$`},
		}}
}

func (p computeVPNTunnelsProvider) DetailActions(ctx context.Context, project string, path []string) []console.Action {
	if p.api() == nil || len(path) != 2 {
		return nil
	}
	tu, err := p.tunnel(project, path)
	if err != nil {
		return nil
	}
	a := tunnelDelete(path)
	a.Leaves = true
	if vpcStr(tu, "router") != "" {
		return []console.Action{bgpAction(tu), a}
	}
	return []console.Action{a}
}

func (p computeVPNTunnelsProvider) ActAt(ctx context.Context, project string, path []string, action string, values map[string]string) error {
	if len(path) != 2 {
		return fmt.Errorf("%s is not available here", action)
	}
	switch action {
	case "delete":
		_, err := p.call("DELETE", project, "regions/"+path[0]+"/vpnTunnels/"+path[1], nil, nil)
		return err
	case "configureBgp":
		return p.configureBGP(project, path, values)
	}
	return fmt.Errorf("%s is not available here", action)
}

func (p computeVPNTunnelsProvider) configureBGP(project string, path []string, values map[string]string) error {
	tu, err := p.tunnel(project, path)
	if err != nil {
		return err
	}
	router := vpcLast(vpcStr(tu, "router"))
	if router == "" {
		return errors.New("the tunnel has no Cloud Router")
	}
	r, err := p.call("GET", project, "regions/"+path[0]+"/routers/"+router, nil, nil)
	if err != nil {
		return err
	}
	asn, err := strconv.ParseUint(strings.TrimSpace(values["peerAsn"]), 10, 32)
	if err != nil {
		return errors.New("Peer ASN: enter a number")
	}
	ifName := "if-" + path[1]
	in := map[string]any{"name": ifName, "linkedVpnTunnel": "regions/" + path[0] + "/vpnTunnels/" + path[1]}
	peer := map[string]any{"name": strings.TrimSpace(values["peerName"]), "interfaceName": ifName, "peerAsn": float64(asn)}
	if ip := strings.TrimSpace(values["ipAddress"]); ip != "" {
		if net.ParseIP(ip) == nil {
			return fmt.Errorf("Cloud Router BGP IPv4 address: %q is not an address", ip)
		}
		in["ipRange"] = ip + "/30"
	}
	if ip := strings.TrimSpace(values["peerIpAddress"]); ip != "" {
		peer["peerIpAddress"] = ip
	}
	if pr, err := strconv.Atoi(vpcOr(strings.TrimSpace(values["priority"]), "100")); err == nil {
		peer["advertisedRoutePriority"] = float64(pr)
	}
	ifs, peers := []any{}, []any{}
	for _, i := range vmMaps(r, "interfaces") {
		ifs = append(ifs, i)
	}
	for _, x := range vmMaps(r, "bgpPeers") {
		peers = append(peers, x)
	}
	_, err = p.call("PATCH", project, "regions/"+path[0]+"/routers/"+router, nil,
		map[string]any{"interfaces": append(ifs, in), "bgpPeers": append(peers, peer)})
	return err
}

// --- Cloud VPN gateways -------------------------------------------------------

type computeVPNGatewaysProvider struct{ computeScreen }

func (computeVPNGatewaysProvider) ID() string    { return "hybrid-vpn-gateways" }
func (computeVPNGatewaysProvider) Title() string { return "VPN" }

func vpnGatewayColumns() []string {
	return []string{"Network", "Region", "VPN gateway type", "IP addresses", "VPN tunnels"}
}

func gatewayRow(g map[string]any, classic bool, tunnels int) console.Resource {
	kind, coll := "High availability", "vpnGateways"
	var ips []string
	for _, i := range vmMaps(g, "vpnInterfaces") {
		ips = append(ips, vpcStr(i, "id")+": "+vpcStr(i, "ipAddress"))
	}
	if classic {
		kind, coll = "Classic", "targetVpnGateways"
		ips = nil
	}
	target := []string{coll, resRegion(g), vpcStr(g, "name")}
	return console.Resource{Name: vpcStr(g, "name"), Opens: target, Target: target,
		Actions: []console.Action{gatewayDelete(target)},
		Fields: map[string]string{"Network": vpcLast(vpcStr(g, "network")), "Region": resRegion(g), "VPN gateway type": kind,
			"IP addresses": vpcDash(strings.Join(ips, ", ")), "VPN tunnels": strconv.Itoa(tunnels)}}
}

func gatewayDelete(path []string) console.Action {
	return console.Action{ID: "delete", Label: "Delete", Destructive: true, ConfirmStyle: console.DeleteConfirmClick,
		Confirm: "Delete Cloud VPN gateway " + path[2] + "? A gateway with tunnels cannot be deleted."}
}

func (p computeVPNGatewaysProvider) List(ctx context.Context, project string) (console.Listing, error) {
	listing := console.Listing{Columns: vpnGatewayColumns(), Noun: "Cloud VPN gateways", Note: vpnNote}
	if p.api() == nil {
		return listing, errors.New(computeNotStarted)
	}
	if project == "" {
		listing.Prompt = "Cloud VPN gateways are listed per project. Choose one in the toolbar."
		return listing, nil
	}
	tus, err := p.regionalItems(project, "vpnTunnels")
	if err != nil {
		return listing, err
	}
	count := map[string]int{}
	for _, tu := range tus {
		count[vpcLast(vpcStr(tu, "vpnGateway"))+"|ha"]++
		count[vpcLast(vpcStr(tu, "targetVpnGateway"))+"|classic"]++
	}
	for _, classic := range []bool{false, true} {
		coll, k := "vpnGateways", "|ha"
		if classic {
			coll, k = "targetVpnGateways", "|classic"
		}
		gs, err := p.regionalItems(project, coll)
		if err != nil {
			return listing, err
		}
		for _, g := range gs {
			listing.Items = append(listing.Items, gatewayRow(g, classic, count[vpcStr(g, "name")+k]))
		}
	}
	listing.Total = len(listing.Items)
	return listing, nil
}

func (computeVPNGatewaysProvider) CreateOnPage() bool   { return true }
func (computeVPNGatewaysProvider) CreateTitle() string  { return "Create a VPN gateway" }
func (computeVPNGatewaysProvider) CreateSubmit() string { return "Create" }

func (computeVPNGatewaysProvider) CreateForm() (string, []console.Field) {
	return "Create VPN gateway", vpnGatewayFields(nil, nil)
}

func (p computeVPNGatewaysProvider) CreateFormFor(ctx context.Context, project string) []console.Field {
	return vpnGatewayFields(p.networkNames(ctx, project), p.encryptedAttachments(project))
}

// encryptedAttachments are the project's VLAN attachments with IPsec
// encryption, as REGION/NAME: those an HA VPN gateway over Cloud
// Interconnect can be put on (#2450).
func (c computeScreen) encryptedAttachments(project string) []string {
	items, err := c.regionalItems(project, "interconnectAttachments")
	if err != nil {
		return nil
	}
	out := []string{}
	for _, a := range items {
		if vpcStr(a, "encryption") == "IPSEC" {
			out = append(out, resRegion(a)+"/"+vpcStr(a, "name"))
		}
	}
	return out
}

// vpnGatewayFields are Create a VPN's gateway step: the VPN options, the
// gateway's name, network, region and (HA) VPN gateway IP version, and
// (#2450) HA VPN over Cloud Interconnect with the encrypted VLAN attachment
// each of its two interfaces is on.
// Their labels are UNVERIFIED (re-read 2026-12-03: how-to/partner/creating-vlan-attachments, ha-vpn-interconnect-internal-ips and ha-vpn-interconnect-deploy-process, read 2026-12-03; deploy-ha-vpn-interconnect still redirects in a loop; Google's console creates the gateways in its Configure HA VPN step, from the attachments' capacity, and names no such fields).
func vpnGatewayFields(networks, attachments []string) []console.Field {
	netField := console.Field{Name: "network", Label: "Network", Type: "select", Required: true, Options: networks}
	if networks == nil {
		netField.Type = "text"
	}
	overIC := map[string]string{"vpnType": "HA", "overInterconnect": "true"}
	att := func(i string) console.Field {
		f := console.Field{Name: "attachment" + i, Label: "VLAN attachment for interface " + i, Type: "select", Required: true, Options: attachments,
			VisibleWhen: overIC, Help: "An encrypted (IPsec) VLAN attachment of the gateway's region and network, as REGION/NAME."}
		if attachments == nil {
			f.Type = "text"
		}
		return f
	}
	return []console.Field{
		{Name: "vpnType", Label: "VPN options", Type: "radio", Default: "HA", Options: []string{"HA", "CLASSIC"},
			OptionLabels: map[string]string{"HA": "High-availability (HA) VPN", "CLASSIC": "Classic VPN"}},
		{Name: "name", Label: "VPN gateway name", Type: "text", Required: true, Pattern: computeNamePattern, Help: computeNameHelp},
		{Name: "description", Label: "Description", Type: "text"},
		netField,
		computeRegionField("region"),
		{Name: "stackType", Label: "VPN gateway IP version", Type: "radio", Default: "IPV4_ONLY", Options: []string{"IPV4_ONLY", "IPV4_IPV6", "IPV6_ONLY"},
			DisabledOptions: []string{"IPV4_IPV6", "IPV6_ONLY"}, VisibleWhen: map[string]string{"vpnType": "HA"},
			OptionLabels: map[string]string{"IPV4_ONLY": "IPv4 (single-stack)", "IPV4_IPV6": "IPv4 and IPv6 (dual-stack)", "IPV6_ONLY": "IPv6 (single-stack)"},
			Help:         "IPv6 VPN gateways are not served locally."},
		{Name: "overInterconnect", Label: "Use this gateway for HA VPN over Cloud Interconnect", Type: "checkbox", Default: "false",
			VisibleWhen: map[string]string{"vpnType": "HA"},
			Help:        "Its interfaces are on encrypted VLAN attachments and take their addresses from the attachments' IPsec ranges, so its tunnels run over Cloud Interconnect."},
		att("0"), att("1"),
	}
}

// gatewayAttachments are the gateway interfaces' VLAN attachments body
// (vpnInterfaces[].interconnectAttachment) for HA VPN over Cloud
// Interconnect, both in the gateway's region.
func gatewayAttachments(project, region string, values map[string]string) ([]any, error) {
	var out []any
	for i := 0; i < 2; i++ {
		what := "VLAN attachment for interface " + strconv.Itoa(i)
		r, n, err := splitRegional(values["attachment"+strconv.Itoa(i)], what)
		if err != nil {
			return nil, err
		}
		if r != region {
			return nil, fmt.Errorf("%s: %s is in %s, the gateway in %s", what, n, r, region)
		}
		out = append(out, map[string]any{"id": float64(i), "interconnectAttachment": "projects/" + project + "/regions/" + r + "/interconnectAttachments/" + n})
	}
	return out, nil
}

func (p computeVPNGatewaysProvider) Create(ctx context.Context, project string, values map[string]string) (string, error) {
	name := strings.TrimSpace(values["name"])
	region := vpcOr(values["region"], "us-central1")
	b := map[string]any{"name": name, "network": "global/networks/" + strings.TrimSpace(values["network"])}
	if d := strings.TrimSpace(values["description"]); d != "" {
		b["description"] = d
	}
	coll := "vpnGateways"
	if values["vpnType"] == "CLASSIC" {
		coll = "targetVpnGateways"
	} else {
		if st := values["stackType"]; st != "" {
			b["stackType"] = st
		}
		if values["overInterconnect"] == "true" {
			ifs, err := gatewayAttachments(project, region, values)
			if err != nil {
				return "", err
			}
			b["vpnInterfaces"] = ifs
		}
	}
	if _, err := p.call("POST", project, "regions/"+region+"/"+coll, nil, b); err != nil {
		return "", err
	}
	return name, nil
}

func (p computeVPNGatewaysProvider) gateway(project string, path []string) (map[string]any, error) {
	if len(path) != 3 || (path[0] != "vpnGateways" && path[0] != "targetVpnGateways") {
		return nil, fmt.Errorf("a Cloud VPN gateway is addressed by its kind, region and name, not %v", path)
	}
	return p.call("GET", project, "regions/"+path[1]+"/"+path[0]+"/"+path[2], nil, nil)
}

func (p computeVPNGatewaysProvider) Detail(ctx context.Context, project string, path []string) (console.Detail, error) {
	if p.api() == nil {
		return console.Detail{Unavailable: computeNotStarted}, nil
	}
	g, err := p.gateway(project, path)
	if err != nil {
		return console.Detail{Unavailable: err.Error()}, nil
	}
	tus, _ := p.regionalItems(project, "vpnTunnels")
	key := "vpnGateway"
	if path[0] == "targetVpnGateways" {
		key = "targetVpnGateway"
	}
	tunnels := console.Listing{Columns: vpnTunnelColumns(), Noun: "VPN tunnels", AlwaysStatus: true}
	var mine []map[string]any
	for _, tu := range tus {
		if vpcLast(vpcStr(tu, key)) == path[2] && resRegion(tu) == path[1] {
			mine = append(mine, tu)
		}
	}
	bgp := p.bgpByTunnel(project, mine)
	for _, tu := range mine {
		tunnels.Items = append(tunnels.Items, tunnelRow(tu, bgp))
	}
	tunnels.Total = len(tunnels.Items)
	row := gatewayRow(g, path[0] == "targetVpnGateways", len(mine))
	props := []console.Property{{Label: "Name", Value: path[2]}, {Label: "Description", Value: vpcDash(vpcStr(g, "description"))}}
	for _, c := range vpnGatewayColumns() {
		props = append(props, console.Property{Label: c, Value: row.Fields[c]})
	}
	if path[0] == "vpnGateways" {
		st, _ := p.call("GET", project, "regions/"+path[1]+"/vpnGateways/"+path[2]+"/getStatus", nil, nil)
		res, _ := st["result"].(map[string]any)
		var parts []string
		for _, vc := range vmMaps(res, "vpnConnections") {
			s, _ := vc["state"].(map[string]any)
			peer := vpcLast(vpcOr(vpcStr(vc, "peerGcpGateway"), vpcStr(vc, "peerExternalGateway")))
			parts = append(parts, peer+": "+map[string]string{"CONNECTION_REDUNDANCY_MET": "redundancy met (99.99% SLA)",
				"CONNECTION_REDUNDANCY_NOT_MET": "redundancy not met"}[vpcStr(s, "state")])
		}
		props = append(props, console.Property{Label: "High availability", Value: vpcDash(strings.Join(parts, "; "))})
		var atts []string
		for _, i := range vmMaps(g, "vpnInterfaces") {
			if a := vpcStr(i, "interconnectAttachment"); a != "" {
				atts = append(atts, "interface "+vpcOr(vpcStr(i, "id"), "0")+": "+vpcLast(a))
			}
		}
		if len(atts) > 0 {
			props = append(props, console.Property{Label: "HA VPN over Cloud Interconnect", Value: "Yes"},
				console.Property{Label: "VLAN attachments", Value: strings.Join(atts, ", ")})
		}
	} else {
		var rules []string
		for _, r := range vpcStrs(g, "forwardingRules") {
			rules = append(rules, vpcLast(r))
		}
		props = append(props, console.Property{Label: "Forwarding rules", Value: vpcDash(strings.Join(rules, ", "))})
	}
	return console.Detail{Title: path[2], Heading: "VPN gateway details",
		Sections: []console.Section{
			{ID: "details", Label: "Details", Kind: console.KindProperties, Groups: []console.PropertyGroup{{Properties: props}}},
			{ID: "tunnels", Label: "VPN tunnels", Listing: tunnels},
		}}, nil
}

func (p computeVPNGatewaysProvider) DetailActions(ctx context.Context, project string, path []string) []console.Action {
	if p.api() == nil {
		return nil
	}
	if _, err := p.gateway(project, path); err != nil {
		return nil
	}
	a := gatewayDelete(path)
	a.Leaves = true
	return []console.Action{a}
}

func (p computeVPNGatewaysProvider) ActAt(ctx context.Context, project string, path []string, action string, values map[string]string) error {
	if len(path) != 3 || action != "delete" {
		return fmt.Errorf("%s is not available here", action)
	}
	_, err := p.call("DELETE", project, "regions/"+path[1]+"/"+path[0]+"/"+path[2], nil, nil)
	return err
}

// --- Peer VPN gateways --------------------------------------------------------

type computePeerVPNGatewaysProvider struct{ computeScreen }

func (computePeerVPNGatewaysProvider) ID() string    { return "hybrid-vpn-peer-gateways" }
func (computePeerVPNGatewaysProvider) Title() string { return "VPN" }

func (p computePeerVPNGatewaysProvider) List(ctx context.Context, project string) (console.Listing, error) {
	listing := console.Listing{Columns: []string{"Interfaces", "IP addresses"}, Noun: "peer VPN gateways",
		Note: "A peer VPN gateway is outside Google Cloud. A tunnel to one whose interface is an on-premises site's (Management tools > On-premises sites) " +
			"reaches that site's VPN router on this machine; to any other it stays in First handshake."}
	if p.api() == nil {
		return listing, errors.New(computeNotStarted)
	}
	if project == "" {
		listing.Prompt = "Peer VPN gateways are listed per project. Choose one in the toolbar."
		return listing, nil
	}
	gs, err := p.list(project, "global/externalVpnGateways")
	if err != nil {
		return listing, err
	}
	for _, g := range gs {
		var ips []string
		for _, i := range vmMaps(g, "interfaces") {
			ips = append(ips, vpcStr(i, "ipAddress"))
		}
		name := vpcStr(g, "name")
		listing.Items = append(listing.Items, console.Resource{Name: name, Target: []string{name},
			Actions: []console.Action{peerGatewayDelete(name)},
			Fields:  map[string]string{"Interfaces": strconv.Itoa(len(ips)), "IP addresses": vpcDash(strings.Join(ips, ", "))}})
	}
	listing.Total = len(listing.Items)
	return listing, nil
}

func (computePeerVPNGatewaysProvider) CreateOnPage() bool   { return true }
func (computePeerVPNGatewaysProvider) CreateTitle() string  { return "Create a peer VPN gateway" }
func (computePeerVPNGatewaysProvider) CreateSubmit() string { return "Create" }

func (computePeerVPNGatewaysProvider) CreateForm() (string, []console.Field) {
	return "Create peer VPN gateway", []console.Field{
		{Name: "name", Label: "Name", Type: "text", Required: true, Pattern: computeNamePattern, Help: computeNameHelp},
		{Name: "description", Label: "Description", Type: "text"},
		{Name: "interfaces", Label: "Interfaces", Type: "radio", Default: "1", Options: []string{"1", "2", "4"},
			OptionLabels: map[string]string{"1": "one interface", "2": "two interfaces", "4": "four interfaces"}},
		{Name: "ip0", Label: "Interface 0 IP address", Type: "text", Required: true},
		{Name: "ip1", Label: "Interface 1 IP address", Type: "text", Required: true, VisibleWhen: map[string]string{"interfaces": "2|4"}},
		{Name: "ip2", Label: "Interface 2 IP address", Type: "text", Required: true, VisibleWhen: map[string]string{"interfaces": "4"}},
		{Name: "ip3", Label: "Interface 3 IP address", Type: "text", Required: true, VisibleWhen: map[string]string{"interfaces": "4"}},
	}
}

func (p computePeerVPNGatewaysProvider) Create(ctx context.Context, project string, values map[string]string) (string, error) {
	name := strings.TrimSpace(values["name"])
	n, _ := strconv.Atoi(vpcOr(values["interfaces"], "1"))
	red := map[int]string{1: "SINGLE_IP_INTERNALLY_REDUNDANT", 2: "TWO_IPS_REDUNDANCY", 4: "FOUR_IPS_REDUNDANCY"}[n]
	if red == "" {
		return "", errors.New("Interfaces: choose one, two or four")
	}
	var ifs []any
	for i := 0; i < n; i++ {
		ifs = append(ifs, map[string]any{"id": float64(i), "ipAddress": strings.TrimSpace(values["ip"+strconv.Itoa(i)])})
	}
	b := map[string]any{"name": name, "redundancyType": red, "interfaces": ifs}
	if d := strings.TrimSpace(values["description"]); d != "" {
		b["description"] = d
	}
	if _, err := p.call("POST", project, "global/externalVpnGateways", nil, b); err != nil {
		return "", err
	}
	return name, nil
}

func peerGatewayDelete(name string) console.Action {
	return console.Action{ID: "delete", Label: "Delete", Destructive: true, ConfirmStyle: console.DeleteConfirmClick, Confirm: "Delete peer VPN gateway " + name + "?"}
}

// DetailActions are a row's: its Delete.
func (p computePeerVPNGatewaysProvider) DetailActions(ctx context.Context, project string, path []string) []console.Action {
	if p.api() == nil || len(path) != 1 {
		return nil
	}
	if _, err := p.call("GET", project, "global/externalVpnGateways/"+path[0], nil, nil); err != nil {
		return nil
	}
	return []console.Action{peerGatewayDelete(path[0])}
}

func (p computePeerVPNGatewaysProvider) ActAt(ctx context.Context, project string, path []string, action string, values map[string]string) error {
	if len(path) != 1 || action != "delete" {
		return fmt.Errorf("%s is not available here", action)
	}
	_, err := p.call("DELETE", project, "global/externalVpnGateways/"+path[0], nil, nil)
	return err
}

// --- Interconnect ---------------------------------------------------------------

type computeInterconnectsProvider struct{ computeScreen }

func (computeInterconnectsProvider) ID() string    { return "hybrid-interconnects" }
func (computeInterconnectsProvider) Title() string { return "Interconnect" }

func stateText(s string) string {
	return vpcTitle(strings.ToLower(strings.ReplaceAll(s, "_", " ")))
}

func (p computeInterconnectsProvider) List(ctx context.Context, project string) (console.Listing, error) {
	listing := console.Listing{Columns: []string{"Location", "Connection type", "Capacity", "Status", "VLAN attachments"},
		Noun: "physical connections", Note: interconnectNote, AlwaysStatus: true}
	if p.api() == nil {
		return listing, errors.New(computeNotStarted)
	}
	if project == "" {
		listing.Prompt = "Interconnect connections are listed per project. Choose one in the toolbar."
		return listing, nil
	}
	ics, err := p.list(project, "global/interconnects")
	if err != nil {
		return listing, err
	}
	for _, ic := range ics {
		name := vpcStr(ic, "name")
		capacity := vpcStr(ic, "requestedLinkCount") + " × " + strings.TrimSuffix(strings.TrimPrefix(vpcStr(ic, "linkType"), "LINK_TYPE_ETHERNET_"), "_LR")
		listing.Items = append(listing.Items, console.Resource{Name: name, Opens: []string{name}, Target: []string{name}, Status: stateText(vpcStr(ic, "state")),
			Actions: []console.Action{interconnectDelete(name)},
			Fields: map[string]string{"Location": vpcLast(vpcStr(ic, "location")), "Connection type": stateText(vpcOr(vpcStr(ic, "interconnectType"), "DEDICATED")),
				"Capacity": capacity, "Status": stateText(vpcStr(ic, "state")), "VLAN attachments": strconv.Itoa(len(vpcStrs(ic, "interconnectAttachments")))}})
	}
	listing.Total = len(listing.Items)
	return listing, nil
}

func (computeInterconnectsProvider) CreateOnPage() bool { return true }
func (computeInterconnectsProvider) CreateTitle() string {
	return "Order a Dedicated Interconnect connection"
}
func (computeInterconnectsProvider) CreateSubmit() string { return "Order" }

func (computeInterconnectsProvider) CreateForm() (string, []console.Field) {
	return "Order connection", interconnectFields(nil)
}

func (p computeInterconnectsProvider) CreateFormFor(ctx context.Context, project string) []console.Field {
	var locs []string
	if l, err := p.list(project, "global/interconnectLocations"); err == nil {
		for _, x := range l {
			locs = append(locs, vpcStr(x, "name"))
		}
	}
	return interconnectFields(locs)
}

func interconnectFields(locations []string) []console.Field {
	loc := console.Field{Name: "location", Label: "Location", Type: "select", Required: true, Options: locations}
	if locations == nil {
		loc.Type = "text"
	}
	return []console.Field{
		{Name: "name", Label: "Name", Type: "text", Required: true, Pattern: computeNamePattern, Help: computeNameHelp},
		{Name: "description", Label: "Description", Type: "text"},
		loc,
		{Name: "linkType", Label: "Capacity", Type: "select", Default: "LINK_TYPE_ETHERNET_10G_LR",
			Options:      []string{"LINK_TYPE_ETHERNET_10G_LR", "LINK_TYPE_ETHERNET_100G_LR", "LINK_TYPE_ETHERNET_400G_LR4"},
			OptionLabels: map[string]string{"LINK_TYPE_ETHERNET_10G_LR": "10 Gbps", "LINK_TYPE_ETHERNET_100G_LR": "100 Gbps", "LINK_TYPE_ETHERNET_400G_LR4": "400 Gbps"}},
		{Name: "requestedLinkCount", Label: "Number of circuits", Type: "select", Default: "1", Options: []string{"1", "2", "3", "4", "5", "6", "7", "8"}},
		{Name: "customerName", Label: "Company name", Type: "text", Required: true, Help: "The name on the Letter of Authorization."},
		{Name: "nocContactEmail", Label: "Technical contact email", Type: "text"},
	}
}

func (p computeInterconnectsProvider) Create(ctx context.Context, project string, values map[string]string) (string, error) {
	name := strings.TrimSpace(values["name"])
	n, _ := strconv.Atoi(vpcOr(values["requestedLinkCount"], "1"))
	b := map[string]any{"name": name, "location": "global/interconnectLocations/" + strings.TrimSpace(values["location"]),
		"linkType": vpcOr(values["linkType"], "LINK_TYPE_ETHERNET_10G_LR"), "requestedLinkCount": float64(n),
		"interconnectType": "DEDICATED", "customerName": strings.TrimSpace(values["customerName"])}
	for _, k := range []string{"description", "nocContactEmail"} {
		if v := strings.TrimSpace(values[k]); v != "" {
			b[k] = v
		}
	}
	if _, err := p.call("POST", project, "global/interconnects", nil, b); err != nil {
		return "", err
	}
	return name, nil
}

// Detail is a connection's page: its details (status, links, circuits)
// and, once provisioned, its diagnostics (getDiagnostics: each link's
// status, LACP and light levels, and the ARP table) (#2383, round 3).
func (p computeInterconnectsProvider) Detail(ctx context.Context, project string, path []string) (console.Detail, error) {
	if p.api() == nil {
		return console.Detail{Unavailable: computeNotStarted}, nil
	}
	if len(path) != 1 {
		return console.Detail{Unavailable: "no such Interconnect connection"}, nil
	}
	ic, err := p.call("GET", project, "global/interconnects/"+path[0], nil, nil)
	if err != nil {
		return console.Detail{Unavailable: err.Error()}, nil
	}
	var circuits []string
	for _, c := range vpcSlice(ic["circuitInfos"]) {
		circuits = append(circuits, vpcStr(c, "googleCircuitId"))
	}
	props := []console.Property{{Label: "Name", Value: path[0]}, {Label: "Description", Value: vpcDash(vpcStr(ic, "description"))},
		{Label: "Status", Value: stateText(vpcStr(ic, "state"))}, {Label: "Operational status", Value: stateText(strings.TrimPrefix(vpcStr(ic, "operationalStatus"), "OS_"))},
		{Label: "Location", Value: vpcLast(vpcStr(ic, "location"))}, {Label: "Connection type", Value: stateText(vpcOr(vpcStr(ic, "interconnectType"), "DEDICATED"))},
		{Label: "Requested circuits", Value: vpcStr(ic, "requestedLinkCount")}, {Label: "Provisioned circuits", Value: vpcOr(vpcStr(ic, "provisionedLinkCount"), "0")},
		{Label: "Circuit IDs", Value: vpcDash(strings.Join(circuits, ", "))}, {Label: "Company name", Value: vpcDash(vpcStr(ic, "customerName"))},
		{Label: "Google reference ID", Value: vpcDash(vpcStr(ic, "googleReferenceId"))}, {Label: "Enabled", Value: vpcOnOff(ic["adminEnabled"] != false)},
		{Label: "VLAN attachments", Value: strconv.Itoa(len(vpcStrs(ic, "interconnectAttachments")))}}
	links := console.Listing{Columns: []string{"Status", "Demarc", "LACP", "Receive light level", "Transmit light level"}, Noun: "circuits"}
	arp := console.Listing{Columns: []string{"MAC address"}, Noun: "ARP entries"}
	bundle := "-"
	if d, err := p.call("GET", project, "global/interconnects/"+path[0]+"/getDiagnostics", nil, nil); err == nil {
		r, _ := d["result"].(map[string]any)
		bundle = stateText(strings.TrimPrefix(vpcStr(r, "bundleOperationalStatus"), "BUNDLE_OPERATIONAL_STATUS_"))
		light := func(m any) string {
			o, _ := m.(map[string]any)
			if o == nil {
				return "-"
			}
			return fmt.Sprintf("%.1f dBm (%s)", o["value"], stateText(vpcStr(o, "state")))
		}
		for _, l := range vpcSlice(r["links"]) {
			st := stateText(strings.TrimPrefix(vpcStr(l, "operationalStatus"), "LINK_OPERATIONAL_STATUS_"))
			lacp, _ := l["lacpStatus"].(map[string]any)
			links.Items = append(links.Items, console.Resource{Name: vpcStr(l, "circuitId"), Status: st,
				Fields: map[string]string{"Status": st, "Demarc": vpcDash(vpcStr(l, "googleDemarc")), "LACP": stateText(vpcStr(lacp, "state")),
					"Receive light level": light(l["receivingOpticalPower"]), "Transmit light level": light(l["transmittingOpticalPower"])}})
		}
		for _, e := range vpcSlice(r["arpCaches"]) {
			arp.Items = append(arp.Items, console.Resource{Name: vpcStr(e, "ipAddress"), Fields: map[string]string{"MAC address": vpcStr(e, "macAddress")}})
		}
	}
	links.Total, arp.Total = len(links.Items), len(arp.Items)
	props = append(props, console.Property{Label: "Bundle status", Value: bundle})
	return console.Detail{Title: path[0], Heading: "Interconnect connection details",
		Sections: []console.Section{
			{ID: "details", Label: "Details", Kind: console.KindProperties, Note: interconnectNote, Groups: []console.PropertyGroup{{Properties: props}}},
			{ID: "circuits", Label: "Circuits", Listing: links},
			{ID: "arp", Label: "ARP table", Listing: arp}}}, nil
}

func interconnectDelete(name string) console.Action {
	return console.Action{ID: "delete", Label: "Delete", Destructive: true, ConfirmStyle: console.DeleteConfirmClick,
		Confirm: "Delete Interconnect connection " + name + "? A connection with VLAN attachments cannot be deleted."}
}

// DetailActions are a row's: its Delete.
func (p computeInterconnectsProvider) DetailActions(ctx context.Context, project string, path []string) []console.Action {
	if p.api() == nil || len(path) != 1 {
		return nil
	}
	if _, err := p.call("GET", project, "global/interconnects/"+path[0], nil, nil); err != nil {
		return nil
	}
	return []console.Action{interconnectDelete(path[0])}
}

func (p computeInterconnectsProvider) ActAt(ctx context.Context, project string, path []string, action string, values map[string]string) error {
	if len(path) != 1 || action != "delete" {
		return fmt.Errorf("%s is not available here", action)
	}
	_, err := p.call("DELETE", project, "global/interconnects/"+path[0], nil, nil)
	return err
}

type computeAttachmentsProvider struct{ computeScreen }

func (computeAttachmentsProvider) ID() string    { return "hybrid-interconnect-attachments" }
func (computeAttachmentsProvider) Title() string { return "Interconnect" }

func attachmentColumns() []string {
	return []string{"Region", "Type", "Connection", "Cloud Router", "VLAN ID", "Status", "Pairing key"}
}

func attachmentRow(a map[string]any) console.Resource {
	target := []string{resRegion(a), vpcStr(a, "name")}
	conn := vpcLast(vpcStr(a, "interconnect"))
	if pm, _ := a["partnerMetadata"].(map[string]any); pm != nil {
		conn = vpcStr(pm, "partnerName") + " " + vpcStr(pm, "interconnectName")
	}
	return console.Resource{Name: vpcStr(a, "name"), Opens: target, Target: target, Status: stateText(vpcStr(a, "state")),
		Actions: []console.Action{attachmentDelete(target)},
		Fields: map[string]string{"Region": target[0], "Type": stateText(vpcOr(vpcStr(a, "type"), "DEDICATED")), "Connection": vpcDash(strings.TrimSpace(conn)),
			"Cloud Router": vpcDash(vpcLast(vpcStr(a, "router"))), "VLAN ID": vpcDash(vpcStr(a, "vlanTag8021q")),
			"Status": stateText(vpcStr(a, "state")), "Pairing key": vpcDash(vpcStr(a, "pairingKey"))}}
}

func attachmentDelete(path []string) console.Action {
	return console.Action{ID: "delete", Label: "Delete", Destructive: true, ConfirmStyle: console.DeleteConfirmClick,
		Confirm: "Delete VLAN attachment " + path[1] + "? Its Cloud Router's BGP session over it goes with it."}
}

func (p computeAttachmentsProvider) List(ctx context.Context, project string) (console.Listing, error) {
	listing := console.Listing{Columns: attachmentColumns(), Noun: "VLAN attachments", Note: interconnectNote, AlwaysStatus: true}
	if p.api() == nil {
		return listing, errors.New(computeNotStarted)
	}
	if project == "" {
		listing.Prompt = "VLAN attachments are listed per project. Choose one in the toolbar."
		return listing, nil
	}
	as, err := p.regionalItems(project, "interconnectAttachments")
	if err != nil {
		return listing, err
	}
	for _, a := range as {
		listing.Items = append(listing.Items, attachmentRow(a))
	}
	listing.Total = len(listing.Items)
	return listing, nil
}

func (computeAttachmentsProvider) CreateOnPage() bool   { return true }
func (computeAttachmentsProvider) CreateTitle() string  { return "Add VLAN attachments" }
func (computeAttachmentsProvider) CreateSubmit() string { return "Create" }

func (computeAttachmentsProvider) CreateForm() (string, []console.Field) {
	return "Add VLAN attachment", attachmentFields(nil, nil, nil, nil, nil)
}

func (p computeAttachmentsProvider) CreateFormFor(ctx context.Context, project string) []console.Field {
	ics := []string{}
	if l, err := p.list(project, "global/interconnects"); err == nil {
		for _, x := range l {
			ics = append(ics, vpcStr(x, "name"))
		}
	}
	return attachmentFields(p.regionalNames(project, "routers"), ics, p.ipsecRanges(project), p.networkNames(ctx, project), p.encryptedRouters(project))
}

// ipsecRanges are the project's IPSEC_INTERCONNECT addresses, as
// REGION/NAME (#2450).
func (c computeScreen) ipsecRanges(project string) []string {
	items, err := c.regionalItems(project, "addresses")
	if err != nil {
		return nil
	}
	out := []string{}
	for _, a := range items {
		if vpcStr(a, "purpose") == "IPSEC_INTERCONNECT" {
			out = append(out, resRegion(a)+"/"+vpcStr(a, "name"))
		}
	}
	return out
}

// attachmentFields are Add VLAN attachments': Partner Interconnect or
// Dedicated Interconnect, the attachment's name, its Cloud Router (whose
// region is the attachment's), the edge availability domain (Partner) or
// the connection, VLAN ID and MTU (Dedicated), and (#2450) the encryption:
// IPsec, for HA VPN over Cloud Interconnect, on an encrypted Cloud Router,
// with its IPsec internal IP address range.
// Google's Create VLAN attachments (how-to/partner/creating-vlan-attachments, ha-vpn-interconnect-internal-ips and ha-vpn-interconnect-deploy-process, read 2026-12-03; deploy-ha-vpn-interconnect still redirects in a loop) names the
// section "Encrypt interconnect", its choice "Set up HA VPN over
// Interconnect", and the gateway's addressing "VPN Gateway IP addresses"
// with "Internal regional IP addresses"; those labels are Google's here
// (#2459). Encrypt interconnect comes first, as Google's section does, and
// its Set up HA VPN over Interconnect is Google's encrypted wizard
// (#2465, consolehavpnwizard2465.go): VPC Network, Encrypted interconnect
// router, VLAN attachment 1 and 2, and VPN Gateway IP addresses with Add
// new IP address range, going on to Configure HA VPN. The "None" and
// external-address options' labels are UNVERIFIED (re-read 2026-12-03).
// ranges are the IPsec Interconnect ranges the wizard offers.
func attachmentFields(routers, interconnects, ranges, networks, encRouters []string) []console.Field {
	sel := func(f console.Field, opts []string) console.Field {
		f.Type, f.Options = "select", opts
		if opts == nil {
			f.Type = "text"
		}
		return f
	}
	plain := map[string]string{"encryption": "NONE"}
	ded := map[string]string{"type": "DEDICATED", "encryption": "NONE"}
	out := []console.Field{
		{Name: "encryption", Label: "Encrypt interconnect", Type: "radio", Default: "NONE", Options: []string{"NONE", "IPSEC"},
			OptionLabels: map[string]string{"NONE": "None", "IPSEC": "Set up HA VPN over Interconnect"},
			Help:         "Set up HA VPN over Interconnect adds two IPsec-encrypted VLAN attachments on an encrypted interconnect router, then goes on to Configure HA VPN. Encryption cannot be added to an attachment later."},
		{Name: "type", Label: "Connection type", Type: "radio", Default: "PARTNER", Options: []string{"PARTNER", "DEDICATED"},
			OptionLabels: map[string]string{"PARTNER": "Partner Interconnect", "DEDICATED": "Dedicated Interconnect"}},
		{Name: "name", Label: "VLAN attachment name", Type: "text", Required: true, Pattern: computeNamePattern, Help: computeNameHelp, VisibleWhen: plain},
		{Name: "description", Label: "Description", Type: "text", VisibleWhen: plain},
		sel(console.Field{Name: "router", Label: "Cloud Router", Required: true, VisibleWhen: plain, Help: "As REGION/NAME; for Partner Interconnect its Google ASN must be 16550."}, routers),
		{Name: "edgeAvailabilityDomain", Label: "Redundancy", Type: "radio", Default: "AVAILABILITY_DOMAIN_1",
			Options: []string{"AVAILABILITY_DOMAIN_1", "AVAILABILITY_DOMAIN_2", "AVAILABILITY_DOMAIN_ANY"}, VisibleWhen: map[string]string{"type": "PARTNER", "encryption": "NONE"},
			OptionLabels: map[string]string{"AVAILABILITY_DOMAIN_1": "Edge availability domain 1", "AVAILABILITY_DOMAIN_2": "Edge availability domain 2",
				"AVAILABILITY_DOMAIN_ANY": "Any"}},
		sel(console.Field{Name: "interconnect", Label: "Interconnect connection", Required: true, VisibleWhen: ded}, interconnects),
		{Name: "vlanTag8021q", Label: "VLAN ID", Type: "text", Pattern: `^[0-9]*$`, VisibleWhen: ded, Help: "2 to 4093; blank picks a free one."},
	}
	out = append(out, encryptedWizardFields(networks, encRouters, interconnects, ranges)...)
	return append(out, console.Field{Name: "mtu", Label: "Maximum transmission unit (MTU)", Type: "select", Default: "1440", Options: []string{"1440", "1460", "1500", "8896"},
		Help: "An encrypted (IPsec) attachment's is 1440."})
}

func (p computeAttachmentsProvider) Create(ctx context.Context, project string, values map[string]string) (string, error) {
	if values["encryption"] == "IPSEC" && values["router"] == "" {
		return p.createEncryptedPair(project, values)
	}
	name := strings.TrimSpace(values["name"])
	region, router, err := splitRegional(values["router"], "Cloud Router")
	if err != nil {
		return "", err
	}
	mtu, _ := strconv.Atoi(vpcOr(values["mtu"], "1440"))
	b := map[string]any{"name": name, "router": "regions/" + region + "/routers/" + router, "type": vpcOr(values["type"], "PARTNER"), "mtu": float64(mtu)}
	if d := strings.TrimSpace(values["description"]); d != "" {
		b["description"] = d
	}
	if values["encryption"] == "IPSEC" {
		b["encryption"] = "IPSEC"
		if v := strings.TrimSpace(values["ipsecInternalAddresses"]); v != "" {
			ar, an, err := splitRegional(v, "IPsec internal IP address range")
			if err != nil {
				return "", err
			}
			if ar != region {
				return "", fmt.Errorf("IPsec internal IP address range: %s is in %s, the attachment in %s", an, ar, region)
			}
			b["ipsecInternalAddresses"] = []any{"projects/" + project + "/regions/" + ar + "/addresses/" + an}
		}
	}
	if b["type"] == "PARTNER" {
		b["edgeAvailabilityDomain"] = vpcOr(values["edgeAvailabilityDomain"], "AVAILABILITY_DOMAIN_1")
	} else {
		b["interconnect"] = "global/interconnects/" + strings.TrimSpace(values["interconnect"])
		if v := strings.TrimSpace(values["vlanTag8021q"]); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil {
				return "", fmt.Errorf("VLAN ID: %q is not a number", v)
			}
			b["vlanTag8021q"] = float64(n)
		}
	}
	if _, err := p.call("POST", project, "regions/"+region+"/interconnectAttachments", nil, b); err != nil {
		return "", err
	}
	return name, nil
}

func (p computeAttachmentsProvider) attachment(project string, path []string) (map[string]any, error) {
	if err := regionalPath(path, "VLAN attachment"); err != nil {
		return nil, err
	}
	return p.call("GET", project, "regions/"+path[0]+"/interconnectAttachments/"+path[1], nil, nil)
}

func (p computeAttachmentsProvider) Detail(ctx context.Context, project string, path []string) (console.Detail, error) {
	if p.api() == nil {
		return console.Detail{Unavailable: computeNotStarted}, nil
	}
	a, err := p.attachment(project, path)
	if err != nil {
		return console.Detail{Unavailable: err.Error()}, nil
	}
	row := attachmentRow(a)
	props := []console.Property{{Label: "Name", Value: path[1]}, {Label: "Description", Value: vpcDash(vpcStr(a, "description"))}}
	for _, c := range attachmentColumns() {
		props = append(props, console.Property{Label: c, Value: row.Fields[c]})
	}
	props = append(props,
		console.Property{Label: "Edge availability domain", Value: stateText(vpcStr(a, "edgeAvailabilityDomain"))},
		console.Property{Label: "Bandwidth", Value: vpcDash(strings.TrimPrefix(vpcStr(a, "bandwidth"), "BPS_"))},
		console.Property{Label: "Cloud Router BGP IP", Value: vpcDash(vpcStr(a, "cloudRouterIpAddress"))},
		console.Property{Label: "BGP peer IP", Value: vpcDash(vpcStr(a, "customerRouterIpAddress"))},
		console.Property{Label: "Peer ASN", Value: vpcDash(vpcStr(a, "partnerAsn"))},
		console.Property{Label: "MTU", Value: vpcDash(vpcStr(a, "mtu"))},
		console.Property{Label: "Encryption", Value: map[bool]string{true: "IPsec", false: "None"}[vpcStr(a, "encryption") == "IPSEC"]},
		console.Property{Label: "IPsec internal IP address ranges", Value: vpcDash(strings.Join(lastAll(vpcStrs(a, "ipsecInternalAddresses")), ", "))},
		console.Property{Label: "Operational status", Value: stateText(strings.TrimPrefix(vpcStr(a, "operationalStatus"), "OS_"))},
		console.Property{Label: "Enabled", Value: vpcOnOff(a["adminEnabled"] == true)})
	return console.Detail{Title: path[1], Heading: "VLAN attachment details",
		Sections: []console.Section{{ID: "details", Label: "Details", Kind: console.KindProperties, Groups: []console.PropertyGroup{{Properties: props}}}}}, nil
}

func (p computeAttachmentsProvider) DetailActions(ctx context.Context, project string, path []string) []console.Action {
	if p.api() == nil {
		return nil
	}
	a, err := p.attachment(project, path)
	if err != nil {
		return nil
	}
	d := attachmentDelete(path)
	d.Leaves = true
	if vpcStr(a, "type") == "PARTNER" && a["adminEnabled"] != true {
		return []console.Action{{ID: "activate", Label: "Activate", Confirm: "Activate VLAN attachment " + path[1] + "? Traffic can then pass once the BGP session is up."}, d}
	}
	var acts []console.Action
	// An encrypted attachment no HA VPN gateway uses yet goes on to
	// Configure HA VPN (#2465), as Google's wizard does.
	if vpcStr(a, "encryption") == "IPSEC" && vpcStr(a, "router") != "" {
		if s := p.haVPNSetup(project, a); !s.onGateway {
			acts = append(acts, configureHaVpnAction(a, s))
		}
	}
	if vpcStr(a, "type") == "DEDICATED" && vpcStr(a, "router") != "" {
		acts = append(acts, attachmentBGPAction(a))
	}
	return append(acts, d)
}

// attachmentBGPAction is a Dedicated attachment's Configure BGP session
// (#2450): an interface on its Cloud Router linking the attachment, and a
// BGP peer on it to the attachment's customer router address.
func attachmentBGPAction(a map[string]any) console.Action {
	peerIP, _, _ := strings.Cut(vpcStr(a, "customerRouterIpAddress"), "/")
	return console.Action{ID: "configureBgp", Label: "Configure BGP session", Title: "Configure BGP session", Submit: "Save and continue",
		Fields: []console.Field{
			{Name: "peerName", Label: "Name", Type: "text", Required: true, Pattern: computeNamePattern, Default: "bgp-" + vpcStr(a, "name")},
			{Name: "peerAsn", Label: "Peer ASN", Type: "text", Required: true, Pattern: `^[0-9]+$`},
			{Name: "peerIpAddress", Label: "BGP peer IPv4 address", Type: "text", Default: peerIP,
				Help: "The on-premises router's address on the attachment (its customer router address)."},
			{Name: "priority", Label: "Advertised route priority (MED)", Type: "text", Default: "100", Pattern: `^[0-9]+$`},
		}}
}

func (p computeAttachmentsProvider) configureBGP(project string, path []string, values map[string]string) error {
	a, err := p.attachment(project, path)
	if err != nil {
		return err
	}
	router := vpcLast(vpcStr(a, "router"))
	if router == "" {
		return errors.New("the VLAN attachment has no Cloud Router")
	}
	r, err := p.call("GET", project, "regions/"+path[0]+"/routers/"+router, nil, nil)
	if err != nil {
		return err
	}
	asn, err := strconv.ParseUint(strings.TrimSpace(values["peerAsn"]), 10, 32)
	if err != nil {
		return errors.New("Peer ASN: enter a number")
	}
	ifName := "if-" + path[1]
	in := map[string]any{"name": ifName, "linkedInterconnectAttachment": "projects/" + project + "/regions/" + path[0] + "/interconnectAttachments/" + path[1]}
	peer := map[string]any{"name": strings.TrimSpace(values["peerName"]), "interfaceName": ifName, "peerAsn": float64(asn)}
	if ip := strings.TrimSpace(values["peerIpAddress"]); ip != "" {
		if net.ParseIP(ip) == nil {
			return fmt.Errorf("BGP peer IPv4 address: %q is not an address", ip)
		}
		peer["peerIpAddress"] = ip
	}
	if pr, err := strconv.Atoi(vpcOr(strings.TrimSpace(values["priority"]), "100")); err == nil {
		peer["advertisedRoutePriority"] = float64(pr)
	}
	ifs, peers := []any{}, []any{}
	for _, i := range vmMaps(r, "interfaces") {
		ifs = append(ifs, i)
	}
	for _, x := range vmMaps(r, "bgpPeers") {
		peers = append(peers, x)
	}
	_, err = p.call("PATCH", project, "regions/"+path[0]+"/routers/"+router, nil,
		map[string]any{"interfaces": append(ifs, in), "bgpPeers": append(peers, peer)})
	return err
}

func (p computeAttachmentsProvider) ActAt(ctx context.Context, project string, path []string, action string, values map[string]string) error {
	if len(path) != 2 {
		return fmt.Errorf("%s is not available here", action)
	}
	switch action {
	case "delete":
		_, err := p.call("DELETE", project, "regions/"+path[0]+"/interconnectAttachments/"+path[1], nil, nil)
		return err
	case "activate":
		_, err := p.call("PATCH", project, "regions/"+path[0]+"/interconnectAttachments/"+path[1], nil, map[string]any{"adminEnabled": true})
		return err
	case "configureBgp":
		return p.configureBGP(project, path, values)
	case "configureHaVpn":
		return p.configureHaVpn(project, path, values)
	}
	return fmt.Errorf("%s is not available here", action)
}

// vpcSlice is a JSON list's objects.
func vpcSlice(v any) []map[string]any {
	var out []map[string]any
	l, _ := v.([]any)
	for _, e := range l {
		if m, ok := e.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}
