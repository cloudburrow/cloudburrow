package main

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/console"
)

// On-premises sites (#2383, round 2, onprem.go) in the console: CloudBurrow's
// own page under Management tools, as Mail and Compute are, since Google has
// none: an on-premises network is the customer's. It lists the sites with
// their tunnels' state, creates one (its interfaces, range, ASN and tunnels;
// hosts by name and address), shows one's tunnels, BGP sessions, routes and
// hosts, and deletes it. A host's command is the CLI's and admin API's
// only: the console starts no process of the user's choosing.

type onPremSitesProvider struct{ computeScreen }

func (onPremSitesProvider) ID() string    { return "onprem-sites" }
func (onPremSitesProvider) Title() string { return "On-premises sites" }

const onPremNote = "CloudBurrow's own page: each site is a local network behind a VPN router that answers Cloud VPN tunnels " +
	"with IKEv2 and ESP and speaks BGP with Cloud Router over them. An external VPN gateway whose interface is one of a site's " +
	"interfaces reaches its router; nothing leaves this machine. A site can also be cross-connected to Dedicated Interconnect connections, " +
	"which are then provisioned, and end VLAN attachments by their VLAN ID. Sites belong to the instance, not to a project."

func (p onPremSitesProvider) sites() (*onPremSites, error) {
	if p.svc == nil || p.svc.onprem == nil {
		return nil, errors.New(computeNotStarted)
	}
	return p.svc.onprem, nil
}

func onPremTunnelsText(st OnPremSiteStatus) string {
	return onPremLinksText(st.Tunnel)
}

func onPremLinksText(links []OnPremTunnelStatus) string {
	var out []string
	for _, t := range links {
		x := t.Name + ": " + tunnelStatusText(t.Status)
		if t.BGP != "" {
			x += ", BGP " + stateText(t.BGP)
		}
		out = append(out, x)
	}
	return vpcDash(strings.Join(out, "; "))
}

func onPremDelete(name string) console.Action {
	return console.Action{ID: "delete", Label: "Delete", Destructive: true, ConfirmStyle: console.DeleteConfirmClick,
		Confirm: "Delete on-premises site " + name + "? Its router and hosts are removed; tunnels to it go to First handshake."}
}

func (p onPremSitesProvider) List(ctx context.Context, project string) (console.Listing, error) {
	listing := console.Listing{Columns: []string{"Status", "Interfaces", "Network", "Router", "Tunnels", "VLAN attachments"}, Noun: "on-premises sites",
		Note: onPremNote, AlwaysStatus: true}
	m, err := p.sites()
	if err != nil {
		return listing, err
	}
	for _, st := range m.list() {
		listing.Items = append(listing.Items, console.Resource{Name: st.Name, Target: []string{st.Name}, Status: stateText(st.State),
			Actions: []console.Action{onPremDelete(st.Name)},
			Fields: map[string]string{"Status": stateText(st.State), "Interfaces": strings.Join(st.Interfaces, ", "), "Network": st.Network,
				"Router": vpcDash(st.Router), "Tunnels": onPremTunnelsText(st), "VLAN attachments": onPremLinksText(st.Attachment)}})
	}
	listing.Total = len(listing.Items)
	return listing, nil
}

func (onPremSitesProvider) CreateOnPage() bool   { return true }
func (onPremSitesProvider) CreateTitle() string  { return "Create an on-premises site" }
func (onPremSitesProvider) CreateSubmit() string { return "Create" }

func (onPremSitesProvider) CreateForm() (string, []console.Field) {
	return "Create on-premises site", []console.Field{
		{Name: "name", Label: "Name", Type: "text", Required: true, Pattern: `^[a-z]([a-z0-9\-]{0,30}[a-z0-9])?$`,
			Help: "Lowercase letters, numbers and hyphens, starting with a letter; at most 32 characters."},
		{Name: "interfaces", Label: "Public IP addresses", Type: "text",
			Help: "The addresses the site's VPN router claims, comma-separated: a peer VPN gateway's interfaces name them. A site with VLAN attachments only needs none."},
		{Name: "network", Label: "Network range", Type: "text", Required: true, Help: "The site's IPv4 range, as 192.168.50.0/24."},
		{Name: "asn", Label: "Router ASN", Type: "text", Default: "65000"},
		{Name: "advertise", Label: "Advertised ranges", Type: "text", Help: "Comma-separated; the network range when empty."},
		{Name: "tunnels", Label: "Tunnels", Type: "textarea",
			Help: "One per line: name, Cloud VPN interface IP, shared secret, then for BGP the router's inside address with its prefix, " +
				"Cloud Router's BGP IP and ASN; or for a static tunnel, the ranges it routes. " +
				"As: t0 34.1.2.3 s3cret 169.254.10.2/30 169.254.10.1 64514. " +
				"Add interface=IP for a tunnel to another of the router's public IP addresses than the first, and mtu=N for its MTU (1354 for HA VPN over Cloud Interconnect)."},
		{Name: "crossConnects", Label: "Cross-connects", Type: "text",
			Help: "Dedicated Interconnect connections the router is cross-connected to, comma-separated, as projects/PROJECT/global/interconnects/NAME."},
		{Name: "attachments", Label: "VLAN attachments", Type: "textarea",
			Help: "One per line: name, the attachment as projects/PROJECT/regions/REGION/interconnectAttachments/NAME, its VLAN ID, " +
				"its customer router address with prefix and its Cloud Router address, then for BGP the Cloud Router's ASN and, for a Layer 3 partner, the partner ASN. " +
				"As: a0 projects/p/regions/us-central1/interconnectAttachments/a 100 169.254.40.2/29 169.254.40.1 64514"},
		{Name: "hosts", Label: "Hosts", Type: "textarea", Help: "One per line: name and address in the network range."},
	}
}

// onPremSpecFromForm is the site Create's fields describe.
func onPremSpecFromForm(values map[string]string) (OnPremSiteSpec, error) {
	sp := OnPremSiteSpec{Name: strings.TrimSpace(values["name"]), Network: strings.TrimSpace(values["network"]),
		Interfaces: vpcSplitList(values["interfaces"]), Advertise: vpcSplitList(values["advertise"])}
	if a := strings.TrimSpace(values["asn"]); a != "" {
		n, err := strconv.ParseUint(a, 10, 32)
		if err != nil {
			return sp, fmt.Errorf("Router ASN %q is not a number", a)
		}
		sp.ASN = uint32(n)
	}
	for i, l := range strings.Split(values["tunnels"], "\n") {
		var f []string
		var opts []string
		for _, x := range strings.Fields(l) {
			if strings.Contains(x, "=") {
				opts = append(opts, x)
			} else {
				f = append(f, x)
			}
		}
		if len(f) == 0 && len(opts) == 0 {
			continue
		}
		if len(f) < 3 {
			return sp, fmt.Errorf("Tunnels, line %d: a name, the Cloud VPN interface's IP and the shared secret", i+1)
		}
		t := OnPremTunnelSpec{Name: f[0], PeerIP: f[1], SharedSecret: f[2]}
		// interface= and mtu= (#2450): HA VPN over Cloud Interconnect's
		// tunnels are to the site's VPN device addresses, with its MTU.
		for _, o := range opts {
			k, v, _ := strings.Cut(o, "=")
			switch k {
			case "interface":
				t.Interface = v
			case "mtu":
				n, err := strconv.Atoi(v)
				if err != nil {
					return sp, fmt.Errorf("Tunnels, line %d: MTU %q is not a number", i+1, v)
				}
				t.MTU = n
			default:
				return sp, fmt.Errorf("Tunnels, line %d: %q is not interface= or mtu=", i+1, o)
			}
		}
		switch {
		case len(f) == 6 && strings.Contains(f[3], "/") && !strings.Contains(f[4], "/"):
			n, err := strconv.ParseUint(f[5], 10, 32)
			if err != nil {
				return sp, fmt.Errorf("Tunnels, line %d: ASN %q is not a number", i+1, f[5])
			}
			t.InsideIP, t.BGPPeerIP, t.BGPPeerASN = f[3], f[4], uint32(n)
		default:
			t.Routes = f[3:]
		}
		sp.Tunnels = append(sp.Tunnels, t)
	}
	sp.CrossConnects = vpcSplitList(values["crossConnects"])
	for i, l := range strings.Split(values["attachments"], "\n") {
		f := strings.Fields(l)
		if len(f) == 0 {
			continue
		}
		if len(f) < 5 || len(f) > 7 {
			return sp, fmt.Errorf("VLAN attachments, line %d: a name, the attachment, its VLAN ID, the customer router and Cloud Router addresses, then the ASNs", i+1)
		}
		vlan, err := strconv.Atoi(f[2])
		if err != nil {
			return sp, fmt.Errorf("VLAN attachments, line %d: VLAN ID %q is not a number", i+1, f[2])
		}
		a := OnPremAttachmentSpec{Name: f[0], Attachment: f[1], VLAN: vlan, InsideIP: f[3], CloudRouterIP: f[4]}
		for j, dst := range []*uint32{&a.BGPPeerASN, &a.LocalASN} {
			if len(f) > 5+j {
				n, err := strconv.ParseUint(f[5+j], 10, 32)
				if err != nil {
					return sp, fmt.Errorf("VLAN attachments, line %d: ASN %q is not a number", i+1, f[5+j])
				}
				*dst = uint32(n)
			}
		}
		sp.Attachments = append(sp.Attachments, a)
	}
	for i, l := range strings.Split(values["hosts"], "\n") {
		f := strings.Fields(l)
		if len(f) == 0 {
			continue
		}
		if len(f) != 2 {
			return sp, fmt.Errorf("Hosts, line %d: a name and an address", i+1)
		}
		sp.Hosts = append(sp.Hosts, OnPremHostSpec{Name: f[0], IP: f[1]})
	}
	return sp, nil
}

func vpcSplitList(s string) []string {
	var out []string
	for _, x := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == '\n' }) {
		out = append(out, strings.TrimSpace(x))
	}
	return out
}

func (p onPremSitesProvider) Create(ctx context.Context, project string, values map[string]string) (string, error) {
	m, err := p.sites()
	if err != nil {
		return "", err
	}
	sp, err := onPremSpecFromForm(values)
	if err != nil {
		return "", err
	}
	if _, ok := m.get(sp.Name); ok {
		return "", fmt.Errorf("an on-premises site named %s exists", sp.Name)
	}
	if _, err := m.put(sp); err != nil {
		return "", err
	}
	return sp.Name, nil
}

func (p onPremSitesProvider) Detail(ctx context.Context, project string, path []string) (console.Detail, error) {
	m, err := p.sites()
	if err != nil {
		return console.Detail{Unavailable: err.Error()}, nil
	}
	if len(path) != 1 {
		return console.Detail{Unavailable: "no such site"}, nil
	}
	st, ok := m.get(path[0])
	if !ok {
		return console.Detail{Unavailable: "no on-premises site " + path[0]}, nil
	}
	props := []console.Property{{Label: "Name", Value: st.Name}, {Label: "Status", Value: stateText(st.State)},
		{Label: "Public IP addresses", Value: strings.Join(st.Interfaces, ", ")}, {Label: "Network range", Value: st.Network},
		{Label: "Router address", Value: vpcDash(st.Router)}, {Label: "Router ASN", Value: strconv.FormatUint(uint64(st.ASN), 10)},
		{Label: "Advertised ranges", Value: vpcDash(strings.Join(st.Advertise, ", "))},
		{Label: "Cross-connects", Value: vpcDash(strings.Join(st.CrossConnects, ", "))},
		{Label: "Router container", Value: vpcDash(st.Container)}, {Label: "Router address on the cluster network", Value: vpcDash(st.Address)}}
	if st.Error != "" {
		props = append(props, console.Property{Label: "Last error", Value: st.Error})
	}
	tunnels := console.Listing{Columns: []string{"Status", "Cloud VPN interface", "BGP session", "Learned routes", "IKE", "ESP", "Packets in / out"},
		Noun: "tunnels"}
	for _, t := range st.Tunnel {
		peer := ""
		for _, ts := range st.Tunnels {
			if ts.Name == t.Name {
				peer = ts.PeerIP
			}
		}
		tunnels.Items = append(tunnels.Items, console.Resource{Name: t.Name, Status: tunnelStatusText(t.Status),
			Fields: map[string]string{"Status": tunnelStatusText(t.Status), "Cloud VPN interface": vpcDash(peer), "BGP session": vpcDash(stateText(t.BGP)),
				"Learned routes": vpcDash(strings.Join(t.Learned, ", ")), "IKE": vpcDash(t.IKE), "ESP": vpcDash(t.ESP),
				"Packets in / out": strconv.FormatUint(t.InPackets, 10) + " / " + strconv.FormatUint(t.OutPackets, 10)}})
	}
	tunnels.Total = len(tunnels.Items)
	atts := console.Listing{Columns: []string{"Status", "VLAN attachment", "VLAN ID", "BGP session", "Learned routes", "Packets in / out"},
		Noun: "VLAN attachments"}
	for _, t := range st.Attachment {
		var spec OnPremAttachmentSpec
		for _, a := range st.Attachments {
			if a.Name == t.Name {
				spec = a
			}
		}
		status := tunnelStatusText(t.Status)
		if t.Status == "ESTABLISHED" {
			status = "Up"
		}
		atts.Items = append(atts.Items, console.Resource{Name: t.Name, Status: status,
			Fields: map[string]string{"Status": status, "VLAN attachment": vpcDash(spec.Attachment), "VLAN ID": strconv.Itoa(spec.VLAN),
				"BGP session": vpcDash(stateText(t.BGP)), "Learned routes": vpcDash(strings.Join(t.Learned, ", ")),
				"Packets in / out": strconv.FormatUint(t.InPackets, 10) + " / " + strconv.FormatUint(t.OutPackets, 10)}})
	}
	atts.Total = len(atts.Items)
	routes := console.Listing{Columns: []string{"Route"}, Noun: "routes"}
	for _, r := range st.Routes {
		routes.Items = append(routes.Items, console.Resource{Name: r, Fields: map[string]string{"Route": r}})
	}
	routes.Total = len(routes.Items)
	hosts := console.Listing{Columns: []string{"Address", "Network namespace", "Status"}, Noun: "hosts"}
	for _, h := range st.HostState {
		hosts.Items = append(hosts.Items, console.Resource{Name: h.Name, Fields: map[string]string{"Address": h.IP, "Network namespace": h.Netns, "Status": h.State}})
	}
	hosts.Total = len(hosts.Items)
	return console.Detail{Title: st.Name, Heading: "On-premises site details",
		Sections: []console.Section{
			{ID: "details", Label: "Details", Kind: console.KindProperties, Groups: []console.PropertyGroup{{Properties: props}}},
			{ID: "tunnels", Label: "Tunnels", Listing: tunnels},
			{ID: "attachments", Label: "VLAN attachments", Listing: atts},
			{ID: "routes", Label: "Routes", Listing: routes},
			{ID: "hosts", Label: "Hosts", Listing: hosts}}}, nil
}

func (p onPremSitesProvider) DetailActions(ctx context.Context, project string, path []string) []console.Action {
	m, err := p.sites()
	if err != nil || len(path) != 1 {
		return nil
	}
	if _, ok := m.get(path[0]); !ok {
		return nil
	}
	return []console.Action{onPremDelete(path[0])}
}

func (p onPremSitesProvider) ActAt(ctx context.Context, project string, path []string, action string, values map[string]string) error {
	m, err := p.sites()
	if err != nil {
		return err
	}
	if len(path) != 1 || action != "delete" {
		return fmt.Errorf("%s is not available here", action)
	}
	if !m.remove(path[0]) {
		return fmt.Errorf("no on-premises site %s", path[0])
	}
	return nil
}
