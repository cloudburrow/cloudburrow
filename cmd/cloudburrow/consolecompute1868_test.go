package main

import (
	"context"
	"testing"
)

// TestConsoleInstanceGroupsAutoscalers1868 (#1868): the Instance groups
// list reads every group's autoscaler, zonal and regional, in one
// autoscalers.aggregatedList, and its Autoscaling column is each one's
// mode and CPU target; a group with none reads Off, and one whose
// autoscaler was turned off with Edit autoscaling reads Off too.
func TestConsoleInstanceGroupsAutoscalers1868(t *testing.T) {
	ctx := context.Background()
	s := computeVMConsoleFixture(t)
	const project = "c1868"
	if _, err := (computeTemplatesProvider{s}).Create(ctx, project, map[string]string{"name": "tpl", "location": "Global", "machineType": "e2-small"}); err != nil {
		t.Fatal(err)
	}
	groups := computeGroupsProvider{s}
	for _, g := range []map[string]string{
		{"kind": groupManaged, "name": "zonal", "template": "global/tpl", "locationType": groupSingleZone, "zone": "us-central1-a",
			"autoscaling": autoscaleOn, "minReplicas": "1", "maxReplicas": "3", "cpuTarget": "75"},
		{"kind": groupManaged, "name": "regional", "template": "global/tpl", "locationType": groupMultipleZones, "region": "us-central1",
			"zones": "us-central1-b, us-central1-c", "targetShape": "EVEN", "autoscaling": autoscaleScaleOut, "minReplicas": "2", "maxReplicas": "4", "cpuTarget": "50"},
		{"kind": groupManaged, "name": "fixed", "template": "global/tpl", "locationType": groupSingleZone, "zone": "us-central1-a",
			"autoscaling": autoscaleOff, "size": "1"},
	} {
		if _, err := groups.Create(ctx, project, g); err != nil {
			t.Fatalf("%s: %v", g["name"], err)
		}
	}
	settle(t, s, project)
	settleRegion(t, s, project, "us-central1")

	agg, err := s.call("GET", project, "aggregated/autoscalers", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(aggregatedItems(agg, "autoscalers")); n != 2 {
		t.Fatalf("autoscalers.aggregatedList has %d autoscalers, want the zonal and the regional one: %v", n, agg)
	}
	gl, err := groups.List(ctx, project)
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"zonal": "On: Target CPU utilization 75%",
		"regional": "Only scale out: Target CPU utilization 50%", "fixed": "Off"} {
		if r := vpcRow(gl, name); r == nil || r.Fields["Autoscaling"] != want {
			t.Errorf("%s's Autoscaling = %+v, want %q", name, r, want)
		}
	}

	// Edit autoscaling turns the regional group's off: the list reads Off.
	if err := groups.ActAt(ctx, project, []string{"us-central1", "regional"}, "editautoscaling", map[string]string{"autoscaling": autoscaleOff}); err != nil {
		t.Fatal(err)
	}
	gl, _ = groups.List(ctx, project)
	if r := vpcRow(gl, "regional"); r == nil || r.Fields["Autoscaling"] != "Off" {
		t.Errorf("after Edit autoscaling Off, regional's Autoscaling = %+v", r)
	}
}
