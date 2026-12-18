package redisadmin

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	longrunningpb "cloud.google.com/go/longrunning/autogen/longrunningpb"
	memorystorepb "cloud.google.com/go/memorystore/apiv1/memorystorepb"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// restartingNodes is vkNodes that also runs commands in a node's
// container (Shell), and whose node restarting answers every connection
// EOF, as a node's tunnel does while its pod starts again (netfwd's
// ResetWhileDown).
type restartingNodes struct {
	*vkNodes
	mu         sync.Mutex
	restarting string
	execs      []string
	// early are the commands a restarting node was sent: none should be.
	early []string
}

func (f *restartingNodes) Exec(_ context.Context, server string, _ []byte, argv ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if server == f.restarting {
		f.early = append(f.early, "exec "+server)
		return nil, errors.New("container not running")
	}
	f.execs = append(f.execs, server+" "+strings.Join(argv, " "))
	return nil, nil
}

func (f *restartingNodes) setRestarting(server string) {
	f.mu.Lock()
	f.restarting = server
	f.mu.Unlock()
}

// hook answers EOF for the restarting node, recording any command sent
// to it but a probe.
func (f *restartingNodes) hook(server string, args []any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if server != f.restarting {
		return nil
	}
	// PING is serving's; INFO the health check's (valkeyfailover.go).
	if cmd := strings.ToUpper(fmt.Sprint(args[0])); cmd != "PING" && cmd != "INFO" {
		f.early = append(f.early, fmt.Sprint(args))
	}
	return io.EOF
}

// newTLSPair makes a primary instance with a replica and its secondary,
// both with in-transit encryption, over restartingNodes.
func newTLSPair(t *testing.T) (*restartingNodes, *MemorystoreServer, *Server, string, string) {
	t.Helper()
	oldEvery, oldTend := healthEvery, tendEvery
	healthEvery, tendEvery = 10*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { healthEvery, tendEvery = oldEvery, oldTend })
	s, _ := newHA(t)
	f := &restartingNodes{vkNodes: &vkNodes{t: t, nodes: map[string]*vkNode{}, byAddr: map[string]*vkNode{}}}
	f.vkNodes.hook = f.hook
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s.EnableValkey(ctx, f, func(addr, _, _ string) ClusterNode { return vkConn{f.vkNodes, addr} }, nil)
	ms := NewMemorystoreServer(s)
	psc := []*memorystorepb.PscAutoConnection{{ProjectId: "test-project", Network: "projects/test-project/global/networks/default"}}
	create := func(id string, in *memorystorepb.Instance) string {
		t.Helper()
		in.Mode, in.NodeType, in.PscAutoConnections = memorystorepb.Instance_CLUSTER_DISABLED, memorystorepb.Instance_SHARED_CORE_NANO, psc
		in.ReplicaCount = proto.Int32(1)
		in.TransitEncryptionMode = memorystorepb.Instance_SERVER_AUTHENTICATION
		if _, err := ms.CreateInstance(ctx, &memorystorepb.CreateInstanceRequest{Parent: haParent, InstanceId: id, Instance: in}); err != nil {
			t.Fatal(err)
		}
		name := haParent + "/instances/" + id
		waitFor(t, "instance "+id+" ACTIVE", func() bool {
			inst, _ := ms.GetInstance(ctx, &memorystorepb.GetInstanceRequest{Name: name})
			return inst.GetState() == memorystorepb.Instance_ACTIVE
		})
		return name
	}
	pname := create("vk-rsp", &memorystorepb.Instance{})
	sname := create("vk-rss", &memorystorepb.Instance{CrossInstanceReplicationConfig: &memorystorepb.CrossInstanceReplicationConfig{
		InstanceRole:    memorystorepb.CrossInstanceReplicationConfig_SECONDARY,
		PrimaryInstance: &memorystorepb.CrossInstanceReplicationConfig_RemoteInstance{Instance: pname}}})
	return f, ms, s, pname, sname
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

// switchover sends the switchover making secondary the primary and
// returns its operation's name.
func switchover(t *testing.T, ms *MemorystoreServer, primary, secondary string) string {
	t.Helper()
	op, err := ms.UpdateInstance(context.Background(), &memorystorepb.UpdateInstanceRequest{
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"cross_instance_replication_config"}},
		Instance: &memorystorepb.Instance{Name: primary, CrossInstanceReplicationConfig: &memorystorepb.CrossInstanceReplicationConfig{
			InstanceRole:       memorystorepb.CrossInstanceReplicationConfig_PRIMARY,
			SecondaryInstances: []*memorystorepb.CrossInstanceReplicationConfig_RemoteInstance{{Instance: secondary}}}}})
	if err != nil {
		t.Fatal(err)
	}
	return op.GetName()
}

func opDone(t *testing.T, s *Server, name string) *longrunningpb.Operation {
	t.Helper()
	op, err := NewOperationsServer(s).GetOperation(context.Background(), &longrunningpb.GetOperationRequest{Name: name})
	if err != nil {
		t.Fatal(err)
	}
	return op
}

// captureLog collects the package's log lines for the test.
func captureLog(t *testing.T) func() string {
	var mu sync.Mutex
	var buf bytes.Buffer
	log.SetOutput(writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return buf.Write(p)
	}))
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return func() string {
		mu.Lock()
		defer mu.Unlock()
		return buf.String()
	}
}

type writerFunc func([]byte) (int, error)

func (w writerFunc) Write(p []byte) (int, error) { return w(p) }

// TestSwitchoverWaitsForARestartingNode3165 (#3165): a switchover of
// cross-instance replication with in-transit encryption, sent while a
// node of the former primary instance starts again (its tunnel answering
// every connection EOF, as after an automatic failover deletes its pod),
// waits for that node to serve before writing it its peers' CAs and
// sending it CONFIG SET tls-ca-cert-file, says so in the log, and
// succeeds once it is back, as an update made after a failover does on
// GCP. Nothing but a PING reaches the node while it restarts.
func TestSwitchoverWaitsForARestartingNode3165(t *testing.T) {
	f, ms, s, pname, sname := newTLSPair(t)
	logs := captureLog(t)
	node := ValkeyServerBase(pname) + "-1"
	f.setRestarting(node)
	op := switchover(t, ms, sname, pname)
	waitFor(t, "the wait for the restarting node to be logged", func() bool {
		return strings.Contains(logs(), "node "+node+" does not answer (EOF); waiting up to")
	})
	time.Sleep(100 * time.Millisecond)
	if got := opDone(t, s, op); got.GetDone() {
		t.Fatalf("the switchover finished while %s restarts: %v", node, got)
	}
	f.setRestarting("")
	waitFor(t, "the switchover to finish", func() bool { return opDone(t, s, op).GetDone() })
	if got := opDone(t, s, op); got.GetError() != nil {
		t.Fatalf("switchover after the node came back: %v", got.GetError())
	}
	if !strings.Contains(logs(), "node "+node+" answers again after") {
		t.Errorf("the node's return is not logged:\n%s", logs())
	}
	f.mu.Lock()
	early, execs := f.early, strings.Join(f.execs, "\n")
	f.mu.Unlock()
	if len(early) != 0 {
		t.Errorf("sent to %s while it restarted: %v", node, early)
	}
	if !strings.Contains(execs, node+" sh -c printf '%s' \"$1\" > "+trustFile) {
		t.Errorf("%s was not written its peers' CAs once back: %s", node, execs)
	}
	s.valkey.mu.Lock()
	prole, srole := s.valkey.byName[pname].Valkey.role(), s.valkey.byName[sname].Valkey.role()
	s.valkey.mu.Unlock()
	if prole != memorystorepb.CrossInstanceReplicationConfig_SECONDARY.String() || srole != memorystorepb.CrossInstanceReplicationConfig_PRIMARY.String() {
		t.Fatalf("after the switchover: former primary %s, former secondary %s", prole, srole)
	}
}

// TestSwitchoverNodeNeverBack3165: a node that does not serve again
// within nodeBackWait fails the switchover, naming the node and its last
// error (EOF), with the replication left as it was and no member busy.
func TestSwitchoverNodeNeverBack3165(t *testing.T) {
	old := nodeBackWait
	nodeBackWait = 200 * time.Millisecond
	t.Cleanup(func() { nodeBackWait = old })
	f, ms, s, pname, sname := newTLSPair(t)
	logs := captureLog(t)
	node := ValkeyServerBase(pname) + "-1"
	f.setRestarting(node)
	op := switchover(t, ms, sname, pname)
	waitFor(t, "the switchover to finish", func() bool { return opDone(t, s, op).GetDone() })
	msg := opDone(t, s, op).GetError().GetMessage()
	if !strings.Contains(msg, "node "+node+" did not serve again within 200ms: EOF") {
		t.Fatalf("switchover with a node never back: %q", msg)
	}
	if !strings.Contains(logs(), "node "+node+" still does not answer after") {
		t.Errorf("the give-up is not logged:\n%s", logs())
	}
	s.valkey.mu.Lock()
	defer s.valkey.mu.Unlock()
	if r := s.valkey.byName[pname].Valkey.role(); r != memorystorepb.CrossInstanceReplicationConfig_PRIMARY.String() {
		t.Errorf("the former primary is %s after a failed switchover", r)
	}
	if len(s.valkey.busy) != 0 {
		t.Errorf("busy marks left: %v", s.valkey.busy)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.early) != 0 {
		t.Errorf("sent to %s while it restarted: %v", node, f.early)
	}
}

// replyErr is a server's error reply, as go-redis returns one.
type replyErr string

func (e replyErr) Error() string { return string(e) }
func (replyErr) RedisError()     {}

type scriptedConn struct{ err error }

func (c scriptedConn) Do(context.Context, ...any) (any, error)      { return "PONG", c.err }
func (c scriptedConn) Pipe(context.Context, [][]any) ([]any, error) { return nil, c.err }
func (scriptedConn) Close() error                                   { return nil }

// TestServingAnswers3165: serving takes any reply of the server, an error
// reply too (a node loading its data answers LOADING), as serving, and a
// failed connection as not; a cancelled context ends the wait at once.
func TestServingAnswers3165(t *testing.T) {
	old := nodeBackWait
	nodeBackWait = time.Minute
	t.Cleanup(func() { nodeBackWait = old })
	r := &clusterRecord{Name: "i"}
	n := &clusterNode{Server: "n0", addr: "a0"}
	for _, err := range []error{nil, replyErr("LOADING Valkey is loading the dataset in memory"), replyErr("NOAUTH Authentication required.")} {
		c := &clusters{dial: func(string, string, string) ClusterNode { return scriptedConn{err} }}
		if got := c.serving(context.Background(), r, n); got != nil {
			t.Errorf("serving with the reply %v: %v", err, got)
		}
	}
	c := &clusters{dial: func(string, string, string) ClusterNode { return scriptedConn{io.EOF} }}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := c.serving(ctx, r, n)
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "last: EOF") || time.Since(start) > 10*time.Second {
		t.Errorf("serving a node that answers EOF, the context ending: %v after %v", err, time.Since(start))
	}
}
