package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/compute"
)

// TestConsoleBGPSessionRoutes2412 (#2412): the Cloud Router page's BGP
// sessions tab lists a router appliance session, which opens its BGP
// session details page (also from the router's BGP sessions section);
// before the session is up its Advertised and Learned routes are empty,
// then they list the session's routes with AS path, origin, MED and
// communities, from listBgpRoutes.
func TestConsoleBGPSessionRoutes2412(t *testing.T) {
	ctx := context.Background()
	screen := computeVMConsoleFixture(t)
	api := screen.svc.api
	const project, region, zone = "bgp-2412", "us-central1", "us-central1-a"
	must := func(method, path string, body map[string]any) map[string]any {
		t.Helper()
		out, err := api.Call(method, project, path, nil, body)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		return out
	}
	must("POST", "zones/"+zone+"/instances", map[string]any{"name": "appliance", "machineType": "zones/" + zone + "/machineTypes/e2-small",
		"canIpForward":      true,
		"disks":             []any{map[string]any{"boot": true, "initializeParams": map[string]any{"sourceImage": "projects/debian-cloud/global/images/family/debian-12"}}},
		"networkInterfaces": []any{map[string]any{"network": "global/networks/default"}}})
	settle(t, screen, project)
	inst := must("GET", "zones/"+zone+"/instances/appliance", nil)
	aip := vpcStr(vmMaps(inst, "networkInterfaces")[0], "networkIP")
	must("POST", "regions/"+region+"/routers", map[string]any{"name": "r1", "network": "global/networks/default", "bgp": map[string]any{"asn": 64514.0},
		"interfaces": []any{map[string]any{"name": "if0", "subnetwork": "regions/" + region + "/subnetworks/default", "privateIpAddress": "10.128.0.250"}},
		"bgpPeers": []any{map[string]any{"name": "p0", "interfaceName": "if0", "peerAsn": 65001.0, "advertisedRoutePriority": 150.0,
			"routerApplianceInstance": "zones/" + zone + "/instances/appliance"}}})
	must("POST", "regions/"+region+"/routers", map[string]any{"name": "r2", "network": "global/networks/default", "bgp": map[string]any{"asn": 64515.0}})

	if d, _ := (computeRoutersProvider{screen}).Detail(ctx, project, []string{region, "r2"}); !strings.Contains(d.Sections[1].Unavailable, "Configure BGP session") {
		t.Fatalf("a router without sessions: %+v", d.Sections[1])
	}
	tab := computeBGPSessionsProvider{screen}
	l, err := tab.List(ctx, project)
	if err != nil || len(l.Items) != 1 || strings.Join(l.Columns, ",") != "BGP session status,Cloud Router,Region,Network,Peer ASN,Cloud Router BGP IP,BGP peer IP" {
		t.Fatalf("BGP sessions tab = %+v %v", l, err)
	}
	row := l.Items[0]
	href := "/hybrid/routers/list/us-central1/r1/bgpSessions/p0?project=bgp-2412"
	if row.Name != "p0" || row.Fields["BGP session status"] != "Down" || row.Fields["Cloud Router"] != "r1" || row.Fields["Peer ASN"] != "65001" || row.Link != href {
		t.Fatalf("session row = %+v", row)
	}
	routers := computeRoutersProvider{screen}
	d, _ := routers.Detail(ctx, project, []string{region, "r1"})
	if s := d.Sections[1]; s.ID != "bgp" || s.Unavailable != "" || len(s.Listing.Items) != 1 || s.Listing.Items[0].Link != href {
		t.Fatalf("the router's BGP sessions = %+v", s)
	}
	path := []string{region, "r1", bgpSessionsTab, "p0"}
	sectionOf := func(d console.Detail, id string) console.Section {
		t.Helper()
		for _, s := range d.Sections {
			if s.ID == id {
				return s
			}
		}
		t.Fatalf("no section %s in %+v", id, d)
		return console.Section{}
	}
	d, _ = routers.Detail(ctx, project, path)
	if d.Unavailable != "" || d.Heading != "BGP session details" || d.Title != "p0" || len(d.Sections) != 3 {
		t.Fatalf("session page = %+v", d)
	}
	props := map[string]string{}
	for _, p := range d.Sections[0].Groups[0].Properties {
		props[p.Label] = p.Value
	}
	if props["Cloud Router"] != "r1" || props["BGP session status"] != "Down" || props["Advertised route priority (MED)"] != "150" || props["Interface"] != "if0" {
		t.Fatalf("session details = %+v", props)
	}
	for _, id := range []string{"advertised", "learned"} {
		if s := sectionOf(d, id); s.Unavailable != "" || len(s.Listing.Items) != 0 || s.Listing.NameColumn != "Destination prefix" {
			t.Fatalf("%s before the session is up = %+v", id, s)
		}
	}

	key := api.BGPSpeakers()[0].Key
	api.SetBGPState(key, compute.BGPState{Neighbors: []compute.BGPNeighbor{{Address: aip, State: 6, Up: time.Now().Add(-time.Minute),
		Learned: []compute.BGPRoute{
			{Prefix: "192.168.77.0/24", NextHop: aip, MED: 50, ASPath: []uint32{65001}, Origin: 0, Communities: []uint32{65001<<16 | 100}},
			{Prefix: "192.168.78.0/24", NextHop: aip, MED: -1, ASPath: []uint32{65001, 4200000001}, Origin: 2},
		},
		Advertised: []compute.BGPRoute{{Prefix: "10.128.0.0/20", NextHop: "10.128.0.250", MED: 150, ASPath: []uint32{64514}, Origin: 2}},
	}}})
	d, _ = routers.Detail(ctx, project, path)
	learned := sectionOf(d, "learned").Listing
	if len(learned.Items) != 2 || strings.Join(learned.Columns, ",") != "AS path,Origin,MED,Communities" {
		t.Fatalf("learned routes = %+v", learned)
	}
	if r := learned.Items[0]; r.Name != "192.168.77.0/24" || r.Fields["AS path"] != "65001" || r.Fields["Origin"] != "IGP" || r.Fields["MED"] != "50" ||
		r.Fields["Communities"] != "65001:100" {
		t.Fatalf("learned route = %+v", r)
	}
	if r := learned.Items[1]; r.Fields["AS path"] != "65001 4200000001" || r.Fields["Origin"] != "Incomplete" || r.Fields["MED"] != "—" || r.Fields["Communities"] != "—" {
		t.Fatalf("second learned route = %+v", r)
	}
	adv := sectionOf(d, "advertised").Listing
	if len(adv.Items) != 1 || adv.Items[0].Name != "10.128.0.0/20" || adv.Items[0].Fields["MED"] != "150" || adv.Items[0].Fields["AS path"] != "64514" {
		t.Fatalf("advertised routes = %+v", adv)
	}
	if l, _ = tab.List(ctx, project); l.Items[0].Fields["BGP session status"] != "Up" {
		t.Fatalf("the session up: %+v", l.Items[0])
	}
	if d, _ = routers.Detail(ctx, project, []string{region, "r1", bgpSessionsTab, "nope"}); !strings.Contains(d.Unavailable, "no BGP session nope") {
		t.Fatalf("no such session: %+v", d)
	}
	if acts := routers.DetailActions(ctx, project, path); len(acts) != 0 {
		t.Fatalf("a session page's actions = %+v", acts)
	}
}
