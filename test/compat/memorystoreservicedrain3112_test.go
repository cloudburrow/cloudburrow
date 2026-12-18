//go:build compat

package compat

import (
	"bytes"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	memorystorepb "cloud.google.com/go/memorystore/apiv1/memorystorepb"
	"github.com/redis/go-redis/v9"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/cloudburrow/cloudburrow/internal/components"
)

// covers: google.cloud.memorystore.v1.Memorystore/CreateInstance, google.cloud.memorystore.v1.Memorystore/UpdateInstance, google.cloud.memorystore.v1.Memorystore/DeleteInstance
//
// TestValkeyReplacedNodeClusterIPDrains3112 (#3112), with cloud.google.com/
// go/memorystore/apiv1 and go-redis on the host and valkey-cli in a pod of
// the instance's cluster: a replaced node's in-cluster address drains as
// its host address does (#3109). Google keeps a replaced node "around for
// a certain drain period", "typically on the order of minutes", during
// which requests sent to it are redirected to its shard's primary, and
// only after it does a client reaching it fail (About maintenance,
// re-read 2026-12-17). A CLUSTER mode instance with one shard and a
// replica has its nodes replaced by a node type change (#2750). Each old
// node's Service, whose cluster IP the node announced to in-cluster
// clients, is kept once its node is gone and leads to a new node of the
// shard: valkey-cli in a pod, through that cluster IP and port, is
// answered CLUSTER MYID by a node that was not there before and, with
// -c, reads the keys the host wrote. When the drain ends, the Service is
// deleted.
func TestValkeyReplacedNodeClusterIPDrains3112(t *testing.T) {
	h := New(t)
	c, project := valkeyAdminClient(t, h) // skips without the admin API
	kubeconfig := strings.TrimSpace(os.Getenv(envKubeconfig))
	if kubeconfig == "" {
		t.Skipf("%s is required to run the in-cluster client", envKubeconfig)
	}
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl is required to run the in-cluster client")
	}
	kubectl := func(args ...string) (string, error) {
		cmd := exec.Command("kubectl", append([]string{"--kubeconfig", kubeconfig, "-n", "cloudburrow"}, args...)...)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			return string(out), fmt.Errorf("kubectl %s: %v %s", args[0], err, stderr.String())
		}
		return string(out), nil
	}
	parent := "projects/" + project + "/locations/us-central1"
	id := fmt.Sprintf("vsd-%d", time.Now().UnixNano()%1e8)
	name := parent + "/instances/" + id
	op, err := c.CreateInstance(h.Context(), &memorystorepb.CreateInstanceRequest{Parent: parent, InstanceId: id, Instance: &memorystorepb.Instance{
		ShardCount: 1, ReplicaCount: proto.Int32(1), NodeType: memorystorepb.Instance_SHARED_CORE_NANO,
		PscAutoConnections: []*memorystorepb.PscAutoConnection{{ProjectId: project, Network: "projects/" + project + "/global/networks/default"}},
	}})
	if err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}
	t.Cleanup(func() {
		if op, err := c.DeleteInstance(h.Context(), &memorystorepb.DeleteInstanceRequest{Name: name}); err == nil {
			_ = waitLRODone(h.Context(), op)
		}
	})
	inst, err := waitLRO(memorystoreWait(t), op)
	if err != nil {
		t.Fatalf("CreateInstance operation: %v", err)
	}
	ep := inst.GetDiscoveryEndpoints()[0]
	if ep.GetAddress() != "127.0.0.1" {
		t.Skipf("the instance is bound to %s: its nodes announce that address to in-cluster clients too", ep.GetAddress())
	}
	rc := redis.NewClusterClient(&redis.ClusterOptions{Addrs: []string{net.JoinHostPort(ep.GetAddress(), strconv.Itoa(int(ep.GetPort())))}})
	t.Cleanup(func() { rc.Close() })
	clusterKeys(t, h, rc, "vsd", 10, true)
	before := clusterNodeIDs(h, rc)
	if len(before) != 2 {
		t.Fatalf("CLUSTER NODES before = %v", before)
	}
	oldAddrs := clusterSlotAddrs(t, h, rc)

	// The nodes' Services: name, cluster IP and port.
	type service struct{ ip, port string }
	nodeServices := func() map[string]service {
		out, err := kubectl("get", "services", "-o", `jsonpath={range .items[*]}{.metadata.name} {.spec.clusterIP} {.spec.ports[0].port}{"\n"}{end}`)
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]service{}
		for _, l := range strings.Split(out, "\n") {
			if f := strings.Fields(l); len(f) == 3 && strings.HasPrefix(f[0], "redis-c"+id+"-") {
				m[f[0]] = service{f[1], f[2]}
			}
		}
		return m
	}
	old := nodeServices()
	if len(old) != 2 {
		t.Fatalf("the instance's node Services = %v, want 2", old)
	}

	// The in-cluster client: a pod that waits to be asked.
	pod := "compat-vsd-client-" + strconv.FormatInt(time.Now().UnixNano()%1e8, 10)
	if _, err := kubectl("run", pod, "--image="+components.MemorystoreImage, "--image-pull-policy=IfNotPresent", "--restart=Never",
		"--command", "--", "sleep", "1200"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = kubectl("delete", "pod", pod, "--ignore-not-found", "--wait=false") })
	if _, err := kubectl("wait", "--for=condition=Ready", "pod/"+pod, "--timeout=180s"); err != nil {
		t.Fatal(err)
	}
	// probe asks, through s, the node that answers its MYID, and reads a
	// key, following MOVED.
	probe := func(s service) (string, string, error) {
		out, err := kubectl("exec", pod, "--", "sh", "-c", fmt.Sprintf(
			"valkey-cli -h %[1]s -p %[2]s CLUSTER MYID && valkey-cli -c -h %[1]s -p %[2]s GET vsd-3", s.ip, s.port))
		f := strings.Fields(out)
		if err != nil || len(f) != 2 {
			return "", "", fmt.Errorf("%q, %v", out, err)
		}
		return f[0], f[1], nil
	}
	for n, s := range old {
		if myID, v, err := probe(s); err != nil || !before[myID] || v != "3" {
			t.Fatalf("through %s's cluster IP %s:%s before the change: MYID %q, GET vsd-3 %q, %v", n, s.ip, s.port, myID, v, err)
		}
	}

	// The change, and each old Service watched until it is gone.
	uop, err := c.UpdateInstance(h.Context(), &memorystorepb.UpdateInstanceRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"node_type"}},
		Instance: &memorystorepb.Instance{Name: name, NodeType: memorystorepb.Instance_STANDARD_SMALL}})
	if err != nil {
		t.Fatalf("UpdateInstance node_type=STANDARD_SMALL: %v", err)
	}
	drainedAt, goneAt := map[string]time.Time{}, map[string]time.Time{}
	reached := map[string]string{}
	done := false
	for deadline := time.Now().Add(10 * time.Minute); len(goneAt) < len(old) || !done; time.Sleep(2 * time.Second) {
		if time.Now().After(deadline) {
			t.Fatalf("after 10 minutes: the change done %v; old Services drained %v, gone %v", done, drainedAt, goneAt)
		}
		if !done {
			if _, err := uop.Poll(h.Context()); err != nil {
				t.Fatalf("UpdateInstance operation: %v", err)
			}
			done = uop.Done()
		}
		for n, s := range old {
			if !goneAt[n].IsZero() {
				continue
			}
			sel, err := kubectl("get", "service", n, "-o", "jsonpath={.spec.selector.app}")
			if err != nil {
				if strings.Contains(err.Error(), "NotFound") {
					goneAt[n] = time.Now()
					continue
				}
				t.Fatal(err)
			}
			if sel = strings.TrimSpace(sel); sel == n {
				continue // its node still serves
			}
			if drainedAt[n].IsZero() {
				drainedAt[n] = time.Now()
			}
			if _, ok := reached[n]; ok {
				continue
			}
			if _, err := kubectl("get", "deployment", n); err == nil || !strings.Contains(err.Error(), "NotFound") {
				continue // the old node is not gone yet
			}
			myID, v, err := probe(s)
			if err != nil {
				t.Errorf("through replaced node %s's cluster IP %s:%s during its drain: %v; want its shard", n, s.ip, s.port, err)
				reached[n] = ""
				continue
			}
			if before[myID] || v != "3" {
				t.Errorf("through replaced node %s's cluster IP %s:%s during its drain: MYID %s (a node from before: %v), GET vsd-3 %q; want a new node of its shard and 3",
					n, s.ip, s.port, myID, before[myID], v)
			}
			reached[n] = myID
		}
	}
	for n := range old {
		if drainedAt[n].IsZero() {
			t.Errorf("replaced node %s's Service was deleted with its node, not kept for the drain", n)
			continue
		}
		if id, ok := reached[n]; !ok || id == "" {
			t.Errorf("replaced node %s's Service was never reached once its node was gone", n)
		}
		// The drain is on the order of minutes (2), from the node's
		// retirement, seen within a poll.
		if kept := goneAt[n].Sub(drainedAt[n]); kept < 100*time.Second {
			t.Errorf("replaced node %s's Service was deleted %s after its drain began; want about 2 minutes", n, kept.Round(time.Second))
		}
	}
	if now := nodeServices(); len(now) != 2 {
		t.Errorf("the instance's node Services after the drains = %v, want its 2 new nodes'", now)
	} else {
		for n := range now {
			if _, ok := old[n]; ok {
				t.Errorf("replaced node %s's Service is still there after its drain", n)
			}
		}
	}
	readBackAfterDrains(t, h, rc, net.JoinHostPort(ep.GetAddress(), strconv.Itoa(int(ep.GetPort()))), nil, "vsd", 10, before, oldAddrs)
}

// clusterSlotAddrs is the host addresses of every node CLUSTER SLOTS
// names, primaries and replicas.
func clusterSlotAddrs(t *testing.T, h *Harness, rc *redis.ClusterClient) map[string]bool {
	t.Helper()
	slots, err := rc.ClusterSlots(h.Context()).Result()
	if err != nil {
		t.Fatalf("CLUSTER SLOTS: %v", err)
	}
	out := map[string]bool{}
	for _, s := range slots {
		for _, n := range s.Nodes {
			out[n.Addr] = true
		}
	}
	if len(out) == 0 {
		t.Fatalf("CLUSTER SLOTS names no node: %v", slots)
	}
	return out
}

// readBackAfterDrains reads back, once every replaced node's drain has
// ended, the n keys prefix-0... that rc wrote before the change (#3151).
//
// rc is the host's cluster client, seeded with the discovery endpoint
// alone (discovery) and not used since before the change, so its slot map
// still names the replaced nodes' host addresses (old), which refuse
// connections once their drains have ended. Google documents this
// window: "If the client tries to reach a removed node after the drain
// period, then the attempt fails. This failure triggers a node topology
// refresh on the connecting client so that it learns about the replica
// change" (About maintenance,
// https://docs.cloud.google.com/memorystore/docs/valkey/about-maintenance),
// and clients are to "use the Memorystore for Valkey discovery endpoint to
// perform node discovery" (General best practices,
// https://docs.cloud.google.com/memorystore/docs/valkey/general-best-practices;
// both re-read 2026-12-17). go-redis (v9.23.0, osscluster.go) does not
// reload its map on a refused dial: a read with a map older than
// ClusterStateReloadInterval (60 s) starts a reload in the background and
// is sent with the old map meanwhile, and that reload asks the addresses
// the map holds (the replaced nodes') before a later one falls back to
// the seed. Whether the first read lands before or after the seed reload
// is a race, which main run 50205610421 lost (#3151).
//
// So: the discovery endpoint answers CLUSTER SLOTS with none of the
// replaced nodes' addresses; rc's reads may fail for up to 30 s, but only
// with refused dials to a replaced node's address, while it refreshes;
// then every key reads back, and CLUSTER NODES through rc names only nodes
// that were not there before.
func readBackAfterDrains(t *testing.T, h *Harness, rc *redis.ClusterClient, discovery string, tc *tls.Config, prefix string, n int, before, old map[string]bool) {
	t.Helper()
	oldPorts := map[string]bool{}
	for a := range old {
		if _, p, err := net.SplitHostPort(a); err == nil {
			oldPorts[p] = true
		}
	}
	opts := &redis.Options{Addr: discovery, MaxRetries: -1, DialTimeout: 5 * time.Second, ReadTimeout: 5 * time.Second, PoolSize: 1}
	if tc != nil {
		opts.TLSConfig = tc.Clone()
	}
	dc := redis.NewClient(opts)
	defer dc.Close()
	slots, err := dc.ClusterSlots(h.Context()).Result()
	if err != nil {
		t.Fatalf("CLUSTER SLOTS through the discovery endpoint %s after the drains: %v", discovery, err)
	}
	covered := 0
	for _, s := range slots {
		covered += s.End - s.Start + 1
		for _, nd := range s.Nodes {
			if _, p, _ := net.SplitHostPort(nd.Addr); old[nd.Addr] || oldPorts[p] {
				t.Errorf("CLUSTER SLOTS through the discovery endpoint after the drains names replaced node %s: %v", nd.Addr, slots)
			}
		}
	}
	if covered != 16384 {
		t.Errorf("CLUSTER SLOTS through the discovery endpoint after the drains covers %d slots, want 16384: %v", covered, slots)
	}

	k := prefix + "-0"
	start, failed := time.Now(), 0
	for deadline := start.Add(30 * time.Second); ; time.Sleep(time.Second) {
		v, err := rc.Get(h.Context(), k).Result()
		if err == nil {
			if v != "0" {
				t.Fatalf("GET %s after the drains = %q, want 0", k, v)
			}
			break
		}
		var op *net.OpError
		port := ""
		if errors.As(err, &op) && op.Op == "dial" && op.Addr != nil {
			_, port, _ = net.SplitHostPort(op.Addr.String())
		}
		if !oldPorts[port] {
			t.Fatalf("GET %s after the drains: %v; want the value, or a refused dial to a replaced node's address (%v) until the client refreshes", k, err, old)
		}
		failed++
		if time.Now().After(deadline) {
			t.Fatalf("GET %s after the drains still dials a replaced node after %s (%d reads): %v; the client never refreshed through the discovery endpoint", k, time.Since(start).Round(time.Second), failed, err)
		}
	}
	t.Logf("after the drains, the host client read %s in %s, after %d failed reads (each of go-redis's own up to %d tries): it refreshed its slot map through the discovery endpoint",
		k, time.Since(start).Round(time.Millisecond), failed, rc.Options().MaxRedirects+1)
	clusterKeys(t, h, rc, prefix, n, false)
	after := clusterNodeIDs(h, rc)
	if len(after) != len(before) {
		t.Errorf("CLUSTER NODES through the host client after the drains = %v, want %d nodes", after, len(before))
	}
	for id := range after {
		if before[id] {
			t.Errorf("CLUSTER NODES through the host client after the drains names node %s from before the change: %v", id, after)
		}
	}
}
