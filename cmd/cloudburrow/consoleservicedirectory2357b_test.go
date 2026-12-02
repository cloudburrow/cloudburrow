package main

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/resource"
)

// TestConsoleServiceDirectoryRound2_2357 (#2357 round 2): Add endpoint's
// Network, a choice of the project's networks, sets the endpoint's
// network in Service Directory's form; Connect endpoint's Service
// Directory region and Namespace register an endpoint for Google APIs
// there, its page shows them, and the services it registered offer no
// Edit or Delete of their endpoints.
func TestConsoleServiceDirectoryRound2_2357(t *testing.T) {
	ctx := context.Background()
	screen := computeConsoleFixture(t)
	const project = "sd-2357b"
	nsp := serviceDirectoryNamespacesProvider{sdScreen{screen}}
	svp := serviceDirectoryServicesProvider{sdScreen{screen}}
	if _, err := nsp.Create(ctx, project, map[string]string{"region": "us-east1", "name": "shop"}); err != nil {
		t.Fatal(err)
	}
	if _, err := svp.Create(ctx, project, map[string]string{"namespace": "us-east1/shop", "name": "web"}); err != nil {
		t.Fatal(err)
	}
	svcPath := []string{"us-east1", "shop", "web"}
	var add []string
	for _, a := range svp.DetailActions(ctx, project, svcPath) {
		if a.ID == "addendpoint" {
			add = append(add, vpcFieldNames(a.Fields))
			for _, f := range a.Fields {
				if f.Name == "network" && !strings.Contains(strings.Join(f.Options, ","), "default") {
					t.Fatalf("Add endpoint's Network = %v", f.Options)
				}
			}
		}
	}
	if len(add) != 1 || add[0] != "name,address,port,network,annotations" {
		t.Fatalf("Add endpoint fields = %v", add)
	}
	if err := svp.ActAt(ctx, project, svcPath, "addendpoint", map[string]string{"name": "e1", "address": "10.0.0.1", "port": "80", "network": "default"}); err != nil {
		t.Fatal(err)
	}
	d, _ := svp.Detail(ctx, project, svcPath)
	want := "projects/" + strconv.FormatInt(resource.ProjectNumber(project), 10) + "/locations/global/networks/default"
	if row := dnsSection(d, "endpoints").Listing.Items[0]; row.Fields["Network"] != want {
		t.Fatalf("the endpoint's network = %q, want %q", row.Fields["Network"], want)
	}

	// Connect endpoint registers in the namespace and region given.
	eps := computePSCEndpointsProvider{screen}
	if _, err := eps.Create(ctx, project, map[string]string{"target": "all-apis", "name": "apis1", "network": "default", "ipAddress": "10.255.255.254",
		"serviceDirectoryRegion": "us-east1", "serviceDirectoryNamespace": "googleapis"}); err != nil {
		t.Fatal(err)
	}
	ed, err := eps.Detail(ctx, project, []string{"global", "apis1"})
	if err != nil || !strings.Contains(vpcProps(ed), "Service Directory namespace=googleapis") || !strings.Contains(vpcProps(ed), "Service Directory region=us-east1") {
		t.Fatalf("the endpoint's page: %s %v", vpcProps(ed), err)
	}
	storage := []string{"us-east1", "googleapis", "storage-apis1"}
	sd, err := svp.Detail(ctx, project, storage)
	if err != nil || sd.Unavailable != "" || len(dnsSection(sd, "endpoints").Listing.Items) != 1 {
		t.Fatalf("storage-apis1's page: %+v %v", sd, err)
	}
	if row := dnsSection(sd, "endpoints").Listing.Items[0]; row.Fields["IP address"] != "10.255.255.254" || len(row.Actions) != 0 {
		t.Fatalf("a registered endpoint's row: %+v", row)
	}
	if got := vpcActionIDs(svp.DetailActions(ctx, project, append(storage, "default"))); got != "" {
		t.Fatalf("a registered endpoint's actions = %s", got)
	}
	if err := svp.ActAt(ctx, project, storage, "delete", nil); err == nil || !strings.Contains(err.Error(), "forwarding rule") {
		t.Fatalf("the console deleted a registered service: %v", err)
	}
	if err := eps.ActAt(ctx, project, []string{"global", "apis1"}, "delete", nil); err != nil {
		t.Fatal(err)
	}
	if l, _ := nsp.List(ctx, project); vpcRow(l, "googleapis") != nil {
		t.Fatalf("the endpoint's namespace outlived the network's last endpoint: %+v", l.Items)
	}
}
