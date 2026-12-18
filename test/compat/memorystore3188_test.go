//go:build compat

package compat

import (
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

	"github.com/cloudburrow/cloudburrow/internal/service/redisadmin"
)

// covers: google.cloud.memorystore.v1.Memorystore/CreateInstance, google.cloud.memorystore.v1.Memorystore/GetInstance
//
// TestMemorystoreValkeyClusterShardFailsAlone3188 (#3188), with
// cloud.google.com/go/memorystore/apiv1 and go-redis: a CLUSTER mode
// instance of three shards with a replica each, without persistence. Both
// nodes of shard 0 (its primary and replica: their Deployments, this
// test's own only) are stopped. GCP: "each shard is designed to fail
// independently", and "shard failure limits the impact to the shard
// responsible for serving the slot" (ha-and-replicas, Valkey's and Redis
// Cluster's). So while shard 0 is down, a client created before it went
// down reads and writes every key of shards 1 and 2 without one error;
// a new client seeded with the other shards' primaries does too (not the
// discovery endpoint, which still carries a new connection to shard 0's
// down primary, #3193);
// the other shards' nodes say cluster_state:ok, and answer a key of shard
// 0 with MOVED to shard 0's own primary (the cluster's map, whose node
// does not answer), never CLUSTERDOWN; and the client's command for such a
// key fails, as one to a node that is down does. Shard 0's nodes started
// again rejoin (#3184): every key of shards 1 and 2 is still there, shard
// 0's are gone (no persistence), and every shard takes writes again.
//
// Three shards, not two: the two still serving are a majority of the
// primaries holding slots, so shard 0 keeps its slots and its keys answer
// MOVED. With one of two shards down, the other's nodes release shard 0's
// slots to stay out of Valkey's minority partition, and its keys answer
// CLUSTERDOWN Hash slot not served (#3194,
// TestMemorystoreValkeyClusterMinorityShards3194).
func TestMemorystoreValkeyClusterShardFailsAlone3188(t *testing.T) {
	h := New(t)
	c, project := valkeyAdminClient(t, h)
	kubeconfig := strings.TrimSpace(os.Getenv(envKubeconfig))
	if kubeconfig == "" {
		t.Skipf("%s is required to stop the instance's nodes", envKubeconfig)
	}
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl is required to stop the instance's nodes")
	}
	ctx := memorystoreWait(t)
	inst := valkeyClusterMode(t, ctx, c, project, fmt.Sprintf("sfa-%d", time.Now().UnixNano()%1e7), 3, func(in *memorystorepb.Instance) {
		in.ReplicaCount = proto.Int32(1)
	})
	addr := discovery3188(inst)
	before := clusterTopology(t, ctx, "before", inst, 3, 2)

	// Shard 0 holds slot 0; the other shards' primaries' client addresses
	// from CLUSTER SLOTS.
	rc := redis.NewClient(&redis.Options{Addr: addr})
	slots, err := rc.ClusterSlots(ctx).Result()
	_ = rc.Close()
	if err != nil {
		t.Fatalf("CLUSTER SLOTS: %v", err)
	}
	type shardRange struct {
		lo, hi int
		addr   string
	}
	var down shardRange
	var healthy []shardRange
	for _, s := range slots {
		sr := shardRange{s.Start, s.End, s.Nodes[0].Addr}
		if s.Start == 0 {
			down = sr
		} else {
			healthy = append(healthy, sr)
		}
	}
	if down.addr == "" || len(healthy) != 2 {
		t.Fatalf("CLUSTER SLOTS %v: no shard holding slot 0, or not two others", slots)
	}

	const keys = 90
	cc := redis.NewClusterClient(&redis.ClusterOptions{Addrs: []string{addr}, MaxRetries: 3})
	defer cc.Close()
	inDown := map[int]bool{}
	for i := 0; i < keys; i++ {
		k := fmt.Sprintf("k-%d", i)
		if err := cc.Set(ctx, k, strconv.Itoa(i), 0).Err(); err != nil {
			t.Fatalf("SET %s: %v", k, err)
		}
		slot, err := cc.ClusterKeySlot(ctx, k).Result()
		if err != nil {
			t.Fatalf("CLUSTER KEYSLOT %s: %v", k, err)
		}
		if int(slot) <= down.hi {
			inDown[i] = true
		}
	}
	if n := len(inDown); n == 0 || n == keys {
		t.Fatalf("%d of %d keys in shard 0: the test needs keys in every shard", n, keys)
	}
	downKey := -1
	for i := range inDown {
		downKey = i
		break
	}

	kubectl := func(args ...string) (string, error) {
		out, err := exec.CommandContext(ctx, "kubectl", append([]string{"--kubeconfig", kubeconfig}, args...)...).CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	// Shard 0's nodes: the first two servers, a Deployment each, named as
	// its server.
	base := redisadmin.ValkeyServerBase(inst.GetName())
	nodes := []string{base + "-0", base + "-1"}
	ns, err := kubectl("get", "deployments", "-A", "--field-selector", "metadata.name="+nodes[0], "-o", "jsonpath={.items[0].metadata.namespace}")
	if err != nil || ns == "" {
		t.Fatalf("the namespace of deployment %s: %q, %v", nodes[0], ns, err)
	}
	scale := func(n int) {
		t.Helper()
		for _, d := range nodes {
			if out, err := kubectl("-n", ns, "scale", "deployment/"+d, fmt.Sprintf("--replicas=%d", n)); err != nil {
				t.Fatalf("kubectl scale %s to %d: %v: %s", d, n, err, out)
			}
		}
	}
	t.Cleanup(func() {
		// Started again whatever happened, so the instance is deleted.
		for _, d := range nodes {
			_ = exec.Command("kubectl", "--kubeconfig", kubeconfig, "-n", ns, "scale", "deployment/"+d, "--replicas=1").Run()
		}
	})

	// The healthy shards' keys, written and read throughout: the client
	// made before shard 0 went down.
	round := 0
	// latest is each healthy key's value as last written.
	latest := map[int]string{}
	for i := 0; i < keys; i++ {
		latest[i] = strconv.Itoa(i)
	}
	healthyOps := func(client *redis.ClusterClient, what string) []string {
		round++
		var problems []string
		for i := 0; i < keys; i++ {
			if inDown[i] {
				continue
			}
			k := fmt.Sprintf("k-%d", i)
			want := fmt.Sprintf("%d-%d", i, round)
			if err := client.Set(ctx, k, want, 0).Err(); err != nil {
				problems = append(problems, fmt.Sprintf("%s: SET %s: %v", what, k, err))
				continue
			}
			latest[i] = want
			if v, err := client.Get(ctx, k).Result(); err != nil || v != want {
				problems = append(problems, fmt.Sprintf("%s: GET %s = %q, %v; want %q", what, k, v, err, want))
			}
		}
		return problems
	}
	scale(0)
	for _, d := range nodes {
		if out, err := kubectl("-n", ns, "wait", "--for=delete", "pod", "-l", "app="+d, "--timeout=120s"); err != nil {
			t.Fatalf("kubectl wait for %s's pod to go: %v: %s", d, err, out)
		}
	}
	downAt := time.Now()
	t.Log("both nodes of shard 0 stopped")
	if p := healthyOps(cc, "the client made before"); len(p) > 0 {
		t.Errorf("shards 1 and 2 refused keys with shard 0 just down:\n%s", strings.Join(p, "\n"))
	}

	// Past cluster-node-timeout (5 s), the other shards' nodes have found
	// shard 0's failed: they still serve their own slots.
	time.Sleep(12 * time.Second)
	for _, sr := range healthy {
		node := redis.NewClient(&redis.Options{Addr: sr.addr, MaxRetries: -1, DialTimeout: 3 * time.Second, ReadTimeout: 3 * time.Second})
		info, err := node.ClusterInfo(ctx).Result()
		if err != nil || !strings.Contains(info, "cluster_state:ok") {
			t.Errorf("CLUSTER INFO of shard %d-%d's primary %s with shard 0 down: %v\n%s", sr.lo, sr.hi, sr.addr, err, info)
		}
		// A key of shard 0: MOVED to shard 0's primary, not CLUSTERDOWN.
		_, err = node.Get(ctx, fmt.Sprintf("k-%d", downKey)).Result()
		// Valkey writes an IPv6 address unbracketed (MOVED 4872 ::1:30994).
		if err == nil || !strings.HasPrefix(err.Error(), "MOVED ") || !strings.HasSuffix(err.Error(), " "+unbracketed(down.addr)) {
			t.Errorf("shard %d-%d's primary answers GET of a shard 0 key with %v; want MOVED to %s", sr.lo, sr.hi, err, down.addr)
		}
		_ = node.Close()
	}
	if p := healthyOps(cc, "the client made before"); len(p) > 0 {
		t.Errorf("shards 1 and 2 refused keys with shard 0 down:\n%s", strings.Join(p, "\n"))
	}
	// A new client, seeded with the healthy shards' primaries: the
	// discovery endpoint still carries a new connection to shard 0's
	// primary, whose tunnel accepts it and closes it (#3193).
	fresh := redis.NewClusterClient(&redis.ClusterOptions{Addrs: []string{healthy[0].addr, healthy[1].addr}, MaxRetries: 3,
		DialTimeout: 3 * time.Second, ReadTimeout: 3 * time.Second})
	if p := healthyOps(fresh, "a new client"); len(p) > 0 {
		t.Errorf("shards 1 and 2 refused a new client's keys with shard 0 down:\n%s", strings.Join(p, "\n"))
	}
	// A key of shard 0 fails, as one whose node is down does; never
	// CLUSTERDOWN.
	for i := range inDown {
		err := fresh.Set(ctx, fmt.Sprintf("k-%d", i), "x", 0).Err()
		if err == nil || strings.Contains(err.Error(), "CLUSTERDOWN") {
			t.Errorf("SET k-%d of shard 0 with its nodes down: %v; want its node's connection error", i, err)
		}
		if i == downKey {
			t.Logf("SET of a shard 0 key with its nodes down: %v", err)
		}
	}
	_ = fresh.Close()
	t.Logf("shards 1 and 2 served throughout %v of shard 0 down", time.Since(downAt).Round(100*time.Millisecond))

	scale(1)
	for _, d := range nodes {
		if out, err := kubectl("-n", ns, "rollout", "status", "deployment/"+d, "--timeout=180s"); err != nil {
			t.Fatalf("kubectl rollout status %s: %v: %s", d, err, out)
		}
	}
	back := time.Now()
	t.Log("both nodes of shard 0 run again")
	// Shard 0 serves again: a write of one of its keys through a fresh
	// client takes.
	var serr error
	for deadline := back.Add(3 * time.Minute); ; time.Sleep(time.Second) {
		rc := redis.NewClusterClient(&redis.ClusterOptions{Addrs: []string{addr}, MaxRetries: -1,
			DialTimeout: 3 * time.Second, ReadTimeout: 3 * time.Second})
		serr = rc.Set(ctx, fmt.Sprintf("after-%d", downKey), "1", 0).Err()
		if serr == nil {
			serr = rc.Set(ctx, fmt.Sprintf("k-%d", downKey), "back", 0).Err()
		}
		_ = rc.Close()
		if serr == nil || time.Now().After(deadline) {
			break
		}
	}
	if serr != nil {
		t.Fatalf("shard 0 does not serve 3 minutes after its nodes ran again: %v", serr)
	}
	t.Logf("shard 0 serves again %v after its nodes ran again", time.Since(back).Round(100*time.Millisecond))
	if got := clusterTopology(t, ctx, "after", mustGetValkey(t, ctx, c, inst.GetName()), 3, 2); fmt.Sprint(got) != fmt.Sprint(before) {
		t.Errorf("slot ranges %v after shard 0 restarted, %v before", got, before)
	}
	after := redis.NewClusterClient(&redis.ClusterOptions{Addrs: []string{addr}, MaxRetries: 3})
	defer after.Close()
	kept, gone := 0, 0
	for i := 0; i < keys; i++ {
		k := fmt.Sprintf("k-%d", i)
		v, err := after.Get(ctx, k).Result()
		switch {
		case inDown[i] && i == downKey:
			if err != nil || v != "back" {
				t.Errorf("GET %s = %q, %v; want back", k, v, err)
			}
		case inDown[i]:
			if errors.Is(err, redis.Nil) {
				gone++
			} else {
				t.Errorf("GET %s of shard 0 = %q, %v; want none (no persistence)", k, v, err)
			}
		case err != nil || v != latest[i]:
			t.Errorf("GET %s of shard 1 or 2 = %q, %v; want %s", k, v, err, latest[i])
		default:
			kept++
		}
	}
	t.Logf("after shard 0 restarted: shards 1 and 2 kept %d of %d keys, shard 0's %d gone", kept, keys-len(inDown), gone)
	if p := healthyOps(after, "after"); len(p) > 0 {
		t.Errorf("shards 1 and 2 after shard 0 rejoined:\n%s", strings.Join(p, "\n"))
	}
}

// unbracketed is addr as Valkey writes it in a MOVED reply: an IPv6 host
// without brackets.
func unbracketed(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	return host + ":" + port
}

// discovery3188 is inst's discovery endpoint's address.
func discovery3188(inst *memorystorepb.Instance) string {
	e := inst.GetDiscoveryEndpoints()[0]
	return net.JoinHostPort(e.GetAddress(), strconv.Itoa(int(e.GetPort())))
}
