package main

import (
	"context"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/service/compute"
)

// A VPC network's Private services access tab (#2476), as Google's: its
// Allocated IP ranges for services and Private connections to services
// tabs; Create connection, offered while the network has none, makes
// Service Networking's connection through services.connections.create's
// path, so Cloud SQL and AlloyDB then see the range; afterwards the
// connection is listed and Create connection is no longer offered. A
// producer sees a range only once it is connected.
func TestConsoleVPCPrivateConnections2476(t *testing.T) {
	ctx := context.Background()
	screen := computeConsoleFixture(t)
	p := computeNetworksProvider{screen}
	const project = "psa-console"
	api := screen.api()
	if _, err := api.Call("POST", project, "global/addresses", nil, map[string]any{"name": "svc-range", "addressType": "INTERNAL",
		"purpose": "VPC_PEERING", "address": "10.40.0.0", "prefixLength": 20.0, "network": "global/networks/default"}); err != nil {
		t.Fatal(err)
	}
	rel := "projects/" + project + "/global/networks/default"
	producer := connectedNetworks{api}
	if len(producer.AllocatedRanges(rel)) != 0 {
		t.Error("a producer sees a range that has no connection")
	}
	tab := func() map[string][]string {
		t.Helper()
		d, err := p.Detail(ctx, project, []string{"default"})
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range d.Sections {
			if s.ID != "psa" {
				continue
			}
			out := map[string][]string{}
			for _, sub := range s.Tabs {
				for _, it := range sub.Listing.Items {
					out[sub.Label] = append(out[sub.Label], it.Name+"="+it.Fields["Assigned allocation"])
				}
			}
			for _, a := range s.Actions {
				out["actions"] = append(out["actions"], a.Label)
			}
			return out
		}
		t.Fatal("no Private services access tab")
		return nil
	}
	got := tab()
	if strings.Join(got["Allocated IP ranges for services"], ",") != "svc-range=" || len(got["Private connections to services"]) != 0 ||
		strings.Join(got["actions"], ",") != "Create connection" {
		t.Errorf("before: %v", got)
	}
	if err := p.ActAt(ctx, project, []string{"default"}, "psaconnect", map[string]string{"ranges": "nope"}); err == nil {
		t.Error("Create connection took a range that is not allocated")
	}
	if err := p.ActAt(ctx, project, []string{"default"}, "psaconnect", map[string]string{"producer": "Google Cloud Platform", "ranges": "svc-range"}); err != nil {
		t.Fatal(err)
	}
	got = tab()
	if strings.Join(got["Private connections to services"], ",") != compute.ServiceNetworkingPeering+"=svc-range" || len(got["actions"]) != 0 {
		t.Errorf("after: %v", got)
	}
	if _, ok := producer.AllocatedRanges(rel)["svc-range"]; !ok {
		t.Error("a producer does not see the connected range")
	}
	if strings.Contains(vpcActionIDs(p.DetailActions(ctx, project, []string{"default"})), "psaconnect") {
		t.Error("Create connection is still offered on a connected network")
	}
}
