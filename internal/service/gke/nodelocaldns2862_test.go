package gke

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// nlFake records the node DNS a cluster is given and its NodeLocal
// DNSCache syncs.
type nlFake struct {
	*upFake
	nmu   sync.Mutex
	calls []string
}

func (f *nlFake) SetNodeDNS(_ context.Context, kind string, d NodeDNS, existing bool) error {
	f.nmu.Lock()
	defer f.nmu.Unlock()
	f.calls = append(f.calls, fmt.Sprintf("dns nodeLocal=%v existing=%v", d.NodeLocal, existing))
	return nil
}

func (f *nlFake) SyncNodeLocalDNS(_ context.Context, kind string) error {
	f.nmu.Lock()
	defer f.nmu.Unlock()
	f.calls = append(f.calls, "sync")
	return nil
}

func (f *nlFake) got() string {
	f.nmu.Lock()
	defer f.nmu.Unlock()
	out := strings.Join(f.calls, ", ")
	f.calls = nil
	return out
}

// nodeNames are a pool's nodes in the fake.
func (f *nlFake) nodeNames(pool string) string {
	f.umu.Lock()
	defer f.umu.Unlock()
	var n []string
	for _, x := range f.pools[pool] {
		n = append(n, x.Name)
	}
	return strings.Join(n, " ")
}

// TestNodeLocalDNSUpdateRecreatesNodes2862: enabling or disabling
// NodeLocal DNSCache on a Standard cluster is an UPDATE_CLUSTER operation
// that sets what new nodes get and leaves the nodes alone; each pool's
// nodes are then re-created, with surge upgrades, in an UPGRADE_NODES
// operation once the maintenance policy allows node maintenance
// (kubernetes-engine/docs/how-to/nodelocal-dns-cache and
// concepts/managing-clusters, re-read 2026-12-13), or at once by a
// same-version upgrade.
func TestNodeLocalDNSUpdateRecreatesNodes2862(t *testing.T) {
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	var clk sync.Mutex
	clock := func() time.Time { clk.Lock(); defer clk.Unlock(); return now }
	set := func(t time.Time) { clk.Lock(); now = t; clk.Unlock() }
	f := &nlFake{upFake: newUpFake()}
	s, err := NewServer(f, Options{Instance: "cloudburrow-t", Now: clock, AutoUpgradeInterval: -1,
		Versions: []Version{{GKE: newV, Image: newImg}, {GKE: oldV, Image: oldImg}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	ctx := context.Background()
	parent := "projects/p/locations/us-central1-a"
	mk := func(name string, mp *containerpb.MaintenancePolicy, us *containerpb.NodePool_UpgradeSettings) string {
		t.Helper()
		op, err := s.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: parent, Cluster: &containerpb.Cluster{
			Name: name, InitialClusterVersion: newV, MaintenancePolicy: mp,
			// Made without the add-on, on by default from
			// 1.34.1-gke.3720000 (#2880).
			AddonsConfig: &containerpb.AddonsConfig{DnsCacheConfig: &containerpb.DnsCacheConfig{}},
			NodePools:    []*containerpb.NodePool{{Name: "default-pool", InitialNodeCount: 2, UpgradeSettings: us}}}})
		if err != nil {
			t.Fatal(err)
		}
		if got := wait(t, s, "p", "us-central1-a", op); got.Error != nil {
			t.Fatal(got.Error)
		}
		return parent + "/clusters/" + name
	}
	update := func(name string, enabled bool) *containerpb.Operation {
		t.Helper()
		op, err := s.UpdateCluster(ctx, &containerpb.UpdateClusterRequest{Name: name, Update: &containerpb.ClusterUpdate{
			DesiredAddonsConfig: &containerpb.AddonsConfig{DnsCacheConfig: &containerpb.DnsCacheConfig{Enabled: enabled}}}})
		if err != nil {
			t.Fatal(err)
		}
		if op.OperationType != containerpb.Operation_UPDATE_CLUSTER {
			t.Errorf("the add-on update's operation is %v, want UPDATE_CLUSTER", op.OperationType)
		}
		if got := wait(t, s, "p", "us-central1-a", op); got.Error != nil {
			t.Fatal(got.Error)
		}
		return op
	}

	// A daily window at 03:00, and a blue-green pool: re-created with
	// surge upgrades all the same.
	st := containerpb.NodePoolUpdateStrategy_BLUE_GREEN
	window := &containerpb.MaintenancePolicy{Window: &containerpb.MaintenanceWindow{
		Policy: &containerpb.MaintenanceWindow_DailyMaintenanceWindow{DailyMaintenanceWindow: &containerpb.DailyMaintenanceWindow{StartTime: "03:00"}}}}
	name := mk("nl1", window, &containerpb.NodePool_UpgradeSettings{Strategy: &st, BlueGreenSettings: &containerpb.BlueGreenSettings{}})
	before := f.nodeNames("default-pool")
	f.got()
	update(name, true)
	if got := f.got(); got != "dns nodeLocal=true existing=false" {
		t.Errorf("the update gave the nodes %q", got)
	}
	c, _ := s.GetCluster(ctx, &containerpb.GetClusterRequest{Name: name})
	if !c.GetAddonsConfig().GetDnsCacheConfig().GetEnabled() {
		t.Fatalf("addonsConfig = %v", c.GetAddonsConfig())
	}
	if got := f.nodeNames("default-pool"); got != before {
		t.Errorf("the update itself replaced the nodes: %s -> %s", before, got)
	}
	// Outside the window: not yet.
	if ops := s.AutoUpgrade(); len(ops) != 0 {
		t.Fatalf("re-created outside the maintenance window: %v", ops)
	}
	// In it: the pool's nodes are re-created, by surge.
	set(time.Date(2026, 11, 21, 4, 0, 0, 0, time.UTC))
	ops := s.AutoUpgrade()
	if len(ops) != 1 || ops[0].OperationType != containerpb.Operation_UPGRADE_NODES || !strings.HasSuffix(ops[0].TargetLink, "/nodePools/default-pool") {
		t.Fatalf("in the window: %v", ops)
	}
	if got := wait(t, s, "p", "us-central1-a", ops[0]); got.Error != nil {
		t.Fatal(got.Error)
	}
	after := f.nodeNames("default-pool")
	for _, n := range strings.Fields(before) {
		if strings.Contains(" "+after+" ", " "+n+" ") {
			t.Errorf("node %s survived the re-creation: %s", n, after)
		}
	}
	if len(strings.Fields(after)) != 2 {
		t.Errorf("after the re-creation: %s", after)
	}
	if e := f.events(); !strings.Contains(e, "add ") || strings.Contains(e, "uncordon") {
		t.Errorf("events = %s", e)
	}
	if got := f.got(); got != "sync" {
		t.Errorf("after the re-creation: %q", got)
	}
	c, _ = s.GetCluster(ctx, &containerpb.GetClusterRequest{Name: name})
	if c.NodePools[0].Version != newV || c.NodePools[0].Status != containerpb.NodePool_RUNNING {
		t.Errorf("pool after: %s %v", c.NodePools[0].Version, c.NodePools[0].Status)
	}
	if ops := s.AutoUpgrade(); len(ops) != 0 {
		t.Errorf("re-created twice: %v", ops)
	}
	// The same setting again changes nothing.
	op, err := s.UpdateCluster(ctx, &containerpb.UpdateClusterRequest{Name: name, Update: &containerpb.ClusterUpdate{
		DesiredAddonsConfig: &containerpb.AddonsConfig{DnsCacheConfig: &containerpb.DnsCacheConfig{Enabled: true}}}})
	if err != nil {
		t.Fatal(err)
	}
	wait(t, s, "p", "us-central1-a", op)
	if ops := s.AutoUpgrade(); len(ops) != 0 {
		t.Errorf("an unchanged add-on re-created the nodes: %v", ops)
	}

	// A NO_MINOR_OR_NODE_UPGRADES exclusion holds the re-creation; a
	// same-version upgrade applies it at once (the documented workaround).
	excl := &containerpb.MaintenancePolicy{Window: &containerpb.MaintenanceWindow{MaintenanceExclusions: map[string]*containerpb.TimeWindow{"freeze": {
		StartTime: timestamppb.New(now.Add(-time.Hour)), EndTime: timestamppb.New(now.Add(48 * time.Hour)),
		Options: &containerpb.TimeWindow_MaintenanceExclusionOptions{MaintenanceExclusionOptions: &containerpb.MaintenanceExclusionOptions{
			Scope: containerpb.MaintenanceExclusionOptions_NO_MINOR_OR_NODE_UPGRADES}}}}}}
	name2 := mk("nl2", excl, nil)
	before = f.nodeNames("default-pool")
	update(name2, true)
	if ops := s.AutoUpgrade(); len(ops) != 0 {
		t.Fatalf("re-created during an exclusion: %v", ops)
	}
	op, err = s.UpdateNodePool(ctx, &containerpb.UpdateNodePoolRequest{Name: name2 + "/nodePools/default-pool", NodeVersion: newV})
	if err != nil {
		t.Fatal(err)
	}
	if op.OperationType != containerpb.Operation_UPGRADE_NODES {
		t.Errorf("same-version upgrade: %v", op.OperationType)
	}
	if got := wait(t, s, "p", "us-central1-a", op); got.Error != nil {
		t.Fatal(got.Error)
	}
	if ops := s.AutoUpgrade(); len(ops) != 0 {
		t.Errorf("re-created again after the manual upgrade: %v", ops)
	}
	// Without a pending change, a same-version upgrade re-creates nothing.
	op, err = s.UpdateNodePool(ctx, &containerpb.UpdateNodePoolRequest{Name: name2 + "/nodePools/default-pool", NodeVersion: newV})
	if err != nil {
		t.Fatal(err)
	}
	if op.OperationType == containerpb.Operation_UPGRADE_NODES {
		wait(t, s, "p", "us-central1-a", op)
	}

	// Disabling on a cluster with no window: re-created at the next pass.
	name3 := mk("nl3", nil, nil)
	update(name3, true)
	if ops := s.AutoUpgrade(); len(ops) != 1 {
		t.Fatalf("no window: %v", ops)
	} else {
		wait(t, s, "p", "us-central1-a", ops[0])
	}
	f.got()
	update(name3, false)
	if got := f.got(); got != "dns nodeLocal=false existing=false" {
		t.Errorf("disabling gave the nodes %q", got)
	}
	ops = s.AutoUpgrade()
	if len(ops) != 1 || ops[0].OperationType != containerpb.Operation_UPGRADE_NODES {
		t.Fatalf("disable: %v", ops)
	}
	wait(t, s, "p", "us-central1-a", ops[0])
	c, _ = s.GetCluster(ctx, &containerpb.GetClusterRequest{Name: name3})
	if c.GetAddonsConfig().GetDnsCacheConfig().GetEnabled() {
		t.Errorf("still enabled: %v", c.GetAddonsConfig())
	}
}

// TestNodeLocalDNSAutopilot2862: an Autopilot cluster's NodeLocal
// DNSCache "is enabled by default and cannot be disabled".
func TestNodeLocalDNSAutopilot2862(t *testing.T) {
	s, _ := newTestServer(t, "")
	ctx := context.Background()
	parent := "projects/p/locations/us-central1"
	op, err := s.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: parent, Cluster: &containerpb.Cluster{
		Name: "ap", Autopilot: &containerpb.Autopilot{Enabled: true}}})
	if err != nil {
		t.Fatal(err)
	}
	wait(t, s, "p", "us-central1", op)
	_, err = s.UpdateCluster(ctx, &containerpb.UpdateClusterRequest{Name: parent + "/clusters/ap", Update: &containerpb.ClusterUpdate{
		DesiredAddonsConfig: &containerpb.AddonsConfig{DnsCacheConfig: &containerpb.DnsCacheConfig{Enabled: false}}}})
	wantCode(t, "disabling Autopilot's NodeLocal DNSCache", err, codes.InvalidArgument)
}
