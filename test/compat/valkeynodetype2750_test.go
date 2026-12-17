//go:build compat

package compat

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	memorystorepb "cloud.google.com/go/memorystore/apiv1/memorystorepb"
	"github.com/redis/go-redis/v9"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// covers: google.cloud.memorystore.v1.Memorystore/CreateInstance, google.cloud.memorystore.v1.Memorystore/GetInstance, google.cloud.memorystore.v1.Memorystore/UpdateInstance, google.cloud.memorystore.v1.Memorystore/DeleteInstance
//
// TestValkeyNodeTypeReplacesNodes2750 (#2750): a Memorystore for Valkey
// node type change replaces the nodes, as Google's "About scaling instance
// capacity" says changing the node type "is similar to what happens with a
// maintenance operation" and "the availability of your instance isn't
// impacted". In CLUSTER mode, a one-shard SHARED_CORE_NANO instance with a
// replica: cloud.google.com/go/memorystore/apiv1's UpdateInstance of
// node_type alone (STANDARD_SMALL). In CLUSTER_DISABLED mode, a
// STANDARD_SMALL instance with a replica: `gcloud memorystore instances
// update --node-type=highmem-medium`. Each time, until the change is done
// GetInstance reads the instance UPDATING with
// state_info.update_info.target_node_type, and the keys are read
// throughout (never failing for 15 s on end); then the instance is ACTIVE
// with the new node type and no update info, its discovery (or primary
// and reader) endpoint the same address, every node new (CLUSTER NODES,
// or the primary's run_id) with the new type's maxmemory, and the keys
// kept. In CLUSTER mode a client idle through the change still reaches
// the cluster through the replaced nodes' addresses, which drain (#3109). A change to SHARED_CORE_NANO is INVALID_ARGUMENT ("You can't scale
// your instance down to the shared-core-nano node type"), as is a custom
// node type in CLUSTER mode.
func TestValkeyNodeTypeReplacesNodes2750(t *testing.T) {
	h := New(t)
	c, project := valkeyAdminClient(t, h) // skips without the admin API
	g := newGcloudSession(t, h)
	parent := "projects/" + project + "/locations/us-central1"
	psc := []*memorystorepb.PscAutoConnection{{ProjectId: project, Network: "projects/" + project + "/global/networks/default"}}
	sfx := time.Now().UnixNano() % 1e8
	create := func(id string, in *memorystorepb.Instance) *memorystorepb.Instance {
		t.Helper()
		name := parent + "/instances/" + id
		in.PscAutoConnections = psc
		op, err := c.CreateInstance(h.Context(), &memorystorepb.CreateInstanceRequest{Parent: parent, InstanceId: id, Instance: in})
		if err != nil {
			t.Fatalf("CreateInstance %s: %v", id, err)
		}
		t.Cleanup(func() {
			if op, err := c.DeleteInstance(h.Context(), &memorystorepb.DeleteInstanceRequest{Name: name}); err == nil {
				_ = waitLRODone(h.Context(), op)
			}
		})
		inst, err := waitLRO(memorystoreWait(t), op)
		if err != nil {
			t.Fatalf("CreateInstance %s operation: %v", id, err)
		}
		return inst
	}
	get := func(name string) *memorystorepb.Instance {
		t.Helper()
		inst, err := c.GetInstance(h.Context(), &memorystorepb.GetInstanceRequest{Name: name})
		if err != nil {
			t.Fatalf("GetInstance: %v", err)
		}
		return inst
	}
	// watch runs start, then until done says the change is over reads the
	// instance and the keys (read), and checks what it ends on. strict:
	// the instance is UPDATING as soon as start returns, and until done.
	watch := func(what, name string, want memorystorepb.Instance_NodeType, strict bool, start func() (done func() (bool, error)), read func() bool) *memorystorepb.Instance {
		t.Helper()
		done := start()
		sawTarget := false
		lastRead, longest := time.Now(), time.Duration(0)
		for deadline := time.Now().Add(8 * time.Minute); ; time.Sleep(500 * time.Millisecond) {
			over, err := done()
			if err != nil {
				t.Fatalf("%s: %v", what, err)
			}
			if !over {
				got := get(name)
				if over, _ = done(); !over {
					// gcloud's request may not have landed yet, or its
					// operation may be done before gcloud has polled it:
					// the instance is then ACTIVE (strict is false).
					switch {
					case !strict && got.GetState() == memorystorepb.Instance_ACTIVE:
					case got.GetState() != memorystorepb.Instance_UPDATING || got.GetStateInfo().GetUpdateInfo().GetTargetNodeType() != want:
						t.Errorf("%s: during the change state %v state_info %v; want UPDATING, target_node_type %v", what, got.GetState(), got.GetStateInfo(), want)
					default:
						sawTarget = true
					}
				}
			}
			if read() {
				lastRead = time.Now()
			} else if gap := time.Since(lastRead); gap > longest {
				longest = gap
			}
			if over {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: the change is not done", what)
			}
		}
		if !sawTarget {
			t.Errorf("%s: the instance was never read UPDATING with target_node_type %v", what, want)
		}
		if longest > 15*time.Second {
			t.Errorf("%s: the keys could not be read for %s on end", what, longest.Round(time.Second))
		}
		got := get(name)
		if got.GetState() != memorystorepb.Instance_ACTIVE || got.GetNodeType() != want || got.GetStateInfo().GetUpdateInfo() != nil {
			t.Fatalf("%s: after the change %v; want ACTIVE %v with no update_info", what, got, want)
		}
		return got
	}
	maxMemory := func(what string, cl *redis.Client, gb float64) {
		t.Helper()
		info, err := cl.Info(h.Context(), "memory").Result()
		want := "maxmemory:" + strconv.FormatInt(int64(gb*(1<<30)), 10)
		if err != nil || !strings.Contains(info, want+"\r\n") {
			t.Errorf("%s: node %s INFO memory = %v, want %s", what, cl.Options().Addr, err, want)
		}
	}

	// CLUSTER mode, through the official client.
	cid := fmt.Sprintf("vnt-c-%d", sfx)
	cname := parent + "/instances/" + cid
	_, err := c.CreateInstance(h.Context(), &memorystorepb.CreateInstanceRequest{Parent: parent, InstanceId: cid + "x", Instance: &memorystorepb.Instance{
		ShardCount: 1, NodeType: memorystorepb.Instance_CUSTOM_MICRO, PscAutoConnections: psc}})
	if status.Code(err) != codes.InvalidArgument {
		t.Errorf("CreateInstance of CUSTOM_MICRO in CLUSTER mode: %v, want InvalidArgument", err)
	}
	inst := create(cid, &memorystorepb.Instance{ShardCount: 1, ReplicaCount: proto.Int32(1), NodeType: memorystorepb.Instance_SHARED_CORE_NANO})
	ep := inst.GetDiscoveryEndpoints()[0]
	seed := net.JoinHostPort(ep.GetAddress(), strconv.Itoa(int(ep.GetPort())))
	rc := redis.NewClusterClient(&redis.ClusterOptions{Addrs: []string{seed}})
	t.Cleanup(func() { rc.Close() })
	clusterKeys(t, h, rc, "vnt", 20, true)
	before := clusterNodeIDs(h, rc)
	if len(before) != 2 {
		t.Fatalf("CLUSTER NODES before = %v", before)
	}
	// idle is a cluster client that knows the nodes from before and is
	// not used during the change (#3109).
	idle := redis.NewClusterClient(&redis.ClusterOptions{Addrs: []string{seed}})
	t.Cleanup(func() { idle.Close() })
	if got := clusterNodeIDs(h, idle); len(got) != 2 {
		t.Fatalf("CLUSTER NODES through a second client = %v", got)
	}
	for _, nt := range []memorystorepb.Instance_NodeType{memorystorepb.Instance_CUSTOM_MINI} {
		_, err := c.UpdateInstance(h.Context(), &memorystorepb.UpdateInstanceRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"node_type"}},
			Instance: &memorystorepb.Instance{Name: cname, NodeType: nt}})
		if status.Code(err) != codes.InvalidArgument {
			t.Errorf("UpdateInstance node_type=%v in CLUSTER mode: %v, want InvalidArgument", nt, err)
		}
	}
	readCluster := func() bool {
		for i := 0; i < 20; i++ {
			if v, err := rc.Get(h.Context(), fmt.Sprintf("vnt-%d", i)).Result(); err != nil || v != strconv.Itoa(i) {
				return false
			}
		}
		return true
	}
	got := watch("UpdateInstance node_type", cname, memorystorepb.Instance_STANDARD_SMALL, true, func() func() (bool, error) {
		op, err := c.UpdateInstance(h.Context(), &memorystorepb.UpdateInstanceRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"node_type"}},
			Instance: &memorystorepb.Instance{Name: cname, NodeType: memorystorepb.Instance_STANDARD_SMALL}})
		if err != nil {
			t.Fatalf("UpdateInstance node_type=STANDARD_SMALL: %v", err)
		}
		return func() (bool, error) {
			_, err := op.Poll(h.Context())
			return op.Done(), err
		}
	}, readCluster)
	if e := got.GetDiscoveryEndpoints(); len(e) != 1 || e[0].GetAddress() != ep.GetAddress() || e[0].GetPort() != ep.GetPort() {
		t.Errorf("the discovery endpoint moved: %v, was %v", e, ep)
	}
	after := clusterNodeIDs(h, rc)
	replaced := len(after) == 2
	for id := range after {
		replaced = replaced && !before[id]
	}
	if !replaced {
		t.Errorf("CLUSTER NODES before %v, after %v; want every node replaced", before, after)
	}
	// The client idle through the change, its slot map naming only the
	// replaced nodes, sends CLUSTER NODES to one of them at once, with no
	// refresh first: a replaced node is kept "around for a certain drain
	// period", "typically on the order of minutes", redirecting to its
	// shard's primary (About maintenance, re-read 2026-12-17), so it is
	// answered, with the nodes there are now.
	if nodes, err := idle.ClusterNodes(h.Context()).Result(); err != nil {
		t.Errorf("CLUSTER NODES through a client idle during the change: %v; want a replaced node's address to serve for its drain period", err)
	} else {
		for _, l := range strings.Split(strings.TrimSpace(nodes), "\n") {
			if f := strings.Fields(l); len(f) > 0 && (before[f[0]] || !after[f[0]]) {
				t.Errorf("CLUSTER NODES through a client idle during the change names %s; want the nodes after the change, %v", f[0], after)
			}
		}
	}
	n := 0
	_ = rc.ForEachShard(h.Context(), func(_ context.Context, cl *redis.Client) error {
		n++
		maxMemory("CLUSTER mode", cl, 5.2)
		return nil
	})
	if n != 2 {
		t.Errorf("CLUSTER mode: %d nodes after the change, want 2", n)
	}
	clusterKeys(t, h, redis.NewClusterClient(&redis.ClusterOptions{Addrs: []string{seed}}), "vnt", 20, false)
	_, err = c.UpdateInstance(h.Context(), &memorystorepb.UpdateInstanceRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"node_type"}},
		Instance: &memorystorepb.Instance{Name: cname, NodeType: memorystorepb.Instance_SHARED_CORE_NANO}})
	if status.Code(err) != codes.InvalidArgument {
		t.Errorf("UpdateInstance node_type=SHARED_CORE_NANO: %v, want InvalidArgument", err)
	}

	// CLUSTER_DISABLED mode, through gcloud.
	did := fmt.Sprintf("vnt-d-%d", sfx)
	dname := parent + "/instances/" + did
	inst = create(did, &memorystorepb.Instance{Mode: memorystorepb.Instance_CLUSTER_DISABLED, ReplicaCount: proto.Int32(1), NodeType: memorystorepb.Instance_STANDARD_SMALL})
	primaryEP := valkeyEndpoint(t, inst, memorystorepb.ConnectionType_CONNECTION_TYPE_PRIMARY)
	readerEP := valkeyEndpoint(t, inst, memorystorepb.ConnectionType_CONNECTION_TYPE_READER)
	primary := redis.NewClient(&redis.Options{Addr: primaryEP})
	t.Cleanup(func() { primary.Close() })
	for i := 0; i < 20; i++ {
		if err := primary.Set(h.Context(), fmt.Sprintf("vnt-%d", i), i, 0).Err(); err != nil {
			t.Fatalf("SET on the primary endpoint: %v", err)
		}
	}
	runID := func() string {
		info, err := primary.Info(h.Context(), "server").Result()
		if err != nil {
			return ""
		}
		for _, l := range strings.Split(info, "\n") {
			if v, ok := strings.CutPrefix(strings.TrimSpace(l), "run_id:"); ok {
				return v
			}
		}
		return ""
	}
	oldRun := runID()
	readPrimary := func() bool {
		for i := 0; i < 20; i++ {
			if v, err := primary.Get(h.Context(), fmt.Sprintf("vnt-%d", i)).Result(); err != nil || v != strconv.Itoa(i) {
				return false
			}
		}
		return true
	}
	got = watch("gcloud memorystore instances update --node-type", dname, memorystorepb.Instance_HIGHMEM_MEDIUM, false, func() func() (bool, error) {
		type result struct {
			out string
			err error
		}
		ch := make(chan result, 1)
		go func() {
			out, err := g.run(nil, "memorystore", "instances", "update", did, "--project="+project, "--location=us-central1",
				"--node-type=highmem-medium", "--quiet")
			ch <- result{out, err}
		}()
		var res *result
		return func() (bool, error) {
			if res == nil {
				select {
				case r := <-ch:
					res = &r
				default:
					return false, nil
				}
			}
			if res.err != nil {
				return true, fmt.Errorf("gcloud memorystore instances update --node-type=highmem-medium: %v\n%s", res.err, res.out)
			}
			return true, nil
		}
	}, readPrimary)
	if p := valkeyEndpoint(t, got, memorystorepb.ConnectionType_CONNECTION_TYPE_PRIMARY); p != primaryEP {
		t.Errorf("the primary endpoint moved: %s, was %s", p, primaryEP)
	}
	if r := valkeyEndpoint(t, got, memorystorepb.ConnectionType_CONNECTION_TYPE_READER); r != readerEP {
		t.Errorf("the reader endpoint moved: %s, was %s", r, readerEP)
	}
	if now := runID(); oldRun == "" || now == "" || now == oldRun {
		t.Errorf("the primary endpoint's run_id was %q, is %q: want a new node", oldRun, now)
	}
	maxMemory("CLUSTER_DISABLED mode", primary, 10.4)
	if !readPrimary() {
		t.Error("the keys are not all read on the primary endpoint after the change")
	}
}
