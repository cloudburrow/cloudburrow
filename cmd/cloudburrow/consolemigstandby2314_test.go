package main

import (
	"context"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/compute"
)

// heldBootVMs is consoleFakeVMs whose boots wait for the test.
type heldBootVMs struct {
	consoleFakeVMs
	boot chan struct{}
}

func (h heldBootVMs) Start(ctx context.Context, _ compute.VMSpec) error {
	select {
	case <-h.boot:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// A standby pool VM being made in the console (#2314): the group page's
// VM instances list a pool VM the group is still making (PROVISIONING)
// with Current action Creating, its Status Not stable (Creating 2) and
// Target size 0, as listManagedInstances and the group's currentActions
// have them ("a new VM is created with the intended target state of
// SUSPENDED or TERMINATED", suspended-and-stopped-vms-in-mig, read
// 2026-11-30); once booted and stopped or suspended, None and Stable.
func TestConsoleMIGStandbyPoolBeingMade2314(t *testing.T) {
	ctx := context.Background()
	vms := heldBootVMs{boot: make(chan struct{})}
	api, err := compute.New(compute.Options{VMs: vms, UpdateEvery: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if err := api.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = api.Stop(context.Background()) })
	s := computeScreen{svc: &computeService{api: api}}
	const project = "c2314"
	if _, err := s.call("POST", project, "global/instanceTemplates", nil, map[string]any{"name": "tpl", "properties": map[string]any{"machineType": "e2-small",
		"disks":             []any{map[string]any{"boot": true, "autoDelete": true, "initializeParams": map[string]any{"sourceImage": "projects/debian-cloud/global/images/family/debian-12"}}},
		"networkInterfaces": []any{map[string]any{"network": "global/networks/default"}}}}); err != nil {
		t.Fatal(err)
	}
	settle(t, s, project)
	if _, err := s.call("POST", project, "zones/us-central1-a/instanceGroupManagers", nil, map[string]any{"name": "g", "baseInstanceName": "g",
		"instanceTemplate": "global/instanceTemplates/tpl", "targetSize": 0.0, "targetStoppedSize": 1.0, "targetSuspendedSize": 1.0,
		"standbyPolicy": map[string]any{"mode": "SCALE_OUT_POOL", "initialDelaySec": 0.0}}); err != nil {
		t.Fatal(err)
	}
	groups := computeGroupsProvider{s}
	page := func() (map[string]string, []console.Resource) {
		d, err := groups.Detail(ctx, project, []string{"us-central1-a", "g"})
		if err != nil {
			t.Fatal(err)
		}
		props := map[string]string{}
		var items []console.Resource
		for _, sec := range d.Sections {
			if sec.ID == "overview" {
				items = sec.Listing.Items
			}
			for _, g := range sec.Groups {
				for _, p := range g.Properties {
					props[p.Label] = p.Value
				}
			}
		}
		return props, items
	}
	until := func(what string, ok func(map[string]string, []console.Resource) bool) {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for {
			p, items := page()
			if ok(p, items) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: %v %+v", what, p, items)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	until("the pool VMs being made", func(p map[string]string, items []console.Resource) bool {
		if len(items) != 2 || p["Status"] != "Not stable (Creating 2)" || p["Target size"] != "0" {
			return false
		}
		for _, it := range items {
			if it.Fields["Status"] != "PROVISIONING" || it.Fields["Current action"] != "Creating" {
				return false
			}
		}
		return true
	})
	close(vms.boot)
	until("the pool at rest", func(p map[string]string, items []console.Resource) bool {
		st := map[string]int{}
		for _, it := range items {
			if it.Fields["Current action"] != "None" {
				return false
			}
			st[it.Fields["Status"]]++
		}
		return p["Status"] == "Stable" && p["Target size"] == "0" && st["TERMINATED"] == 1 && st["SUSPENDED"] == 1
	})
}
