package redisadmin

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	memorystorepb "cloud.google.com/go/memorystore/apiv1/memorystorepb"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// releaseNodes is vkNodes recording the release and version each node
// started with.
type releaseNodes struct {
	*vkNodes
	mu       sync.Mutex
	releases map[string]string // server -> Spec.Version + "@" + Spec.Release
}

func (f *releaseNodes) StartClusterNode(ctx context.Context, spec Spec) (string, string, int, error) {
	f.mu.Lock()
	f.releases[spec.Server] = spec.Version + "@" + spec.Release
	f.mu.Unlock()
	return f.vkNodes.StartClusterNode(ctx, spec)
}

// runs is the releases the instance's current nodes started with.
func (f *releaseNodes) runs(t *testing.T, c *clusters, name string) []string {
	t.Helper()
	c.mu.Lock()
	var servers []string
	for _, n := range c.byName[name].Nodes {
		servers = append(servers, n.Server)
	}
	c.mu.Unlock()
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, s := range servers {
		out = append(out, f.releases[s])
	}
	return out
}

// TestValkeyMaintenanceVersions2458 (#2458): a Memorystore for Valkey
// instance of each engine line runs its newest release, with no available
// maintenance version; CloudBurrow's control call puts one on the previous
// release, whose nodes then run that image and list the newer release; a
// v1 update of maintenance_version alone moves it onto the newer, its
// nodes replaced under the operation; an older or the same version, a
// version with another field and a create on the previous release are
// refused; current_default is the newest; an engine upgrade runs the new
// line's newest release.
func TestValkeyMaintenanceVersions2458(t *testing.T) {
	for _, line := range []string{"VALKEY_7_2", "VALKEY_8_0", "VALKEY_9_0", "VALKEY_9_1"} {
		if got := maintenanceReleases[line]; len(got) != 2 || got[0] != PreviousRelease || got[1] != CurrentRelease {
			t.Errorf("%s releases = %v", line, got)
		}
	}
	oldEvery := healthEvery
	healthEvery = time.Hour
	t.Cleanup(func() { healthEvery = oldEvery })
	s, _ := newHA(t)
	f := &releaseNodes{vkNodes: &vkNodes{t: t, nodes: map[string]*vkNode{}, byAddr: map[string]*vkNode{}}, releases: map[string]string{}}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s.EnableValkey(ctx, f, func(addr, _, _ string) ClusterNode { return vkConn{f.vkNodes, addr} }, nil)
	ms := NewMemorystoreServer(s)
	c := s.valkey
	name := haParent + "/instances/vk-rel"
	create := func(id, mv string) error {
		in := &memorystorepb.Instance{Mode: memorystorepb.Instance_CLUSTER_DISABLED, ReplicaCount: proto.Int32(1),
			NodeType: memorystorepb.Instance_SHARED_CORE_NANO, EngineVersion: "VALKEY_7_2",
			PscAutoConnections: []*memorystorepb.PscAutoConnection{{ProjectId: "test-project", Network: "projects/test-project/global/networks/default"}}}
		if mv != "" {
			in.MaintenanceVersion = proto.String(mv)
		}
		_, err := ms.CreateInstance(ctx, &memorystorepb.CreateInstanceRequest{Parent: haParent, InstanceId: id, Instance: in})
		return err
	}
	if err := create("vk-old", PreviousRelease); err == nil || !strings.Contains(err.Error(), "newest") {
		t.Errorf("create on %s: %v, want INVALID_ARGUMENT (a create runs the newest)", PreviousRelease, err)
	}
	if err := create("vk-rel", ""); err != nil {
		t.Fatal(err)
	}
	get := func() *memorystorepb.Instance {
		t.Helper()
		inst, err := ms.GetInstance(ctx, &memorystorepb.GetInstanceRequest{Name: name})
		if err != nil {
			t.Fatal(err)
		}
		return inst
	}
	waitActive := func() *memorystorepb.Instance {
		t.Helper()
		var inst *memorystorepb.Instance
		for i := 0; i < 1000; i++ {
			if inst = get(); inst.GetState() == memorystorepb.Instance_ACTIVE {
				return inst
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("instance %v is not ACTIVE", inst)
		return nil
	}
	waitOp := func(op string) {
		t.Helper()
		for i := 0; ; i++ {
			got, err := s.created.ops.Get(op)
			if err != nil {
				t.Fatal(err)
			}
			if got.Done() {
				if e := got.Error; e != nil {
					t.Fatalf("operation %s: %v", op, e)
				}
				return
			}
			if i == 1000 {
				t.Fatalf("operation %s is not done", op)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	check := func(want string, available []string) {
		t.Helper()
		inst := waitActive()
		if inst.GetEffectiveMaintenanceVersion() != want || strings.Join(inst.GetAvailableMaintenanceVersions(), ",") != strings.Join(available, ",") {
			t.Fatalf("effective %q available %v, want %s %v", inst.GetEffectiveMaintenanceVersion(), inst.GetAvailableMaintenanceVersions(), want, available)
		}
		for _, r := range f.runs(t, c, name) {
			if r != "VALKEY_7_2@"+want {
				t.Fatalf("a node runs %s, want VALKEY_7_2@%s (%v)", r, want, f.runs(t, c, name))
			}
		}
	}
	check(CurrentRelease, nil)

	// The control call puts it on the previous release.
	op, err := s.SetValkeyMaintenanceRelease(name, PreviousRelease)
	if err != nil {
		t.Fatal(err)
	}
	waitOp(op)
	check(PreviousRelease, []string{CurrentRelease})
	if _, err := s.SetValkeyMaintenanceRelease(name, "20200101_00_00"); err == nil {
		t.Error("a release of no line was taken")
	}

	update := func(mv string, paths ...string) (string, error) {
		in := &memorystorepb.Instance{Name: name, MaintenanceVersion: proto.String(mv), DeletionProtectionEnabled: proto.Bool(false)}
		o, err := ms.UpdateInstance(ctx, &memorystorepb.UpdateInstanceRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: paths}, Instance: in})
		return o.GetName(), err
	}
	for _, tc := range []struct {
		mv    string
		paths []string
	}{
		{PreviousRelease, []string{"maintenance_version"}},                               // the version running
		{"20250101_00_00", []string{"maintenance_version"}},                              // not available
		{CurrentRelease, []string{"maintenance_version", "deletion_protection_enabled"}}, // not alone
	} {
		if _, err := update(tc.mv, tc.paths...); err == nil {
			t.Errorf("update to %s with %v was taken", tc.mv, tc.paths)
		}
	}
	// The self-service update: UPDATING until the nodes are replaced.
	op, err = update(CurrentRelease, "maintenance_version")
	if err != nil {
		t.Fatal(err)
	}
	waitOp(op)
	check(CurrentRelease, nil)
	if got := get().GetMaintenanceVersion(); got != CurrentRelease {
		t.Errorf("maintenance_version = %q, want %s", got, CurrentRelease)
	}
	// Newer only; current_default is the newest, which it runs.
	if _, err := update(PreviousRelease, "maintenance_version"); err == nil {
		t.Error("a move to an older release was taken")
	}
	if op, err = update(currentDefault, "maintenance_version"); err != nil {
		t.Fatal(err)
	}
	waitOp(op)
	check(CurrentRelease, nil)

	// An engine upgrade from the previous release runs the new line's
	// newest release.
	if op, err = s.SetValkeyMaintenanceRelease(name, PreviousRelease); err != nil {
		t.Fatal(err)
	}
	waitOp(op)
	o, err := ms.UpdateInstance(ctx, &memorystorepb.UpdateInstanceRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"engine_version"}},
		Instance: &memorystorepb.Instance{Name: name, EngineVersion: "VALKEY_8_0"}})
	if err != nil {
		t.Fatal(err)
	}
	waitOp(o.GetName())
	inst := waitActive()
	if inst.GetEffectiveMaintenanceVersion() != CurrentRelease || len(inst.GetAvailableMaintenanceVersions()) != 0 {
		t.Errorf("after the upgrade: effective %q available %v", inst.GetEffectiveMaintenanceVersion(), inst.GetAvailableMaintenanceVersions())
	}
	for _, r := range f.runs(t, c, name) {
		if r != "VALKEY_8_0@"+CurrentRelease {
			t.Errorf("after the upgrade a node runs %s", r)
		}
	}

	// simulate_maintenance_event schedules an event now.
	if _, err := ms.UpdateInstance(ctx, &memorystorepb.UpdateInstanceRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"simulate_maintenance_event"}},
		Instance: &memorystorepb.Instance{Name: name, SimulateMaintenanceEvent: proto.Bool(true)}}); err != nil {
		t.Fatal(err)
	}
}
