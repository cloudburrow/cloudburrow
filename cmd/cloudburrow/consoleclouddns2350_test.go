package main

import (
	"context"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/console"
)

func dnsSection(d console.Detail, id string) *console.Section {
	for i := range d.Sections {
		if d.Sections[i].ID == id {
			return &d.Sections[i]
		}
	}
	return nil
}

// TestConsoleCloudDNS2350 (#2350): Cloud DNS's Create a DNS zone (Zone
// type, name, DNS name, description, a private zone's networks), the list,
// the API's refusals shown as they are, a zone's page with its record
// sets, Add standard, a record set's Edit and Delete, the zone's Edit and
// Delete.
func TestConsoleCloudDNS2350(t *testing.T) {
	ctx := context.Background()
	screen := computeConsoleFixture(t)
	const project = "dns-2350"
	p := cloudDNSProvider{screen}
	if got := vpcFieldNames(p.CreateFormFor(ctx, project)); got != "zoneType,name,dnsName,description,privateKind,targets,privateForwarding,outboundEndpoints,peerNetwork,namespace,networks,dnssec,logging" {
		t.Fatalf("Create a DNS zone fields = %s", got)
	}
	var nets []string
	for _, f := range p.CreateFormFor(ctx, project) {
		if f.Name == "networks" {
			nets = f.Options
		}
	}
	if strings.Join(nets, ",") != "default" {
		t.Fatalf("Networks options = %v", nets)
	}
	if _, err := p.Create(ctx, project, map[string]string{"zoneType": "public", "name": "pub", "dnsName": "example.com", "description": "web"}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Create(ctx, project, map[string]string{"zoneType": "private", "name": "priv", "dnsName": "corp.internal.", "networks": "default"}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Create(ctx, project, map[string]string{"zoneType": "public", "name": "pub", "dnsName": "other.com"}); err == nil ||
		!strings.Contains(err.Error(), "already exists") {
		t.Fatalf("a duplicate zone: %v", err)
	}
	if _, err := p.Create(ctx, project, map[string]string{"zoneType": "private", "name": "bad", "dnsName": "x.internal", "networks": "nope"}); err == nil {
		t.Fatal("a zone on a network that does not exist was made")
	}
	l, err := p.List(ctx, project)
	if err != nil {
		t.Fatal(err)
	}
	pub, priv := vpcRow(l, "pub"), vpcRow(l, "priv")
	if pub == nil || pub.Fields["DNS name"] != "example.com." || pub.Fields["Type"] != "Public" || pub.Fields["Description"] != "web" {
		t.Fatalf("pub row = %+v", pub)
	}
	if priv == nil || priv.Fields["Type"] != "Private" || priv.Fields["In use by"] != "default" {
		t.Fatalf("priv row = %+v", priv)
	}
	d, err := p.Detail(ctx, project, []string{"pub"})
	if err != nil || d.Unavailable != "" {
		t.Fatalf("detail: %+v %v", d, err)
	}
	rec := dnsSection(d, "records")
	if rec == nil || len(rec.Listing.Items) != 2 || vpcActionIDs(rec.Actions) != "addrecord" {
		t.Fatalf("record sets: %+v", rec)
	}
	for _, it := range rec.Listing.Items {
		if vpcActionIDs(it.Actions) != "editrecord" {
			t.Errorf("the apex %s %s offers %s; want Edit only", it.Name, it.Fields["Type"], vpcActionIDs(it.Actions))
		}
	}
	if got := vpcActionIDs(p.DetailActions(ctx, project, []string{"pub"})); got != "addrecord,edit,delete" {
		t.Fatalf("detail actions = %s", got)
	}
	if err := p.ActAt(ctx, project, []string{"pub"}, "addrecord", map[string]string{"dnsName": "www", "type": "A", "ttl": "5",
		"ttlUnit": "minutes", "rrdatas": "192.0.2.1\n192.0.2.2"}); err != nil {
		t.Fatal(err)
	}
	if err := p.ActAt(ctx, project, []string{"pub"}, "addrecord", map[string]string{"dnsName": "bad", "type": "A", "ttl": "5",
		"rrdatas": "1.2.3"}); err == nil {
		t.Fatal("a malformed A record was added")
	}
	if err := p.ActAt(ctx, project, []string{"pub"}, "addrecord", map[string]string{"dnsName": "", "type": "CNAME", "ttl": "5",
		"rrdatas": "x.example.net."}); err == nil || !strings.Contains(strings.ToLower(err.Error()), "apex") && !strings.Contains(err.Error(), "CNAME") {
		t.Fatalf("a CNAME at the apex: %v", err)
	}
	d, _ = p.Detail(ctx, project, []string{"pub"})
	var www *console.Resource
	for i, it := range dnsSection(d, "records").Listing.Items {
		if it.Name == "www.example.com." {
			www = &dnsSection(d, "records").Listing.Items[i]
		}
	}
	if www == nil || www.Fields["TTL (seconds)"] != "300" || www.Fields["Data"] != "192.0.2.1\n192.0.2.2" || vpcActionIDs(www.Actions) != "editrecord,deleterecord" {
		t.Fatalf("www = %+v", www)
	}
	// The console offers a row's action only where DetailActions of its
	// target lists it (Server.actAtPath).
	if got := vpcActionIDs(p.DetailActions(ctx, project, www.Target)); got != "editrecord,deleterecord" {
		t.Errorf("DetailActions(%v) = %q", www.Target, got)
	}
	if got := vpcActionIDs(p.DetailActions(ctx, project, []string{"pub", "example.com.", "SOA"})); got != "editrecord" {
		t.Errorf("DetailActions of the apex SOA = %q; want Edit only", got)
	}
	if err := p.ActAt(ctx, project, www.Target, "editrecord", map[string]string{"ttl": "60", "ttlUnit": "seconds", "rrdatas": "192.0.2.3"}); err != nil {
		t.Fatal(err)
	}
	if r, err := screen.svc.cloudDNS.api.GetRecordSet(project, "pub", "www.example.com.", "A"); err != nil || r.Ttl != 60 || strings.Join(r.Rrdatas, ",") != "192.0.2.3" {
		t.Fatalf("after Edit: %+v %v", r, err)
	}
	if err := p.ActAt(ctx, project, []string{"pub"}, "delete", nil); err == nil || !strings.Contains(err.Error(), "not empty") {
		t.Fatalf("deleting a zone with records: %v", err)
	}
	if err := p.ActAt(ctx, project, www.Target, "deleterecord", nil); err != nil {
		t.Fatal(err)
	}
	if err := p.ActAt(ctx, project, []string{"priv"}, "edit", map[string]string{"description": "now", "networks": ""}); err != nil {
		t.Fatal(err)
	}
	if z, _ := screen.svc.cloudDNS.api.GetZone(project, "priv"); z.Description != "now" || len(z.PrivateVisibilityConfig.Networks) != 0 {
		t.Fatalf("after Edit: %+v", z)
	}
	for _, z := range []string{"pub", "priv"} {
		if err := p.ActAt(ctx, project, []string{z}, "delete", nil); err != nil {
			t.Fatal(err)
		}
	}
	if l, _ := p.List(ctx, project); len(l.Items) != 0 {
		t.Fatalf("after Delete: %+v", l.Items)
	}
}

// TestConsoleCloudDNSRound2 (#2350, round 2): Create a DNS zone's
// forwarding and peering options and a public zone's Cloud Logging; the
// DNS server policies tab (create, In use by with the inbound entry
// points, edit, delete) and the Response policies tab (create, Add rule
// with local data and passthru, a rule's edit and delete).
func TestConsoleCloudDNSRound2(t *testing.T) {
	ctx := context.Background()
	screen := computeConsoleFixture(t)
	const project = "dns-2350b"
	z := cloudDNSProvider{screen}
	if _, err := z.Create(ctx, project, map[string]string{"zoneType": "private", "privateKind": "forwarding", "name": "fwd", "dnsName": "onprem.example",
		"networks": "default", "targets": "10.1.0.2\nfd00::53", "privateForwarding": "true"}); err != nil {
		t.Fatal(err)
	}
	if _, err := z.Create(ctx, project, map[string]string{"zoneType": "private", "privateKind": "peering", "name": "peer", "dnsName": "prod.internal",
		"networks": "default", "peerNetwork": "default"}); err != nil {
		t.Fatal(err)
	}
	if _, err := z.Create(ctx, project, map[string]string{"zoneType": "public", "name": "pub", "dnsName": "example.com", "logging": "true"}); err != nil {
		t.Fatal(err)
	}
	api := screen.svc.cloudDNS.api
	if f, _ := api.GetZone(project, "fwd"); f.ForwardingConfig == nil || len(f.ForwardingConfig.TargetNameServers) != 2 ||
		f.ForwardingConfig.TargetNameServers[1].Ipv6Address != "fd00::53" || f.ForwardingConfig.TargetNameServers[0].ForwardingPath != "private" {
		t.Fatalf("forwarding zone: %+v", f.ForwardingConfig)
	}
	if pz, _ := api.GetZone(project, "peer"); pz.PeeringConfig == nil || !strings.HasSuffix(pz.PeeringConfig.TargetNetwork.NetworkUrl, "/networks/default") {
		t.Fatalf("peering zone: %+v", pz.PeeringConfig)
	}
	if pz, _ := api.GetZone(project, "pub"); !pz.CloudLoggingConfig.EnableLogging {
		t.Fatal("logging not set")
	}
	if got := vpcActionIDs(z.DetailActions(ctx, project, []string{"fwd"})); got != "edit,delete" {
		t.Errorf("a forwarding zone's actions = %s", got)
	}
	if err := z.ActAt(ctx, project, []string{"fwd"}, "edit", map[string]string{"networks": "default", "targets": "10.1.0.3"}); err != nil {
		t.Fatal(err)
	}
	if f, _ := api.GetZone(project, "fwd"); len(f.ForwardingConfig.TargetNameServers) != 1 || f.ForwardingConfig.TargetNameServers[0].ForwardingPath != "" {
		t.Fatalf("edited targets: %+v", f.ForwardingConfig.TargetNameServers)
	}
	d, _ := z.Detail(ctx, project, []string{"peer"})
	if !strings.Contains(fmtProps(d), "Peer network=default") {
		t.Errorf("peering zone details: %s", fmtProps(d))
	}

	pp := cloudDNSPoliciesProvider{screen}
	if got := vpcFieldNames(pp.CreateFormFor(ctx, project)); got != "name,description,inbound,logging,alternative,outboundEndpoints,dns64,networks" {
		t.Fatalf("Create policy fields = %s", got)
	}
	if _, err := pp.Create(ctx, project, map[string]string{"name": "pol", "inbound": "true", "logging": "true",
		"alternative": "10.0.0.2\n8.8.8.8 (private)", "networks": "default"}); err != nil {
		t.Fatal(err)
	}
	if _, err := pp.Create(ctx, project, map[string]string{"name": "pol2", "networks": "default"}); err == nil {
		t.Fatal("a second policy on one network")
	}
	l, err := pp.List(ctx, project)
	if err != nil {
		t.Fatal(err)
	}
	row := vpcRow(l, "pol")
	if row == nil || row.Fields["Inbound query forwarding"] != "On" || row.Fields["Logs"] != "On" || row.Fields["In use by"] != "default" ||
		row.Fields["Alternative DNS servers"] != "10.0.0.2\n8.8.8.8 (private)" {
		t.Fatalf("policy row = %+v", row)
	}
	pd, _ := pp.Detail(ctx, project, []string{"pol"})
	if use := dnsSection(pd, "inuseby"); use == nil || len(use.Listing.Items) != 1 || use.Listing.Items[0].Name != "default" {
		t.Fatalf("In use by: %+v", use)
	}
	if got := vpcActionIDs(pp.DetailActions(ctx, project, []string{"pol"})); got != "edit,delete" {
		t.Errorf("policy actions = %s", got)
	}
	if err := pp.ActAt(ctx, project, []string{"pol"}, "delete", nil); err == nil {
		t.Fatal("a bound policy was deleted")
	}
	if err := pp.ActAt(ctx, project, []string{"pol"}, "edit", map[string]string{"description": "x", "networks": ""}); err != nil {
		t.Fatal(err)
	}
	if pol, _ := api.GetPolicy(project, "pol"); len(pol.Networks) != 0 || pol.EnableLogging || pol.AlternativeNameServerConfig != nil {
		t.Fatalf("edited policy: %+v", pol)
	}
	if err := pp.ActAt(ctx, project, []string{"pol"}, "delete", nil); err != nil {
		t.Fatal(err)
	}

	rp := cloudDNSResponsePoliciesProvider{screen}
	if _, err := rp.Create(ctx, project, map[string]string{"name": "rp", "description": "d", "networks": "default"}); err != nil {
		t.Fatal(err)
	}
	if err := rp.ActAt(ctx, project, []string{"rp"}, "addrule", map[string]string{"ruleName": "wild", "dnsName": "*.googleapis.com", "action": "local",
		"type": "A", "ttl": "300", "rrdatas": "199.36.153.4\n199.36.153.5"}); err != nil {
		t.Fatal(err)
	}
	if err := rp.ActAt(ctx, project, []string{"rp"}, "addrule", map[string]string{"ruleName": "www", "dnsName": "www.googleapis.com.", "action": "passthru"}); err != nil {
		t.Fatal(err)
	}
	rd, _ := rp.Detail(ctx, project, []string{"rp"})
	rules := dnsSection(rd, "rules")
	if rules == nil || len(rules.Listing.Items) != 2 || vpcActionIDs(rules.Actions) != "addrule" {
		t.Fatalf("rules: %+v", rules)
	}
	if w := rules.Listing.Items[1]; w.Name != "www" || w.Fields["Action"] != "Passthru" || vpcActionIDs(w.Actions) != "editrule,deleterule" {
		t.Fatalf("www rule: %+v", w)
	}
	if got := vpcActionIDs(rp.DetailActions(ctx, project, []string{"rp", "wild"})); got != "editrule,deleterule" {
		t.Errorf("rule actions = %s", got)
	}
	if err := rp.ActAt(ctx, project, []string{"rp", "www"}, "editrule", map[string]string{"dnsName": "www.googleapis.com", "action": "local",
		"type": "CNAME", "ttl": "60", "rrdatas": "restricted.googleapis.com."}); err != nil {
		t.Fatal(err)
	}
	if r, _ := api.GetRule(project, "rp", "www"); r.Behavior != "" || r.LocalData.LocalDatas[0].Type != "CNAME" {
		t.Fatalf("edited rule: %+v", r)
	}
	if err := rp.ActAt(ctx, project, []string{"rp"}, "delete", nil); err == nil {
		t.Fatal("a response policy with rules was deleted")
	}
	for _, r := range []string{"wild", "www"} {
		if err := rp.ActAt(ctx, project, []string{"rp", r}, "deleterule", nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := rp.ActAt(ctx, project, []string{"rp"}, "edit", map[string]string{"description": "d", "networks": ""}); err != nil {
		t.Fatal(err)
	}
	if err := rp.ActAt(ctx, project, []string{"rp"}, "delete", nil); err != nil {
		t.Fatal(err)
	}
}

func fmtProps(d console.Detail) string {
	var out []string
	for _, s := range d.Sections {
		for _, g := range s.Groups {
			for _, p := range g.Properties {
				out = append(out, p.Label+"="+p.Value)
			}
		}
	}
	return strings.Join(out, "; ")
}
