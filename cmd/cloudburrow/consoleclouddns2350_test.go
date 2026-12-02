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
	if got := vpcFieldNames(p.CreateFormFor(ctx, project)); got != "zoneType,name,dnsName,description,zoneOption,namespace,networks" {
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
