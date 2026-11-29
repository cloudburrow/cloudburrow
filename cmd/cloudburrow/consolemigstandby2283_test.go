package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/compute"
)

// A managed group's standby pool in the console (#2283): Edit standby
// pool's Standby pool section (Mode Manual or Scale-out, Initial delay,
// Suspended VMs, Stopped VMs, defaults from the group) patches the group's
// standbyPolicy and pool sizes, which Details show under Standby pool and
// the group fills; an initial delay beyond 3600 seconds is refused before
// the API, and the API's refusal (a pool with repairs off) is shown.
func TestConsoleMIGStandbyPool2283(t *testing.T) {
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
	const project = "c2283"
	if _, err := s.call("POST", project, "global/instanceTemplates", nil, map[string]any{"name": "tpl", "properties": map[string]any{"machineType": "e2-small",
		"disks":             []any{map[string]any{"boot": true, "autoDelete": true, "initializeParams": map[string]any{"sourceImage": "projects/debian-cloud/global/images/family/debian-12"}}},
		"networkInterfaces": []any{map[string]any{"network": "global/networks/default"}}}}); err != nil {
		t.Fatal(err)
	}
	settle(t, s, project)
	groups := computeGroupsProvider{s}
	if _, err := groups.Create(ctx, project, map[string]string{"kind": groupManaged, "name": "g", "template": "global/tpl",
		"locationType": groupSingleZone, "zone": "us-central1-a", "autoscaling": autoscaleOff, "size": "1"}); err != nil {
		t.Fatal(err)
	}
	settle(t, s, project)
	path := []string{"us-central1-a", "g"}
	props := func() map[string]string {
		d, err := groups.Detail(ctx, project, path)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for _, sec := range d.Sections {
			for _, g := range sec.Groups {
				if g.Heading == "Standby pool" {
					for _, p := range g.Properties {
						out[p.Label] = p.Value
					}
				}
			}
		}
		return out
	}
	if p := props(); p["Mode"] != "Manual" || p["Initial delay"] != "0 seconds" || p["Suspended VMs"] != "0" || p["Stopped VMs"] != "0" {
		t.Fatalf("Standby pool = %v", p)
	}
	edit := func() *console.Action {
		for _, a := range groups.DetailActions(ctx, project, path) {
			if a.ID == "editstandby" {
				return &a
			}
		}
		return nil
	}
	a := edit()
	if a == nil || a.Label != "Edit standby pool" {
		t.Fatalf("Edit standby pool: %+v", a)
	}
	for name, want := range map[string]string{"standbyMode": "Mode", "initialDelay": "Initial delay", "suspendedSize": "Suspended VMs", "stoppedSize": "Stopped VMs"} {
		f := vpcField(a.Fields, name)
		if f == nil || f.Label != want || f.Section != "Standby pool" {
			t.Fatalf("field %s: %+v", name, f)
		}
	}
	if f := vpcField(a.Fields, "standbyMode"); f.Default != "Manual" || strings.Join(f.Options, ",") != "Manual,Scale-out" || f.Type != "radio" {
		t.Fatalf("Mode: %+v", f)
	}
	if err := groups.ActAt(ctx, project, path, "editstandby", map[string]string{"standbyMode": "Scale-out", "initialDelay": "3601", "suspendedSize": "0", "stoppedSize": "0"}); err == nil || !strings.Contains(err.Error(), "3600") {
		t.Fatalf("an initial delay of 3601: %v", err)
	}
	if err := groups.ActAt(ctx, project, path, "editstandby", map[string]string{"standbyMode": "Scale-out", "initialDelay": "0", "suspendedSize": "1", "stoppedSize": "1"}); err != nil {
		t.Fatal(err)
	}
	if p := props(); p["Mode"] != "Scale-out" || p["Initial delay"] != "0 seconds" || p["Suspended VMs"] != "1" || p["Stopped VMs"] != "1" {
		t.Fatalf("after Edit standby pool: %v", p)
	}
	// The group fills its pool: a stopped VM and a suspended one.
	deadline := time.Now().Add(20 * time.Second)
	for {
		out, err := s.call("POST", project, "zones/us-central1-a/instanceGroupManagers/g/listManagedInstances", nil, map[string]any{})
		if err != nil {
			t.Fatal(err)
		}
		st := map[string]int{}
		for _, e := range out["managedInstances"].([]any) {
			st[vpcStr(e.(map[string]any), "instanceStatus")]++
		}
		if st["RUNNING"] == 1 && st["TERMINATED"] == 1 && st["SUSPENDED"] == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the pool never filled: %v", st)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if f := vpcField(edit().Fields, "standbyMode"); f.Default != "Scale-out" || vpcField(edit().Fields, "stoppedSize").Default != "1" {
		t.Fatalf("Edit standby pool's defaults after the edit: %+v", edit().Fields)
	}
	// The API's refusal is shown: repairs off with a pool.
	if err := groups.ActAt(ctx, project, path, "editautohealing", map[string]string{"healthCheck": noHealthCheck, "defaultActionOnFailure": "DO_NOTHING"}); err == nil {
		t.Fatal("repairs turned off with a standby pool")
	}
}
