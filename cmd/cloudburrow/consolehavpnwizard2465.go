package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/console"
)

// HA VPN over Cloud Interconnect as Google's console makes it (#2465).
//
// Google's encrypted Create VLAN attachments (how-to/partner/
// creating-vlan-attachments, ha-vpn-interconnect-internal-ips and
// ha-vpn-interconnect-deploy-process, read 2026-12-03;
// deploy-ha-vpn-interconnect still redirects in a loop) is one wizard for
// both attachments: Encrypt interconnect (Set up HA VPN over
// Interconnect), VPC Network, the Encrypted interconnect router (one
// picked, or Create new router, ASN 16550 for Partner), VLAN attachment 1
// and VLAN attachment 2, and VPN Gateway IP addresses, whose Internal
// regional IP addresses take a range picked or made there with Add new IP
// address range (Name, IP range). BGP and the gateways are not steps of
// it: they come after, in Configure HA VPN, where Google creates the HA
// VPN gateway on the attachments, then its tunnels (Associated peer VPN
// gateway interface, IKE version, IKE pre-shared key) and their BGP
// sessions. Here Add VLAN attachments' encrypted choice is that wizard,
// and it goes on to the first attachment's Configure HA VPN page. The
// separate pages it replaces keep working: Create a router's encryption
// option, Reserve internal static IP address's IPsec Interconnect purpose,
// Create VPN gateway's VLAN attachments, a tunnel's and a Dedicated
// attachment's Configure BGP session.
//
// UNVERIFIED (re-read 2026-12-03): the external-address option's label, the
// labels of the peer VPN gateway and Cloud Router choices inside Configure
// HA VPN, Generate keys (not offered: a key is typed), Capacity and the
// BGP IP fields of each attachment (Google picks them here), and the
// Dedicated variant's steps (the connection and VLAN ID of each
// attachment, and its attachments' BGP sessions in Configure HA VPN).

// haVPNWizardNew is the choice that makes a router, a range or a peer VPN
// gateway inside the wizard instead of picking one.
const haVPNWizardNew = "_new"

// encryptedWizardFields are the encrypted Add VLAN attachments wizard's,
// shown while Encrypt interconnect is Set up HA VPN over Interconnect.
func encryptedWizardFields(networks, encRouters, interconnects, ranges []string) []console.Field {
	ipsec := func(extra ...string) map[string]string {
		m := map[string]string{"encryption": "IPSEC"}
		for i := 0; i+1 < len(extra); i += 2 {
			m[extra[i]] = extra[i+1]
		}
		return m
	}
	selOr := func(f console.Field, opts []string) console.Field {
		f.Type, f.Options = "select", opts
		if opts == nil {
			f.Type = "text"
		}
		return f
	}
	routerOpts := append(append([]string{}, encRouters...), haVPNWizardNew)
	if encRouters == nil {
		routerOpts = nil
	}
	rangeOpts := append(append([]string{}, ranges...), haVPNWizardNew)
	out := []console.Field{
		selOr(console.Field{Name: "network", Label: "VPC Network", Required: true, Default: "default", VisibleWhen: ipsec()}, networks),
		selOr(console.Field{Name: "encryptedRouter", Label: "Encrypted interconnect router", Required: true, VisibleWhen: ipsec(),
			OptionLabels: map[string]string{haVPNWizardNew: "Create new router"},
			Help:         "An encrypted Cloud Router of the network, as REGION/NAME: it carries only the encrypted attachments' BGP sessions and advertises only the HA VPN gateways' addresses."}, routerOpts),
		{Name: "newRouterName", Label: "Name", Type: "text", Required: true, Pattern: computeNamePattern, Help: computeNameHelp,
			VisibleWhen: ipsec("encryptedRouter", haVPNWizardNew), Subsection: "Create new router"},
		func() console.Field {
			f := computeRegionField("newRouterRegion")
			f.VisibleWhen, f.Subsection = ipsec("encryptedRouter", haVPNWizardNew), "Create new router"
			return f
		}(),
		{Name: "newRouterAsn", Label: "Google ASN", Type: "text", Required: true, Default: "16550", Pattern: `^[0-9]+$`,
			VisibleWhen: ipsec("encryptedRouter", haVPNWizardNew), Subsection: "Create new router",
			Help: "16550 for Partner Interconnect; a private ASN (64512-65534 or 4200000000-4294967294) for Dedicated Interconnect."},
	}
	for i := 1; i <= 2; i++ {
		n := strconv.Itoa(i)
		sub := "VLAN attachment " + n
		f := []console.Field{
			{Name: "attachment" + n + "Name", Label: "Name", Type: "text", Required: i == 1, Pattern: computeNamePattern, VisibleWhen: ipsec(), Subsection: sub,
				Help: map[bool]string{true: computeNameHelp, false: computeNameHelp + " Blank adds VLAN attachment 1 alone."}[i == 1]},
			{Name: "attachment" + n + "Description", Label: "Description", Type: "text", VisibleWhen: ipsec(), Subsection: sub},
			selOr(console.Field{Name: "attachment" + n + "Interconnect", Label: "Interconnect connection", Required: i == 1, VisibleWhen: ipsec("type", "DEDICATED"), Subsection: sub}, interconnects),
			{Name: "attachment" + n + "Vlan", Label: "VLAN ID", Type: "text", Pattern: `^[0-9]*$`, VisibleWhen: ipsec("type", "DEDICATED"), Subsection: sub,
				Help: "2 to 4093; blank picks a free one."},
		}
		if i == 1 {
			f[0].SubsectionNote = "In edge availability domain 1 for Partner Interconnect; VLAN attachment 2 in domain 2, for redundancy."
		}
		out = append(out, f...)
	}
	out = append(out, console.Field{Name: "gatewayAddresses", Label: "VPN Gateway IP addresses", Type: "radio", Default: "INTERNAL", Options: []string{"INTERNAL", "EXTERNAL"},
		OptionLabels: map[string]string{"INTERNAL": "Internal regional IP addresses", "EXTERNAL": "Regional external IP addresses"}, VisibleWhen: ipsec(),
		Help: "The addresses of the HA VPN gateway's interfaces on the attachments: an IPsec Interconnect range of the network for each attachment (prefix length 26 to 29), or regional external addresses Google Cloud selects."})
	for i := 1; i <= 2; i++ {
		n := strconv.Itoa(i)
		sub := "VLAN attachment " + n + "'s IP address range"
		out = append(out,
			console.Field{Name: "attachment" + n + "Range", Label: "IP address range", Type: "select", Required: i == 1, Options: rangeOpts, Default: map[bool]string{true: haVPNWizardNew, false: ""}[len(ranges) == 0],
				OptionLabels: map[string]string{haVPNWizardNew: "Add new IP address range"}, VisibleWhen: ipsec("gatewayAddresses", "INTERNAL"), Subsection: sub,
				Help: "A reserved IPsec Interconnect range of the attachment's region, as REGION/NAME, or a new one."},
			console.Field{Name: "attachment" + n + "RangeName", Label: "Name", Type: "text", Required: true, Pattern: computeNamePattern,
				VisibleWhen: ipsec("gatewayAddresses", "INTERNAL", "attachment"+n+"Range", haVPNWizardNew), Subsection: sub},
			console.Field{Name: "attachment" + n + "RangeCidr", Label: "IP range", Type: "text", Required: true, Pattern: `^[0-9.]+/(26|27|28|29)$`,
				VisibleWhen: ipsec("gatewayAddresses", "INTERNAL", "attachment"+n+"Range", haVPNWizardNew), Subsection: sub,
				Help: "An RFC 1918 range of prefix length 26 to 29, in no subnet or other range of the network; for example, 192.168.1.0/29."})
	}
	return out
}

// encryptedRouters are the project's encrypted Cloud Routers, as
// REGION/NAME.
func (c computeScreen) encryptedRouters(project string) []string {
	items, err := c.regionalItems(project, "routers")
	if err != nil {
		return nil
	}
	out := []string{}
	for _, r := range items {
		if r["encryptedInterconnectRouter"] == true {
			out = append(out, resRegion(r)+"/"+vpcStr(r, "name"))
		}
	}
	return out
}

// createEncryptedPair is the encrypted wizard's Create: the router when
// it is a new one, each new range, then VLAN attachment 1 and 2 on the
// router, each with its range. It answers attachment 1's name.
func (p computeAttachmentsProvider) createEncryptedPair(project string, values map[string]string) (string, error) {
	network := strings.TrimSpace(vpcOr(values["network"], "default"))
	typ := vpcOr(values["type"], "PARTNER")
	// Each new range is checked before anything is made.
	for _, n := range []string{"1", "2"} {
		if vpcOr(values["gatewayAddresses"], "INTERNAL") == "INTERNAL" && values["attachment"+n+"Range"] == haVPNWizardNew &&
			(n == "1" || strings.TrimSpace(values["attachment2Name"]) != "") {
			if _, _, err := wizardRangeCIDR(n, values); err != nil {
				return "", err
			}
		}
	}
	var region, router string
	if values["encryptedRouter"] == haVPNWizardNew {
		region, router = vpcOr(values["newRouterRegion"], "us-central1"), strings.TrimSpace(values["newRouterName"])
		asn, err := strconv.ParseUint(strings.TrimSpace(values["newRouterAsn"]), 10, 32)
		if err != nil {
			return "", errors.New("Google ASN: enter 16550 for Partner Interconnect, or a private ASN")
		}
		if typ == "PARTNER" && asn != 16550 {
			return "", errors.New("Google ASN: a Partner Interconnect attachment's Cloud Router must have ASN 16550")
		}
		if _, err := p.call("POST", project, "regions/"+region+"/routers", nil, map[string]any{"name": router, "network": "global/networks/" + network,
			"bgp": map[string]any{"asn": float64(asn)}, "encryptedInterconnectRouter": true}); err != nil {
			return "", err
		}
	} else {
		var err error
		if region, router, err = splitRegional(values["encryptedRouter"], "Encrypted interconnect router"); err != nil {
			return "", err
		}
	}
	mtu, _ := strconv.Atoi(vpcOr(values["mtu"], "1440"))
	first := ""
	for i := 1; i <= 2; i++ {
		n := strconv.Itoa(i)
		name := strings.TrimSpace(values["attachment"+n+"Name"])
		if name == "" {
			if i == 1 {
				return "", errors.New("VLAN attachment 1: enter its name")
			}
			break
		}
		b := map[string]any{"name": name, "router": "regions/" + region + "/routers/" + router, "type": typ, "mtu": float64(mtu), "encryption": "IPSEC"}
		if d := strings.TrimSpace(values["attachment"+n+"Description"]); d != "" {
			b["description"] = d
		}
		if typ == "PARTNER" {
			b["edgeAvailabilityDomain"] = "AVAILABILITY_DOMAIN_" + n
		} else {
			ic := strings.TrimSpace(values["attachment"+n+"Interconnect"])
			if ic == "" {
				return "", fmt.Errorf("VLAN attachment %s: choose its Interconnect connection", n)
			}
			b["interconnect"] = "global/interconnects/" + ic
			if v := strings.TrimSpace(values["attachment"+n+"Vlan"]); v != "" {
				tag, err := strconv.Atoi(v)
				if err != nil {
					return "", fmt.Errorf("VLAN attachment %s's VLAN ID: %q is not a number", n, v)
				}
				b["vlanTag8021q"] = float64(tag)
			}
		}
		if vpcOr(values["gatewayAddresses"], "INTERNAL") == "INTERNAL" {
			rng, err := p.wizardRange(project, region, network, n, values)
			if err != nil {
				return "", err
			}
			b["ipsecInternalAddresses"] = []any{"projects/" + project + "/regions/" + region + "/addresses/" + rng}
		}
		if _, err := p.call("POST", project, "regions/"+region+"/interconnectAttachments", nil, b); err != nil {
			return "", fmt.Errorf("VLAN attachment %s: %w", n, err)
		}
		if i == 1 {
			first = name
		}
	}
	return first, nil
}

// wizardRange is attachment n's IPsec range: the one picked, or the one
// Add new IP address range reserves.
func (p computeAttachmentsProvider) wizardRange(project, region, network, n string, values map[string]string) (string, error) {
	what := "VLAN attachment " + n + "'s IP address range"
	if values["attachment"+n+"Range"] != haVPNWizardNew {
		ar, an, err := splitRegional(values["attachment"+n+"Range"], what)
		if err != nil {
			return "", err
		}
		if ar != region {
			return "", fmt.Errorf("%s: %s is in %s, the attachment in %s", what, an, ar, region)
		}
		return an, nil
	}
	name := strings.TrimSpace(values["attachment"+n+"RangeName"])
	ip, pl, err := wizardRangeCIDR(n, values)
	if err != nil {
		return "", err
	}
	if _, err := p.call("POST", project, "regions/"+region+"/addresses", nil, map[string]any{"name": name, "addressType": "INTERNAL",
		"purpose": "IPSEC_INTERCONNECT", "address": ip.String(), "prefixLength": float64(pl), "network": "global/networks/" + network}); err != nil {
		return "", fmt.Errorf("%s: %w", what, err)
	}
	return name, nil
}

// wizardRangeCIDR is Add new IP address range's IP range for attachment
// n: an IPv4 range of prefix length 26 to 29, given by its first address.
func wizardRangeCIDR(n string, values map[string]string) (net.IP, int, error) {
	what := "VLAN attachment " + n + "'s IP address range"
	ip, ipn, err := net.ParseCIDR(strings.TrimSpace(values["attachment"+n+"RangeCidr"]))
	if err != nil || ip.To4() == nil {
		return nil, 0, fmt.Errorf("%s: %q is not an IPv4 range", what, values["attachment"+n+"RangeCidr"])
	}
	pl, _ := ipn.Mask.Size()
	if pl < 26 || pl > 29 {
		return nil, 0, fmt.Errorf("%s: the prefix length is from 26 to 29, not %d", what, pl)
	}
	if !ip.Equal(ipn.IP) {
		return nil, 0, fmt.Errorf("%s: %s is not the range's first address (%s)", what, ip, ipn.IP)
	}
	return ip, pl, nil
}

// CreateNext goes on from the encrypted wizard to its first attachment's
// Configure HA VPN, as Google's flow does; a plain attachment returns to
// the list.
func (computeAttachmentsProvider) CreateNext(values map[string]string, name string) ([]string, string) {
	if values["encryption"] != "IPSEC" || name == "" {
		return nil, ""
	}
	region := vpcOr(values["newRouterRegion"], "us-central1")
	if values["encryptedRouter"] != haVPNWizardNew {
		region, _, _ = strings.Cut(values["encryptedRouter"], "/")
	}
	return []string{region, name}, "configureHaVpn"
}

// haVPNSetup is what Configure HA VPN needs of an encrypted attachment:
// its region, network and router, the other encrypted attachments of
// that router no gateway uses yet, the region's other routers of the
// network, and the peer VPN gateways.
type haVPNSetup struct {
	region, network, router string
	others, routers, peers  []string
	onGateway               bool
}

func (p computeAttachmentsProvider) haVPNSetup(project string, a map[string]any) haVPNSetup {
	s := haVPNSetup{region: vpcLast(vpcStr(a, "region")), router: vpcLast(vpcStr(a, "router"))}
	used := map[string]bool{}
	if gws, err := p.regionalItems(project, "vpnGateways"); err == nil {
		for _, g := range gws {
			for _, in := range vmMaps(g, "vpnInterfaces") {
				used[resRegion(g)+"/"+vpcLast(vpcStr(in, "interconnectAttachment"))] = true
			}
		}
	}
	s.onGateway = used[s.region+"/"+vpcStr(a, "name")]
	if rs, err := p.regionalItems(project, "routers"); err == nil {
		for _, r := range rs {
			if resRegion(r) == s.region && vpcStr(r, "name") == s.router {
				s.network = vpcLast(vpcStr(r, "network"))
			}
		}
		for _, r := range rs {
			if resRegion(r) == s.region && r["encryptedInterconnectRouter"] != true && vpcLast(vpcStr(r, "network")) == s.network {
				s.routers = append(s.routers, s.region+"/"+vpcStr(r, "name"))
			}
		}
	}
	if as, err := p.regionalItems(project, "interconnectAttachments"); err == nil {
		for _, o := range as {
			k := resRegion(o) + "/" + vpcStr(o, "name")
			if resRegion(o) == s.region && vpcStr(o, "name") != vpcStr(a, "name") && vpcStr(o, "encryption") == "IPSEC" &&
				vpcLast(vpcStr(o, "router")) == s.router && !used[k] {
				s.others = append(s.others, k)
			}
		}
	}
	if l, err := p.list(project, "global/externalVpnGateways"); err == nil {
		for _, e := range l {
			s.peers = append(s.peers, vpcStr(e, "name"))
		}
	}
	return s
}

// configureHaVpnAction is an encrypted attachment's Configure HA VPN, a
// page of its own: the HA VPN gateway on this attachment (interface 0) and
// another (interface 1), its peer VPN gateway, the Cloud Router of its
// tunnels, a tunnel from each interface, and their BGP sessions; for a
// Dedicated pair, the attachments' own BGP sessions too.
func configureHaVpnAction(a map[string]any, s haVPNSetup) console.Action {
	name := vpcStr(a, "name")
	newPeer := map[string]string{"peerGateway": haVPNWizardNew}
	newRouter := map[string]string{"tunnelRouter": haVPNWizardNew}
	other := ""
	if len(s.others) > 0 {
		other = s.others[0]
	}
	fields := []console.Field{
		{Name: "attachment0", Type: "hidden", Default: s.region + "/" + name},
		{Name: "gatewayName", Label: "VPN gateway name", Type: "text", Required: true, Pattern: computeNamePattern, Help: computeNameHelp, Subsection: "Cloud HA VPN gateway",
			SubsectionNote: "Interface 0 on VLAN attachment " + name + ", interface 1 on the attachment chosen here; each takes its address from its attachment's IP address range."},
		{Name: "attachment1", Label: "VLAN attachment for interface 1", Type: "select", Required: true, Options: s.others, Default: other, Subsection: "Cloud HA VPN gateway",
			Help: "Another encrypted VLAN attachment of the same encrypted interconnect router."},
		{Name: "peerGateway", Label: "Peer VPN gateway", Type: "select", Required: true, Options: append(append([]string{}, s.peers...), haVPNWizardNew),
			Default: map[bool]string{true: haVPNWizardNew, false: ""}[len(s.peers) == 0], OptionLabels: map[string]string{haVPNWizardNew: "Create new peer VPN gateway"},
			Subsection: "Peer VPN gateway", SubsectionNote: "The on-premises VPN device's addresses, reached over the VLAN attachments."},
		{Name: "peerName", Label: "Name", Type: "text", Required: true, Pattern: computeNamePattern, VisibleWhen: newPeer, Subsection: "Peer VPN gateway"},
		{Name: "peerIp0", Label: "Interface 0 IP address", Type: "text", Required: true, VisibleWhen: newPeer, Subsection: "Peer VPN gateway"},
		{Name: "peerIp1", Label: "Interface 1 IP address", Type: "text", VisibleWhen: newPeer, Subsection: "Peer VPN gateway",
			Help: "Blank: a peer VPN gateway of one interface, which both tunnels reach."},
		{Name: "tunnelRouter", Label: "Cloud Router", Type: "select", Required: true, Options: append(append([]string{}, s.routers...), haVPNWizardNew),
			Default: map[bool]string{true: haVPNWizardNew, false: ""}[len(s.routers) == 0], OptionLabels: map[string]string{haVPNWizardNew: "Create new router"},
			Subsection: "Cloud Router", SubsectionNote: "The tunnels' router: one of the network in " + s.region + " that is not the encrypted interconnect router."},
		{Name: "newTunnelRouterName", Label: "Name", Type: "text", Required: true, Pattern: computeNamePattern, VisibleWhen: newRouter, Subsection: "Cloud Router"},
		{Name: "newTunnelRouterAsn", Label: "Google ASN", Type: "text", Required: true, Pattern: `^[0-9]+$`, VisibleWhen: newRouter, Subsection: "Cloud Router",
			Help: "A private ASN (64512-65534 or 4200000000-4294967294), other than the encrypted interconnect router's."},
	}
	for i := 0; i < 2; i++ {
		n := strconv.Itoa(i)
		sub := "VPN tunnel " + strconv.Itoa(i+1) + " (interface " + n + ")"
		fields = append(fields,
			console.Field{Name: "tunnel" + n + "Name", Label: "Name", Type: "text", Required: true, Pattern: computeNamePattern, Subsection: sub},
			console.Field{Name: "tunnel" + n + "PeerInterface", Label: "Associated peer VPN gateway interface", Type: "select", Default: n, Options: []string{"0", "1"}, Subsection: sub},
			console.Field{Name: "tunnel" + n + "IkeVersion", Label: "IKE version", Type: "select", Default: "2", Options: []string{"2", "1"},
				OptionLabels: map[string]string{"2": "IKEv2", "1": "IKEv1"}, Subsection: sub},
			console.Field{Name: "tunnel" + n + "Secret", Label: "IKE pre-shared key", Type: "password", Required: true, Subsection: sub,
				Help: "The same key on the peer VPN gateway. It is never shown again."})
	}
	fields = append(fields, console.Field{Name: "bgpPeerAsn", Label: "Peer ASN", Type: "text", Required: true, Pattern: `^[0-9]+$`, Subsection: "BGP sessions",
		SubsectionNote: "A BGP session on each tunnel, between the tunnels' Cloud Router and the peer VPN gateway."})
	for i := 0; i < 2; i++ {
		n := strconv.Itoa(i)
		t := "Tunnel " + strconv.Itoa(i+1) + "'s "
		fields = append(fields,
			console.Field{Name: "tunnel" + n + "BgpIp", Label: t + "Cloud Router BGP IPv4 address", Type: "text", Subsection: "BGP sessions",
				Help: "A link-local address of 169.254.0.0/16; blank allocates a /30 automatically."},
			console.Field{Name: "tunnel" + n + "PeerBgpIp", Label: t + "BGP peer IPv4 address", Type: "text", Subsection: "BGP sessions", Help: "Blank: the /30's other address."})
	}
	if vpcStr(a, "type") == "DEDICATED" {
		fields = append(fields, console.Field{Name: "attachmentPeerAsn", Label: "On-premises router's ASN", Type: "text", Pattern: `^[0-9]*$`,
			Subsection: "VLAN attachments' BGP sessions", SubsectionNote: "The encrypted interconnect router's BGP session on each attachment, to its customer router address; blank leaves them to Configure BGP session on each attachment's page."})
	}
	return console.Action{ID: "configureHaVpn", Label: "Configure HA VPN", Title: "Configure HA VPN", Submit: "Create and continue", Page: true, Fields: fields}
}

// configureHaVpn makes what Configure HA VPN asks for, in Google's
// order: the peer VPN gateway and the tunnels' router when they are new,
// the HA VPN gateway on the two attachments, the tunnels, their BGP
// sessions, and a Dedicated pair's attachment BGP sessions.
func (p computeAttachmentsProvider) configureHaVpn(project string, path []string, values map[string]string) error {
	a, err := p.attachment(project, path)
	if err != nil {
		return err
	}
	s := p.haVPNSetup(project, a)
	if s.onGateway {
		return fmt.Errorf("VLAN attachment %s is already on an HA VPN gateway", path[1])
	}
	peer := strings.TrimSpace(values["peerGateway"])
	if peer == haVPNWizardNew {
		peer = strings.TrimSpace(values["peerName"])
		v := map[string]string{"name": peer, "interfaces": "2", "ip0": values["peerIp0"], "ip1": values["peerIp1"]}
		if strings.TrimSpace(values["peerIp1"]) == "" {
			v["interfaces"] = "1"
		}
		if _, err := (computePeerVPNGatewaysProvider{p.computeScreen}).Create(context.Background(), project, v); err != nil {
			return fmt.Errorf("Peer VPN gateway: %w", err)
		}
	}
	router := strings.TrimSpace(values["tunnelRouter"])
	if router == haVPNWizardNew {
		router = path[0] + "/" + strings.TrimSpace(values["newTunnelRouterName"])
		if _, err := (computeRoutersProvider{p.computeScreen}).Create(context.Background(), project, map[string]string{"name": strings.TrimSpace(values["newTunnelRouterName"]),
			"network": s.network, "region": path[0], "asn": values["newTunnelRouterAsn"]}); err != nil {
			return fmt.Errorf("Cloud Router: %w", err)
		}
	}
	gw := strings.TrimSpace(values["gatewayName"])
	if _, err := (computeVPNGatewaysProvider{p.computeScreen}).Create(context.Background(), project, map[string]string{"vpnType": "HA", "name": gw,
		"network": s.network, "region": path[0], "overInterconnect": "true", "attachment0": path[0] + "/" + path[1], "attachment1": values["attachment1"]}); err != nil {
		return fmt.Errorf("Cloud HA VPN gateway: %w", err)
	}
	tunnels := computeVPNTunnelsProvider{p.computeScreen}
	for i := 0; i < 2; i++ {
		n := strconv.Itoa(i)
		name := strings.TrimSpace(values["tunnel"+n+"Name"])
		if _, err := tunnels.Create(context.Background(), project, map[string]string{"vpnType": "HA", "name": name, "gateway": path[0] + "/" + gw, "interface": n,
			"peerType": "external", "peerExternalGateway": peer, "peerExternalGatewayInterface": vpcOr(values["tunnel"+n+"PeerInterface"], n),
			"router": router, "ikeVersion": values["tunnel"+n+"IkeVersion"], "sharedSecret": values["tunnel"+n+"Secret"]}); err != nil {
			return fmt.Errorf("VPN tunnel %d: %w", i+1, err)
		}
		if err := tunnels.configureBGP(project, []string{path[0], name}, map[string]string{"peerName": "bgp-" + name, "peerAsn": values["bgpPeerAsn"],
			"ipAddress": values["tunnel"+n+"BgpIp"], "peerIpAddress": values["tunnel"+n+"PeerBgpIp"]}); err != nil {
			return fmt.Errorf("VPN tunnel %d's BGP session: %w", i+1, err)
		}
	}
	if asn := strings.TrimSpace(values["attachmentPeerAsn"]); asn != "" && vpcStr(a, "type") == "DEDICATED" {
		_, other, _ := strings.Cut(values["attachment1"], "/")
		for _, att := range []string{path[1], other} {
			o, err := p.attachment(project, []string{path[0], att})
			if err != nil {
				return err
			}
			if p.attachmentHasBGP(project, path[0], o) {
				continue
			}
			peerIP, _, _ := strings.Cut(vpcStr(o, "customerRouterIpAddress"), "/")
			if err := p.configureBGP(project, []string{path[0], att}, map[string]string{"peerName": "bgp-" + att, "peerAsn": asn, "peerIpAddress": peerIP}); err != nil {
				return fmt.Errorf("VLAN attachment %s's BGP session: %w", att, err)
			}
		}
	}
	return nil
}

// attachmentHasBGP is whether the attachment's router already has an
// interface on it.
func (p computeAttachmentsProvider) attachmentHasBGP(project, region string, a map[string]any) bool {
	r, err := p.call("GET", project, "regions/"+region+"/routers/"+vpcLast(vpcStr(a, "router")), nil, nil)
	if err != nil {
		return false
	}
	for _, in := range vmMaps(r, "interfaces") {
		if vpcLast(vpcStr(in, "linkedInterconnectAttachment")) == vpcStr(a, "name") {
			return true
		}
	}
	return false
}
