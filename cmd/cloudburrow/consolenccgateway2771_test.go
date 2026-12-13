package main

import (
	"context"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/service/compute"
	"github.com/cloudburrow/cloudburrow/internal/service/networkconnectivity"
)

// TestConsoleNCCGateway2771 (#2771): an NCC Gateway spoke from Add spokes,
// its details page's Advertised routes tab, and the Add routes, Edit
// route and Delete routes actions Google's Spoke details page has.
func TestConsoleNCCGateway2771(t *testing.T) {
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
	hubs := nccHubsProvider{computeScreen{svc: svc}}
	spokes := nccSpokesProvider{computeScreen{svc: svc}}
	if _, err := hubs.Create(ctx, "nccg", map[string]string{"name": "hub1", "topology": "MESH"}); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, o := range spokes.CreateFormFor(ctx, "nccg")[3].Options {
		found = found || o == "gateway"
	}
	if !found {
		t.Fatal("Add spokes offers no NCC Gateway spoke type")
	}
	if _, err := spokes.Create(ctx, "nccg", map[string]string{"hub": "hub1", "name": "gw", "type": "gateway", "region": "us-central1",
		"capacity": "1g", "reservations": "10.250.0.0/23"}); err != nil {
		t.Fatal(err)
	}
	path := []string{"nccg", "us-central1", "gw"}
	ids := func() map[string]bool {
		out := map[string]bool{}
		for _, a := range spokes.DetailActions(ctx, "nccg", path) {
			out[a.ID] = true
		}
		return out
	}
	if a := ids(); !a["addRoutes"] || a["deleteRoutes"] {
		t.Fatalf("actions before any route: %v", a)
	}
	if err := spokes.ActAt(ctx, "nccg", path, "addRoutes", map[string]string{"routes": "r1 10.60.0.0/16 200\nr2 192.168.9.9", "advertiseToHub": "true"}); err != nil {
		t.Fatal(err)
	}
	if err := spokes.ActAt(ctx, "nccg", path, "addRoutes", map[string]string{"routes": "r3 10.60.0.1/16"}); err == nil {
		t.Fatal("a range with host bits was added")
	}
	d, err := spokes.Detail(ctx, "nccg", path)
	if err != nil || len(d.Sections) != 2 || d.Sections[1].Label != "Advertised routes" {
		t.Fatalf("detail: %+v, %v", d, err)
	}
	rows := map[string]map[string]string{}
	for _, r := range d.Sections[1].Listing.Items {
		rows[r.Name] = r.Fields
	}
	if rows["r1"]["Priority"] != "200" || rows["r1"]["Recipient"] != "Advertise to hub" || rows["r2"]["IP range"] != "192.168.9.9/32" || rows["r2"]["Priority"] != "100" {
		t.Fatalf("routes: %v", rows)
	}
	if err := spokes.ActAt(ctx, "nccg", path, "editRoute", map[string]string{"route": "r1", "priority": "7"}); err != nil {
		t.Fatal(err)
	}
	if err := spokes.ActAt(ctx, "nccg", path, "editRoute", map[string]string{"route": "r1", "priority": "70000"}); err == nil {
		t.Fatal("priority 70000 was accepted")
	}
	if err := spokes.ActAt(ctx, "nccg", path, "deleteRoutes", map[string]string{"routes": "r1, r2"}); err != nil {
		t.Fatal(err)
	}
	if d, _ := spokes.Detail(ctx, "nccg", path); len(d.Sections[1].Listing.Items) != 0 {
		t.Fatalf("routes left: %+v", d.Sections[1].Listing.Items)
	}
	if err := spokes.Edit(ctx, "nccg", path, map[string]string{"capacity": "10g"}); err != nil {
		t.Fatal(err)
	}
	d, _ = spokes.Detail(ctx, "nccg", path)
	if props := d.Sections[0].Groups[0].Properties; props[len(props)-1].Label != "Capacity" || props[len(props)-1].Value != "10 Gbps" {
		t.Fatalf("capacity after Edit: %+v", props[len(props)-1])
	}
}
