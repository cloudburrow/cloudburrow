package sqladmin

import (
	"context"
	"sort"
	"strings"
	"sync"
	"testing"

	sqladmin "google.golang.org/api/sqladmin/v1"
)

// autoConns is an AutoConnector that records each attachment's
// consumers and answers an ACTIVE endpoint for each.
type autoConns struct {
	mu  sync.Mutex
	set map[string][]AutoConsumer
}

func (a *autoConns) SetAutoConnections(attachment, _, _ string, consumers []AutoConsumer) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.set == nil {
		a.set = map[string][]AutoConsumer{}
	}
	if len(consumers) == 0 {
		delete(a.set, attachment)
		return nil
	}
	a.set[attachment] = consumers
	return nil
}

func (a *autoConns) AutoConnections(attachment string) []AutoConnection {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []AutoConnection
	for i, c := range a.set[attachment] {
		out = append(out, AutoConnection{Network: c.Network, Project: c.Project, IP: "10.9.0." + string(rune('1'+i)),
			Status: "ACTIVE", NetworkStatus: "VALID"})
	}
	return out
}

func (a *autoConns) attachments() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []string
	for k := range a.set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func pscPool(name, master string, n int64) *sqladmin.DatabaseInstance {
	in := pool(name, master, n)
	in.Settings.IpConfiguration = &sqladmin.IpConfiguration{Ipv4Enabled: false, ForceSendFields: []string{"Ipv4Enabled"},
		PscConfig: &sqladmin.PscConfig{PscEnabled: true, AllowedConsumerProjects: []string{"consumer"},
			PscAutoConnections: []*sqladmin.PscAutoConnectionConfig{{ConsumerNetwork: "projects/proj/global/networks/default"}}}}
	return in
}

// TestReadPoolPrivateServiceConnect (#2345): a read pool with
// pscConfig answers a service attachment of its own, the read
// endpoint's, and one for each node in nodes[], with each node's
// automatic endpoints (PoolNodeConfig.pscServiceAttachmentLink and
// pscAutoConnections); an endpoint of a node's attachment reaches that
// node's server alone, the pool's the read endpoint's, for the projects
// the pool allows; scaling in removes the removed nodes' attachments and
// endpoints, scaling out adds them, and a pool made a read replica has
// none of its nodes'.
func TestReadPoolPrivateServiceConnect(t *testing.T) {
	srv, _, svc := poolTestServer(t)
	ac := &autoConns{}
	srv.SetAutoConnector(ac)
	op, err := svc.Instances.Insert("proj", &sqladmin.DatabaseInstance{Name: "prim", DatabaseVersion: "POSTGRES_17",
		Settings: &sqladmin.Settings{Tier: "db-perf-optimized-N-2", Edition: "ENTERPRISE_PLUS"}}).Do()
	mustOp(t, svc, op, err)
	// pscAutoConnections without Private Service Connect is refused, on a
	// pool as on any instance.
	bad := pool("rp", "prim", 2)
	bad.Settings.IpConfiguration = &sqladmin.IpConfiguration{PscConfig: &sqladmin.PscConfig{
		PscAutoConnections: []*sqladmin.PscAutoConnectionConfig{{ConsumerNetwork: "projects/proj/global/networks/default"}}}}
	_, err = svc.Instances.Insert("proj", bad).Do()
	wantErr(t, "pscAutoConnections without pscEnabled", err, "400", "pscEnabled")

	op, err = svc.Instances.Insert("proj", pscPool("rp", "prim", 2)).Do()
	mustOp(t, svc, op, err)
	in, err := svc.Instances.Get("proj", "rp").Do()
	if err != nil {
		t.Fatal(err)
	}
	if in.PscServiceAttachmentLink == "" || len(in.Nodes) != 2 {
		t.Fatalf("the PSC pool: %+v", in)
	}
	links := map[string]bool{in.PscServiceAttachmentLink: true}
	for i, n := range in.Nodes {
		if !strings.HasPrefix(n.PscServiceAttachmentLink, "projects/") || !strings.Contains(n.PscServiceAttachmentLink, "/serviceAttachments/") {
			t.Errorf("node %d's pscServiceAttachmentLink: %q", i+1, n.PscServiceAttachmentLink)
		}
		links[n.PscServiceAttachmentLink] = true
		if len(n.PscAutoConnections) != 1 || n.PscAutoConnections[0].Status != "ACTIVE" ||
			n.PscAutoConnections[0].ConsumerNetwork != "projects/proj/global/networks/default" || n.PscAutoConnections[0].IpAddress == "" {
			t.Errorf("node %d's pscAutoConnections: %+v", i+1, n.PscAutoConnections)
		}
	}
	if len(links) != 3 {
		t.Errorf("the pool's and its nodes' attachments are not three: %v", links)
	}
	if got := ac.attachments(); len(got) != 3 {
		t.Errorf("automatic endpoints made for %v, want the pool's and both nodes'", got)
	}
	// Each attachment reaches its own server, for the allowed projects.
	for i, n := range in.Nodes {
		ep, accepted, ok := srv.PSCAttachment(n.PscServiceAttachmentLink, "consumer")
		if !ok || !accepted || ep.Server != poolNodeServer("rp", i+1) || ep.Instance != "rp" || ep.HostAddr == "" {
			t.Errorf("node %d's attachment resolves to %+v accepted %v ok %v", i+1, ep, accepted, ok)
		}
		if _, accepted, _ := srv.PSCAttachment(n.PscServiceAttachmentLink, "stranger"); accepted {
			t.Errorf("node %d's attachment accepts a project the pool does not allow", i+1)
		}
		// The automatic endpoint's project, proj, is accepted too.
		if _, accepted, _ := srv.PSCAttachment(n.PscServiceAttachmentLink, "proj"); !accepted {
			t.Errorf("node %d's attachment refuses its automatic endpoint's project", i+1)
		}
	}
	if ep, _, ok := srv.PSCAttachment(in.PscServiceAttachmentLink, "consumer"); !ok || ep.Server != "rp" {
		t.Errorf("the pool's attachment resolves to %+v (%v), want its read endpoint", ep, ok)
	}

	// Scale in: node 2's attachment and endpoints go.
	node2 := in.Nodes[1].PscServiceAttachmentLink
	op, err = svc.Instances.Patch("proj", "rp", &sqladmin.DatabaseInstance{NodeCount: 1}).Do()
	mustOp(t, svc, op, err)
	if _, _, ok := srv.PSCAttachment(node2, "consumer"); ok {
		t.Error("a removed node's attachment still resolves")
	}
	if got := ac.attachments(); len(got) != 2 {
		t.Errorf("after scaling in, endpoints for %v, want the pool's and node 1's", got)
	}
	op, err = svc.Instances.Patch("proj", "rp", &sqladmin.DatabaseInstance{NodeCount: 3}).Do()
	mustOp(t, svc, op, err)
	if in, _ = svc.Instances.Get("proj", "rp").Do(); len(in.Nodes) != 3 || in.Nodes[2].PscServiceAttachmentLink == "" ||
		len(in.Nodes[2].PscAutoConnections) != 1 || in.Nodes[2].PscAutoConnections[0].Status != "ACTIVE" {
		t.Errorf("after scaling out: %+v", in.Nodes)
	}
	if in.Nodes[1].PscServiceAttachmentLink != node2 {
		t.Errorf("node 2's attachment changed: %q, was %q", in.Nodes[1].PscServiceAttachmentLink, node2)
	}
	// Made a read replica, none of its nodes' attachments is left.
	op, err = svc.Instances.Patch("proj", "rp", &sqladmin.DatabaseInstance{InstanceType: "READ_REPLICA_INSTANCE",
		Settings: &sqladmin.Settings{AvailabilityType: "ZONAL"}}).Do()
	mustOp(t, svc, op, err)
	if got := ac.attachments(); len(got) != 1 || got[0] != in.PscServiceAttachmentLink {
		t.Errorf("a pool made a replica keeps endpoints for %v, want its own alone", got)
	}
	// Deleted, nothing.
	op, err = svc.Instances.Delete("proj", "rp").Do()
	mustOp(t, svc, op, err)
	if got := ac.attachments(); len(got) != 0 {
		t.Errorf("a deleted instance keeps endpoints: %v", got)
	}
}

// TestReadPoolManagedConnectionPooling (#2345): a read pool with
// connectionPoolConfig runs a pooler beside each node's server, answers
// poolerCount, and the connectors' route takes each new connection to
// one node's pooler, the nodes in turn; each node's private endpoint
// serves its pooler's port, as the pool's does; pooling turned off starts
// every node again without one; and the pool's flags are checked as an
// instance's.
func TestReadPoolManagedConnectionPooling(t *testing.T) {
	srv, prov, svc := poolTestServer(t)
	op, err := svc.Instances.Insert("proj", &sqladmin.DatabaseInstance{Name: "prim", DatabaseVersion: "POSTGRES_17",
		Settings: &sqladmin.Settings{Tier: "db-perf-optimized-N-8", Edition: "ENTERPRISE_PLUS"}}).Do()
	mustOp(t, svc, op, err)
	in := pool("rp", "prim", 2)
	in.Settings.Tier = "db-perf-optimized-N-8"
	in.Settings.ConnectionPoolConfig = &sqladmin.ConnectionPoolConfig{ConnectionPoolingEnabled: true,
		Flags: []*sqladmin.ConnectionPoolFlags{{Name: "pool_mode", Value: "bogus"}}}
	_, err = svc.Instances.Insert("proj", in).Do()
	wantErr(t, "a pool_mode that is not one", err, "400", "pool_mode")
	in.Settings.ConnectionPoolConfig.Flags = []*sqladmin.ConnectionPoolFlags{{Name: "max_pool_size", Value: "2"}}
	op, err = svc.Instances.Insert("proj", in).Do()
	mustOp(t, svc, op, err)
	got, err := svc.Instances.Get("proj", "rp").Do()
	if err != nil {
		t.Fatal(err)
	}
	if cp := got.Settings.ConnectionPoolConfig; cp == nil || !cp.ConnectionPoolingEnabled || cp.PoolerCount != 2 {
		t.Errorf("the pool's connectionPoolConfig: %+v", cp)
	}
	for i := 1; i <= 2; i++ {
		prov.mu.Lock()
		sp := prov.started[poolNodeServer("rp", i)]
		prov.mu.Unlock()
		if !sp.PGPooling() || sp.PoolerSettings()["default_pool_size"] != "2" {
			t.Errorf("node %d's server runs no pooler with max_pool_size 2: %+v", i, sp.PoolerSettings())
		}
	}
	// The connectors' route: one node a connection, its pooler's address.
	pe, ok := srv.engine("rp").(*poolEngine)
	if !ok {
		t.Fatalf("the pool's engine is %T", srv.engine("rp"))
	}
	seen := map[string]bool{}
	for range 4 {
		n := pe.pick()
		if n == nil {
			t.Fatal("no node picked")
		}
		pl, _ := n.(interface{ PoolerAddr() string })
		if pl == nil || pl.PoolerAddr() == "" || pl.PoolerAddr() == n.Addr() {
			t.Fatalf("node %s has no pooler", n.Addr())
		}
		seen[pl.PoolerAddr()] = true
	}
	if len(seen) != 2 {
		t.Errorf("connections went to the poolers %v, want both nodes'", seen)
	}
	if pe.PoolerAddr() == "" {
		t.Error("the read endpoint has no pooler")
	}
	// Pooling off starts every node again without a pooler.
	op, err = svc.Instances.Patch("proj", "rp", &sqladmin.DatabaseInstance{Settings: &sqladmin.Settings{
		ConnectionPoolConfig: &sqladmin.ConnectionPoolConfig{ConnectionPoolingEnabled: false, ForceSendFields: []string{"ConnectionPoolingEnabled"}}}}).Do()
	mustOp(t, svc, op, err)
	for i := 1; i <= 2; i++ {
		prov.mu.Lock()
		sp := prov.started[poolNodeServer("rp", i)]
		prov.mu.Unlock()
		if sp.PGPooling() {
			t.Errorf("node %d still pools connections", i)
		}
	}
	if pe, _ := srv.engine("rp").(*poolEngine); pe == nil || pe.PoolerAddr() != "" {
		t.Error("the read endpoint still has a pooler")
	}
	// And on again, on a scaled pool: the added node pools too.
	op, err = svc.Instances.Patch("proj", "rp", &sqladmin.DatabaseInstance{NodeCount: 3, Settings: &sqladmin.Settings{
		ConnectionPoolConfig: &sqladmin.ConnectionPoolConfig{ConnectionPoolingEnabled: true}}}).Do()
	mustOp(t, svc, op, err)
	for i := 1; i <= 3; i++ {
		prov.mu.Lock()
		sp := prov.started[poolNodeServer("rp", i)]
		prov.mu.Unlock()
		if !sp.PGPooling() {
			t.Errorf("node %d does not pool connections after pooling is turned on again", i)
		}
	}
}

// TestReadPoolNodeEndpointsServeThePooler (#2345): on a VPC network, each
// node's private IP and the pool's serve the pooler's port when the pool
// pools connections, and reach their own servers.
func TestReadPoolNodeEndpointsServeThePooler(t *testing.T) {
	srv := &Server{}
	srv.writes = &instances{prov: newPoolProv(), byName: map[string]*created{}}
	spec := Spec{Name: "rp", Project: "proj", DatabaseVersion: "POSTGRES_17", MasterInstanceName: "prim", NodeCount: 2,
		PrivateNetwork: "projects/proj/global/networks/default", PrivateIP: "10.0.0.5", NodeIPs: []string{"10.0.0.6", "10.0.0.7"},
		Settings: map[string]any{"edition": "ENTERPRISE_PLUS", "connectionPoolConfig": map[string]any{"connectionPoolingEnabled": true}}}
	prov := srv.writes.prov.(*poolProv)
	for i := 1; i <= 2; i++ {
		_ = prov.Start(context.Background(), spec.nodeSpec(i))
	}
	srv.writes.byName["rp"] = &created{spec: spec, engine: srv.engineFor(spec), state: "RUNNABLE"}
	byIP := map[string]PrivateEndpoint{}
	for _, ep := range srv.PrivateEndpoints() {
		byIP[ep.IP] = ep
	}
	for ip, server := range map[string]string{"10.0.0.5": "rp", "10.0.0.6": "rp-node-01", "10.0.0.7": "rp-node-02"} {
		ep, ok := byIP[ip]
		if !ok || ep.Server != server || ep.PoolerPort != PoolerPort || ep.PoolerHostAddr == "" {
			t.Errorf("the endpoint at %s: %+v (%v), want %s's with its pooler", ip, ep, ok, server)
		}
	}
}

// TestReadPoolAfterSwitchover (#2345): a primary's read pool stays its
// pool through a switchover, the old primary now the new one's DR
// replica, and the pool can still be scaled; a new pool of a DR replica
// is still refused, as a cascading one; a switchover while a pool of the
// primary is being scaled is 409.
func TestReadPoolAfterSwitchover(t *testing.T) {
	srv, prov, svc := poolTestServer(t)
	op, err := svc.Instances.Insert("proj", &sqladmin.DatabaseInstance{Name: "prim", DatabaseVersion: "POSTGRES_17",
		Settings: &sqladmin.Settings{Tier: "db-perf-optimized-N-2", Edition: "ENTERPRISE_PLUS"}}).Do()
	mustOp(t, svc, op, err)
	op, err = svc.Instances.Insert("proj", pool("rp", "prim", 1)).Do()
	mustOp(t, svc, op, err)
	op, err = svc.Instances.Insert("proj", &sqladmin.DatabaseInstance{Name: "dr", MasterInstanceName: "prim", Region: "us-east1",
		Settings: &sqladmin.Settings{Tier: "db-perf-optimized-N-2", Edition: "ENTERPRISE_PLUS"}}).Do()
	mustOp(t, svc, op, err)
	op, err = svc.Instances.Patch("proj", "prim", &sqladmin.DatabaseInstance{ReplicationCluster: &sqladmin.ReplicationCluster{
		FailoverDrReplicaName: "proj:dr"}}).Do()
	mustOp(t, svc, op, err)

	// A switchover meanwhile a scale of the pool is 409.
	gate := make(chan struct{})
	prov.mu.Lock()
	prov.gate = gate
	prov.mu.Unlock()
	op, err = svc.Instances.Patch("proj", "rp", &sqladmin.DatabaseInstance{NodeCount: 2}).Do()
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.Instances.Switchover("proj", "dr").Do()
	wantErr(t, "a switchover while the pool scales", err, "409")
	prov.mu.Lock()
	prov.gate = nil
	prov.mu.Unlock()
	close(gate)
	mustOp(t, svc, op, nil)

	// The roles reversed as runPGSwitchover leaves them: dr the primary,
	// prim its DR replica, rp still prim's pool.
	srv.emu.Lock()
	d, p := srv.writes.byName["dr"], srv.writes.byName["prim"]
	d.spec.MasterInstanceName, d.spec.FailoverDR = "", "prim"
	p.spec.MasterInstanceName, p.spec.FailoverDR = "dr", ""
	srv.emu.Unlock()
	op, err = svc.Instances.Patch("proj", "rp", &sqladmin.DatabaseInstance{NodeCount: 3}).Do()
	mustOp(t, svc, op, err)
	if in, _ := svc.Instances.Get("proj", "rp").Do(); in.NodeCount != 3 || in.MasterInstanceName != "proj:prim" {
		t.Errorf("the pool after the switchover: %+v", in)
	}
	_, err = svc.Instances.Insert("proj", pool("rp2", "prim", 1)).Do()
	wantErr(t, "a new pool of the DR replica", err, "400", "cascading")
}

// TestSwitchoverNotRefusedForAPool (#2345): a switchover of a primary
// with a read pool is no longer refused with 501; it is accepted as an
// operation.
func TestSwitchoverNotRefusedForAPool(t *testing.T) {
	_, _, svc := poolTestServer(t)
	op, err := svc.Instances.Insert("proj", &sqladmin.DatabaseInstance{Name: "prim", DatabaseVersion: "POSTGRES_17",
		Settings: &sqladmin.Settings{Tier: "db-perf-optimized-N-2", Edition: "ENTERPRISE_PLUS"}}).Do()
	mustOp(t, svc, op, err)
	op, err = svc.Instances.Insert("proj", pool("rp", "prim", 1)).Do()
	mustOp(t, svc, op, err)
	op, err = svc.Instances.Insert("proj", &sqladmin.DatabaseInstance{Name: "dr", MasterInstanceName: "prim", Region: "us-east1",
		Settings: &sqladmin.Settings{Tier: "db-perf-optimized-N-2", Edition: "ENTERPRISE_PLUS"}}).Do()
	mustOp(t, svc, op, err)
	op, err = svc.Instances.Patch("proj", "prim", &sqladmin.DatabaseInstance{ReplicationCluster: &sqladmin.ReplicationCluster{
		FailoverDrReplicaName: "proj:dr"}}).Do()
	mustOp(t, svc, op, err)
	op, err = svc.Instances.Switchover("proj", "dr").Do()
	if err != nil {
		t.Fatalf("a switchover of a primary with a read pool: %v", err)
	}
	// The fakes are not PostgreSQL servers: the operation itself fails
	// there, not at the request, and the pool is RUNNABLE again.
	if got := wait(t, svc, "proj", op); got.Error == nil || strings.Contains(got.Error.Errors[0].Message, "read pool") {
		t.Errorf("the switchover's operation: %+v", got.Error)
	}
	if in, _ := svc.Instances.Get("proj", "rp").Do(); in == nil || in.State != "RUNNABLE" {
		t.Errorf("the pool after the failed switchover: %+v", in)
	}
}
