package main

import (
	"context"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/config"
)

// TestConsoleOnPremSites2383 (#2383): Management tools > On-premises sites
// creates a site from its form (a BGP tunnel and a static one, a host),
// lists it with its tunnels First handshake until its router reports,
// shows its Details, Tunnels, Routes and Hosts, refuses a second site of
// the same name or a malformed tunnel line, and deletes it.
func TestConsoleOnPremSites2383(t *testing.T) {
	ctx := context.Background()
	svc := &computeService{cfg: config.Config{Name: "t"}}
	p := onPremSitesProvider{computeScreen{svc: svc}}
	if _, err := p.List(ctx, ""); err == nil {
		t.Fatal("before Compute Engine starts")
	}
	svc.onprem = newOnPremSites(svc, "")
	_, fields := p.CreateForm()
	if got := vpcFieldNames(fields); got != "name,interfaces,network,asn,advertise,tunnels,crossConnects,attachments,hosts" {
		t.Fatalf("fields = %s", got)
	}
	values := map[string]string{"name": "branch", "interfaces": "198.51.100.10, 198.51.100.11", "network": "192.168.50.0/24", "asn": "65010",
		"tunnels": "t0 34.1.2.3 s3cret 169.254.10.2/30 169.254.10.1 64514\nt1 34.1.2.4 s3cret 10.1.0.0/24 10.2.0.0/24\n",
		"hosts":   "db 192.168.50.10"}
	if name, err := p.Create(ctx, "", values); err != nil || name != "branch" {
		t.Fatalf("create: %q %v", name, err)
	}
	st, _ := svc.onprem.get("branch")
	if t0, t1 := st.Tunnels[0], st.Tunnels[1]; t0.BGPPeerIP != "169.254.10.1" || t0.BGPPeerASN != 64514 || t0.InsideIP != "169.254.10.2/30" ||
		len(t1.Routes) != 2 || t1.BGPPeerIP != "" || st.Hosts[0].IP != "192.168.50.10" || st.ASN != 65010 || len(st.Interfaces) != 2 {
		t.Fatalf("the site made: %+v", st.OnPremSiteSpec)
	}
	if _, err := p.Create(ctx, "", values); err == nil || !strings.Contains(err.Error(), "exists") {
		t.Fatalf("a second branch: %v", err)
	}
	bad := map[string]string{"name": "x", "interfaces": "198.51.100.20", "network": "192.168.70.0/24", "tunnels": "t0 34.1.2.3"}
	if _, err := p.Create(ctx, "", bad); err == nil || !strings.Contains(err.Error(), "line 1") {
		t.Fatalf("a short tunnel line: %v", err)
	}
	// The loop has not run: the router has not reported.
	svc.onprem.mu.Lock()
	s := svc.onprem.sites["branch"]
	s.status.State = "RUNNING"
	s.status.Address = "172.18.0.40"
	s.status.Tunnel = []OnPremTunnelStatus{{Name: "t0", Device: "vpn0", BGP: "ESTABLISHED", Learned: []string{"10.1.0.0/24"}}, {Name: "t1", Device: "vpn1"}}
	s.status.Tunnel[0].Status, s.status.Tunnel[0].IKE, s.status.Tunnel[1].Status = "ESTABLISHED", "aes256gcm16-prfsha256-ecp256", "FIRST_HANDSHAKE"
	s.status.Routes = []string{"10.1.0.0/24 dev vpn0"}
	s.status.HostState = []OnPremHostStatus{{Name: "db", IP: "192.168.50.10", Container: "c-db", State: "RUNNING"}}
	svc.onprem.mu.Unlock()
	l, err := p.List(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	r := vpcRow(l, "branch")
	if r == nil || r.Fields["Status"] != "Running" || !strings.Contains(r.Fields["Tunnels"], "t0: Established, BGP Established") ||
		!strings.Contains(r.Fields["Tunnels"], "t1: First handshake") || r.Fields["Router"] != "192.168.50.254" {
		t.Fatalf("row = %+v", r)
	}
	d, err := p.Detail(ctx, "", []string{"branch"})
	if err != nil || d.Unavailable != "" || len(d.Sections) != 5 {
		t.Fatalf("detail: %+v %v", d, err)
	}
	tr := vpcRow(d.Sections[1].Listing, "t0")
	if tr == nil || tr.Fields["Cloud VPN interface"] != "34.1.2.3" || tr.Fields["Learned routes"] != "10.1.0.0/24" || tr.Fields["IKE"] != "aes256gcm16-prfsha256-ecp256" {
		t.Fatalf("tunnels = %+v", d.Sections[1].Listing)
	}
	if vpcRow(d.Sections[3].Listing, "10.1.0.0/24 dev vpn0") == nil || vpcRow(d.Sections[4].Listing, "db") == nil {
		t.Fatalf("routes and hosts: %+v", d.Sections)
	}
	if acts := p.DetailActions(ctx, "", []string{"branch"}); len(acts) != 1 || acts[0].ID != "delete" {
		t.Fatalf("actions = %+v", acts)
	}
	if err := p.ActAt(ctx, "", []string{"branch"}, "delete", nil); err != nil {
		t.Fatal(err)
	}
	if l, _ := p.List(ctx, ""); len(l.Items) != 0 {
		t.Fatalf("after delete: %+v", l.Items)
	}
}

// TestConsoleOnPremAttachments2383 (#2383, round 3): a site of VLAN
// attachments only, made from the form (cross-connects, a Dedicated
// attachment with BGP and a Layer 3 partner's with the partner ASN), lists
// and shows its attachments' links; a malformed attachment line is refused.
func TestConsoleOnPremAttachments2383(t *testing.T) {
	ctx := context.Background()
	svc := &computeService{cfg: config.Config{Name: "t"}}
	p := onPremSitesProvider{computeScreen{svc: svc}}
	svc.onprem = newOnPremSites(svc, "")
	att := "projects/p/regions/us-central1/interconnectAttachments/ded"
	values := map[string]string{"name": "dc", "network": "192.168.40.0/24", "asn": "65040",
		"crossConnects": "projects/p/global/interconnects/ic",
		"attachments": "a0 " + att + " 100 169.254.40.2/29 169.254.40.1 64514\n" +
			"a1 projects/p/regions/us-central1/interconnectAttachments/par 2 169.254.41.2/29 169.254.41.1 16550 65100\n"}
	if _, err := p.Create(ctx, "", values); err != nil {
		t.Fatal(err)
	}
	st, _ := svc.onprem.get("dc")
	if len(st.Attachments) != 2 || st.Attachments[0].VLAN != 100 || st.Attachments[1].LocalASN != 65100 || len(st.CrossConnects) != 1 {
		t.Fatalf("the site made: %+v", st.OnPremSiteSpec)
	}
	bad := map[string]string{"name": "x", "network": "192.168.71.0/24", "attachments": "a0 " + att + " vlan 169.254.40.2/29 169.254.40.1"}
	if _, err := p.Create(ctx, "", bad); err == nil || !strings.Contains(err.Error(), "line 1") {
		t.Fatalf("a malformed attachment line: %v", err)
	}
	svc.onprem.mu.Lock()
	s := svc.onprem.sites["dc"]
	s.status.State = "RUNNING"
	s.status.Attachment = []OnPremTunnelStatus{{Name: "a0", Device: "ic0", BGP: "ESTABLISHED", Learned: []string{"10.1.0.0/24"}}, {Name: "a1", Device: "ic1"}}
	s.status.Attachment[0].Status, s.status.Attachment[1].Status = "ESTABLISHED", "FIRST_HANDSHAKE"
	svc.onprem.mu.Unlock()
	l, _ := p.List(ctx, "")
	if r := vpcRow(l, "dc"); r == nil || !strings.Contains(r.Fields["VLAN attachments"], "a0: Established, BGP Established") {
		t.Fatalf("row = %+v", r)
	}
	d, _ := p.Detail(ctx, "", []string{"dc"})
	ar := vpcRow(d.Sections[2].Listing, "a0")
	if d.Sections[2].ID != "attachments" || ar == nil || ar.Status != "Up" || ar.Fields["VLAN ID"] != "100" || ar.Fields["VLAN attachment"] != att {
		t.Fatalf("attachments = %+v", d.Sections[2])
	}
}
