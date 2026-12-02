//go:build compat

package compat

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/cloudsqlconn/postgres/pgxv5"
	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	ncpb "cloud.google.com/go/networkconnectivity/apiv1/networkconnectivitypb"
	sqladmin "google.golang.org/api/sqladmin/v1"
	"google.golang.org/protobuf/proto"
)

// readPoolPrimary creates an Enterprise Plus PostgreSQL 17 primary with a
// table t of one row, and answers it and a database/sql pool on it.
func readPoolPrimary(t *testing.T, h *Harness, svc *sqladmin.Service, name, region string) (*sqladmin.DatabaseInstance, *sql.DB) {
	t.Helper()
	p := h.Project()
	t.Cleanup(func() { deleteReadPoolInstance(t, svc, p, name) })
	in := createSQLInstance(t, svc, p, &sqladmin.DatabaseInstance{Name: name, DatabaseVersion: "POSTGRES_17", RootPassword: pgRootPassword,
		Region: region, Settings: &sqladmin.Settings{Tier: "db-perf-optimized-N-2", Edition: "ENTERPRISE_PLUS"}})
	db := sqlEngine{}.root(t, h, in.ConnectionName)
	for _, q := range []string{"CREATE TABLE t (v text)", "INSERT INTO t VALUES ('before')"} {
		q := q
		eventually(t, q, func() error { _, err := db.Exec(q); return err })
	}
	return in, db
}

// TestCloudSQLReadPoolPrivateServiceConnect (#2345), through the official
// clients (sqladmin/v1, compute/apiv1, networkconnectivity/apiv1): a
// read pool of two nodes created with Private Service Connect
// (settings.ipConfiguration.pscConfig: no public IP, an allowed consumer
// project, an automatic endpoint in a network with a google-cloud-sql
// service connection policy) answers, for itself and for each node
// (nodes[].pscServiceAttachmentLink, nodes[].pscAutoConnections), a
// service attachment of its own and an ACTIVE automatic endpoint at an
// address of the policy's subnet. A forwarding rule targeting each
// node's attachment is an ACCEPTED Private Service Connect endpoint, and
// a VM on the network reaches each node's PostgreSQL server, and its
// pooler on 6432 (managed connection pooling on the pool), through its
// endpoint, and the pool's read endpoint through the pool's: each answers
// PostgreSQL's SSLRequest. Scaled in to one node, the second node's
// endpoints are gone.
// covers: sql.instances.insert, sql.instances.get, sql.instances.patch, sql.instances.delete, compute.forwardingRules.insert, compute.forwardingRules.get, compute.instances.insert, compute.instances.getSerialPortOutput
func TestCloudSQLReadPoolPrivateServiceConnect(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvCloudSQL) == "" {
		t.Skip("needs --services cloudsql")
	}
	opts := sqlComputeOpts(t, h)
	c := ncClient(t, h)
	svc := sqlAdminService(t, h)
	// A primary, a pool of two nodes, a VM's boot and its serial port.
	ctx, cancel := context.WithTimeout(context.Background(), 13*time.Minute)
	t.Cleanup(cancel)
	p := h.Project()
	const region, zone = "us-central1", "us-central1-a"
	rules, _ := computeapi.NewForwardingRulesRESTClient(ctx, opts...)
	insts, err := computeapi.NewInstancesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	suffix := fmt.Sprintf("%d", time.Now().UnixNano()%1e6)
	net, sub := ncNetwork(t, h, "ct-rpsc-"+suffix, "10.162.0.0/28")
	op0, err := c.CreateServiceConnectionPolicy(ctx, &ncpb.CreateServiceConnectionPolicyRequest{Parent: "projects/" + p + "/locations/" + region,
		ServiceConnectionPolicyId: "ct-rpsc-" + suffix, ServiceConnectionPolicy: &ncpb.ServiceConnectionPolicy{Network: net,
			ServiceClass: "google-cloud-sql", PscConfig: &ncpb.ServiceConnectionPolicy_PscConfig{Subnetworks: []string{sub}}}})
	if err != nil {
		t.Fatal(err)
	}
	pol, err := op0.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if op, err := c.DeleteServiceConnectionPolicy(ctx, &ncpb.DeleteServiceConnectionPolicyRequest{Name: pol.GetName()}); err == nil {
			_ = op.Wait(ctx)
		}
	})
	primary, _ := readPoolPrimary(t, h, svc, "ct-rpsc-p-"+suffix, region)
	pool := "ct-rpsc-" + suffix
	t.Cleanup(func() { deleteReadPoolInstance(t, svc, p, pool) })
	op, err := svc.Instances.Insert(p, &sqladmin.DatabaseInstance{Name: pool, MasterInstanceName: primary.Name, InstanceType: "READ_POOL_INSTANCE",
		NodeCount: 2, Region: region, Settings: &sqladmin.Settings{Tier: "db-perf-optimized-N-2", Edition: "ENTERPRISE_PLUS",
			ConnectionPoolConfig: &sqladmin.ConnectionPoolConfig{ConnectionPoolingEnabled: true},
			IpConfiguration: &sqladmin.IpConfiguration{Ipv4Enabled: false, ForceSendFields: []string{"Ipv4Enabled"},
				PscConfig: &sqladmin.PscConfig{PscEnabled: true, AllowedConsumerProjects: []string{p},
					PscAutoConnections: []*sqladmin.PscAutoConnectionConfig{{ConsumerNetwork: net, ConsumerProject: p}}}}}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	waitSQLOp(t, svc, p, op)
	rp, err := svc.Instances.Get(p, pool).Do()
	if err != nil {
		t.Fatal(err)
	}
	if rp.PscServiceAttachmentLink == "" || len(rp.Nodes) != 2 {
		t.Fatalf("the pool: attachment %q, %d nodes", rp.PscServiceAttachmentLink, len(rp.Nodes))
	}
	activeIn := func(what string, acs []*sqladmin.PscAutoConnectionConfig) string {
		t.Helper()
		if len(acs) != 1 || acs[0].ConsumerNetwork != net || acs[0].Status != "ACTIVE" || !strings.HasPrefix(acs[0].IpAddress, "10.162.0.") {
			t.Errorf("%s's automatic endpoints: %+v; want one ACTIVE in 10.162.0.0/28", what, acs)
			return ""
		}
		return acs[0].IpAddress
	}
	seen := map[string]bool{rp.PscServiceAttachmentLink: true}
	addrs := map[string]bool{activeIn("the pool", rp.Settings.IpConfiguration.PscConfig.PscAutoConnections): true}
	for i, n := range rp.Nodes {
		if n.PscServiceAttachmentLink == "" || seen[n.PscServiceAttachmentLink] {
			t.Errorf("node %d's attachment %q: want one of its own", i+1, n.PscServiceAttachmentLink)
		}
		seen[n.PscServiceAttachmentLink] = true
		addrs[activeIn(n.Name, n.PscAutoConnections)] = true
	}
	if len(addrs) != 3 {
		t.Errorf("the automatic endpoints' addresses: %v, want three", addrs)
	}
	pol2, err := c.GetServiceConnectionPolicy(ctx, &ncpb.GetServiceConnectionPolicyRequest{Name: pol.GetName()})
	if err != nil || len(pol2.GetPscConnections()) != 3 {
		t.Errorf("the policy's connections: %d, %v; want the pool's and each node's", len(pol2.GetPscConnections()), err)
	}

	// An endpoint of the default network for each node and for the pool.
	endpoint := func(name, target string) string {
		t.Helper()
		op, err := rules.Insert(ctx, &computepb.InsertForwardingRuleRequest{Project: p, Region: region, ForwardingRuleResource: &computepb.ForwardingRule{
			Name: proto.String(name), Network: proto.String("global/networks/default"), Target: proto.String(target)}})
		if err != nil {
			t.Fatal(err)
		}
		_ = op.Wait(ctx)
		t.Cleanup(func() {
			if op, err := rules.Delete(ctx, &computepb.DeleteForwardingRuleRequest{Project: p, Region: region, ForwardingRule: name}); err == nil {
				_ = op.Wait(ctx)
			}
		})
		fr, err := rules.Get(ctx, &computepb.GetForwardingRuleRequest{Project: p, Region: region, ForwardingRule: name})
		if err != nil || fr.GetPscConnectionStatus() != "ACCEPTED" {
			t.Fatalf("the endpoint %s: %v, %v; want ACCEPTED", name, fr, err)
		}
		return fr.GetIPAddress()
	}
	ips := []string{endpoint("ct-rpsc-n1-"+suffix, rp.Nodes[0].PscServiceAttachmentLink),
		endpoint("ct-rpsc-n2-"+suffix, rp.Nodes[1].PscServiceAttachmentLink), endpoint("ct-rpsc-rp-"+suffix, rp.PscServiceAttachmentLink)}
	var script strings.Builder
	// PostgreSQL's SSLRequest, which the server and PgBouncer answer S or
	// N: the server or pooler itself, not only a port open.
	script.WriteString("#!/bin/bash\nssl() { timeout 5 bash -c \"exec 3<>/dev/tcp/$1/$2; " +
		"printf '\\\\x00\\\\x00\\\\x00\\\\x08\\\\x04\\\\xd2\\\\x16\\\\x2f' >&3; head -c1 <&3\" 2>/dev/null; }\n")
	for i, ip := range ips {
		for _, port := range []string{"5432", "6432"} {
			fmt.Fprintf(&script, "for i in $(seq 1 40); do\n  case \"$(ssl %s %s)\" in S|N) echo EP%d-%s-REACHED; break;; esac; sleep 2\ndone\n",
				ip, port, i+1, port)
		}
	}
	script.WriteString("echo REACH-DONE\n")
	vm := "ct-rpsc-vm-" + suffix
	op2, err := insts.Insert(ctx, &computepb.InsertInstanceRequest{Project: p, Zone: zone, InstanceResource: &computepb.Instance{
		Name:        proto.String(vm),
		MachineType: proto.String("zones/" + zone + "/machineTypes/e2-small"),
		Disks: []*computepb.AttachedDisk{{Boot: proto.Bool(true), AutoDelete: proto.Bool(true),
			InitializeParams: &computepb.AttachedDiskInitializeParams{SourceImage: proto.String("projects/debian-cloud/global/images/family/debian-12")}}},
		NetworkInterfaces: []*computepb.NetworkInterface{{Network: proto.String("global/networks/default")}},
		Metadata:          &computepb.Metadata{Items: []*computepb.Items{{Key: proto.String("startup-script"), Value: proto.String(script.String())}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if op, err := insts.Delete(ctx, &computepb.DeleteInstanceRequest{Project: p, Zone: zone, Instance: vm}); err == nil {
			_ = op.Wait(ctx)
		}
	})
	if err := op2.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	var serial string
	var next int64
	for deadline := time.Now().Add(8 * time.Minute); time.Now().Before(deadline); time.Sleep(3 * time.Second) {
		out, err := insts.GetSerialPortOutput(ctx, &computepb.GetSerialPortOutputInstanceRequest{Project: p, Zone: zone, Instance: vm,
			Start: proto.Int64(next)})
		if err == nil {
			serial += out.GetContents()
			next = out.GetNext()
			if strings.Contains(serial, "REACH-DONE") {
				break
			}
		}
	}
	for i := range ips {
		for _, port := range []string{"5432", "6432"} {
			if w := fmt.Sprintf("EP%d-%s-REACHED", i+1, port); !strings.Contains(serial, w) {
				tail := serial
				if len(tail) > 2000 {
					tail = tail[len(tail)-2000:]
				}
				t.Errorf("the VM's serial port lacks %s (endpoints %v): ...%s", w, ips, tail)
			}
		}
	}

	// Scaled in, the second node's attachment takes no endpoint.
	op, err = svc.Instances.Patch(p, pool, &sqladmin.DatabaseInstance{NodeCount: 1}).Do()
	if err != nil {
		t.Fatal(err)
	}
	waitSQLOp(t, svc, p, op)
	if pol2, err = c.GetServiceConnectionPolicy(ctx, &ncpb.GetServiceConnectionPolicyRequest{Name: pol.GetName()}); err != nil ||
		len(pol2.GetPscConnections()) != 2 {
		t.Errorf("after scaling in, the policy's connections: %d, %v; want the pool's and node 1's", len(pol2.GetPscConnections()), err)
	}
}

// TestCloudSQLReadPoolManagedConnectionPooling (#2345), through the
// official Admin API client and the official Cloud SQL Go connector with
// pgx: a PostgreSQL read pool of two nodes with managed connection
// pooling (settings.connectionPoolConfig: pool_mode transaction,
// max_pool_size 2, max_prepared_statements 100) answers it enabled with
// its poolerCount. Eight clients held open at once through the pool's
// read endpoint reach both nodes, each node serving its clients from at
// most two server connections of the user, and read the primary's rows.
// Turned off by a patch, four clients each have a server connection of
// their own.
// covers: sql.instances.insert, sql.instances.get, sql.instances.patch, sql.users.insert, sql.instances.delete, sql.connect.get, sql.connect.generateEphemeral
func TestCloudSQLReadPoolManagedConnectionPooling(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvCloudSQL) == "" {
		t.Skip("needs --services cloudsql")
	}
	svc := sqlAdminService(t, h)
	p := h.Project()
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	suffix := fmt.Sprint(time.Now().UnixNano() % 1e6)
	primary, pdb := readPoolPrimary(t, h, svc, "ct-rpmc-p-"+suffix, "us-central1")
	const user, password = "pooluser", "Pool-pw-2345"
	uop, err := svc.Users.Insert(p, primary.Name, &sqladmin.User{Name: user, Password: password}).Do()
	if err != nil {
		t.Fatal(err)
	}
	waitSQLOp(t, svc, p, uop)
	if _, err := pdb.Exec("GRANT SELECT ON t TO " + user); err != nil {
		t.Fatal(err)
	}
	pool := "ct-rpmc-" + suffix
	t.Cleanup(func() { deleteReadPoolInstance(t, svc, p, pool) })
	flags := []*sqladmin.ConnectionPoolFlags{{Name: "pool_mode", Value: "transaction"}, {Name: "max_pool_size", Value: "2"},
		{Name: "max_prepared_statements", Value: "100"}}
	op, err := svc.Instances.Insert(p, &sqladmin.DatabaseInstance{Name: pool, MasterInstanceName: primary.Name, InstanceType: "READ_POOL_INSTANCE",
		NodeCount: 2, Settings: &sqladmin.Settings{Tier: "db-perf-optimized-N-8", Edition: "ENTERPRISE_PLUS",
			ConnectionPoolConfig: &sqladmin.ConnectionPoolConfig{ConnectionPoolingEnabled: true, Flags: flags}}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	waitSQLOp(t, svc, p, op)
	rp, err := svc.Instances.Get(p, pool).Do()
	if err != nil {
		t.Fatal(err)
	}
	if pc := rp.Settings.ConnectionPoolConfig; pc == nil || !pc.ConnectionPoolingEnabled || pc.PoolerCount != 2 || len(pc.Flags) != 3 {
		t.Fatalf("the pool's connectionPoolConfig %+v; want enabled, its three flags, poolerCount 2", pc)
	}

	drv := fmt.Sprintf("cloudsql-rpmc-%d", time.Now().UnixNano())
	cleanup, err := pgxv5.RegisterDriver(drv, connectorOptions(h)...)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	dsn := fmt.Sprintf("host=%s user=%s password=%s dbname=postgres sslmode=disable", rp.ConnectionName, user, password)
	// clients opens n connections at once through the read endpoint, runs
	// rounds transactions on each, and answers each node's (by its
	// server's start time) server backends and the most server
	// connections the user had there.
	clients := func(t *testing.T, n, rounds int) (pids map[string]map[int]bool, most map[string]int) {
		t.Helper()
		db, err := sql.Open(drv, dsn)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		db.SetMaxOpenConns(n)
		db.SetMaxIdleConns(n)
		conns := make([]*sql.Conn, n)
		for i := range conns {
			if conns[i], err = db.Conn(ctx); err != nil {
				t.Fatalf("client %d: %v", i, err)
			}
			defer conns[i].Close()
		}
		var mu sync.Mutex
		pids, most = map[string]map[int]bool{}, map[string]int{}
		var wg sync.WaitGroup
		errs := make(chan error, n)
		for _, c := range conns {
			wg.Add(1)
			go func(c *sql.Conn) {
				defer wg.Done()
				for r := 0; r < rounds; r++ {
					tx, err := c.BeginTx(ctx, nil)
					if err != nil {
						errs <- err
						return
					}
					var node, v string
					var pid, count int
					err = tx.QueryRowContext(ctx, "SELECT pg_postmaster_start_time()::text, pg_backend_pid(), "+
						"(SELECT count(*) FROM pg_stat_activity WHERE usename = $1), (SELECT v FROM t LIMIT 1)", user).Scan(&node, &pid, &count, &v)
					_ = tx.Commit()
					if err == nil && v != "before" {
						err = fmt.Errorf("the primary's row read %q", v)
					}
					if err != nil {
						errs <- err
						return
					}
					mu.Lock()
					if pids[node] == nil {
						pids[node] = map[int]bool{}
					}
					pids[node][pid] = true
					most[node] = max(most[node], count)
					mu.Unlock()
				}
			}(c)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatalf("a client's transaction: %v", err)
		}
		return pids, most
	}
	t.Run("pooled", func(t *testing.T) {
		pids, most := clients(t, 8, 5)
		if len(pids) != 2 {
			t.Errorf("8 clients reached %d nodes; want both", len(pids))
		}
		for node, ps := range pids {
			if len(ps) > 2 || most[node] > 2 {
				t.Errorf("node %s served its clients from %d server backends, the user having at most %d; want at most 2 (max_pool_size)",
					node, len(ps), most[node])
			}
		}
	})

	op, err = svc.Instances.Patch(p, pool, &sqladmin.DatabaseInstance{Settings: &sqladmin.Settings{
		ConnectionPoolConfig: &sqladmin.ConnectionPoolConfig{ConnectionPoolingEnabled: false, ForceSendFields: []string{"ConnectionPoolingEnabled"}}}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	waitSQLOp(t, svc, p, op)
	if rp, err = svc.Instances.Get(p, pool).Do(); err != nil {
		t.Fatal(err)
	}
	if pc := rp.Settings.ConnectionPoolConfig; pc != nil && (pc.ConnectionPoolingEnabled || pc.PoolerCount != 0) {
		t.Errorf("the pool's connectionPoolConfig turned off: %+v", pc)
	}
	t.Run("unpooled", func(t *testing.T) {
		pids, _ := clients(t, 4, 2)
		total := 0
		for _, ps := range pids {
			total += len(ps)
		}
		if total != 4 {
			t.Errorf("4 clients without the pooler were served by %d server backends; want 4", total)
		}
	})
}

// TestCloudSQLReadPoolSwitchover (#2345), through the official Go client
// and connector, as Cloud SQL documents advanced disaster recovery
// (postgres/use-advanced-disaster-recovery) with a read pool: an
// Enterprise Plus PostgreSQL 17 primary with a read pool of two nodes and
// a cross-region DR replica switches over to the replica. The pool stays
// the old primary's, RUNNABLE with both nodes, now replicating the new
// primary through it: a row written on the new primary is read through
// the pool's read endpoint from both nodes, and a write there is still
// refused. The pool still scales, to three nodes, each serving the row.
// covers: sql.instances.switchover, sql.instances.patch, sql.instances.insert, sql.instances.get, sql.instances.delete, sql.instances.promoteReplica, sql.connect.get, sql.connect.generateEphemeral
func TestCloudSQLReadPoolSwitchover(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvCloudSQL) == "" {
		t.Skip("needs --services cloudsql")
	}
	svc := sqlAdminService(t, h)
	project := h.Project()
	e := readPoolEngines()[0]
	n := time.Now().UnixNano() % 1e6
	pName, rName, pool := fmt.Sprintf("rpsw-p-%d", n), fmt.Sprintf("rpsw-r-%d", n), fmt.Sprintf("rpsw-rp-%d", n)
	p, _ := readPoolPrimary(t, h, svc, pName, "us-central1")
	plus := &sqladmin.Settings{Tier: "db-perf-optimized-N-2", Edition: "ENTERPRISE_PLUS"}
	r := createSQLInstance(t, svc, project, &sqladmin.DatabaseInstance{Name: rName, DatabaseVersion: "POSTGRES_17",
		MasterInstanceName: pName, InstanceType: "READ_REPLICA_INSTANCE", Region: "us-east1", Settings: plus})
	t.Cleanup(func() {
		// Whichever is the replica is promoted, so both can be deleted;
		// the pool (deleted first, a later cleanup) leaves it no replicas.
		for _, nm := range []string{pName, rName} {
			if in, err := svc.Instances.Get(project, nm).Do(); err == nil && in.MasterInstanceName != "" {
				if op, err := svc.Instances.PromoteReplica(project, nm).Do(); err == nil {
					waitSQLOpDone(t, svc, project, op)
				}
			}
		}
		deleteReadPoolInstance(t, svc, project, rName)
	})
	t.Cleanup(func() { deleteReadPoolInstance(t, svc, project, pool) })
	op, err := svc.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: pool, MasterInstanceName: pName, InstanceType: "READ_POOL_INSTANCE",
		NodeCount: 2, Settings: plus}).Do()
	if err != nil {
		t.Fatal(err)
	}
	waitSQLOp(t, svc, project, op)
	op, err = svc.Instances.Patch(project, pName, &sqladmin.DatabaseInstance{
		ReplicationCluster: &sqladmin.ReplicationCluster{FailoverDrReplicaName: project + ":" + rName}}).Do()
	if err != nil {
		t.Fatalf("designate the DR replica: %v", err)
	}
	if op = waitSQLOpDone(t, svc, project, op); op.Error != nil {
		t.Fatalf("designate the DR replica: %+v", op.Error.Errors[0])
	}
	rp, err := svc.Instances.Get(project, pool).Do()
	if err != nil {
		t.Fatal(err)
	}
	rdb := readPoolDB(t, h, e, rp.ConnectionName)
	rdb.SetMaxIdleConns(0)
	// read waits for v through the pool's read endpoint, on nodes nodes.
	read := func(what, v string, nodes int) {
		t.Helper()
		seen := map[string]bool{}
		for end := time.Now().Add(3 * time.Minute); len(seen) < nodes; time.Sleep(time.Second) {
			var who string
			var c int
			err := rdb.QueryRow("SELECT pg_postmaster_start_time()::text, (SELECT count(*) FROM t WHERE v = $1)", v).Scan(&who, &c)
			if err == nil && c == 1 {
				seen[who] = true
			}
			if time.Now().After(end) {
				t.Fatalf("%s: %q read on %d of %d nodes (%v)", what, v, len(seen), nodes, err)
			}
		}
	}
	read("before the switchover", "before", 2)

	op, err = svc.Instances.Switchover(project, rName).DbTimeout("600s").Do()
	if err != nil {
		t.Fatalf("switchover with a read pool: %v", err)
	}
	if op = waitSQLOpDone(t, svc, project, op); op.Error != nil || op.OperationType != "SWITCHOVER" {
		t.Fatalf("switchover: %s %+v", op.OperationType, op.Error)
	}
	ri, err := svc.Instances.Get(project, rName).Do()
	if err != nil || ri.MasterInstanceName != "" || ri.InstanceType != "CLOUD_SQL_INSTANCE" {
		t.Fatalf("the new primary: %+v %v", ri, err)
	}
	pi, err := svc.Instances.Get(project, pName).Do()
	if err != nil || pi.MasterInstanceName != project+":"+rName || strings.Join(pi.ReplicaNames, ",") != pool {
		t.Errorf("the old primary: master %q replicas %v (%v); want %s's, with the pool", pi.MasterInstanceName, pi.ReplicaNames, err, rName)
	}
	rp, err = svc.Instances.Get(project, pool).Do()
	if err != nil || rp.MasterInstanceName != project+":"+pName || rp.State != "RUNNABLE" || len(rp.Nodes) != 2 ||
		rp.Nodes[0].State != "RUNNABLE" || rp.Nodes[1].State != "RUNNABLE" {
		t.Fatalf("the pool after the switchover: %+v %v", rp, err)
	}
	ndb := sqlEngine{}.root(t, h, r.ConnectionName)
	eventually(t, "a write on the new primary", func() error {
		_, err := ndb.Exec("INSERT INTO t VALUES ('after')")
		return err
	})
	read("the new primary's row through the pool", "after", 2)
	if _, err := rdb.Exec("INSERT INTO t VALUES ('nope')"); err == nil {
		t.Error("a write through the pool's read endpoint was taken after the switchover")
	}

	op, err = svc.Instances.Patch(project, pool, &sqladmin.DatabaseInstance{NodeCount: 3}).Do()
	if err != nil {
		t.Fatalf("scale the pool after the switchover: %v", err)
	}
	waitSQLOp(t, svc, project, op)
	read("after scaling out", "after", 3)
	_ = p
}
