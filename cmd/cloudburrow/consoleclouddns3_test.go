package main

import (
	"context"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/console"
)

// TestConsoleCloudDNSRound3 (#2350, round 3): a public zone's DNSSEC and
// Registrar setup, a managed reverse lookup zone, a record set's weighted
// round robin and geo-based routing policies, a zone's Permissions, DNS64
// on a server policy, and the Outbound endpoints tab.
func TestConsoleCloudDNSRound3(t *testing.T) {
	ctx := context.Background()
	screen := computeConsoleFixture(t)
	const project = "dns-2350c"
	p := cloudDNSProvider{screen}
	api := screen.svc.cloudDNS.api
	if _, err := p.Create(ctx, project, map[string]string{"zoneType": "public", "name": "signed", "dnsName": "signed.example", "dnssec": "on"}); err != nil {
		t.Fatal(err)
	}
	l, _ := p.List(ctx, project)
	if r := vpcRow(l, "signed"); r == nil || r.Fields["DNSSEC"] != "On" {
		t.Fatalf("signed row: %+v", r)
	}
	d, _ := p.Detail(ctx, project, []string{"signed"})
	reg := dnsSection(d, "registrar")
	if reg == nil || len(reg.Listing.Items) != 2 {
		t.Fatalf("registrar setup: %+v", reg)
	}
	ds := ""
	for _, it := range reg.Listing.Items {
		if it.Fields["Key type"] == "Key signing" {
			ds = it.Fields["DS record"]
		}
	}
	if !strings.HasPrefix(ds, "signed.example. DS ") || !strings.Contains(ds, " 8 2 ") {
		t.Errorf("DS record: %q", ds)
	}
	// DNSSEC off from the zone's Edit.
	if err := p.ActAt(ctx, project, []string{"signed"}, "edit", map[string]string{"description": "", "dnssec": "off"}); err != nil {
		t.Fatal(err)
	}
	if z, _ := api.GetZone(project, "signed"); z.DnssecConfig.State != "off" {
		t.Errorf("after Edit: %+v", z.DnssecConfig)
	}

	// A managed reverse lookup zone takes no records.
	if _, err := p.Create(ctx, project, map[string]string{"zoneType": "private", "privateKind": "reverse", "name": "rev",
		"dnsName": "10.in-addr.arpa", "networks": "default"}); err != nil {
		t.Fatal(err)
	}
	if z, _ := api.GetZone(project, "rev"); z.ReverseLookupConfig == nil {
		t.Fatal("not a managed reverse lookup zone")
	}
	if got := vpcActionIDs(p.DetailActions(ctx, project, []string{"rev"})); got != "edit,delete" {
		t.Errorf("a reverse zone's actions = %s", got)
	}

	// Routing policies.
	if _, err := p.Create(ctx, project, map[string]string{"zoneType": "private", "name": "priv", "dnsName": "corp.internal", "networks": "default"}); err != nil {
		t.Fatal(err)
	}
	if err := p.ActAt(ctx, project, []string{"priv"}, "addrecord", map[string]string{"dnsName": "wrr", "type": "A", "ttl": "30",
		"routingPolicy": "wrr", "policyItems": "100: 10.0.0.1, 10.0.0.2\n0: 10.0.0.3"}); err != nil {
		t.Fatal(err)
	}
	if err := p.ActAt(ctx, project, []string{"priv"}, "addrecord", map[string]string{"dnsName": "geo", "type": "A", "ttl": "30",
		"routingPolicy": "geo", "policyItems": "us-central1: 10.1.0.1\neurope-west1: 10.1.0.2", "fencing": "true"}); err != nil {
		t.Fatal(err)
	}
	if err := p.ActAt(ctx, project, []string{"priv"}, "addrecord", map[string]string{"dnsName": "bad", "type": "A", "ttl": "30",
		"routingPolicy": "geo", "policyItems": "mars-1: 10.1.0.1"}); err == nil {
		t.Error("a geo item outside any region was taken")
	}
	r, err := api.GetRecordSet(project, "priv", "wrr.corp.internal.", "A")
	if err != nil || r.RoutingPolicy == nil || len(r.RoutingPolicy.Wrr.Items) != 2 || r.RoutingPolicy.Wrr.Items[1].Weight != 0 {
		t.Fatalf("wrr: %+v %v", r, err)
	}
	d, _ = p.Detail(ctx, project, []string{"priv"})
	for _, it := range dnsSection(d, "records").Listing.Items {
		switch it.Name {
		case "wrr.corp.internal.":
			if it.Fields["Routing policy"] != "Weighted round robin" || it.Fields["Data"] != "100: 10.0.0.1, 10.0.0.2\n0: 10.0.0.3" {
				t.Errorf("wrr row: %+v", it.Fields)
			}
		case "geo.corp.internal.":
			if it.Fields["Routing policy"] != "Geo-based (fenced)" {
				t.Errorf("geo row: %+v", it.Fields)
			}
		}
	}
	// Edit keeps the policy as the form gives it back.
	if err := p.ActAt(ctx, project, []string{"priv", "wrr.corp.internal.", "A"}, "editrecord", map[string]string{"ttl": "60",
		"routingPolicy": "wrr", "policyItems": "5: 10.0.0.9"}); err != nil {
		t.Fatal(err)
	}
	if r, _ := api.GetRecordSet(project, "priv", "wrr.corp.internal.", "A"); r.Ttl != 60 || len(r.RoutingPolicy.Wrr.Items) != 1 {
		t.Errorf("after Edit: %+v", r)
	}

	// Permissions.
	if p.PolicyOn(ctx, []string{"priv"}) == nil {
		t.Fatal("no Permissions tab")
	}
	pol, err := p.GetPolicy(ctx, project, []string{"priv"})
	if err != nil {
		t.Fatal(err)
	}
	pol.Bindings = append(pol.Bindings, console.Binding{Role: "roles/dns.reader", Members: []string{"user:a@example.com"}})
	if err := p.SetPolicy(ctx, project, []string{"priv"}, pol); err != nil {
		t.Fatal(err)
	}
	if got, _ := p.GetPolicy(ctx, project, []string{"priv"}); len(got.Bindings) != 1 || got.Bindings[0].Role != "roles/dns.reader" {
		t.Errorf("policy: %+v", got)
	}
	if held, err := p.TestPermissions(ctx, project, []string{"priv"}, []string{"dns.managedZones.get"}); err != nil || len(held) != 1 {
		t.Errorf("test: %v %v", held, err)
	}

	// DNS64 on a server policy.
	pp := cloudDNSPoliciesProvider{screen}
	if _, err := pp.Create(ctx, project, map[string]string{"name": "six", "dns64": "true", "networks": "default"}); err != nil {
		t.Fatal(err)
	}
	if pol, _ := api.GetPolicy(project, "six"); pol.Dns64Config == nil || !pol.Dns64Config.Scope.AllQueries {
		t.Errorf("DNS64: %+v", pol.Dns64Config)
	}

	// Outbound endpoints: a proxy-only subnet's address.
	if _, err := screen.call("POST", project, "regions/us-central1/subnetworks", nil, map[string]any{"name": "proxy", "network": "global/networks/default",
		"ipCidrRange": "10.10.0.0/23", "purpose": "REGIONAL_MANAGED_PROXY", "role": "ACTIVE"}); err != nil {
		t.Fatal(err)
	}
	op := cloudDNSOutboundProvider{screen}
	if got := vpcFieldNames(op.CreateFormFor(ctx, project)); got != "name,region,network,subnetwork,endpointIp,description" {
		t.Errorf("Create outbound endpoint fields = %s", got)
	}
	if _, err := op.Create(ctx, project, map[string]string{"name": "oe", "region": "us-central1", "network": "default", "subnetwork": "proxy"}); err != nil {
		t.Fatal(err)
	}
	ol, err := op.List(ctx, project)
	if err != nil || len(ol.Items) != 1 || !strings.HasPrefix(ol.Items[0].Fields["Endpoint IP"], "10.10.") {
		t.Fatalf("outbound endpoints: %+v %v", ol.Items, err)
	}
	if err := op.ActAt(ctx, project, []string{"us-central1", "oe"}, "delete", nil); err != nil {
		t.Fatal(err)
	}
}
