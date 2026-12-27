//go:build compat

package compat

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	dnsv1 "google.golang.org/api/dns/v1"
	"google.golang.org/api/iterator"
	"google.golang.org/protobuf/proto"
)

// siteAttachments is the site's VLAN attachments as the admin API reports
// them (#2383, round 3).
type siteAttachments struct {
	State       string `json:"state"`
	Attachments []struct {
		Name    string   `json:"Name"`
		Status  string   `json:"status"`
		BGP     string   `json:"bgp"`
		Learned []string `json:"learned"`
		In      uint64   `json:"inPackets"`
		Out     uint64   `json:"outPackets"`
	} `json:"attachmentStatus"`
	Routes []string `json:"routes"`
}

// waitAttachments waits until ok holds of the site's attachments.
func (l *onPremLab) waitAttachments(what string, within time.Duration, ok func(siteAttachments) bool) siteAttachments {
	l.t.Helper()
	deadline := time.Now().Add(within)
	for {
		raw := l.siteJSON()
		var st siteAttachments
		if json.Unmarshal([]byte(raw), &st) == nil && ok(st) {
			return st
		}
		if time.Now().After(deadline) {
			l.t.Fatalf("%s: the site reads %s", what, raw)
		}
		time.Sleep(3 * time.Second)
	}
}

// covers: compute.interconnects.insert, compute.interconnects.get, compute.interconnects.getDiagnostics, compute.interconnectAttachments.insert, compute.interconnectAttachments.patch, compute.routers.update, compute.routers.getRouterStatus, compute.routers.listBgpRoutes
//
// TestInterconnectToAnOnPremSiteThroughTheGoClient2383 (#2383, round 3),
// the official compute/apiv1 REST and dns/v1 clients, as network-
// connectivity/docs/interconnect's Dedicated (how-to/dedicated/ordering-
// connections, creating-vlan-attachments, then the Cloud Router's
// interface and BGP session) and Layer 3 Partner (how-to/partner/
// creating-vlan-attachments, activating-connections) setups have it, the
// on-premises side being an on-premises site of CloudBurrow's. The
// connection is UNPROVISIONED, its diagnostics down, until the site is
// cross-connected to it, then ACTIVE with its two circuits up. The site
// configured with another VLAN ID than the Dedicated attachment's shares
// no link with it; with the right one, both attachments' BGP sessions
// come up (the Partner one with the partner's ASN), the routes come with
// nextHopInterconnectAttachment, the diagnostics' ARP table has the
// customer router, and the VM and a host of the site reach each other,
// the VPC firewall deciding. A forwarding zone's target on the site
// answers over the attachments, the router advertising 35.199.192.0/19;
// with the Dedicated attachment disabled, the Partner one still carries.
func TestInterconnectToAnOnPremSiteThroughTheGoClient2383(t *testing.T) {
	h := New(t)
	opts := computeOpts(t, h)
	svc := dnsClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	t.Cleanup(cancel)
	l := &onPremLab{t: t, ctx: ctx, control: h.Endpoint(EnvControl), p: h.Project(), region: "us-central1",
		sfx: fmt.Sprintf("%d", time.Now().UnixNano()%1e6), cidr: "10.92.1.0/24", wait: vpnWait(ctx, t)}
	l.network = "ct-ic3-" + l.sfx
	const lan = "192.168.92.0/24"
	nets, _ := computeapi.NewNetworksRESTClient(ctx, opts...)
	subs, _ := computeapi.NewSubnetworksRESTClient(ctx, opts...)
	l.fws, _ = computeapi.NewFirewallsRESTClient(ctx, opts...)
	l.routers, _ = computeapi.NewRoutersRESTClient(ctx, opts...)
	ics, _ := computeapi.NewInterconnectsRESTClient(ctx, opts...)
	atts, _ := computeapi.NewInterconnectAttachmentsRESTClient(ctx, opts...)
	var cleanups []func(context.Context)
	t.Cleanup(func() {
		c := context.Background()
		for i := len(cleanups) - 1; i >= 0; i-- {
			cleanups[i](c)
		}
	})
	later := func(f func(c context.Context) (*computeapi.Operation, error)) {
		cleanups = append(cleanups, func(c context.Context) {
			if op, err := f(c); err == nil {
				_ = op.Wait(c)
			}
		})
	}
	l.wait(nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: l.p, NetworkResource: &computepb.Network{
		Name: proto.String(l.network), AutoCreateSubnetworks: proto.Bool(false)}}))
	later(func(c context.Context) (*computeapi.Operation, error) {
		return nets.Delete(c, &computepb.DeleteNetworkRequest{Project: l.p, Network: l.network})
	})
	l.wait(subs.Insert(ctx, &computepb.InsertSubnetworkRequest{Project: l.p, Region: l.region, SubnetworkResource: &computepb.Subnetwork{
		Name: proto.String(l.network), Network: proto.String(l.netRel()), IpCidrRange: proto.String(l.cidr)}}))
	later(func(c context.Context) (*computeapi.Operation, error) {
		return subs.Delete(c, &computepb.DeleteSubnetworkRequest{Project: l.p, Region: l.region, Subnetwork: l.network})
	})
	// Partner Interconnect's Cloud Router has the ASN 16550; it advertises
	// the subnet and Cloud DNS's 35.199.192.0/19.
	l.wait(l.routers.Insert(ctx, &computepb.InsertRouterRequest{Project: l.p, Region: l.region, RouterResource: &computepb.Router{
		Name: proto.String(l.network), Network: proto.String(l.netRel()), Bgp: &computepb.RouterBgp{Asn: proto.Uint32(16550),
			AdvertiseMode: proto.String("CUSTOM"), AdvertisedGroups: []string{"ALL_SUBNETS"},
			AdvertisedIpRanges: []*computepb.RouterAdvertisedIpRange{{Range: proto.String("35.199.192.0/19")}}}}}))
	later(func(c context.Context) (*computeapi.Operation, error) {
		return l.routers.Delete(c, &computepb.DeleteRouterRequest{Project: l.p, Region: l.region, Router: l.network})
	})
	routerURL := l.regional("routers", l.network)

	// The Dedicated connection: ordered, unprovisioned.
	ic := l.network
	icRel := "projects/" + l.p + "/global/interconnects/" + ic
	l.wait(ics.Insert(ctx, &computepb.InsertInterconnectRequest{Project: l.p, InterconnectResource: &computepb.Interconnect{
		Name: proto.String(ic), Location: proto.String("projects/" + l.p + "/global/interconnectLocations/ord-zone1-7"),
		LinkType: proto.String("LINK_TYPE_ETHERNET_10G_LR"), InterconnectType: proto.String("DEDICATED"), RequestedLinkCount: proto.Int32(2),
		CustomerName: proto.String("Compat Co")}}))
	later(func(c context.Context) (*computeapi.Operation, error) {
		return ics.Delete(c, &computepb.DeleteInterconnectRequest{Project: l.p, Interconnect: ic})
	})
	getIC := func() *computepb.Interconnect {
		t.Helper()
		x, err := ics.Get(ctx, &computepb.GetInterconnectRequest{Project: l.p, Interconnect: ic})
		if err != nil {
			t.Fatal(err)
		}
		return x
	}
	diag := func() *computepb.InterconnectDiagnostics {
		t.Helper()
		d, err := ics.GetDiagnostics(ctx, &computepb.GetDiagnosticsInterconnectRequest{Project: l.p, Interconnect: ic})
		if err != nil {
			t.Fatal(err)
		}
		return d.GetResult()
	}
	if x, d := getIC(), diag(); x.GetState() != "UNPROVISIONED" || x.GetProvisionedLinkCount() != 0 ||
		d.GetBundleOperationalStatus() != "BUNDLE_OPERATIONAL_STATUS_DOWN" || len(d.GetLinks()) != 0 {
		t.Fatalf("before the cross-connect: %v / %v", x, d)
	}
	ded, par := l.network+"-ded", l.network+"-par"
	l.wait(atts.Insert(ctx, &computepb.InsertInterconnectAttachmentRequest{Project: l.p, Region: l.region, InterconnectAttachmentResource: &computepb.InterconnectAttachment{
		Name: proto.String(ded), Interconnect: proto.String(icRel), Router: proto.String(routerURL), Type: proto.String("DEDICATED"),
		VlanTag8021Q: proto.Int32(100), CandidateSubnets: []string{"169.254.92.0/29"}}}))
	l.wait(atts.Insert(ctx, &computepb.InsertInterconnectAttachmentRequest{Project: l.p, Region: l.region, InterconnectAttachmentResource: &computepb.InterconnectAttachment{
		Name: proto.String(par), Router: proto.String(routerURL), Type: proto.String("PARTNER"), EdgeAvailabilityDomain: proto.String("AVAILABILITY_DOMAIN_1")}}))
	for _, n := range []string{par + "-prov", par, ded} {
		n := n
		later(func(c context.Context) (*computeapi.Operation, error) {
			return atts.Delete(c, &computepb.DeleteInterconnectAttachmentRequest{Project: l.p, Region: l.region, InterconnectAttachment: n})
		})
	}
	getAtt := func(n string) *computepb.InterconnectAttachment {
		t.Helper()
		a, err := atts.Get(ctx, &computepb.GetInterconnectAttachmentRequest{Project: l.p, Region: l.region, InterconnectAttachment: n})
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	pa := getAtt(par)
	// The Layer 3 provider completes it with its ASN; the customer activates.
	l.wait(atts.Insert(ctx, &computepb.InsertInterconnectAttachmentRequest{Project: l.p, Region: l.region, InterconnectAttachmentResource: &computepb.InterconnectAttachment{
		Name: proto.String(par + "-prov"), Type: proto.String("PARTNER_PROVIDER"), PairingKey: proto.String(pa.GetPairingKey()),
		Bandwidth: proto.String("BPS_1G"), PartnerAsn: proto.Int64(65100),
		PartnerMetadata: &computepb.InterconnectAttachmentPartnerMetadata{PartnerName: proto.String("Compat provider"),
			InterconnectName: proto.String("compat-1"), PortalUrl: proto.String("https://provider.invalid/")}}}))
	l.wait(atts.Patch(ctx, &computepb.PatchInterconnectAttachmentRequest{Project: l.p, Region: l.region, InterconnectAttachment: par,
		InterconnectAttachmentResource: &computepb.InterconnectAttachment{AdminEnabled: proto.Bool(true)}}))
	pa, da := getAtt(par), getAtt(ded)
	if pa.GetState() != "ACTIVE" || da.GetState() != "UNPROVISIONED" || da.GetCloudRouterIpAddress() != "169.254.92.1/29" {
		t.Fatalf("the attachments: %v / %v", pa, da)
	}
	// The Dedicated attachment's interface and BGP peer, beside the ones
	// Google made for the Partner attachment.
	r, err := l.routers.Get(ctx, &computepb.GetRouterRequest{Project: l.p, Region: l.region, Router: l.network})
	if err != nil {
		t.Fatal(err)
	}
	r.Interfaces = append(r.Interfaces, &computepb.RouterInterface{Name: proto.String("if-ded"),
		LinkedInterconnectAttachment: proto.String(l.regional("interconnectAttachments", ded))})
	r.BgpPeers = append(r.BgpPeers, &computepb.RouterBgpPeer{Name: proto.String("peer-ded"), InterfaceName: proto.String("if-ded"),
		PeerIpAddress: proto.String("169.254.92.2"), PeerAsn: proto.Uint32(65092)})
	l.wait(l.routers.Update(ctx, &computepb.UpdateRouterRequest{Project: l.p, Region: l.region, Router: l.network, RouterResource: r}))
	cleanups = append(cleanups, func(c context.Context) {
		r, err := l.routers.Get(c, &computepb.GetRouterRequest{Project: l.p, Region: l.region, Router: l.network})
		if err != nil {
			return
		}
		var ifs []*computepb.RouterInterface
		var peers []*computepb.RouterBgpPeer
		for _, i := range r.Interfaces {
			if i.GetName() != "if-ded" {
				ifs = append(ifs, i)
			}
		}
		for _, p := range r.BgpPeers {
			if p.GetName() != "peer-ded" {
				peers = append(peers, p)
			}
		}
		r.Interfaces, r.BgpPeers = ifs, peers
		if op, err := l.routers.Update(c, &computepb.UpdateRouterRequest{Project: l.p, Region: l.region, Router: l.network, RouterResource: r}); err == nil {
			_ = op.Wait(c)
		}
	})

	// The site's network may reach the VM on 22 and 80.
	l.wait(l.fws.Insert(ctx, &computepb.InsertFirewallRequest{Project: l.p, FirewallResource: &computepb.Firewall{
		Name: proto.String(l.network + "-allow"), Network: proto.String(l.netRel()), SourceRanges: []string{lan},
		Allowed: []*computepb.Allowed{{IPProtocol: proto.String("tcp"), Ports: []string{"80", "22"}}}}}))
	for _, n := range []string{l.network + "-allow", l.network + "-deny"} {
		n := n
		later(func(c context.Context) (*computeapi.Operation, error) {
			return l.fws.Delete(c, &computepb.DeleteFirewallRequest{Project: l.p, Firewall: n})
		})
	}
	// A forwarding zone to the site's DNS server.
	fwd := "dc" + l.sfx + ".example."
	if _, err := svc.ManagedZones.Create(l.p, &dnsv1.ManagedZone{Name: "ct-ic3f-" + l.sfx, DnsName: fwd, Description: "", Visibility: "private",
		PrivateVisibilityConfig: &dnsv1.ManagedZonePrivateVisibilityConfig{Networks: []*dnsv1.ManagedZonePrivateVisibilityConfigNetwork{{NetworkUrl: l.netRel()}}},
		ForwardingConfig: &dnsv1.ManagedZoneForwardingConfig{TargetNameServers: []*dnsv1.ManagedZoneForwardingConfigNameServerTarget{
			{Ipv4Address: "192.168.92.53"}}}}).Do(); err != nil {
		t.Fatal(err)
	}
	cleanups = append(cleanups, func(context.Context) { dnsDeleteZone(svc, l.p, "ct-ic3f-"+l.sfx) })
	dnsd := buildDNSD(ctx, t)
	v := newVPCVMs(ctx, t, h, "us-central1-a")
	vm := "ct-ic3vm-" + l.sfx
	ips := v.make(map[string]*computepb.NetworkInterface{vm: {Network: proto.String(l.netRel()),
		Subnetwork: proto.String(l.regional("subnetworks", l.network))}})

	// The site: cross-connected, the Dedicated attachment at VLAN 101 (not
	// its VLAN ID yet), the Partner one as the Layer 3 provider's ASN.
	inside := func(a *computepb.InterconnectAttachment) (string, string) {
		cr, _, _ := strings.Cut(a.GetCloudRouterIpAddress(), "/")
		return a.GetCustomerRouterIpAddress(), cr
	}
	dIn, dCR := inside(da)
	pIn, pCR := inside(pa)
	attachments := []map[string]any{
		{"name": "ded", "attachment": l.regional("interconnectAttachments", ded), "vlan": 101, "insideIp": dIn, "cloudRouterIp": dCR, "bgpPeerAsn": 16550},
		{"name": "par", "attachment": l.regional("interconnectAttachments", par), "vlan": pa.GetVlanTag8021Q(), "insideIp": pIn, "cloudRouterIp": pCR,
			"bgpPeerAsn": 16550, "localAsn": 65100}}
	l.site = map[string]any{"name": "ct-ic3-" + l.sfx, "network": lan, "asn": 65092, "crossConnects": []string{icRel}, "attachments": attachments,
		"hosts": []map[string]any{{"name": "web", "ip": "192.168.92.10", "command": onPremWeb}, {"name": "ns", "ip": "192.168.92.53"}}}
	st := l.startSite()

	// Provisioned: the connection and its attachment ACTIVE.
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(3 * time.Second) {
		x := getIC()
		if x.GetState() == "ACTIVE" && x.GetOperationalStatus() == "OS_ACTIVE" && x.GetProvisionedLinkCount() == 2 && len(x.GetCircuitInfos()) == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("cross-connected: %v", x)
		}
	}
	// ACTIVE, but not turned up while its link is down (#2383, round 4).
	if a := getAtt(ded); a.GetState() != "ACTIVE" || a.GetOperationalStatus() != "OS_UNPROVISIONED" {
		t.Fatalf("the Dedicated attachment, its connection provisioned: %v", a)
	}
	// VLAN 101 is not the attachment's: no link.
	l.waitAttachments("the VLAN mismatch", 5*time.Minute, func(s siteAttachments) bool {
		return len(s.Attachments) == 2 && s.Attachments[0].Status == "AUTHORIZATION_ERROR" && s.Attachments[1].Status == "ESTABLISHED"
	})
	attachments[0]["vlan"] = 100
	l.putSite()
	l.waitAttachments("both attachments' links and sessions", 5*time.Minute, func(s siteAttachments) bool {
		n := 0
		for _, a := range s.Attachments {
			if a.Status == "ESTABLISHED" && a.BGP == "ESTABLISHED" && len(a.Learned) == 2 {
				n++
			}
		}
		return n == 2
	})
	for deadline := time.Now().Add(4 * time.Minute); ; time.Sleep(5 * time.Second) {
		rs, err := l.routers.GetRouterStatus(ctx, &computepb.GetRouterStatusRouterRequest{Project: l.p, Region: l.region, Router: l.network})
		if err != nil {
			t.Fatal(err)
		}
		up := 0
		for _, ps := range rs.GetResult().GetBgpPeerStatus() {
			if ps.GetStatus() == "UP" && ps.GetNumLearnedRoutes() == 1 {
				up++
			}
		}
		learned := false
		for _, b := range rs.GetResult().GetBestRoutes() {
			learned = learned || (b.GetDestRange() == lan && strings.Contains(b.GetNextHopInterconnectAttachment(), "/interconnectAttachments/") &&
				b.GetNextHopVpnTunnel() == "")
		}
		if up == 2 && learned {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the sessions over the attachments: %v; the site: %s", rs, l.siteJSON())
		}
	}
	// Both links up: both attachments turned up (#2383, round 4). The
	// site's change has its links set up again, which a BGP session
	// outlives, and a link's state is read every few seconds, so an
	// attachment may say so after the sessions do (main run 52036469504).
	for _, n := range []string{ded, par} {
		for deadline := time.Now().Add(time.Minute); ; time.Sleep(2 * time.Second) {
			a := getAtt(n)
			if a.GetState() == "ACTIVE" && a.GetOperationalStatus() == "OS_ACTIVE" {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("attachment %s, its link up: %v", n, a)
			}
		}
	}
	// listBgpRoutes (#2383, round 4): the Dedicated session's learned
	// route is the site's range from its ASN; it is advertised the
	// subnet with the default priority as the MED, from the router's ASN.
	bgpRoutes := func(kind string) []*computepb.BgpRoute {
		var out []*computepb.BgpRoute
		it := l.routers.ListBgpRoutes(ctx, &computepb.ListBgpRoutesRoutersRequest{Project: l.p, Region: l.region, Router: l.network,
			Peer: proto.String("peer-ded"), AddressFamily: proto.String("IPV4"), RouteType: proto.String(kind)})
		for {
			r, err := it.Next()
			if err == iterator.Done {
				return out
			}
			if err != nil {
				t.Fatalf("listBgpRoutes %s: %v", kind, err)
			}
			out = append(out, r)
		}
	}
	learned := bgpRoutes("LEARNED")
	if len(learned) != 1 || learned[0].GetDestination().GetPrefix() != lan || len(learned[0].GetAsPaths()) != 1 ||
		learned[0].GetAsPaths()[0].GetAsns32()[0] != 65092 || learned[0].GetAsPaths()[0].GetType() != "AS_PATH_TYPE_SEQUENCE" {
		t.Fatalf("listBgpRoutes LEARNED: %v", learned)
	}
	advertised := bgpRoutes("ADVERTISED")
	adv := false
	for _, r := range advertised {
		adv = adv || (r.GetDestination().GetPrefix() == l.cidr && r.GetMed() == 100)
	}
	if !adv {
		t.Fatalf("listBgpRoutes ADVERTISED: %v", advertised)
	}
	if _, err := l.routers.ListBgpRoutes(ctx, &computepb.ListBgpRoutesRoutersRequest{Project: l.p, Region: l.region, Router: l.network,
		Peer: proto.String("peer-ded"), RouteType: proto.String("LEARNED")}).Next(); err == nil || err == iterator.Done {
		t.Fatalf("listBgpRoutes without addressFamily: %v", err)
	}
	d := diag()
	arp := false
	for _, e := range d.GetArpCaches() {
		arp = arp || e.GetIpAddress() == strings.Split(dIn, "/")[0]
	}
	if d.GetBundleOperationalStatus() != "BUNDLE_OPERATIONAL_STATUS_UP" || len(d.GetLinks()) != 2 || !arp ||
		d.GetLinks()[0].GetOperationalStatus() != "LINK_OPERATIONAL_STATUS_UP" || d.GetLinks()[0].GetLacpStatus().GetState() != "ACTIVE" ||
		d.GetLinks()[0].GetReceivingOpticalPower().GetState() != "OK" {
		t.Fatalf("diagnostics: %v", d)
	}

	// Traffic both ways.
	v.eventually("the VM reaches the site's host", vm, "curl -s -m 5 http://192.168.92.10/", "ONPREM-web")
	l.hostEventually(st, "the site's host reaches the VM", "web", "curl -s -m 5 http://"+ips[vm]+"/", "VM-"+vm)
	// The link's MTU is the attachment's, 1440 (#2383, round 4): a
	// 1460-byte datagram with DF set is refused on the way with the
	// link's MTU, which the VM then routes by.
	v.eventually("the attachment's MTU learned by path MTU discovery", vm,
		"head -c 1432 /dev/zero | socat -u - UDP:192.168.92.10:9; sleep 1; ip route get 192.168.92.10", "mtu 1440")
	l.wait(l.fws.Insert(ctx, &computepb.InsertFirewallRequest{Project: l.p, FirewallResource: &computepb.Firewall{
		Name: proto.String(l.network + "-deny"), Network: proto.String(l.netRel()), SourceRanges: []string{lan}, Priority: proto.Int32(100),
		Denied: []*computepb.Denied{{IPProtocol: proto.String("tcp"), Ports: []string{"80"}}}}}))
	l.hostEventually(st, "port 80 denied by the VPC firewall", "web", "curl -s -m 5 http://"+ips[vm]+"/ || echo DENIED", "DENIED")
	l.hostEventually(st, "TCP 22 still allowed", "web", "timeout 5 bash -c '</dev/tcp/"+ips[vm]+"/22' && echo OPEN", "OPEN")

	// Cloud DNS forwarding over the attachments.
	var ns, nsNetns string
	for _, hs := range st.Hosts {
		if hs.Name == "ns" {
			ns, nsNetns = hs.Container, hs.Netns
		}
	}
	if b, err := exec.CommandContext(ctx, "docker", "cp", dnsd, ns+":/usr/local/bin/dnsd").CombinedOutput(); err != nil {
		t.Fatalf("copy dnsd to the site: %v %s", err, b)
	}
	if b, err := exec.CommandContext(ctx, "docker", "exec", "-d", ns, "ip", "netns", "exec", nsNetns, "bash", "-c", "dnsd -ip 10.99.92.1 > /tmp/dnsd.log 2>&1").CombinedOutput(); err != nil {
		t.Fatalf("start dnsd: %v %s", err, b)
	}
	v.push(vm, dnsd, "/tmp/dnsd", "true")
	var got string
	if !dnsEventually(2*time.Minute, func() bool {
		got = strings.TrimSpace(v.run(vm, "/tmp/dnsd -dig www."+fwd+" 2>&1 || true"))
		return strings.Contains(got, "10.99.92.1")
	}) {
		log, _ := l.host(st, "ns", "cat /tmp/dnsd.log")
		t.Fatalf("the forwarding zone over the attachments: %q; dnsd: %s", got, log)
	}

	// The Dedicated attachment disabled: the Partner one carries alone.
	l.wait(atts.Patch(ctx, &computepb.PatchInterconnectAttachmentRequest{Project: l.p, Region: l.region, InterconnectAttachment: ded,
		InterconnectAttachmentResource: &computepb.InterconnectAttachment{AdminEnabled: proto.Bool(false)}}))
	l.waitAttachments("the Dedicated attachment's link gone", 3*time.Minute, func(s siteAttachments) bool {
		return len(s.Routes) == 2 && !strings.Contains(strings.Join(s.Routes, " "), "ic0")
	})
	v.eventually("the VM reaches the site over the Partner attachment", vm, "curl -s -m 5 http://192.168.92.10/", "ONPREM-web")
	l.waitAttachments("packets over the Partner attachment", time.Minute, func(s siteAttachments) bool {
		return len(s.Attachments) == 2 && s.Attachments[1].In > 10 && s.Attachments[1].Out > 10
	})
}

// covers: compute.interconnects.getDiagnostics, compute.interconnectAttachments.insert, compute.routers.patch, compute.routers.listBgpRoutes
//
// TestGcloudInterconnectToAnOnPremSite2383 (#2383, round 3), gcloud's
// compute commands as ordering-connections and creating-vlan-attachments
// run them for Dedicated Interconnect: interconnects create, interconnects
// attachments dedicated create, routers add-interface
// --interconnect-attachment and add-bgp-peer; an on-premises site
// cross-connected to the connection and ending the attachment provisions
// them: interconnects describe is ACTIVE, get-diagnostics shows the
// circuit up, and routers get-status the session UP with the site's range.
func TestGcloudInterconnectToAnOnPremSite2383(t *testing.T) {
	h := New(t)
	computeOpts(t, h) // skips without CLOUDBURROW_TEST_COMPUTE
	gcloud := gcloudBinary(t)
	cli := os.Getenv(EnvCLI)
	if cli == "" {
		t.Skipf("%s is not set", EnvCLI)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	t.Cleanup(cancel)
	gdir := t.TempDir()
	cfg := gcloudSetup(t, cli, gdir)
	run := func(args ...string) (string, error) {
		cmd := exec.Command(gcloud, append(args, "--quiet")...)
		cmd.Env = append(gcloudTargetEnv(toolEnv()), "CLOUDSDK_CONFIG="+gdir, "CLOUDSDK_ACTIVE_CONFIG_NAME="+cfg)
		b, err := cmd.CombinedOutput()
		return string(b), err
	}
	gc := func(args ...string) string {
		t.Helper()
		out, err := run(args...)
		if err != nil {
			t.Fatalf("gcloud %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return out
	}
	p := h.Project()
	pr, rg := "--project="+p, "--region=us-central1"
	n := fmt.Sprintf("gic-%d", time.Now().UnixNano()%1e6)
	t.Cleanup(func() {
		_, _ = run("compute", "routers", "remove-bgp-peer", n, "--peer-name=peer-0", rg, pr)
		_, _ = run("compute", "routers", "remove-interface", n, "--interface-name=if-0", rg, pr)
		_, _ = run("compute", "interconnects", "attachments", "delete", n, rg, pr)
		_, _ = run("compute", "interconnects", "delete", n, pr)
		_, _ = run("compute", "routers", "delete", n, rg, pr)
		_, _ = run("compute", "networks", "subnets", "delete", n, rg, pr)
		_, _ = run("compute", "networks", "delete", n, pr)
	})
	gc("compute", "networks", "create", n, "--subnet-mode=custom", pr)
	gc("compute", "networks", "subnets", "create", n, "--network="+n, "--range=10.93.1.0/24", rg, pr)
	gc("compute", "routers", "create", n, "--network="+n, "--asn=64593", rg, pr)
	gc("compute", "interconnects", "create", n, "--customer-name=Compat Co", "--interconnect-type=DEDICATED",
		"--link-type=LINK_TYPE_ETHERNET_10G_LR", "--requested-link-count=1", "--location=ord-zone1-7", pr)
	if got := gc("compute", "interconnects", "describe", n, "--format=value(state)", pr); !strings.Contains(got, "UNPROVISIONED") {
		t.Fatalf("interconnects describe before the cross-connect: %q", got)
	}
	gc("compute", "interconnects", "attachments", "dedicated", "create", n, "--interconnect="+n, "--router="+n, "--vlan=200",
		"--candidate-subnets=169.254.93.0/29", rg, pr)
	gc("compute", "routers", "add-interface", n, "--interface-name=if-0", "--interconnect-attachment="+n, rg, pr)
	gc("compute", "routers", "add-bgp-peer", n, "--peer-name=peer-0", "--interface=if-0", "--peer-ip-address=169.254.93.2", "--peer-asn=65093", rg, pr)
	l := &onPremLab{t: t, ctx: ctx, control: h.Endpoint(EnvControl),
		site: map[string]any{"name": n, "network": "192.168.93.0/24", "asn": 65093,
			"crossConnects": []string{"projects/" + p + "/global/interconnects/" + n},
			"attachments": []map[string]any{{"name": "a0", "attachment": "projects/" + p + "/regions/us-central1/interconnectAttachments/" + n,
				"vlan": 200, "insideIp": "169.254.93.2/29", "cloudRouterIp": "169.254.93.1", "bgpPeerAsn": 64593}}}}
	l.startSite()
	var got string
	for deadline := time.Now().Add(2 * time.Minute); ; time.Sleep(3 * time.Second) {
		got = gc("compute", "interconnects", "describe", n, "--format=value(state,provisionedLinkCount)", pr)
		if strings.Contains(got, "ACTIVE") && strings.Contains(got, "1") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("interconnects describe: %q", got)
		}
	}
	for deadline := time.Now().Add(6 * time.Minute); ; time.Sleep(5 * time.Second) {
		got = gc("compute", "routers", "get-status", n, rg, "--format=value(result.bgpPeerStatus[0].status,result.bestRoutes[0].destRange)", pr)
		if strings.Contains(got, "UP") && strings.Contains(got, "192.168.93.0/24") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("routers get-status: %q; the site: %s", got, l.siteJSON())
		}
	}
	// list-bgp-routes (#2383, round 4): INBOUND is the learned routes.
	if got = gc("compute", "routers", "list-bgp-routes", n, rg, "--peer=peer-0", "--address-family=IPV4", "--route-direction=INBOUND",
		"--format=value(destination.prefix)", pr); !strings.Contains(got, "192.168.93.0/24") {
		t.Fatalf("routers list-bgp-routes INBOUND: %q", got)
	}
	if got = gc("compute", "routers", "list-bgp-routes", n, rg, "--peer=peer-0", "--address-family=IPV4", "--route-direction=OUTBOUND",
		"--format=value(destination.prefix)", pr); !strings.Contains(got, "10.93.1.0/24") {
		t.Fatalf("routers list-bgp-routes OUTBOUND: %q", got)
	}
	if got = gc("compute", "interconnects", "attachments", "describe", n, rg, "--format=value(operationalStatus)", pr); !strings.Contains(got, "OS_ACTIVE") {
		t.Fatalf("attachments describe, the link up: %q", got)
	}
	if got = gc("compute", "interconnects", "get-diagnostics", n, "--format=json", pr); !strings.Contains(got, "LINK_OPERATIONAL_STATUS_UP") ||
		!strings.Contains(got, "169.254.93.2") {
		t.Fatalf("interconnects get-diagnostics: %s", got)
	}
	if got = gc("compute", "interconnects", "attachments", "describe", n, rg, "--format=value(state,vlanTag8021q)", pr); !strings.Contains(got, "ACTIVE") ||
		!strings.Contains(got, "200") {
		t.Fatalf("attachments describe: %q", got)
	}
}

// TestTerraformInterconnectToAnOnPremSite2383 (#2383, round 3), the Google
// provider's google_compute_interconnect, google_compute_interconnect_
// attachment (Dedicated), google_compute_router_interface (on the
// attachment) and google_compute_router_peer, applied with an on-premises
// site already cross-connected to the connection by name and ending the
// attachment: the provider's wait for the attachment to leave
// UNPROVISIONED ends, the session comes UP with the site's range learned,
// a second plan is empty and destroy removes them.
func TestTerraformInterconnectToAnOnPremSite2383(t *testing.T) {
	h := New(t)
	opts := computeOpts(t, h) // skips without CLOUDBURROW_TEST_COMPUTE
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	t.Cleanup(cancel)
	routers, _ := computeapi.NewRoutersRESTClient(ctx, opts...)
	ics, _ := computeapi.NewInterconnectsRESTClient(ctx, opts...)
	m := newTFModule(t)
	name := fmt.Sprintf("tfic-%d", time.Now().UnixNano()%1e6)
	l := &onPremLab{t: t, ctx: ctx, control: h.Endpoint(EnvControl),
		site: map[string]any{"name": name, "network": "192.168.94.0/24", "asn": 65094,
			"crossConnects": []string{"projects/" + m.project + "/global/interconnects/" + name},
			"attachments": []map[string]any{{"name": "a0", "attachment": "projects/" + m.project + "/regions/us-central1/interconnectAttachments/" + name,
				"vlan": 300, "insideIp": "169.254.94.2/29", "cloudRouterIp": "169.254.94.1", "bgpPeerAsn": 64594}}}}
	l.startSite()
	m.write(fmt.Sprintf(`
resource "google_compute_network" "n" {
  project                 = %[1]q
  name                    = %[2]q
  auto_create_subnetworks = false
}
resource "google_compute_subnetwork" "s" {
  project       = %[1]q
  region        = "us-central1"
  name          = %[2]q
  network       = google_compute_network.n.id
  ip_cidr_range = "10.94.1.0/24"
}
resource "google_compute_router" "r" {
  project = %[1]q
  region  = "us-central1"
  name    = %[2]q
  network = google_compute_network.n.name
  bgp {
    asn = 64594
  }
}
resource "google_compute_interconnect" "ic" {
  project              = %[1]q
  name                 = %[2]q
  customer_name        = "Compat Co"
  interconnect_type    = "DEDICATED"
  link_type            = "LINK_TYPE_ETHERNET_10G_LR"
  location             = "https://www.googleapis.com/compute/v1/projects/%[1]s/global/interconnectLocations/ord-zone1-7"
  requested_link_count = 1
}
resource "google_compute_interconnect_attachment" "a" {
  project           = %[1]q
  region            = "us-central1"
  name              = %[2]q
  type              = "DEDICATED"
  interconnect      = google_compute_interconnect.ic.id
  router            = google_compute_router.r.id
  vlan_tag8021q     = 300
  candidate_subnets = ["169.254.94.0/29"]
}
resource "google_compute_router_interface" "i" {
  project                 = %[1]q
  region                  = "us-central1"
  name                    = "if-0"
  router                  = google_compute_router.r.name
  interconnect_attachment = google_compute_interconnect_attachment.a.name
}
resource "google_compute_router_peer" "p" {
  project                   = %[1]q
  region                    = "us-central1"
  name                      = "peer-0"
  router                    = google_compute_router.r.name
  peer_ip_address           = "169.254.94.2"
  peer_asn                  = 65094
  advertised_route_priority = 100
  interface                 = google_compute_router_interface.i.name
}
`, m.project, name))
	m.must("init", "-input=false", "-no-color")
	m.apply()
	if x, err := ics.Get(ctx, &computepb.GetInterconnectRequest{Project: m.project, Interconnect: name}); err != nil || x.GetState() != "ACTIVE" {
		t.Fatalf("the connection Terraform ordered: %v %v", x, err)
	}
	for deadline := time.Now().Add(6 * time.Minute); ; time.Sleep(5 * time.Second) {
		rs, err := routers.GetRouterStatus(ctx, &computepb.GetRouterStatusRouterRequest{Project: m.project, Region: "us-central1", Router: name})
		if err != nil {
			t.Fatal(err)
		}
		up, learned := false, false
		for _, ps := range rs.GetResult().GetBgpPeerStatus() {
			up = up || ps.GetStatus() == "UP"
		}
		for _, b := range rs.GetResult().GetBestRoutes() {
			learned = learned || (b.GetDestRange() == "192.168.94.0/24" && b.GetNextHopInterconnectAttachment() != "")
		}
		if up && learned {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the session with the site: %v; the site: %s", rs, l.siteJSON())
		}
	}
	m.planClean()
	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	if _, err := ics.Get(ctx, &computepb.GetInterconnectRequest{Project: m.project, Interconnect: name}); err == nil {
		t.Fatal("the connection outlived destroy")
	}
}
