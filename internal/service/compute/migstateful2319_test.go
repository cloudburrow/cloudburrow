package compute

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/protobuf/proto"
)

// statefulTemplate makes template name in the fixture's project: a boot
// disk, a data disk of device name data, the default network.
func statefulTemplate(t *testing.T, s *Server, name string) {
	t.Helper()
	if _, err := s.Call("POST", standbyProject, "global/instanceTemplates", nil, obj{"name": name, "properties": obj{"machineType": "e2-small",
		"disks": []any{
			map[string]any{"boot": true, "autoDelete": true, "initializeParams": map[string]any{"sourceImage": "projects/debian-cloud/global/images/family/debian-12"}},
			map[string]any{"deviceName": "data", "autoDelete": true, "initializeParams": map[string]any{"diskSizeGb": "10"}}},
		"networkInterfaces": []any{map[string]any{"network": "global/networks/default"}}}}); err != nil {
		t.Fatal(err)
	}
}

func (f *standbyFixture) managed() map[string]*computepb.ManagedInstance {
	f.t.Helper()
	out := map[string]*computepb.ManagedInstance{}
	it := f.igms.ListManagedInstances(f.ctx, &computepb.ListManagedInstancesInstanceGroupManagersRequest{Project: standbyProject, Zone: standbyZone, InstanceGroupManager: f.group})
	for {
		mi, err := it.Next()
		if err != nil {
			return out
		}
		out[mi.GetName()] = mi
	}
}

func (f *standbyFixture) pics() map[string]*computepb.PerInstanceConfig {
	f.t.Helper()
	out := map[string]*computepb.PerInstanceConfig{}
	it := f.igms.ListPerInstanceConfigs(f.ctx, &computepb.ListPerInstanceConfigsInstanceGroupManagersRequest{Project: standbyProject, Zone: standbyZone, InstanceGroupManager: f.group})
	for {
		p, err := it.Next()
		if err != nil {
			return out
		}
		out[p.GetName()] = p
	}
}

func (f *standbyFixture) updatePICs(pics ...*computepb.PerInstanceConfig) error {
	return f.wait(f.igms.UpdatePerInstanceConfigs(f.ctx, &computepb.UpdatePerInstanceConfigsInstanceGroupManagerRequest{Project: standbyProject, Zone: standbyZone,
		InstanceGroupManager: f.group, InstanceGroupManagersUpdatePerInstanceConfigsReqResource: &computepb.InstanceGroupManagersUpdatePerInstanceConfigsReq{PerInstanceConfigs: pics}}))
}

func (f *standbyFixture) applyTo(minimal string, names ...string) error {
	var insts []string
	for _, n := range names {
		insts = append(insts, "zones/"+standbyZone+"/instances/"+n)
	}
	return f.wait(f.igms.ApplyUpdatesToInstances(f.ctx, &computepb.ApplyUpdatesToInstancesInstanceGroupManagerRequest{Project: standbyProject, Zone: standbyZone,
		InstanceGroupManager: f.group, InstanceGroupManagersApplyUpdatesRequestResource: &computepb.InstanceGroupManagersApplyUpdatesRequest{
			Instances: insts, MinimalAction: proto.String(minimal)}}))
}

func (f *standbyFixture) res(rel string) obj {
	f.s.mu.Lock()
	defer f.s.mu.Unlock()
	return objOf(deepCopy(f.s.res[rel]))
}

func diskOf(o obj, dev string) obj { return vmDisk(o, dev) }

// TestMIGStatefulPolicy2319 (#2319), the official compute/apiv1 REST
// client, as configuring-stateful-disks-in-migs, configuring-stateful-ip-
// addresses-in-migs and preserved-state document it (read 2026-12-01): a
// zonal group of 2 made with a stateful policy (the data disk, deleted on
// permanent instance deletion; nic0's internal IP, never deleted): each VM
// lists preservedStateFromPolicy with its data disk's source and its
// internal IP promoted to a static address (IN_USE), the disk no longer
// auto-deleted on the VM; status.stateful.hasStatefulConfig. Refused
// (400): a policy disk the template lacks (insert, setInstanceTemplate),
// PROACTIVE with SUBSTITUTE, an autoscaler. recreateInstances keeps the
// VM's name, data disk and IP. deleteInstances deletes the data disk
// (ON_PERMANENT_INSTANCE_DELETION) and keeps the address reserved
// (NEVER). The policy's disk removed by a JSON merge patch null: the VM's
// disk is auto-deleted again, as its template has it.
func TestMIGStatefulPolicy2319(t *testing.T) {
	f := newStandbyFixture(t)
	statefulTemplate(t, f.s, "st")
	f.group = "sf"
	pol := &computepb.StatefulPolicy{PreservedState: &computepb.StatefulPolicyPreservedState{
		Disks:       map[string]*computepb.StatefulPolicyPreservedStateDiskDevice{"data": {AutoDelete: proto.String("ON_PERMANENT_INSTANCE_DELETION")}},
		InternalIPs: map[string]*computepb.StatefulPolicyPreservedStateNetworkIp{"nic0": {AutoDelete: proto.String("NEVER")}}}}
	insert := func(name, tpl string, p *computepb.StatefulPolicy) error {
		return f.wait(f.igms.Insert(f.ctx, &computepb.InsertInstanceGroupManagerRequest{Project: standbyProject, Zone: standbyZone,
			InstanceGroupManagerResource: &computepb.InstanceGroupManager{Name: proto.String(name), BaseInstanceName: proto.String(name),
				InstanceTemplate: proto.String("global/instanceTemplates/" + tpl), TargetSize: proto.Int32(2), StatefulPolicy: p}}))
	}
	// A policy disk the template lacks.
	if err := insert("bad", "t", pol); abandonCode(err) != 400 {
		t.Fatalf("insert with a stateful disk the template lacks: %v, want 400", err)
	}
	if err := insert("sf", "st", pol); err != nil {
		t.Fatal(err)
	}
	l := f.settle("made", 0)
	if len(l) != 2 {
		t.Fatalf("made: %v", l)
	}
	g := f.get()
	if g.GetStatus().GetStateful().GetHasStatefulConfig() != true || g.GetStatus().GetStateful().GetPerInstanceConfigs().GetAllEffective() != true ||
		g.GetStatefulPolicy().GetPreservedState().GetDisks()["data"].GetAutoDelete() != "ON_PERMANENT_INSTANCE_DELETION" ||
		g.GetStatefulPolicy().GetPreservedState().GetInternalIPs()["nic0"].GetAutoDelete() != "NEVER" {
		t.Fatalf("the group: statefulPolicy %v, status %v", g.GetStatefulPolicy(), g.GetStatus())
	}
	mis := f.managed()
	var vm1, vm2 string
	for n, mi := range mis {
		ps := mi.GetPreservedStateFromPolicy()
		d := ps.GetDisks()["data"]
		if !strings.HasSuffix(d.GetSource(), "/zones/"+standbyZone+"/disks/"+n+"-1") || d.GetAutoDelete() != "ON_PERMANENT_INSTANCE_DELETION" || d.GetMode() != "READ_WRITE" {
			t.Fatalf("%s preservedStateFromPolicy.disks: %v", n, ps.GetDisks())
		}
		ip := ps.GetInternalIPs()["nic0"]
		if !strings.HasSuffix(ip.GetIpAddress().GetAddress(), "/regions/us-central1/addresses/"+n+"-nic0-int") || ip.GetAutoDelete() != "NEVER" {
			t.Fatalf("%s preservedStateFromPolicy.internalIPs: %v", n, ps.GetInternalIPs())
		}
		if mi.GetPreservedStateFromConfig() != nil {
			t.Fatalf("%s preservedStateFromConfig: %v", n, mi.GetPreservedStateFromConfig())
		}
		o := f.res("projects/" + standbyProject + "/zones/" + standbyZone + "/instances/" + n)
		if d := diskOf(o, "data"); d == nil || d["autoDelete"] != false {
			t.Fatalf("%s's data disk: %v", n, d)
		}
		if d := diskOf(o, "persistent-disk-0"); d == nil || d["autoDelete"] != true {
			t.Fatalf("%s's boot disk (persistent-disk-0): %v", n, o["disks"])
		}
		a := f.res("projects/" + standbyProject + "/regions/us-central1/addresses/" + n + "-nic0-int")
		if str(a, "status") != "IN_USE" || str(a, "address") != vmIP(o, "internalIPs", "nic0") || str(a, "addressType") != "INTERNAL" {
			t.Fatalf("%s's promoted address: %v", n, a)
		}
		if vm1 == "" {
			vm1 = n
		} else {
			vm2 = n
		}
	}

	// Refused: a template without the stateful disk, PROACTIVE with
	// SUBSTITUTE, an autoscaler.
	if err := f.wait(f.igms.SetInstanceTemplate(f.ctx, &computepb.SetInstanceTemplateInstanceGroupManagerRequest{Project: standbyProject, Zone: standbyZone, InstanceGroupManager: "sf",
		InstanceGroupManagersSetInstanceTemplateRequestResource: &computepb.InstanceGroupManagersSetInstanceTemplateRequest{InstanceTemplate: proto.String("global/instanceTemplates/t")}})); abandonCode(err) != 400 {
		t.Errorf("setInstanceTemplate to a template without the stateful disk: %v, want 400", err)
	}
	if err := f.patch("proactive substitute", &computepb.InstanceGroupManager{UpdatePolicy: &computepb.InstanceGroupManagerUpdatePolicy{
		Type: proto.String("PROACTIVE"), ReplacementMethod: proto.String("SUBSTITUTE")}}); abandonCode(err) != 400 {
		t.Errorf("PROACTIVE with SUBSTITUTE: %v, want 400", err)
	}
	if _, err := f.s.Call("POST", standbyProject, "zones/"+standbyZone+"/autoscalers", nil, obj{"name": "as", "target": "zones/" + standbyZone + "/instanceGroupManagers/sf",
		"autoscalingPolicy": obj{"maxNumReplicas": 3.0}}); callCode(err) != 400 {
		t.Errorf("an autoscaler of a stateful group: %v, want 400", err)
	}

	// recreateInstances keeps the name, the data disk and the IP.
	o1 := f.res("projects/" + standbyProject + "/zones/" + standbyZone + "/instances/" + vm1)
	src, ip := str(diskOf(o1, "data"), "source"), vmIP(o1, "internalIPs", "nic0")
	f.must("recreate")(f.igms.RecreateInstances(f.ctx, &computepb.RecreateInstancesInstanceGroupManagerRequest{Project: standbyProject, Zone: standbyZone, InstanceGroupManager: "sf",
		InstanceGroupManagersRecreateInstancesRequestResource: &computepb.InstanceGroupManagersRecreateInstancesRequest{Instances: []string{"zones/" + standbyZone + "/instances/" + vm1}}}))
	f.settle("recreated", time.Second)
	o1b := f.res("projects/" + standbyProject + "/zones/" + standbyZone + "/instances/" + vm1)
	if str(o1b, "id") == str(o1, "id") || str(diskOf(o1b, "data"), "source") != src || vmIP(o1b, "internalIPs", "nic0") != ip {
		t.Fatalf("after recreate: id %s (was %s), data %s (was %s), IP %s (was %s)", str(o1b, "id"), str(o1, "id"),
			str(diskOf(o1b, "data"), "source"), src, vmIP(o1b, "internalIPs", "nic0"), ip)
	}
	if a := f.res("projects/" + standbyProject + "/regions/us-central1/addresses/" + vm1 + "-nic0-int"); str(a, "status") != "IN_USE" {
		t.Fatalf("the address after recreate: %v", a)
	}

	// deleteInstances: the data disk deleted, the address kept reserved.
	o2 := f.res("projects/" + standbyProject + "/zones/" + standbyZone + "/instances/" + vm2)
	f.must("deleteInstances")(f.igms.DeleteInstances(f.ctx, &computepb.DeleteInstancesInstanceGroupManagerRequest{Project: standbyProject, Zone: standbyZone, InstanceGroupManager: "sf",
		InstanceGroupManagersDeleteInstancesRequestResource: &computepb.InstanceGroupManagersDeleteInstancesRequest{Instances: []string{"zones/" + standbyZone + "/instances/" + vm2}}}))
	f.settle("deleted", time.Second)
	if d := f.res(str(diskOf(o2, "data"), "source")); d != nil {
		t.Fatalf("%s's data disk (ON_PERMANENT_INSTANCE_DELETION) after deleteInstances: %v", vm2, d)
	}
	if a := f.res("projects/" + standbyProject + "/regions/us-central1/addresses/" + vm2 + "-nic0-int"); str(a, "status") != "RESERVED" {
		t.Fatalf("%s's address (NEVER) after deleteInstances: %v", vm2, a)
	}

	// The disk removed from the policy (a JSON merge patch's null): the
	// VM's disk is auto-deleted again; the IP stays stateful.
	if _, err := f.s.Call(http.MethodPatch, standbyProject, "zones/"+standbyZone+"/instanceGroupManagers/sf", nil,
		obj{"statefulPolicy": map[string]any{"preservedState": map[string]any{"disks": map[string]any{"data": nil}}}}); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, f.s)
	g = f.get()
	if len(g.GetStatefulPolicy().GetPreservedState().GetDisks()) != 0 || len(g.GetStatefulPolicy().GetPreservedState().GetInternalIPs()) != 1 {
		t.Fatalf("the policy after removing data: %v", g.GetStatefulPolicy())
	}
	o1 = f.res("projects/" + standbyProject + "/zones/" + standbyZone + "/instances/" + vm1)
	if d := diskOf(o1, "data"); d["autoDelete"] != true {
		t.Fatalf("the data disk once stateless: %v", d)
	}
	if mi := f.managed()[vm1]; len(mi.GetPreservedStateFromPolicy().GetDisks()) != 0 || mi.GetPreservedStateFromPolicy().GetInternalIPs()["nic0"] == nil {
		t.Fatalf("preservedStateFromPolicy after removing data: %v", mi.GetPreservedStateFromPolicy())
	}
	// The whole policy removed: no stateful configuration left.
	if _, err := f.s.Call(http.MethodPatch, standbyProject, "zones/"+standbyZone+"/instanceGroupManagers/sf", nil, obj{"statefulPolicy": nil}); err != nil {
		t.Fatal(err)
	}
	if g := f.get(); g.GetStatefulPolicy() != nil || g.GetStatus().GetStateful().GetHasStatefulConfig() {
		t.Fatalf("after removing the policy: %v, %v", g.GetStatefulPolicy(), g.GetStatus().GetStateful())
	}
}

// callCode is a Server.Call error's HTTP status, 0 for none.
func callCode(err error) int {
	if ae, ok := err.(*apiError); ok {
		return ae.code
	}
	return abandonCode(err)
}

// TestMIGPerInstanceConfigs2319 (#2319), the official REST client, as
// updatePerInstanceConfigs, patchPerInstanceConfigs,
// deletePerInstanceConfigs, listPerInstanceConfigs and applying-viewing-
// removing-stateful-config-in-migs document them (read 2026-12-01): of an
// OPPORTUNISTIC group of 2, a config for one VM (an existing disk outside
// the template, stateful metadata) is UNAPPLIED (allEffective false)
// until applyUpdatesToInstances applies it: EFFECTIVE, the disk attached,
// the metadata set, preservedStateFromConfig listed. A patch removes a
// metadata key (null) and adds one; recreateInstances keeps the extra
// disk and the metadata. Deleted, the config is UNAPPLIED_DELETION until
// applied: then gone, the disk detached and kept. Refused: a VM not in
// the group (400), a stale fingerprint (412), a READ_ONLY disk deleted on
// permanent deletion (400), a missing disk (404), an orderBy (400).
// Abandoning a VM deletes its config, the VM keeping its disk.
func TestMIGPerInstanceConfigs2319(t *testing.T) {
	f := newStandbyFixture(t)
	f.group = "pc"
	f.must("insert")(f.igms.Insert(f.ctx, &computepb.InsertInstanceGroupManagerRequest{Project: standbyProject, Zone: standbyZone,
		InstanceGroupManagerResource: &computepb.InstanceGroupManager{Name: proto.String("pc"), BaseInstanceName: proto.String("pc"),
			InstanceTemplate: proto.String("global/instanceTemplates/t"), TargetSize: proto.Int32(2)}}))
	l := f.settle("made", 0)
	var vm, other string
	for n := range l {
		if vm == "" {
			vm = n
		} else {
			other = n
		}
	}
	if _, err := f.s.Call("POST", standbyProject, "zones/"+standbyZone+"/disks", nil, obj{"name": "extra", "sizeGb": "10"}); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, f.s)
	extra := "projects/" + standbyProject + "/zones/" + standbyZone + "/disks/extra"
	pic := &computepb.PerInstanceConfig{Name: proto.String(vm), PreservedState: &computepb.PreservedState{
		Disks:    map[string]*computepb.PreservedStatePreservedDisk{"extra": {Source: proto.String("zones/" + standbyZone + "/disks/extra")}},
		Metadata: map[string]string{"role": "primary"}}}
	if err := f.updatePICs(pic); err != nil {
		t.Fatal(err)
	}
	p := f.pics()[vm]
	if p.GetStatus() != "UNAPPLIED" || p.GetFingerprint() == "" || p.GetPreservedState().GetDisks()["extra"].GetMode() != "READ_WRITE" ||
		p.GetPreservedState().GetDisks()["extra"].GetAutoDelete() != "NEVER" || !strings.HasSuffix(p.GetPreservedState().GetDisks()["extra"].GetSource(), "/zones/"+standbyZone+"/disks/extra") {
		t.Fatalf("the config before it is applied: %v", p)
	}
	if g := f.get(); g.GetStatus().GetStateful().GetHasStatefulConfig() != true || g.GetStatus().GetStateful().GetPerInstanceConfigs().GetAllEffective() {
		t.Fatalf("status.stateful with an unapplied config: %v", g.GetStatus().GetStateful())
	}
	o := f.res("projects/" + standbyProject + "/zones/" + standbyZone + "/instances/" + vm)
	if diskOf(o, "extra") != nil {
		t.Fatal("the disk is attached before the config is applied")
	}
	// Refusals.
	stale := proto.Clone(pic).(*computepb.PerInstanceConfig)
	stale.Fingerprint = proto.String("AAAAAAAAAAA=")
	ro := &computepb.PerInstanceConfig{Name: proto.String(vm), PreservedState: &computepb.PreservedState{Disks: map[string]*computepb.PreservedStatePreservedDisk{
		"extra": {Source: proto.String(extra), Mode: proto.String("READ_ONLY"), AutoDelete: proto.String("ON_PERMANENT_INSTANCE_DELETION")}}}}
	missing := &computepb.PerInstanceConfig{Name: proto.String(vm), PreservedState: &computepb.PreservedState{Disks: map[string]*computepb.PreservedStatePreservedDisk{
		"nope": {Source: proto.String("zones/" + standbyZone + "/disks/nope")}}}}
	for what, c := range map[string]struct {
		p    *computepb.PerInstanceConfig
		code int
	}{"a VM not in the group": {&computepb.PerInstanceConfig{Name: proto.String("nope")}, 400}, "a stale fingerprint": {stale, 412},
		"a READ_ONLY disk deleted on permanent deletion": {ro, 400}, "a missing disk": {missing, 404}} {
		if err := f.updatePICs(c.p); abandonCode(err) != c.code {
			t.Errorf("updatePerInstanceConfigs with %s: %v, want %d", what, err, c.code)
		}
	}
	if _, err := f.s.Call("POST", standbyProject, "zones/"+standbyZone+"/instanceGroupManagers/pc/listPerInstanceConfigs", map[string][]string{"orderBy": {"name"}}, obj{}); err == nil {
		t.Error("listPerInstanceConfigs with orderBy was taken")
	}

	// Applied.
	if err := f.applyTo("NONE", vm); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, f.s)
	if p := f.pics()[vm]; p.GetStatus() != "EFFECTIVE" {
		t.Fatalf("the config once applied: %v", p)
	}
	if g := f.get(); !g.GetStatus().GetStateful().GetPerInstanceConfigs().GetAllEffective() {
		t.Fatalf("allEffective once applied: %v", g.GetStatus().GetStateful())
	}
	o, md := vmMeta(t, f.s, standbyZone, vm)
	if d := diskOf(o, "extra"); d == nil || d["autoDelete"] != false || md["role"] != "primary" || md["created-by"] == "" {
		t.Fatalf("the VM once its config is applied: disks %v, metadata %v", o["disks"], md)
	}
	if mi := f.managed()[vm]; mi.GetPreservedStateFromConfig().GetMetadata()["role"] != "primary" || mi.GetPreservedStateFromConfig().GetDisks()["extra"] == nil {
		t.Fatalf("preservedStateFromConfig: %v", mi.GetPreservedStateFromConfig())
	}

	// A patch: role removed, tier added; the disk kept.
	cur := f.pics()[vm]
	if err := f.wait(f.igms.PatchPerInstanceConfigs(f.ctx, &computepb.PatchPerInstanceConfigsInstanceGroupManagerRequest{Project: standbyProject, Zone: standbyZone,
		InstanceGroupManager: "pc", InstanceGroupManagersPatchPerInstanceConfigsReqResource: &computepb.InstanceGroupManagersPatchPerInstanceConfigsReq{
			PerInstanceConfigs: []*computepb.PerInstanceConfig{{Name: proto.String(vm), Fingerprint: cur.Fingerprint,
				PreservedState: &computepb.PreservedState{Metadata: map[string]string{"tier": "gold"}}}}}})); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.Call("POST", standbyProject, "zones/"+standbyZone+"/instanceGroupManagers/pc/patchPerInstanceConfigs", nil,
		obj{"perInstanceConfigs": []any{map[string]any{"name": vm, "preservedState": map[string]any{"metadata": map[string]any{"role": nil}}}}}); err != nil {
		t.Fatal(err)
	}
	p = f.pics()[vm]
	if p.GetStatus() != "UNAPPLIED" || p.GetPreservedState().GetMetadata()["tier"] != "gold" || p.GetPreservedState().GetMetadata()["role"] != "" || p.GetPreservedState().GetDisks()["extra"] == nil {
		t.Fatalf("after the patches: %v", p)
	}
	// recreateInstances applies it, keeping the extra disk.
	f.must("recreate")(f.igms.RecreateInstances(f.ctx, &computepb.RecreateInstancesInstanceGroupManagerRequest{Project: standbyProject, Zone: standbyZone, InstanceGroupManager: "pc",
		InstanceGroupManagersRecreateInstancesRequestResource: &computepb.InstanceGroupManagersRecreateInstancesRequest{Instances: []string{"zones/" + standbyZone + "/instances/" + vm}}}))
	f.settle("recreated", time.Second)
	o, md = vmMeta(t, f.s, standbyZone, vm)
	if d := diskOf(o, "extra"); d == nil || str(d, "source") != extra || md["tier"] != "gold" || md["role"] != "" {
		t.Fatalf("after recreate: disks %v, metadata %v", o["disks"], md)
	}
	if p := f.pics()[vm]; p.GetStatus() != "EFFECTIVE" {
		t.Fatalf("the config after recreate: %v", p)
	}

	// Deleted: UNAPPLIED_DELETION, then gone once applied, the disk
	// detached and kept.
	f.must("deletePerInstanceConfigs")(f.igms.DeletePerInstanceConfigs(f.ctx, &computepb.DeletePerInstanceConfigsInstanceGroupManagerRequest{Project: standbyProject, Zone: standbyZone,
		InstanceGroupManager: "pc", InstanceGroupManagersDeletePerInstanceConfigsReqResource: &computepb.InstanceGroupManagersDeletePerInstanceConfigsReq{Names: []string{vm}}}))
	if p := f.pics()[vm]; p.GetStatus() != "UNAPPLIED_DELETION" {
		t.Fatalf("a deleted config before it is applied: %v", p)
	}
	if g := f.get(); g.GetStatus().GetStateful().GetHasStatefulConfig() {
		t.Fatalf("hasStatefulConfig with only a deleted config: %v", g.GetStatus().GetStateful())
	}
	if err := f.applyTo("NONE", vm); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, f.s)
	if _, ok := f.pics()[vm]; ok {
		t.Fatal("the deleted config is still listed once applied")
	}
	o, md = vmMeta(t, f.s, standbyZone, vm)
	if diskOf(o, "extra") != nil || md["tier"] != "" || f.res(extra) == nil {
		t.Fatalf("after the deletion is applied: disks %v, metadata %v, extra %v", o["disks"], md, f.res(extra) != nil)
	}
	if f.managed()[vm].GetPreservedStateFromConfig() != nil {
		t.Fatal("preservedStateFromConfig after the deletion")
	}

	// Abandoned: its config deleted, the VM keeping the disk.
	if err := f.updatePICs(&computepb.PerInstanceConfig{Name: proto.String(other), PreservedState: &computepb.PreservedState{
		Disks: map[string]*computepb.PreservedStatePreservedDisk{"extra": {Source: proto.String(extra)}}}}); err != nil {
		t.Fatal(err)
	}
	if err := f.applyTo("NONE", other); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, f.s)
	f.must("abandon")(f.igms.AbandonInstances(f.ctx, &computepb.AbandonInstancesInstanceGroupManagerRequest{Project: standbyProject, Zone: standbyZone,
		InstanceGroupManager: "pc", InstanceGroupManagersAbandonInstancesRequestResource: &computepb.InstanceGroupManagersAbandonInstancesRequest{Instances: []string{"zones/" + standbyZone + "/instances/" + other}}}))
	if _, ok := f.pics()[other]; ok {
		t.Fatal("an abandoned VM's config is still listed")
	}
	f.settle("abandoned", abandonDelay+time.Second)
	o, _ = vmMeta(t, f.s, standbyZone, other)
	if d := diskOf(o, "extra"); d == nil || d["autoDelete"] != false {
		t.Fatalf("the abandoned VM's disks: %v", o["disks"])
	}
}

// TestMIGCreateInstancesAndProactiveConfigs2319 (#2319): createInstances
// through the official client makes a VM of a given name with its config
// (stateful metadata), targetSize up by one, the config EFFECTIVE once it
// is made; a name already in the group is refused (409). With a PROACTIVE
// RECREATE update policy, a config is APPLYING until the group applies it
// itself (the group not stable meanwhile), then EFFECTIVE. A config's
// static internal IP (literal, not yet reserved) is reserved and applied
// by a replacement.
func TestMIGCreateInstancesAndProactiveConfigs2319(t *testing.T) {
	f := newStandbyFixture(t)
	f.group = "ci"
	f.must("insert")(f.igms.Insert(f.ctx, &computepb.InsertInstanceGroupManagerRequest{Project: standbyProject, Zone: standbyZone,
		InstanceGroupManagerResource: &computepb.InstanceGroupManager{Name: proto.String("ci"), BaseInstanceName: proto.String("ci"),
			InstanceTemplate: proto.String("global/instanceTemplates/t"), TargetSize: proto.Int32(0)}}))
	create := func(name string, md map[string]string) error {
		return f.wait(f.igms.CreateInstances(f.ctx, &computepb.CreateInstancesInstanceGroupManagerRequest{Project: standbyProject, Zone: standbyZone,
			InstanceGroupManager: "ci", InstanceGroupManagersCreateInstancesRequestResource: &computepb.InstanceGroupManagersCreateInstancesRequest{
				Instances: []*computepb.PerInstanceConfig{{Name: proto.String(name), PreservedState: &computepb.PreservedState{Metadata: md}}}}}))
	}
	if err := create("db-0", map[string]string{"shard": "0"}); err != nil {
		t.Fatal(err)
	}
	if g := f.get(); g.GetTargetSize() != 1 {
		t.Fatalf("targetSize after createInstances: %d", g.GetTargetSize())
	}
	l := f.settle("made", 0)
	if _, ok := l["db-0"]; !ok || len(l) != 1 {
		t.Fatalf("after createInstances: %v", l)
	}
	if _, md := vmMeta(t, f.s, standbyZone, "db-0"); md["shard"] != "0" {
		t.Fatalf("db-0's metadata: %v", md)
	}
	if p := f.pics()["db-0"]; p.GetStatus() != "EFFECTIVE" {
		t.Fatalf("db-0's config: %v", p)
	}
	if err := create("db-0", nil); abandonCode(err) != 409 {
		t.Fatalf("createInstances of a name in the group: %v, want 409", err)
	}

	// PROACTIVE: the group applies the config itself.
	if err := f.patch("proactive", &computepb.InstanceGroupManager{UpdatePolicy: &computepb.InstanceGroupManagerUpdatePolicy{
		Type: proto.String("PROACTIVE"), ReplacementMethod: proto.String("RECREATE"), MaxSurge: &computepb.FixedOrPercent{Fixed: proto.Int32(0)},
		MaxUnavailable: &computepb.FixedOrPercent{Fixed: proto.Int32(1)}}}); err != nil {
		t.Fatal(err)
	}
	o := f.res("projects/" + standbyProject + "/zones/" + standbyZone + "/instances/db-0")
	ip := vmIP(o, "internalIPs", "nic0")
	parts := strings.Split(ip, ".")
	want := strings.Join(parts[:3], ".") + ".200"
	if err := f.updatePICs(&computepb.PerInstanceConfig{Name: proto.String("db-0"), PreservedState: &computepb.PreservedState{
		Metadata:    map[string]string{"shard": "1"},
		InternalIPs: map[string]*computepb.PreservedStatePreservedNetworkIp{"nic0": {IpAddress: &computepb.PreservedStatePreservedNetworkIpIpAddress{Literal: proto.String(want)}}}}}); err != nil {
		t.Fatal(err)
	}
	if p := f.pics()["db-0"]; p.GetStatus() != "APPLYING" {
		t.Fatalf("a config of a PROACTIVE group: %v", p)
	}
	if f.get().GetStatus().GetIsStable() {
		t.Fatal("the group is stable while it applies a config")
	}
	f.settle("applied", time.Second)
	if p := f.pics()["db-0"]; p.GetStatus() != "EFFECTIVE" {
		t.Fatalf("the config once applied: %v", p)
	}
	o, md := vmMeta(t, f.s, standbyZone, "db-0")
	if vmIP(o, "internalIPs", "nic0") != want || md["shard"] != "1" {
		t.Fatalf("db-0 once its config is applied: IP %s (want %s), metadata %v", vmIP(o, "internalIPs", "nic0"), want, md)
	}
	if a := f.res("projects/" + standbyProject + "/regions/us-central1/addresses/db-0-nic0-int"); str(a, "status") != "IN_USE" || str(a, "address") != want {
		t.Fatalf("the reserved literal: %v", a)
	}
}

// TestMIGStatefulRegional2319 (#2319): a regional group needs proactive
// redistribution off for stateful configuration (400 otherwise); with it
// off, regionInstanceGroupManagers.createInstances puts a VM with a
// stateful zonal disk in the disk's zone, and its config lists through
// the regional listPerInstanceConfigs.
func TestMIGStatefulRegional2319(t *testing.T) {
	s, _, _, rigms := zoneFullFixture(t)
	ctx := context.Background()
	statefulTemplate(t, s, "st")
	pol := &computepb.StatefulPolicy{PreservedState: &computepb.StatefulPolicyPreservedState{
		Disks: map[string]*computepb.StatefulPolicyPreservedStateDiskDevice{"data": {}}}}
	insert := func(name, redist string) error {
		g := regionalGroup(name, "EVEN", nil, 0)
		g.InstanceTemplate = proto.String("global/instanceTemplates/st")
		g.UpdatePolicy = &computepb.InstanceGroupManagerUpdatePolicy{InstanceRedistributionType: proto.String(redist)}
		g.StatefulPolicy = pol
		op, err := rigms.Insert(ctx, &computepb.InsertRegionInstanceGroupManagerRequest{Project: standbyProject, Region: "us-central1", InstanceGroupManagerResource: g})
		if err == nil {
			err = op.Wait(ctx)
		}
		waitIdle(t, s)
		return err
	}
	if err := insert("rbad", "PROACTIVE"); abandonCode(err) != 400 {
		t.Fatalf("a regional stateful group with proactive redistribution: %v, want 400", err)
	}
	if err := insert("rs", "NONE"); err != nil {
		t.Fatal(err)
	}
	if g, err := rigms.Get(ctx, &computepb.GetRegionInstanceGroupManagerRequest{Project: standbyProject, Region: "us-central1", InstanceGroupManager: "rs"}); err != nil ||
		g.GetStatefulPolicy().GetPreservedState().GetDisks()["data"].GetAutoDelete() != "NEVER" {
		t.Fatalf("the regional group's policy: %v, %v", g.GetStatefulPolicy(), err)
	}
	if _, err := s.Call("POST", standbyProject, "zones/us-central1-b/disks", nil, obj{"name": "db-disk", "sizeGb": "10"}); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, s)
	op, err := rigms.CreateInstances(ctx, &computepb.CreateInstancesRegionInstanceGroupManagerRequest{Project: standbyProject, Region: "us-central1", InstanceGroupManager: "rs",
		RegionInstanceGroupManagersCreateInstancesRequestResource: &computepb.RegionInstanceGroupManagersCreateInstancesRequest{Instances: []*computepb.PerInstanceConfig{
			{Name: proto.String("db-1"), PreservedState: &computepb.PreservedState{Disks: map[string]*computepb.PreservedStatePreservedDisk{
				"db": {Source: proto.String("zones/us-central1-b/disks/db-disk")}}}}}}})
	if err == nil {
		err = op.Wait(ctx)
	}
	if err != nil {
		t.Fatal(err)
	}
	waitIdle(t, s)
	o, err := s.Call("GET", standbyProject, "zones/us-central1-b/instances/db-1", nil, nil)
	if err != nil {
		t.Fatalf("db-1 in us-central1-b: %v", err)
	}
	if d := vmDisk(o, "db"); d == nil || !strings.HasSuffix(str(d, "source"), "/disks/db-disk") {
		t.Fatalf("db-1's disks: %v", o["disks"])
	}
	it := rigms.ListPerInstanceConfigs(ctx, &computepb.ListPerInstanceConfigsRegionInstanceGroupManagersRequest{Project: standbyProject, Region: "us-central1", InstanceGroupManager: "rs"})
	p, err := it.Next()
	if err != nil || p.GetName() != "db-1" || p.GetStatus() != "EFFECTIVE" {
		t.Fatalf("the regional listPerInstanceConfigs: %v, %v", p, err)
	}
	var _ *computeapi.RegionInstanceGroupManagersClient = rigms
}
