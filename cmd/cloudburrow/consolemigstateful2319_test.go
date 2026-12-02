package main

import (
	"context"
	"strings"
	"testing"
)

// TestConsoleStatefulMIG2319 (#2319): Create instance group's "New
// managed instance group (stateful)" with its Stateful configuration (the
// boot disk by device name, Delete disk; the internal IP, Detach IP), no
// autoscaler made and autoscaling hidden for it; the list and page say
// Managed (stateful) with the Stateful configuration; Stateful &
// per-instance configuration's Group config adds the external IP and
// drops the disk; Add instance makes a VM by name with its config
// (metadata); Set per-instance config replaces it; the Per-instance
// configs tab lists them, and Delete of the checked configs deletes them
// (Deletion not applied until the group applies it).
func TestConsoleStatefulMIG2319(t *testing.T) {
	ctx := context.Background()
	s := computeVMConsoleFixture(t)
	const project = "c2319"
	if _, err := (computeTemplatesProvider{s}).Create(ctx, project, map[string]string{"name": "tpl", "location": "Global", "machineType": "e2-small"}); err != nil {
		t.Fatal(err)
	}
	groups := computeGroupsProvider{s}
	gf := groups.CreateFormFor(ctx, project)
	if f := vpcField(gf, "kind"); f == nil || strings.Join(f.Options, "|") != groupManaged+"|"+groupStateful+"|"+groupUnmanaged {
		t.Fatalf("Group type = %+v", f)
	}
	if f := vpcField(gf, "autoscaling"); f.VisibleWhen["kind"] != groupManaged {
		t.Errorf("Autoscaling shows for a stateful group: %v", f.VisibleWhen)
	}
	if f := vpcField(gf, "template"); f.VisibleWhen["kind"] != groupManaged+"|"+groupStateful {
		t.Errorf("Instance template's visibility: %v", f.VisibleWhen)
	}
	if f := vpcField(gf, "statefulDisks"); f == nil || f.Section != "Stateful configuration" || f.VisibleWhen["kind"] != groupStateful ||
		f.Group[0].Label != "Device name" || strings.Join(f.Group[1].Options, ",") != statefulDetachDisk+","+statefulDeleteDisk {
		t.Fatalf("Stateful disks = %+v", f)
	}
	if f := vpcField(gf, "internalIPsOnDelete"); f == nil || f.ShowWhen != "internalIPs" || strings.Join(f.Options, ",") != statefulDetachIP+","+statefulDeleteIP {
		t.Fatalf("Internal IP's On permanent instance deletion = %+v", f)
	}

	if _, err := groups.Create(ctx, project, map[string]string{"kind": groupStateful, "name": "db", "template": "global/tpl", "locationType": groupSingleZone,
		"zone": "us-central1-a", "statefulSize": "1", "autoscaling": autoscaleOn,
		"statefulDisks": `[{"deviceName":"persistent-disk-0","onDelete":"` + statefulDeleteDisk + `"}]`,
		"internalIPs":   "true", "internalIPsOnDelete": statefulDetachIP}); err != nil {
		t.Fatal(err)
	}
	settle(t, s, project)
	if _, err := s.call("GET", project, "zones/us-central1-a/autoscalers/db", nil, nil); err == nil {
		t.Fatal("a stateful group was given an autoscaler")
	}
	mgr, err := s.call("GET", project, "zones/us-central1-a/instanceGroupManagers/db", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ps := vmMap(vmMap(mgr, "statefulPolicy"), "preservedState")
	if vpcStr(vmMap(vmMap(ps, "disks"), "persistent-disk-0"), "autoDelete") != "ON_PERMANENT_INSTANCE_DELETION" ||
		vpcStr(vmMap(vmMap(ps, "internalIPs"), "nic0"), "autoDelete") != "NEVER" || vpcNum(mgr, "targetSize") != 1 {
		t.Fatalf("db = %v", mgr)
	}
	gl, _ := groups.List(ctx, project)
	if r := vpcRow(gl, "db"); r == nil || r.Fields["Group type"] != "Managed (stateful)" {
		t.Fatalf("db's row = %+v", r)
	}
	path := []string{"us-central1-a", "db"}
	d, err := groups.Detail(ctx, project, path)
	if err != nil {
		t.Fatal(err)
	}
	props := map[string]string{}
	var tabs []string
	for _, sec := range d.Sections {
		tabs = append(tabs, sec.Label)
		for _, g := range sec.Groups {
			for _, p := range g.Properties {
				props[p.Label] = p.Value
			}
		}
	}
	if props["Group type"] != "Managed (stateful)" || props["Stateful disks"] != "persistent-disk-0 ("+statefulDeleteDisk+")" ||
		props["Stateful internal IP"] != "nic0 ("+statefulDetachIP+")" || props["Stateful external IP"] != "—" {
		t.Fatalf("db's page = %v", props)
	}
	if !strings.Contains(strings.Join(tabs, ","), "Per-instance configs") {
		t.Fatalf("db's tabs = %v", tabs)
	}
	acts := groups.DetailActions(ctx, project, path)
	ed := c2139bAction(acts, "editstateful")
	if ed == nil || ed.Label != "Stateful & per-instance configuration" || c2139bAction(acts, "createvm") == nil || c2139bAction(acts, "setpic") == nil ||
		c2139bAction(acts, "deletepics") == nil {
		t.Fatalf("db's actions = %+v", acts)
	}
	if f := vpcField(ed.Fields, "statefulDisks"); f.Default != `[{"deviceName":"persistent-disk-0","onDelete":"`+statefulDeleteDisk+`"}]` {
		t.Errorf("Group config's Stateful disks = %q", f.Default)
	}
	if f := vpcField(ed.Fields, "internalIPs"); f.Default != "true" {
		t.Errorf("Group config's Internal IP = %q", f.Default)
	}

	// Group config: the disk dropped, the external IP added.
	if err := groups.ActAt(ctx, project, path, "editstateful", map[string]string{"statefulDisks": "", "internalIPs": "true", "internalIPsOnDelete": statefulDetachIP,
		"externalIPs": "true", "externalIPsOnDelete": statefulDeleteIP}); err != nil {
		t.Fatal(err)
	}
	mgr, _ = s.call("GET", project, "zones/us-central1-a/instanceGroupManagers/db", nil, nil)
	ps = vmMap(vmMap(mgr, "statefulPolicy"), "preservedState")
	if len(vmMap(ps, "disks")) != 0 || vpcStr(vmMap(vmMap(ps, "externalIPs"), "nic0"), "autoDelete") != "ON_PERMANENT_INSTANCE_DELETION" || vmMap(vmMap(ps, "internalIPs"), "nic0") == nil {
		t.Fatalf("db's policy after Group config = %v", ps)
	}

	// Add instance: db-x with its metadata.
	if err := groups.ActAt(ctx, project, path, "createvm", map[string]string{"instance": "db-x", "picMetadata": `[{"key":"role","value":"primary"}]`}); err != nil {
		t.Fatal(err)
	}
	settle(t, s, project)
	mgr, _ = s.call("GET", project, "zones/us-central1-a/instanceGroupManagers/db", nil, nil)
	if vpcNum(mgr, "targetSize") != 2 {
		t.Fatalf("targetSize after Add instance = %v", mgr["targetSize"])
	}
	vm, err := s.call("GET", project, "zones/us-central1-a/instances/db-x", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	role := ""
	for _, it := range vmMaps(vmMap(vm, "metadata"), "items") {
		if vpcStr(it, "key") == "role" {
			role = vpcStr(it, "value")
		}
	}
	if role != "primary" {
		t.Fatalf("db-x's metadata = %v", vm["metadata"])
	}
	// Set per-instance config: replaced.
	if err := groups.ActAt(ctx, project, path, "setpic", map[string]string{"instance": "db-x", "picMetadata": `[{"key":"role","value":"replica"}]`}); err != nil {
		t.Fatal(err)
	}
	sec := groups.picsSection(project, "zones/us-central1-a/instanceGroupManagers/db")
	r := vpcRow(sec.Listing, "db-x")
	if r == nil || r.Fields["Metadata"] != "role=replica" || !r.Selectable || r.Fields["Status"] == "" {
		t.Fatalf("db-x's config row = %+v", r)
	}
	if err := groups.ActAt(ctx, project, path, "deletepics", map[string]string{picsField: "db-x"}); err != nil {
		t.Fatal(err)
	}
	if err := groups.ActAt(ctx, project, path, "deletepics", map[string]string{}); err == nil {
		t.Error("Delete with no config checked was taken")
	}
	sec = groups.picsSection(project, "zones/us-central1-a/instanceGroupManagers/db")
	if r := vpcRow(sec.Listing, "db-x"); r != nil && r.Fields["Status"] != "Deletion not applied" && r.Fields["Status"] != "Deleting" {
		t.Fatalf("db-x's deleted config row = %+v", r)
	}
}
