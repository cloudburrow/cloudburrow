package redisadmin

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	memorystorepb "cloud.google.com/go/memorystore/apiv1/memorystorepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// downPair is newTLSPair with a way to stop and start the primary
// instance's nodes, recording every command but a probe sent to a
// stopped one.
type downPair struct {
	f            *restartingNodes
	ms           *MemorystoreServer
	s            *Server
	pname, sname string
	mu           sync.Mutex
	sent         []string
}

func newDownPair(t *testing.T) *downPair {
	t.Helper()
	f, ms, s, pname, sname := newTLSPair(t)
	d := &downPair{f: f, ms: ms, s: s, pname: pname, sname: sname}
	f.vkNodes.mu.Lock()
	f.vkNodes.hook = func(server string, args []any) error {
		f.vkNodes.mu.Lock()
		n := f.vkNodes.nodes[server]
		down := n != nil && n.down
		f.vkNodes.mu.Unlock()
		if cmd := strings.ToUpper(fmt.Sprint(args[0])); down && cmd != "PING" && cmd != "INFO" {
			d.mu.Lock()
			d.sent = append(d.sent, server+" "+fmt.Sprint(args))
			d.mu.Unlock()
		}
		return nil
	}
	f.vkNodes.mu.Unlock()
	return d
}

// node is server k of instance name.
func node(name string, k int) string { return ValkeyServerBase(name) + "-" + strconv.Itoa(k) }

// stop stops servers; start starts them again as a pod started again
// does: serving, as a primary.
func (d *downPair) stop(servers ...string)  { d.set(true, servers) }
func (d *downPair) start(servers ...string) { d.set(false, servers) }

func (d *downPair) set(down bool, servers []string) {
	d.f.vkNodes.mu.Lock()
	defer d.f.vkNodes.mu.Unlock()
	for _, s := range servers {
		n := d.f.vkNodes.nodes[s]
		n.down = down
		if !down {
			n.primary = ""
		}
	}
}

func (d *downPair) replicates(server string) string {
	d.f.vkNodes.mu.Lock()
	defer d.f.vkNodes.mu.Unlock()
	return d.f.vkNodes.nodes[server].primary
}

// execsOf are the container commands run on server.
func (d *downPair) execsOf(server string) int {
	d.f.mu.Lock()
	defer d.f.mu.Unlock()
	n := 0
	for _, e := range d.f.execs {
		if strings.HasPrefix(e, server+" ") {
			n++
		}
	}
	return n
}

// update sends an UpdateInstance of name's cross_instance_replication_
// config, again while a member is busy (an automatic failover's attempt
// on the stopped primary instance marks it for a moment), as a client
// told FAILED_PRECONDITION would, and waits for its operation.
func (d *downPair) update(t *testing.T, name string, cfg *memorystorepb.CrossInstanceReplicationConfig) error {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		op, err := d.ms.UpdateInstance(context.Background(), &memorystorepb.UpdateInstanceRequest{
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"cross_instance_replication_config"}},
			Instance:   &memorystorepb.Instance{Name: name, CrossInstanceReplicationConfig: cfg}})
		if status.Code(err) == codes.FailedPrecondition && strings.Contains(err.Error(), "operation in progress") && time.Now().Before(end) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		waitFor(t, "the update to finish", func() bool { return opDone(t, d.s, op.GetName()).GetDone() })
		if e := opDone(t, d.s, op.GetName()).GetError(); e != nil {
			return fmt.Errorf("%s", e.GetMessage())
		}
		return nil
	}
}

func (d *downPair) switchover(t *testing.T) error {
	return d.update(t, d.sname, &memorystorepb.CrossInstanceReplicationConfig{
		InstanceRole:       memorystorepb.CrossInstanceReplicationConfig_PRIMARY,
		SecondaryInstances: []*memorystorepb.CrossInstanceReplicationConfig_RemoteInstance{{Instance: d.pname}}})
}

func (d *downPair) get(t *testing.T, name string) *memorystorepb.Instance {
	t.Helper()
	inst, err := d.ms.GetInstance(context.Background(), &memorystorepb.GetInstanceRequest{Name: name})
	if err != nil {
		t.Fatal(err)
	}
	return inst
}

func (d *downPair) pending() bool {
	d.s.valkey.mu.Lock()
	defer d.s.valkey.mu.Unlock()
	return d.s.valkey.byName[d.pname].rejoinPending()
}

// endpointsUp are the nodes the former primary's endpoints carry
// connections to.
func (d *downPair) endpointsUp() (string, string) {
	d.s.valkey.mu.Lock()
	defer d.s.valkey.mu.Unlock()
	e := d.s.valkey.eps[d.pname]
	if e == nil {
		return "", ""
	}
	return e.primaryUp, e.readerUps
}

// TestSwitchoverPrimaryInstanceDown3167 (#3167): with every node of the
// primary instance stopped, a switchover promotes the secondary at once,
// as Google's page says it may ("even if the primary instance isn't
// available"): the promoted instance's primary stops replicating, and the
// API reports the former primary its secondary. Nothing but a probe
// reaches the stopped nodes, which the log says it skipped, and the former
// primary's endpoints carry no connections. Once its nodes start again,
// as primaries, it "becomes a secondary instance": its nodes are given
// the members' CAs, its primary node replicates the new primary's primary
// Service and its replica its own primary node, and its endpoints open.
func TestSwitchoverPrimaryInstanceDown3167(t *testing.T) {
	d := newDownPair(t)
	logs := captureLog(t)
	p0, p1, s0 := node(d.pname, 0), node(d.pname, 1), node(d.sname, 0)
	d.stop(p0, p1)
	execs0, execs1 := d.execsOf(p0), d.execsOf(p1)
	start := time.Now()
	if err := d.switchover(t); err != nil {
		t.Fatalf("switchover with the primary instance down: %v", err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("the switchover took %v: it waited for the stopped nodes", took)
	}
	if got := d.replicates(s0); got != "" {
		t.Errorf("the promoted instance's primary still replicates %s", got)
	}
	sec := d.get(t, d.pname).GetCrossInstanceReplicationConfig()
	if sec.GetInstanceRole() != memorystorepb.CrossInstanceReplicationConfig_SECONDARY || sec.GetPrimaryInstance().GetInstance() != d.sname {
		t.Errorf("the former primary after the switchover: %v", sec)
	}
	pri := d.get(t, d.sname).GetCrossInstanceReplicationConfig()
	if pri.GetInstanceRole() != memorystorepb.CrossInstanceReplicationConfig_PRIMARY || len(pri.GetSecondaryInstances()) != 1 ||
		pri.GetSecondaryInstances()[0].GetInstance() != d.pname || pri.GetMembership().GetPrimaryInstance().GetInstance() != d.sname {
		t.Errorf("the promoted instance after the switchover: %v", pri)
	}
	if !d.pending() {
		t.Fatal("the former primary is not marked to rejoin")
	}
	for _, want := range []string{"the former primary instance is unavailable", "switchover done without the unavailable former primary " + d.pname} {
		if !strings.Contains(logs(), want) {
			t.Errorf("the log does not say %q:\n%s", want, logs())
		}
	}
	if pu, ru := d.endpointsUp(); pu != "" || ru != "" {
		t.Errorf("the former primary's endpoints carry connections to %q and %q while it is down", pu, ru)
	}
	// Some checks while it stays down: still nothing is sent to it.
	time.Sleep(200 * time.Millisecond)
	d.mu.Lock()
	sent := d.sent
	d.mu.Unlock()
	if len(sent) != 0 || d.execsOf(p0) != execs0 || d.execsOf(p1) != execs1 {
		t.Errorf("sent to the stopped nodes: %v (execs %d, %d; were %d, %d)", sent, d.execsOf(p0), d.execsOf(p1), execs0, execs1)
	}
	if !d.pending() {
		t.Fatal("the former primary rejoined while down")
	}

	d.start(p0, p1)
	waitFor(t, "the former primary to rejoin", func() bool { return !d.pending() })
	rr := d.f.vkNodes
	want := rr.NodeHost(ValkeyServerBase(d.sname)+"-primary") + ":" + strconv.Itoa(TLSPort)
	if got := d.replicates(p0); got != want {
		t.Errorf("the former primary's primary replicates %q, want the new primary's Service %q", got, want)
	}
	d.s.valkey.mu.Lock()
	p0port := d.s.valkey.byName[d.pname].Nodes[0].port
	d.s.valkey.mu.Unlock()
	if got, want := d.replicates(p1), rr.NodeHost(p0)+":"+strconv.Itoa(p0port); got != want {
		t.Errorf("the former primary's replica replicates %q, want its primary %q", got, want)
	}
	if d.execsOf(p0) == execs0 || d.execsOf(p1) == execs1 {
		t.Errorf("the former primary's nodes were not given the members' CAs once back")
	}
	if !strings.Contains(logs(), d.pname+": rejoined as a secondary of "+d.sname) {
		t.Errorf("the rejoin is not logged:\n%s", logs())
	}
	if pu, ru := d.endpointsUp(); pu == "" || ru == "" {
		t.Errorf("the former primary's endpoints do not open once it rejoined: %q, %q", pu, ru)
	}
	if got := d.get(t, d.pname).GetCrossInstanceReplicationConfig().GetInstanceRole(); got != memorystorepb.CrossInstanceReplicationConfig_SECONDARY {
		t.Errorf("the former primary is %v after it rejoined", got)
	}
	d.s.valkey.mu.Lock()
	busy := len(d.s.valkey.busy)
	d.s.valkey.mu.Unlock()
	if busy != 0 {
		t.Errorf("busy marks left after the rejoin")
	}
}

// TestSwitchoverPrimaryNodeDownReplicaUp3167: a primary instance of which
// any node answers is not unavailable, only restarting: a switchover waits
// for its stopped primary node as #3165 has it, and fails naming it when
// it does not come back within nodeBackWait, the replication left as it
// was.
func TestSwitchoverPrimaryNodeDownReplicaUp3167(t *testing.T) {
	old := nodeBackWait
	nodeBackWait = 300 * time.Millisecond
	t.Cleanup(func() { nodeBackWait = old })
	d := newDownPair(t)
	p0 := node(d.pname, 0)
	d.stop(p0)
	err := d.switchover(t)
	if err == nil || !strings.Contains(err.Error(), "node "+p0+" did not serve again within 300ms") {
		t.Fatalf("switchover with the primary node down and its replica up: %v", err)
	}
	if d.pending() {
		t.Error("a former primary with a node serving is marked to rejoin")
	}
	if r := d.get(t, d.pname).GetCrossInstanceReplicationConfig().GetInstanceRole(); r != memorystorepb.CrossInstanceReplicationConfig_PRIMARY {
		t.Errorf("the primary instance is %v after the failed switchover", r)
	}
}

// TestDetachUnavailableFormerPrimary3167: a former primary still to
// rejoin, detached while it is down, is detached without a write to its
// nodes, which were never linked to the new primary; started again, it is
// an instance of its own, replicating nothing.
func TestDetachUnavailableFormerPrimary3167(t *testing.T) {
	d := newDownPair(t)
	logs := captureLog(t)
	p0, p1 := node(d.pname, 0), node(d.pname, 1)
	d.stop(p0, p1)
	if err := d.switchover(t); err != nil {
		t.Fatal(err)
	}
	if err := d.update(t, d.pname, &memorystorepb.CrossInstanceReplicationConfig{InstanceRole: memorystorepb.CrossInstanceReplicationConfig_NONE}); err != nil {
		t.Fatalf("detach of the unavailable former primary: %v", err)
	}
	if !strings.Contains(logs(), "a former primary still to rejoin, is unavailable") {
		t.Errorf("the skipped detach is not logged:\n%s", logs())
	}
	d.mu.Lock()
	sent := d.sent
	d.mu.Unlock()
	if len(sent) != 0 {
		t.Errorf("sent to the stopped nodes: %v", sent)
	}
	if c := d.get(t, d.pname).GetCrossInstanceReplicationConfig(); c.GetInstanceRole() == memorystorepb.CrossInstanceReplicationConfig_SECONDARY {
		t.Errorf("the detached instance: %v", c)
	}
	if c := d.get(t, d.sname).GetCrossInstanceReplicationConfig(); len(c.GetSecondaryInstances()) != 0 {
		t.Errorf("the primary still lists secondaries after the detach: %v", c)
	}
	d.start(p0, p1)
	time.Sleep(200 * time.Millisecond)
	if got := d.replicates(p0); got != "" {
		t.Errorf("the detached instance's primary replicates %s", got)
	}
}

// TestSecondSwitchoverWhileFormerPrimaryDown3167: a former primary still
// to rejoin keeps its mark when another secondary is created of the new
// primary, and a later switchover to that secondary, while the former
// primary is still down, skips its nodes as well; once back, it rejoins
// the instance that switchover promoted.
func TestSecondSwitchoverWhileFormerPrimaryDown3167(t *testing.T) {
	d := newDownPair(t)
	p0, p1 := node(d.pname, 0), node(d.pname, 1)
	d.stop(p0, p1)
	if err := d.switchover(t); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	tname := haParent + "/instances/vk-rst"
	if _, err := d.ms.CreateInstance(ctx, &memorystorepb.CreateInstanceRequest{Parent: haParent, InstanceId: "vk-rst", Instance: &memorystorepb.Instance{
		Mode: memorystorepb.Instance_CLUSTER_DISABLED, NodeType: memorystorepb.Instance_SHARED_CORE_NANO, ReplicaCount: proto.Int32(1),
		TransitEncryptionMode: memorystorepb.Instance_SERVER_AUTHENTICATION,
		PscAutoConnections:    []*memorystorepb.PscAutoConnection{{ProjectId: "test-project", Network: "projects/test-project/global/networks/default"}},
		CrossInstanceReplicationConfig: &memorystorepb.CrossInstanceReplicationConfig{
			InstanceRole:    memorystorepb.CrossInstanceReplicationConfig_SECONDARY,
			PrimaryInstance: &memorystorepb.CrossInstanceReplicationConfig_RemoteInstance{Instance: d.sname}}}}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the third instance ACTIVE", func() bool {
		return d.get(t, tname).GetState() == memorystorepb.Instance_ACTIVE
	})
	if !d.pending() {
		t.Fatal("a new secondary of the new primary dropped the former primary's mark")
	}
	if err := d.update(t, tname, &memorystorepb.CrossInstanceReplicationConfig{
		InstanceRole: memorystorepb.CrossInstanceReplicationConfig_PRIMARY,
		SecondaryInstances: []*memorystorepb.CrossInstanceReplicationConfig_RemoteInstance{
			{Instance: d.sname}, {Instance: d.pname}}}); err != nil {
		t.Fatalf("a second switchover with the former primary still down: %v", err)
	}
	if !d.pending() {
		t.Fatal("the second switchover dropped the former primary's mark")
	}
	if c := d.get(t, d.pname).GetCrossInstanceReplicationConfig(); c.GetPrimaryInstance().GetInstance() != tname {
		t.Errorf("the former primary after the second switchover: %v", c)
	}
	d.mu.Lock()
	sent := d.sent
	d.mu.Unlock()
	if len(sent) != 0 {
		t.Errorf("sent to the stopped nodes: %v", sent)
	}
	d.start(p0, p1)
	waitFor(t, "the former primary to rejoin", func() bool { return !d.pending() })
	if got, want := d.replicates(p0), d.f.vkNodes.NodeHost(ValkeyServerBase(tname)+"-primary")+":"+strconv.Itoa(TLSPort); got != want {
		t.Errorf("the former primary's primary replicates %q, want %q", got, want)
	}
}
