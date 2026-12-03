package main

import (
	"context"
	"sort"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/console"
)

// TestConsoleMIGTargetPools2319 (#2319): a managed group's Set target
// pools offers the target pools of its region (not another region's),
// with none picked; saving two puts every VM of the group in both and
// Details lists them under Target pools; saving none clears them, the
// VMs out of the pools.
func TestConsoleMIGTargetPools2319(t *testing.T) {
	ctx := context.Background()
	s := computeVMConsoleFixture(t)
	const project = "c2319tp"
	if _, err := (computeTemplatesProvider{s}).Create(ctx, project, map[string]string{"name": "tpl", "location": "Global", "machineType": "e2-small"}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"regions/us-central1/targetPools/web", "regions/us-central1/targetPools/api", "regions/europe-west1/targetPools/far"} {
		parts := strings.Split(p, "/")
		if _, err := s.call("POST", project, strings.Join(parts[:3], "/"), nil, map[string]any{"name": parts[3]}); err != nil {
			t.Fatal(err)
		}
	}
	groups := computeGroupsProvider{s}
	if _, err := groups.Create(ctx, project, map[string]string{"kind": groupManaged, "name": "fe", "template": "global/tpl", "locationType": groupSingleZone,
		"zone": "us-central1-a", "size": "2", "autoscaling": autoscaleOff}); err != nil {
		t.Fatal(err)
	}
	settle(t, s, project)
	path := []string{"us-central1-a", "fe"}
	action := func() console.Action {
		for _, a := range groups.DetailActions(ctx, project, path) {
			if a.ID == "settargetpools" {
				return a
			}
		}
		t.Fatal("no Set target pools action")
		return console.Action{}
	}
	a := action()
	if a.Label != "Set target pools" || len(a.Fields) != 1 || a.Fields[0].Type != "multiselect" ||
		strings.Join(a.Fields[0].Options, ",") != "api,web" || a.Fields[0].Default != "" {
		t.Fatalf("Set target pools = %+v", a)
	}
	members := func(pool string) []string {
		o, err := s.call("GET", project, "regions/us-central1/targetPools/"+pool, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, e := range o["instances"].([]any) {
			out = append(out, vpcLast(e.(string)))
		}
		sort.Strings(out)
		return out
	}
	props := func() map[string]string {
		d, err := groups.Detail(ctx, project, path)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for _, sec := range d.Sections {
			for _, g := range sec.Groups {
				for _, p := range g.Properties {
					out[p.Label] = p.Value
				}
			}
		}
		return out
	}
	if v := props()["Target pools"]; v != "—" {
		t.Fatalf("Target pools before = %q", v)
	}
	if err := groups.ActAt(ctx, project, path, "settargetpools", map[string]string{"targetPools": "web\napi"}); err != nil {
		t.Fatal(err)
	}
	if web, api := members("web"), members("api"); len(web) != 2 || strings.Join(web, ",") != strings.Join(api, ",") {
		t.Fatalf("pools after Set target pools: web %v, api %v", web, api)
	}
	if v := props()["Target pools"]; v != "web, api" {
		t.Fatalf("Target pools = %q", v)
	}
	if d := action().Fields[0].Default; d != "web\napi" {
		t.Fatalf("Set target pools' default = %q", d)
	}
	if err := groups.ActAt(ctx, project, path, "settargetpools", map[string]string{"targetPools": ""}); err != nil {
		t.Fatal(err)
	}
	o, _ := s.call("GET", project, "regions/us-central1/targetPools/web", nil, nil)
	if o["instances"] != nil {
		t.Fatalf("web after clearing: %v", o["instances"])
	}
	if v := props()["Target pools"]; v != "—" {
		t.Fatalf("Target pools after clearing = %q", v)
	}
}
