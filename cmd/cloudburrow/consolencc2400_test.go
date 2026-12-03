package main

import (
	"context"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/compute"
	"github.com/cloudburrow/cloudburrow/internal/service/networkconnectivity"
)

// TestConsoleNCC2400 (#2400): Network Connectivity Center's hubs and
// spokes, internal ranges and policy-based routes through the console's
// providers, over a real Compute Engine: Create hub, Add spokes (two VPC
// spokes, the second with an exclude range), the hub's page with its
// spokes and routes, a spoke from another project pending review and
// accepted from its page, Reserve internal range, Create a policy-based
// route, and the deletes.
func TestConsoleNCC2400(t *testing.T) {
	ctx := context.Background()
	api, err := compute.New(compute.Options{})
	if err != nil {
		t.Fatal(err)
	}
	nc, err := networkconnectivity.NewServer(networkconnectivity.Options{Compute: func() networkconnectivity.Compute { return ncCompute{api: api} }})
	if err != nil {
		t.Fatal(err)
	}
	svc := &computeService{api: api, nc: nc}
	call := func(project, method, path string, body map[string]any) {
		t.Helper()
		if _, err := api.Call(method, project, path, nil, body); err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
	}
	for _, n := range []struct{ project, name, cidr string }{{"ncch", "a", "10.1.0.0/24"}, {"ncch", "b", "10.2.0.0/24"}, {"nccq", "c", "10.3.0.0/24"}} {
		call(n.project, "POST", "global/networks", map[string]any{"name": n.name, "autoCreateSubnetworks": false})
		call(n.project, "POST", "regions/us-central1/subnetworks", map[string]any{"name": n.name + "1", "network": "global/networks/" + n.name, "ipCidrRange": n.cidr})
	}
	call("ncch", "POST", "regions/us-central1/subnetworks", map[string]any{"name": "b2", "network": "global/networks/b", "ipCidrRange": "10.2.1.0/24"})

	hubs := nccHubsProvider{computeScreen{svc: svc}}
	spokes := nccSpokesProvider{computeScreen{svc: svc}}
	title, fields := hubs.CreateForm()
	if title != "Create hub" || hubs.CreateSubmit() != "Create" || fields[0].Label != "Hub name" {
		t.Fatalf("Create hub: %q %+v", title, fields)
	}
	if _, err := hubs.Create(ctx, "ncch", map[string]string{"name": "hub1", "description": "d", "topology": "MESH"}); err != nil {
		t.Fatal(err)
	}
	if t2, _ := spokes.CreateForm(); t2 != "Add spokes" {
		t.Fatalf("Add spokes: %q", t2)
	}
	if f := spokes.CreateFormFor(ctx, "ncch"); f[0].Options[0] != "hub1" {
		t.Fatalf("hub choices %v", f[0].Options)
	}
	if _, err := spokes.Create(ctx, "ncch", map[string]string{"hub": "hub1", "name": "sa", "type": "vpc", "network": "a"}); err != nil {
		t.Fatal(err)
	}
	if _, err := spokes.Create(ctx, "ncch", map[string]string{"hub": "hub1", "name": "sb", "type": "vpc", "network": "b", "exclude": "10.2.1.0/24"}); err != nil {
		t.Fatal(err)
	}
	if _, err := spokes.Create(ctx, "ncch", map[string]string{"hub": "hub1", "name": "again", "type": "vpc", "network": "a"}); err == nil {
		t.Error("a network was a spoke twice")
	}
	l, err := hubs.List(ctx, "ncch")
	if err != nil || len(l.Items) != 1 || l.Items[0].Fields["Spokes"] != "2" || l.Items[0].Fields["Topology"] != "Mesh" {
		t.Fatalf("hubs: %+v %v", l, err)
	}
	d, err := hubs.Detail(ctx, "ncch", []string{"hub1"})
	if err != nil || len(d.Sections) != 4 || d.Edit == nil || d.Edit.Label != "Edit hub" {
		t.Fatalf("hub page: %+v %v", d, err)
	}
	// The console draws a listing's name column itself, before its
	// columns: a column of the same name would be drawn twice and the
	// cells shifted.
	for _, sec := range d.Sections {
		noNameColumn(t, "the hub page's "+sec.Label, sec.Listing)
	}
	noNameColumn(t, "hubs", l)
	ranges := map[string]bool{}
	for _, r := range d.Sections[2].Listing.Items {
		ranges[r.Fields["IP range"]] = true
	}
	if !ranges["10.1.0.0/24"] || !ranges["10.2.0.0/24"] || ranges["10.2.1.0/24"] {
		t.Fatalf("route tables: %v", ranges)
	}
	// Another project's spoke: a proposal, accepted from its page.
	if _, err := spokes.Create(ctx, "nccq", map[string]string{"hub": "projects/ncch/locations/global/hubs/hub1", "name": "sc", "type": "vpc", "network": "c"}); err != nil {
		t.Fatal(err)
	}
	sl, _ := spokes.List(ctx, "nccq")
	noNameColumn(t, "spokes", sl)
	if len(sl.Items) != 1 || sl.Items[0].Fields["State"] != "Pending review" {
		t.Fatalf("proposal row: %+v", sl.Items)
	}
	path := sl.Items[0].Target
	acts := spokes.DetailActions(ctx, "nccq", path)
	if len(acts) == 0 || acts[0].Label != "Accept spoke" {
		t.Fatalf("proposal actions %+v", acts)
	}
	if err := spokes.ActAt(ctx, "nccq", path, "accept", nil); err != nil {
		t.Fatal(err)
	}
	if sl, _ = spokes.List(ctx, "nccq"); sl.Items[0].Fields["State"] != "Active" {
		t.Fatalf("accepted row: %+v", sl.Items[0])
	}
	// A spoke's Edit: an exclude range on a spoke of its own project's hub.
	if err := spokes.Edit(ctx, "ncch", []string{"ncch", "global", "sa"}, map[string]string{"description": "x", "exclude": "10.1.0.0/24"}); err != nil {
		t.Fatal(err)
	}
	if sd, _ := spokes.Detail(ctx, "ncch", []string{"ncch", "global", "sa"}); !strings.Contains(propsText(sd.Sections[0].Groups[0].Properties), "10.1.0.0/24") {
		t.Fatalf("edited spoke: %+v", sd)
	}
	if err := hubs.Delete(ctx, "ncch", "hub1"); err == nil {
		t.Error("a hub with spokes was deleted")
	}

	// Internal ranges.
	ir := nccRangesProvider{computeScreen{svc: svc}}
	if _, err := ir.Create(ctx, "ncch", map[string]string{"name": "r1", "network": "a", "reservation": "manual", "ipCidrRange": "10.50.0.0/16",
		"usage": "FOR_VPC", "peering": "FOR_SELF"}); err != nil {
		t.Fatal(err)
	}
	if _, err := ir.Create(ctx, "ncch", map[string]string{"name": "r2", "network": "a", "reservation": "auto", "prefixLength": "24",
		"targets": "10.60.0.0/16", "strategy": "FIRST_AVAILABLE", "usage": "FOR_VPC", "peering": "FOR_SELF"}); err != nil {
		t.Fatal(err)
	}
	rl, _ := ir.List(ctx, "ncch")
	noNameColumn(t, "internal ranges", rl)
	if len(rl.Items) != 2 || rl.Items[1].Fields["IP range"] != "10.60.0.0/24" {
		t.Fatalf("ranges: %+v", rl.Items)
	}
	call("ncch", "POST", "regions/us-central1/subnetworks", map[string]any{"name": "inr", "network": "global/networks/a",
		"reservedInternalRange": "projects/ncch/locations/global/internalRanges/r1"})
	if rd, err := ir.Detail(ctx, "ncch", []string{"r1"}); err != nil || len(rd.Sections[1].Listing.Items) != 1 {
		t.Fatalf("range users: %+v %v", rd, err)
	}
	if err := ir.Delete(ctx, "ncch", "r1"); err == nil {
		t.Error("a range with users was deleted")
	}
	if err := ir.Delete(ctx, "ncch", "r2"); err != nil {
		t.Fatal(err)
	}

	// Policy-based routes.
	pbr := nccPBRProvider{computeScreen{svc: svc}}
	if _, err := pbr.Create(ctx, "ncch", map[string]string{"name": "p1", "network": "a", "priority": "100", "scope": "tags", "tags": "web",
		"protocol": "TCP", "src": "10.1.0.0/24", "dst": "0.0.0.0/0", "hop": "ilb", "ilb": "10.1.0.200"}); err != nil {
		t.Fatal(err)
	}
	pl, _ := pbr.List(ctx, "ncch")
	noNameColumn(t, "policy-based routes", pl)
	if len(pl.Items) != 1 || pl.Items[0].Fields["Applies to"] != "Instances with network tags web" || pl.Items[0].Fields["Warnings"] == "—" {
		t.Fatalf("pbr rows: %+v", pl.Items)
	}
	if err := pbr.Delete(ctx, "ncch", "p1"); err != nil {
		t.Fatal(err)
	}
}

// noNameColumn fails when a listing's columns repeat its name column.
func noNameColumn(t *testing.T, what string, l console.Listing) {
	t.Helper()
	for _, c := range l.Columns {
		if c == l.NameColumn || (l.NameColumn == "" && c == "Name") {
			t.Errorf("%s: the name column %q is among the columns %v", what, c, l.Columns)
		}
	}
}
