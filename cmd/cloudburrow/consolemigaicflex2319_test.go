package main

import (
	"context"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/console"
)

// TestConsoleMIGConfig2319 (#2319): All-instances configuration saves
// metadata and labels (Details' All instances configuration lists them,
// Pending VM update until Update VMs applies them to a Selective group's
// VMs, then Applied to all VMs), and an empty save clears it; a zonal
// group's Instance flexibility and Target distribution shape are
// unavailable; a regional Balanced group's Instance flexibility saves its
// selections (Details lists them, its VMs made with the rank-0 type) and
// Target distribution shape and Target size policy save theirs.
func TestConsoleMIGConfig2319(t *testing.T) {
	ctx := context.Background()
	s := computeVMConsoleFixture(t)
	const project = "c2319cfg"
	if _, err := (computeTemplatesProvider{s}).Create(ctx, project, map[string]string{"name": "tpl", "location": "Global", "machineType": "e2-small"}); err != nil {
		t.Fatal(err)
	}
	groups := computeGroupsProvider{s}
	if _, err := groups.Create(ctx, project, map[string]string{"kind": groupManaged, "name": "fe", "template": "global/tpl", "locationType": groupSingleZone,
		"zone": "us-central1-a", "size": "1", "autoscaling": autoscaleOff}); err != nil {
		t.Fatal(err)
	}
	settle(t, s, project)
	path := []string{"us-central1-a", "fe"}
	action := func(path []string, id string) console.Action {
		t.Helper()
		for _, a := range groups.DetailActions(ctx, project, path) {
			if a.ID == id {
				return a
			}
		}
		t.Fatalf("no %s action", id)
		return console.Action{}
	}
	props := func(path []string) map[string]string {
		t.Helper()
		d, err := groups.Detail(ctx, project, path)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for _, sec := range d.Sections {
			for _, g := range sec.Groups {
				for _, p := range g.Properties {
					if _, dup := out[p.Label]; !dup {
						out[p.Label] = p.Value
					}
				}
			}
		}
		return out
	}
	if a := action(path, "editaic"); a.Label != "All-instances configuration" || len(a.Fields) != 2 || a.Fields[0].Type != console.GroupFieldType {
		t.Fatalf("All-instances configuration = %+v", a)
	}
	if v := props(path)["Configuration status"]; v != "—" {
		t.Fatalf("Configuration status before = %q", v)
	}
	if err := groups.ActAt(ctx, project, path, "editaic", map[string]string{
		"aicMetadata": `[{"key":"role","value":"web"}]`, "aicLabels": `[{"key":"env","value":"dev"}]`}); err != nil {
		t.Fatal(err)
	}
	p := props(path)
	if p["Metadata"] != "role=web" || p["Labels"] != "env=dev" || p["Configuration status"] != "Pending VM update" || p["Last modified"] == "—" {
		t.Fatalf("All instances configuration after saving: %v", p)
	}
	if d := action(path, "editaic").Fields[0].Default; !strings.Contains(d, `"role"`) {
		t.Fatalf("Metadata's default = %q", d)
	}
	if _, err := s.call("POST", project, "zones/us-central1-a/instanceGroupManagers/fe/applyUpdatesToInstances", nil, map[string]any{"allInstances": true}); err != nil {
		t.Fatal(err)
	}
	settle(t, s, project)
	if v := props(path)["Configuration status"]; v != "Applied to all VMs" {
		t.Fatalf("Configuration status after Update VMs = %q", v)
	}
	if err := groups.ActAt(ctx, project, path, "editaic", map[string]string{"aicMetadata": "", "aicLabels": ""}); err != nil {
		t.Fatal(err)
	}
	if mgr, _ := s.call("GET", project, "zones/us-central1-a/instanceGroupManagers/fe", nil, nil); mgr["allInstancesConfig"] != nil {
		t.Fatalf("allInstancesConfig after clearing = %v", mgr["allInstancesConfig"])
	}
	for _, id := range []string{"editflex", "editshape"} {
		if a := action(path, id); a.Unavailable == "" {
			t.Fatalf("a zonal group's %s = %+v", id, a)
		}
	}

	// Regional.
	if _, err := groups.Create(ctx, project, map[string]string{"kind": groupManaged, "name": "reg", "template": "global/tpl", "locationType": groupMultipleZones,
		"region": "us-central1", "zones": "us-central1-b, us-central1-c", "targetShape": "BALANCED", "autoscaling": autoscaleOff, "size": "0"}); err != nil {
		t.Fatal(err)
	}
	rpath := []string{"us-central1", "reg"}
	if err := groups.ActAt(ctx, project, rpath, "editflex", map[string]string{
		"selections": `[{"name":"best","rank":"0","machineTypes":"e2-medium"},{"name":"next","rank":"1","machineTypes":"n2-standard-2, e2-standard-2"}]`}); err != nil {
		t.Fatal(err)
	}
	if v := props(rpath)["Instance flexibility"]; v != "best (rank 0): e2-medium; next (rank 1): n2-standard-2, e2-standard-2" {
		t.Fatalf("Instance flexibility = %q", v)
	}
	if err := groups.ActAt(ctx, project, rpath, "resize", map[string]string{"size": "1"}); err != nil {
		t.Fatal(err)
	}
	settleRegion(t, s, project, "us-central1")
	l, err := s.call("POST", project, "regions/us-central1/instanceGroupManagers/reg/listManagedInstances", nil, map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	mis, _ := l["managedInstances"].([]any)
	if len(mis) != 1 || vpcStr(vmMap(mis[0].(map[string]any), "propertiesFromFlexibilityPolicy"), "machineType") != "e2-medium" {
		t.Fatalf("managed instances = %v", mis)
	}
	if err := groups.ActAt(ctx, project, rpath, "editflex", map[string]string{"selections": `[{"name":"best","rank":"0","machineTypes":"e2-medium"}]`}); err != nil {
		t.Fatal(err)
	}
	if v := props(rpath)["Instance flexibility"]; v != "best (rank 0): e2-medium" {
		t.Fatalf("Instance flexibility after removing next = %q", v)
	}
	if err := groups.ActAt(ctx, project, rpath, "editshape", map[string]string{"targetShape": "EVEN"}); err == nil {
		t.Fatal("Even with instance flexibility was taken")
	}
	if err := groups.ActAt(ctx, project, rpath, "editshape", map[string]string{"targetShape": "ANY"}); err != nil {
		t.Fatal(err)
	}
	if v := props(rpath)["Target distribution shape"]; v != "Any" {
		t.Fatalf("Target distribution shape = %q", v)
	}
	if err := groups.ActAt(ctx, project, rpath, "editsizepolicy", map[string]string{"mode": "BULK"}); err != nil {
		t.Fatal(err)
	}
	if v := props(rpath)["Target size policy"]; v != "All at once (bulk)" {
		t.Fatalf("Target size policy = %q", v)
	}
	if a := action(rpath, "editsizepolicy"); a.Fields[0].Default != "BULK" {
		t.Fatalf("Target size policy's default = %q", a.Fields[0].Default)
	}
}
