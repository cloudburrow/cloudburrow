package main

import (
	"context"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/compute"
)

// Repairs in the console (#2220, #2225): Create instance group's Action on
// failure (Default action on failure, Updates during VM instance repair)
// and Autohealing's On failed health check make a group with that
// instanceLifecyclePolicy; its Details show it under Instance lifecycle,
// and Edit autohealing changes it.
func TestConsoleMIGLifecycle2220(t *testing.T) {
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
	const project = "c2220l"
	if _, err := s.call("POST", project, "global/instanceTemplates", nil, map[string]any{"name": "tpl", "properties": map[string]any{"machineType": "e2-small",
		"disks":             []any{map[string]any{"boot": true, "autoDelete": true, "initializeParams": map[string]any{"sourceImage": "projects/debian-cloud/global/images/family/debian-12"}}},
		"networkInterfaces": []any{map[string]any{"network": "global/networks/default"}}}}); err != nil {
		t.Fatal(err)
	}
	settle(t, s, project)
	groups := computeGroupsProvider{s}
	byName := map[string]console.Field{}
	for _, f := range groups.CreateFormFor(ctx, project) {
		byName[f.Name] = f
	}
	for name, want := range map[string][3]string{
		"defaultActionOnFailure": {"Action on failure", "Default action on failure", "REPAIR"},
		"forceUpdateOnRepair":    {"Action on failure", "Updates during VM instance repair", "NO"},
		"onFailedHealthCheck":    {"Autohealing", "On failed health check", "DEFAULT_ACTION"},
	} {
		f, ok := byName[name]
		if !ok || f.Section != want[0] || f.Label != want[1] || f.Default != want[2] {
			t.Fatalf("%s field: %+v", name, f)
		}
	}
	if l := byName["defaultActionOnFailure"].OptionLabels; l["REPAIR"] != "Repair instance" || l["DO_NOTHING"] != "No action" {
		t.Fatalf("Default action on failure options: %v", l)
	}
	if _, err := groups.Create(ctx, project, map[string]string{"kind": groupManaged, "name": "g", "template": "global/tpl",
		"locationType": groupSingleZone, "zone": "us-central1-a", "autoscaling": autoscaleOff, "size": "0",
		"defaultActionOnFailure": "DO_NOTHING", "forceUpdateOnRepair": "YES", "onFailedHealthCheck": "REPAIR"}); err != nil {
		t.Fatal(err)
	}
	settle(t, s, project)
	props := func() map[string]string {
		d, err := groups.Detail(ctx, project, []string{"us-central1-a", "g"})
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for _, sec := range d.Sections {
			for _, g := range sec.Groups {
				if g.Heading == "Instance lifecycle" {
					for _, p := range g.Properties {
						out[p.Label] = p.Value
					}
				}
			}
		}
		return out
	}
	if p := props(); p["Default action on failure"] != "No action" || p["On failed health check"] != "Repair instance" ||
		p["Updates during VM instance repair"] != "Update the instance configuration" {
		t.Fatalf("Instance lifecycle = %v", p)
	}
	var edit *console.Action
	for _, a := range groups.DetailActions(ctx, project, []string{"us-central1-a", "g"}) {
		if a.ID == "editautohealing" {
			edit = &a
		}
	}
	if edit == nil {
		t.Fatal("no Edit autohealing")
	}
	defaults := map[string]string{}
	for _, f := range edit.Fields {
		defaults[f.Name] = f.Default
	}
	if defaults["defaultActionOnFailure"] != "DO_NOTHING" || defaults["forceUpdateOnRepair"] != "YES" || defaults["onFailedHealthCheck"] != "REPAIR" {
		t.Fatalf("Edit autohealing defaults = %v", defaults)
	}
	if err := groups.ActAt(ctx, project, []string{"us-central1-a", "g"}, "editautohealing", map[string]string{"healthCheck": noHealthCheck,
		"defaultActionOnFailure": "REPAIR", "forceUpdateOnRepair": "NO", "onFailedHealthCheck": "DEFAULT_ACTION"}); err != nil {
		t.Fatal(err)
	}
	if p := props(); p["Default action on failure"] != "Repair instance" || p["On failed health check"] != "Default action" ||
		p["Updates during VM instance repair"] != "Keep the same instance configuration" {
		t.Fatalf("edited = %v", p)
	}
	// Repairs off under an autoscaler: the API's refusal is shown.
	if _, err := s.call("POST", project, "zones/us-central1-a/autoscalers", nil, map[string]any{"name": "as", "target": "zones/us-central1-a/instanceGroupManagers/g",
		"autoscalingPolicy": map[string]any{"maxNumReplicas": 2.0, "minNumReplicas": 0.0}}); err != nil {
		t.Fatal(err)
	}
	if err := groups.ActAt(ctx, project, []string{"us-central1-a", "g"}, "editautohealing", map[string]string{"healthCheck": noHealthCheck,
		"defaultActionOnFailure": "DO_NOTHING"}); err == nil {
		t.Fatal("repairs turned off under an autoscaler")
	}
}
