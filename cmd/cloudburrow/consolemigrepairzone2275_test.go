package main

import (
	"context"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/compute"
)

// A regional group's repair in another zone in the console (#2275):
// Create instance group's "Allow repair of VMs in an alternate zone"
// (shown for Multiple zones) makes a Balanced group with
// onRepair.allowChangingZone YES; Details show it as Change zone during VM
// instance repair and the Standby pool's Stopped VMs and Suspended VMs;
// Edit autohealing offers it for the regional group only and turns it
// off; the API's refusal (the Even shape) is shown.
func TestConsoleMIGRepairZone2275(t *testing.T) {
	ctx := context.Background()
	api, err := compute.New(compute.Options{VMs: consoleFakeVMs{}, UpdateEvery: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if err := api.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = api.Stop(context.Background()) })
	s := computeScreen{svc: &computeService{api: api}}
	const project = "c2275"
	if _, err := s.call("POST", project, "global/instanceTemplates", nil, map[string]any{"name": "tpl", "properties": map[string]any{"machineType": "e2-small",
		"disks":             []any{map[string]any{"boot": true, "autoDelete": true, "initializeParams": map[string]any{"sourceImage": "projects/debian-cloud/global/images/family/debian-12"}}},
		"networkInterfaces": []any{map[string]any{"network": "global/networks/default"}}}}); err != nil {
		t.Fatal(err)
	}
	settle(t, s, project)
	groups := computeGroupsProvider{s}
	var field *console.Field
	for _, f := range groups.CreateFormFor(ctx, project) {
		if f.Name == "allowChangingZone" {
			f := f
			field = &f
		}
	}
	if field == nil || field.Label != "Allow repair of VMs in an alternate zone" || field.Type != "checkbox" || field.Section != "Action on failure" ||
		field.ShowWhen != "locationType="+groupMultipleZones || field.Default != "false" {
		t.Fatalf("Allow repair of VMs in an alternate zone field: %+v", field)
	}
	create := func(name, shape string) error {
		_, err := groups.Create(ctx, project, map[string]string{"kind": groupManaged, "name": name, "template": "global/tpl",
			"locationType": groupMultipleZones, "region": "us-central1", "zones": "us-central1-a,us-central1-b", "targetShape": shape,
			"autoscaling": autoscaleOff, "size": "0", "forceUpdateOnRepair": "YES", "allowChangingZone": "true"})
		return err
	}
	if err := create("even", "EVEN"); err == nil {
		t.Fatal("an Even group repairing in another zone was made")
	}
	if err := create("g", "BALANCED"); err != nil {
		t.Fatal(err)
	}
	settle(t, s, project)
	path := []string{"us-central1", "g"}
	props := func(heading string) map[string]string {
		d, err := groups.Detail(ctx, project, path)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for _, sec := range d.Sections {
			for _, g := range sec.Groups {
				if g.Heading == heading {
					for _, p := range g.Properties {
						out[p.Label] = p.Value
					}
				}
			}
		}
		return out
	}
	if p := props("Instance lifecycle"); p["Change zone during VM instance repair"] != "Allow repair of VMs in an alternate zone" ||
		p["Updates during VM instance repair"] != "Update the instance configuration" {
		t.Fatalf("Instance lifecycle = %v", p)
	}
	if p := props("Standby pool"); p["Stopped VMs"] != "0" || p["Suspended VMs"] != "0" {
		t.Fatalf("Standby pool = %v", p)
	}
	edit := func(p []string) *console.Action {
		for _, a := range groups.DetailActions(ctx, project, p) {
			if a.ID == "editautohealing" {
				return &a
			}
		}
		return nil
	}
	a := edit(path)
	if a == nil || vpcField(a.Fields, "allowChangingZone") == nil || vpcField(a.Fields, "allowChangingZone").Default != "true" {
		t.Fatalf("Edit autohealing of the regional group: %+v", a)
	}
	if err := groups.ActAt(ctx, project, path, "editautohealing", map[string]string{"healthCheck": noHealthCheck, "allowChangingZone": "false"}); err != nil {
		t.Fatal(err)
	}
	if p := props("Instance lifecycle"); p["Change zone during VM instance repair"] != "Repair in the original zone" {
		t.Fatalf("after Edit autohealing: %v", p)
	}
	// A zonal group has no such choice.
	if _, err := groups.Create(ctx, project, map[string]string{"kind": groupManaged, "name": "z", "template": "global/tpl",
		"locationType": groupSingleZone, "zone": "us-central1-a", "autoscaling": autoscaleOff, "size": "0", "allowChangingZone": "true"}); err != nil {
		t.Fatalf("a zonal group with the hidden checkbox sent: %v", err)
	}
	settle(t, s, project)
	if a := edit([]string{"us-central1-a", "z"}); a == nil || vpcField(a.Fields, "allowChangingZone") != nil {
		t.Fatalf("Edit autohealing of a zonal group: %+v", a)
	}
	if _, ok := props("Instance lifecycle")["Change zone during VM instance repair"]; !ok {
		t.Fatal("the regional group lost its Change zone row")
	}
}
