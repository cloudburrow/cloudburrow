package sqladmin

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	sqladminapi "google.golang.org/api/sqladmin/v1"
)

// msPool is a SQL Server read pool of master with n nodes.
func msPool(name, master string, n int64) *sqladminapi.DatabaseInstance {
	return &sqladminapi.DatabaseInstance{Name: name, MasterInstanceName: master, InstanceType: "READ_POOL_INSTANCE", NodeCount: n,
		Settings: &sqladminapi.Settings{Tier: "db-perf-optimized-N-2", Edition: "ENTERPRISE_PLUS"}}
}

func msPoolInsert(t *testing.T, svc *sqladminapi.Service, in *sqladminapi.DatabaseInstance, accept bool) (string, error) {
	t.Helper()
	call := svc.Instances.Insert("proj", in)
	if accept {
		call.Header().Set(EULAHeader, "Y")
	}
	op, err := call.Do()
	if err != nil {
		return "", err
	}
	return opErr(t, svc, op, nil), nil
}

// A SQL Server read pool (#2345), as Google documents it
// (sqlserver/about-read-pools, create-read-pool, read-pool-autoscaling,
// read 2026-11-30), with no SQL Server image run: the user accepts
// Microsoft's licence for its servers (412 without); its primary is SQL
// Server 2017, 2019 or 2022 Enterprise on the Enterprise Plus edition;
// it has 1 to 7 nodes, and with the primary's other replicas and pools
// at most seven; a primary has no cascadable replica beside a pool; each
// node is seeded from the primary's databases and logins and restores
// each of its log backups after; added nodes are seeded, removed nodes
// forgotten; a conversion to a read replica seeds the replica; and the
// autoscaler's connections target is 10 to 32,767.
func TestSQLServerReadPool(t *testing.T) {
	srv, svc, prov, _ := msBackupServer(t)
	std := msInstance("std", "SQLSERVER_2022_STANDARD")
	std.Settings.Edition = "ENTERPRISE_PLUS"
	msCreate(t, svc, std, true)
	if _, err := msPoolInsert(t, svc, msPool("stdrp", "std", 2), true); code(err) != 400 || !strings.Contains(err.Error(), "Enterprise") {
		t.Errorf("a pool of a SQL Server Standard instance: %v, want 400", err)
	}
	ent := msInstance("ent", "SQLSERVER_2022_ENTERPRISE")
	msCreate(t, svc, ent, true)
	if _, err := msPoolInsert(t, svc, msPool("entrp", "ent", 2), true); code(err) != 400 || !strings.Contains(err.Error(), "Enterprise Plus") {
		t.Errorf("a pool of a Cloud SQL Enterprise edition instance: %v, want 400", err)
	}
	pri := msInstance("pri", "SQLSERVER_2022_ENTERPRISE")
	pri.Settings.Edition = "ENTERPRISE_PLUS"
	msCreate(t, svc, pri, true)
	pe := prov.engine("pri")
	pe.set("app", "v1")
	pe.logins = append(pe.logins, MSLogin{Name: "app", PasswordHash: "0x0200BB", SID: "0xAB"})

	if _, err := msPoolInsert(t, svc, msPool("rp", "pri", 2), false); code(err) != 412 {
		t.Errorf("a pool with no acceptance of Microsoft's licence: %v, want 412", err)
	}
	if _, err := msPoolInsert(t, svc, msPool("rp", "pri", 8), true); code(err) != 400 || !strings.Contains(err.Error(), "between 1 and 7") {
		t.Errorf("a pool of 8 nodes: %v, want 400", err)
	}
	as := msPool("rp", "pri", 2)
	as.Settings.ReadPoolAutoScaleConfig = &sqladminapi.ReadPoolAutoScaleConfig{Enabled: true, MinNodeCount: 1, MaxNodeCount: 3,
		TargetMetrics: []*sqladminapi.TargetMetric{{Metric: "AVERAGE_DB_CONNECTIONS", TargetValue: 40000}}}
	if _, err := msPoolInsert(t, svc, as, true); code(err) != 400 || !strings.Contains(err.Error(), "32767") {
		t.Errorf("a connections target of 40000: %v, want 400", err)
	}
	as.Settings.ReadPoolAutoScaleConfig.MaxNodeCount = 8
	as.Settings.ReadPoolAutoScaleConfig.TargetMetrics[0].TargetValue = 50
	if _, err := msPoolInsert(t, svc, as, true); code(err) != 400 || !strings.Contains(err.Error(), " 7") {
		t.Errorf("an autoscaling maximum of 8: %v, want 400", err)
	}
	pooled := msPool("rp", "pri", 2)
	pooled.Settings.ConnectionPoolConfig = &sqladminapi.ConnectionPoolConfig{ConnectionPoolingEnabled: true}
	if _, err := msPoolInsert(t, svc, pooled, true); code(err) != 400 || !strings.Contains(err.Error(), "SQL Server") {
		t.Errorf("managed connection pooling on a SQL Server pool: %v, want 400", err)
	}

	if msg, err := msPoolInsert(t, svc, msPool("rp", "pri", 2), true); err != nil || msg != "" {
		t.Fatalf("create the pool: %v %s", err, msg)
	}
	in, err := svc.Instances.Get("proj", "rp").Do()
	if err != nil || in.State != "RUNNABLE" || in.InstanceType != "READ_POOL_INSTANCE" || in.NodeCount != 2 || len(in.Nodes) != 2 ||
		in.DatabaseVersion != "SQLSERVER_2022_ENTERPRISE" {
		t.Fatalf("the pool: %+v %v", in, err)
	}
	for i := 1; i <= 2; i++ {
		server := poolNodeServer("rp", i)
		n := prov.engine(server)
		if n == nil {
			t.Fatalf("node %d has no server", i)
		}
		if v, _ := n.db("app"); v != "v1" || n.dbState("app") != "STANDBY" {
			t.Errorf("node %d's app: %q %s", i, v, n.dbState("app"))
		}
		if len(n.logins) != 2 || n.logins[1].SID != "0xAB" {
			t.Errorf("node %d's logins: %+v", i, n.logins)
		}
		prov.mu.Lock()
		sp := prov.started["rp"]
		prov.mu.Unlock()
		if sp.MSSQLEULA == nil || sp.PoolServer != "rp" {
			t.Errorf("the nodes' servers start without the user's acceptance: %+v", sp.MSSQLEULA)
		}
	}
	if in.Nodes[0].State != "RUNNABLE" || in.Nodes[1].State != "RUNNABLE" {
		t.Errorf("the nodes' states: %s %s", in.Nodes[0].State, in.Nodes[1].State)
	}

	// The primary's log reaches every node.
	pe.set("app", "v2")
	srv.msLogTick(1, 6)
	for i := 1; i <= 2; i++ {
		if v, _ := prov.engine(poolNodeServer("rp", i)).db("app"); v != "v2" {
			t.Errorf("node %d's app after a cycle: %q, want v2", i, v)
		}
	}

	// Google's limits around a pool: no cascadable replica beside it, and
	// seven replicas and nodes in all.
	if _, err := msReplicaInsert(t, svc, "casc", "pri", true, &sqladminapi.ReplicaConfiguration{CascadableReplica: true}, "us-east1"); code(err) != 400 ||
		!strings.Contains(err.Error(), "cascadable") {
		t.Errorf("a cascadable replica of a primary with a pool: %v, want 400", err)
	}
	if _, err := msPoolInsert(t, svc, msPool("rp2", "pri", 6), true); code(err) != 400 || !strings.Contains(err.Error(), "can't exceed 7") {
		t.Errorf("a second pool past seven nodes and replicas: %v, want 400", err)
	}
	if _, err := svc.Instances.Patch("proj", "rp", &sqladminapi.DatabaseInstance{NodeCount: 8}).Do(); code(err) != 400 {
		t.Errorf("scaling to 8 nodes: %v, want 400", err)
	}
	for _, r := range []string{"r1", "r2", "r3", "r4", "r5"} {
		if msg, err := msReplicaInsert(t, svc, r, "pri", true, nil, ""); err != nil || msg != "" {
			t.Fatalf("replica %s: %v %s", r, err, msg)
		}
	}
	if _, err := msReplicaInsert(t, svc, "r6", "pri", true, nil, ""); code(err) != 400 || !strings.Contains(err.Error(), "can't exceed 7") {
		t.Errorf("a replica past seven replicas and nodes: %v, want 400", err)
	}
	for _, r := range []string{"r1", "r2", "r3", "r4", "r5"} {
		op, err := svc.Instances.Delete("proj", r).Do()
		if msg := opErr(t, svc, op, err); msg != "" {
			t.Fatal(msg)
		}
	}

	// Scale out: node 3 is seeded. Scale in: it and node 2 are forgotten.
	op, err := svc.Instances.Patch("proj", "rp", &sqladminapi.DatabaseInstance{NodeCount: 3}).Do()
	if msg := opErr(t, svc, op, err); msg != "" {
		t.Fatalf("scale out: %s", msg)
	}
	if v, _ := prov.engine(poolNodeServer("rp", 3)).db("app"); v != "v2" {
		t.Errorf("the added node's app: %q, want v2", v)
	}
	op, err = svc.Instances.Patch("proj", "rp", &sqladminapi.DatabaseInstance{NodeCount: 1}).Do()
	if msg := opErr(t, svc, op, err); msg != "" {
		t.Fatalf("scale in: %s", msg)
	}
	pe.set("app", "v3")
	srv.msLogTick(1, 6)
	if v, _ := prov.engine(poolNodeServer("rp", 1)).db("app"); v != "v3" {
		t.Errorf("node 1's app after scaling in: %q, want v3", v)
	}
	srv.mslog.mu.Lock()
	chain, err := srv.loadMSChain("pri")
	srv.mslog.mu.Unlock()
	if err != nil || chain == nil {
		t.Fatal(err)
	}
	for k := range chain.Replicas {
		if k != "rp-node-01" {
			t.Errorf("the log chain still ships to %s", k)
		}
	}

	// Made a read replica: its own server, seeded.
	op, err = svc.Instances.Patch("proj", "rp", &sqladminapi.DatabaseInstance{InstanceType: "READ_REPLICA_INSTANCE",
		Settings: &sqladminapi.Settings{AvailabilityType: "ZONAL"}}).Do()
	if msg := opErr(t, svc, op, err); msg != "" {
		t.Fatalf("convert to a read replica: %s", msg)
	}
	if v, _ := prov.engine("rp").db("app"); v != "v3" || prov.engine("rp").dbState("app") != "STANDBY" {
		t.Errorf("the replica the pool was made: %q", v)
	}
	// And a pool again.
	op, err = svc.Instances.Patch("proj", "rp", &sqladminapi.DatabaseInstance{InstanceType: "READ_POOL_INSTANCE", NodeCount: 2}).Do()
	if msg := opErr(t, svc, op, err); msg != "" {
		t.Fatalf("convert to a read pool: %s", msg)
	}
	for i := 1; i <= 2; i++ {
		if v, _ := prov.engine(poolNodeServer("rp", i)).db("app"); v != "v3" {
			t.Errorf("node %d of the converted pool: %q, want v3", i, v)
		}
	}
	// What a read pool does not support.
	if _, err := svc.Instances.PromoteReplica("proj", "rp").Do(); code(err) != 400 {
		t.Errorf("promoting a SQL Server pool: %v, want 400", err)
	}
	op, err = svc.Instances.Delete("proj", "rp").Do()
	if msg := opErr(t, svc, op, err); msg != "" {
		t.Fatal(msg)
	}
}

// TestSQLServerReadPoolRepairBrokenLogShipping (#2345): a SQL Server read
// pool node whose log shipping is broken is repaired, as Google repairs a
// node "when the replication is broken" (sqlserver/about-read-pools, read
// 2026-12-02), with no SQL Server image run. A cycle that fails to
// restore the log on a node once is retried by the next and repairs
// nothing; msShipBrokenAfter cycles in a row make the node's replication
// broken, and repairAfter readings of it so rebuild it from the primary
// in a REPAIR_READ_POOL operation: its server removed, started afresh and
// seeded with the primary's databases and logins, the other node left
// as it was.
func TestSQLServerReadPoolRepairBrokenLogShipping(t *testing.T) {
	srv, svc, prov, _ := msBackupServer(t)
	pri := msInstance("pri", "SQLSERVER_2022_ENTERPRISE")
	pri.Settings.Edition = "ENTERPRISE_PLUS"
	msCreate(t, svc, pri, true)
	pe := prov.engine("pri")
	pe.set("app", "v1")
	pe.logins = append(pe.logins, MSLogin{Name: "app", PasswordHash: "0x0200BB", SID: "0xAB"})
	if msg, err := msPoolInsert(t, svc, msPool("rp", "pri", 2), true); err != nil || msg != "" {
		t.Fatalf("create the pool: %v %s", err, msg)
	}
	ctx := context.Background()
	n1, n2 := prov.engine(poolNodeServer("rp", 1)), prov.engine(poolNodeServer("rp", 2))
	if n1 == nil || n2 == nil {
		t.Fatal("the pool's nodes have no servers")
	}

	// One failed cycle, then a good one: not broken, nothing repaired.
	n2.mu.Lock()
	n2.failRestores = errors.New("RESTORE LOG is terminating abnormally")
	n2.mu.Unlock()
	pe.set("app", "v2")
	srv.msLogTick(1, 6)
	if srv.msShipBroken("rp-node-02") {
		t.Error("one failed restore made the node's log shipping broken")
	}
	n2.mu.Lock()
	n2.failRestores = nil
	n2.mu.Unlock()
	srv.msLogTick(1, 6)
	for range repairAfter {
		srv.repairTick(ctx)
	}
	if got := opTypes(t, svc, "rp"); slices.Contains(got, "REPAIR_READ_POOL") {
		t.Errorf("a node whose log shipping recovered was repaired: %v", got)
	}
	if v, _ := n2.db("app"); v != "v2" {
		t.Errorf("node 2 after its log shipping recovered: %q, want v2", v)
	}

	// Broken: every restore on node 2 fails.
	n2.mu.Lock()
	n2.failRestores = errors.New("RESTORE LOG is terminating abnormally")
	n2.mu.Unlock()
	pe.set("app", "v3")
	for range msShipBrokenAfter {
		srv.msLogTick(1, 6)
	}
	if !srv.msShipBroken("rp-node-02") || srv.msShipBroken("rp-node-01") {
		t.Fatalf("after %d failed cycles: node 2 broken %v, node 1 broken %v", msShipBrokenAfter,
			srv.msShipBroken("rp-node-02"), srv.msShipBroken("rp-node-01"))
	}
	if v, _ := n2.db("app"); v != "v2" {
		t.Errorf("node 2 while its log shipping is broken: %q, want v2 still", v)
	}
	n1.mu.Lock()
	n1Restores := len(n1.restores)
	n1.mu.Unlock()
	for range repairAfter - 1 {
		srv.repairTick(ctx)
	}
	if got := opTypes(t, svc, "rp"); slices.Contains(got, "REPAIR_READ_POOL") {
		t.Errorf("repaired before %d readings: %v", repairAfter, got)
	}
	srv.repairTick(ctx)
	if got := opTypes(t, svc, "rp"); !slices.Contains(got, "REPAIR_READ_POOL") {
		t.Fatalf("the pool's operations: %v, want a REPAIR_READ_POOL", got)
	}
	ops, err := svc.Operations.List("proj").Instance("rp").Do()
	if err != nil {
		t.Fatal(err)
	}
	for _, op := range ops.Items {
		if op.OperationType == "REPAIR_READ_POOL" && (op.Status != "DONE" || op.Error != nil) {
			t.Errorf("the repair: %s %+v", op.Status, op.Error)
		}
	}
	if v, _ := n2.db("app"); v != "v3" || n2.dbState("app") != "STANDBY" {
		t.Errorf("node 2 after its rebuild: %q %s, want v3 in STANDBY", v, n2.dbState("app"))
	}
	if len(n2.logins) != 2 || n2.logins[1].SID != "0xAB" {
		t.Errorf("node 2's logins after its rebuild: %+v", n2.logins)
	}
	if srv.msShipBroken("rp-node-02") {
		t.Error("node 2 is still broken after its rebuild")
	}
	n1.mu.Lock()
	reseeded := false
	for _, r := range n1.restores[n1Restores:] {
		if r.Kind == "FULL" {
			reseeded = true
		}
	}
	n1.mu.Unlock()
	if reseeded {
		t.Error("node 1, whose log shipping was not broken, was seeded again")
	}
	if in, err := svc.Instances.Get("proj", "rp").Do(); err != nil || in.State != "RUNNABLE" || in.Nodes[1].State != "RUNNABLE" {
		t.Errorf("the pool after the repair: %+v %v", in, err)
	}

	// Its log goes on reaching the rebuilt node.
	pe.set("app", "v4")
	srv.msLogTick(1, 6)
	if v, _ := n2.db("app"); v != "v4" {
		t.Errorf("node 2 after a cycle: %q, want v4", v)
	}
}
