//go:build compat

package compat

import (
	"errors"
	"fmt"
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
// TestMemorystoreValkeyClusterMinorityShards3194 (#3194), with
// cloud.google.com/go/memorystore/apiv1 and go-redis: a CLUSTER mode
// instance of two shards with a replica each, without persistence. Both
// nodes of shard 0 (their Deployments, this test's own only) are stopped.
// Valkey alone would refuse every key on shard 1 too: its nodes reach one
// of the two primaries holding slots, a minority. GCP: "each shard is
// designed to fail independently", "shard failure limits the impact to the
// shard responsible for serving the slot", and of a zone outage without
// replicas, only "the portion of the keyspace that is provisioned in the
// affected zone" is unavailable (ha-and-replicas, Valkey's and Redis
// Cluster's). So while shard 0 is down, shard 1's primary and replica say
// cluster_state:ok, a client made before and a new one (seeded with the
// discovery endpoint alone, #3193) read and write every key of shard 1 for 20 seconds without
// one error, and a key of shard 0 answers "CLUSTERDOWN Hash slot not
// served". Shard 0's nodes started again rejoin (#3184) with their slots:
// the slot ranges are as before, every key of shard 1 is still there,
// shard 0's are gone (no persistence), and both shards take writes.
func TestMemorystoreValkeyClusterMinorityShards3194(t *testing.T) {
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
	inst := valkeyClusterMode(t, ctx, c, project, fmt.Sprintf("min-%d", time.Now().UnixNano()%1e7), 2, func(in *memorystorepb.Instance) {
		in.ReplicaCount = proto.Int32(1)
	})
	addr := discovery3188(inst)
	before := clusterTopology(t, ctx, "before", inst, 2, 2)

	rc := redis.NewClient(&redis.Options{Addr: addr})
	slots, err := rc.ClusterSlots(ctx).Result()
	_ = rc.Close()
	if err != nil {
		t.Fatalf("CLUSTER SLOTS: %v", err)
	}
	var downHi int
	var healthy redis.ClusterSlot
	for _, s := range slots {
		if s.Start == 0 {
			downHi = s.End
		} else {
			healthy = s
		}
	}
	if downHi == 0 || len(healthy.Nodes) != 2 {
		t.Fatalf("CLUSTER SLOTS %v: want shard 0 holding slot 0 and shard 1 with a primary and a replica", slots)
	}
	healthyPrimary, healthyReplica := healthy.Nodes[0].Addr, healthy.Nodes[1].Addr

	const keys = 60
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
		if int(slot) <= downHi {
			inDown[i] = true
		}
	}
	if n := len(inDown); n == 0 || n == keys {
		t.Fatalf("%d of %d keys in shard 0: the test needs keys in both shards", n, keys)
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
		for _, d := range nodes {
			_ = exec.Command("kubectl", "--kubeconfig", kubeconfig, "-n", ns, "scale", "deployment/"+d, "--replicas=1").Run()
		}
	})

	round := 0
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
	node := func(a string) *redis.Client {
		return redis.NewClient(&redis.Options{Addr: a, MaxRetries: -1, DialTimeout: 3 * time.Second, ReadTimeout: 3 * time.Second})
	}

	scale(0)
	for _, d := range nodes {
		if out, err := kubectl("-n", ns, "wait", "--for=delete", "pod", "-l", "app="+d, "--timeout=120s"); err != nil {
			t.Fatalf("kubectl wait for %s's pod to go: %v: %s", d, err, out)
		}
	}
	downAt := time.Now()
	t.Log("both nodes of shard 0 stopped")

	// Shard 1's nodes say ok once CloudBurrow's checks have found shard 0
	// failed (a few seconds), and stay so past cluster-node-timeout (5 s),
	// when Valkey would have found them a minority.
	var info string
	settled := false
	for deadline := downAt.Add(60 * time.Second); time.Now().Before(deadline); time.Sleep(500 * time.Millisecond) {
		p := node(healthyPrimary)
		info, err = p.ClusterInfo(ctx).Result()
		_ = p.Close()
		if err == nil && strings.Contains(info, "cluster_state:ok") && strings.Contains(info, fmt.Sprintf("cluster_slots_assigned:%d", 16383-downHi)) {
			settled = true
			break
		}
	}
	if !settled {
		t.Fatalf("shard 1's primary %s 60 s after shard 0 went down: %v\n%s", healthyPrimary, err, info)
	}
	t.Logf("shard 1 serves alone %v after shard 0 went down", time.Since(downAt).Round(100*time.Millisecond))
	fresh := redis.NewClusterClient(&redis.ClusterOptions{Addrs: []string{addr}, MaxRetries: 3,
		DialTimeout: 3 * time.Second, ReadTimeout: 3 * time.Second})
	defer fresh.Close()
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(2 * time.Second) {
		if p := healthyOps(cc, "the client made before"); len(p) > 0 {
			t.Errorf("shard 1 refused keys with shard 0 down (%v):\n%s", time.Since(downAt).Round(time.Second), strings.Join(p, "\n"))
		}
		if p := healthyOps(fresh, "a new client"); len(p) > 0 {
			t.Errorf("shard 1 refused a new client's keys with shard 0 down (%v):\n%s", time.Since(downAt).Round(time.Second), strings.Join(p, "\n"))
		}
		for _, a := range []string{healthyPrimary, healthyReplica} {
			n := node(a)
			info, err := n.ClusterInfo(ctx).Result()
			_ = n.Close()
			if err != nil || !strings.Contains(info, "cluster_state:ok") {
				t.Errorf("CLUSTER INFO of shard 1's node %s with shard 0 down: %v\n%s", a, err, info)
			}
		}
	}
	// A key of shard 0: no node serves its slot.
	p := node(healthyPrimary)
	_, err = p.Get(ctx, fmt.Sprintf("k-%d", downKey)).Result()
	_ = p.Close()
	if err == nil || !strings.HasPrefix(err.Error(), "CLUSTERDOWN Hash slot not served") {
		t.Errorf("shard 1's primary answers GET of a shard 0 key with %v; want CLUSTERDOWN Hash slot not served", err)
	}
	if err := fresh.Set(ctx, fmt.Sprintf("k-%d", downKey), "x", 0).Err(); err == nil {
		t.Errorf("SET k-%d of shard 0 with its nodes down took", downKey)
	} else {
		t.Logf("SET of a shard 0 key with its nodes down: %v", err)
	}
	t.Logf("shard 1 served throughout %v of shard 0 down", time.Since(downAt).Round(100*time.Millisecond))

	scale(1)
	for _, d := range nodes {
		if out, err := kubectl("-n", ns, "rollout", "status", "deployment/"+d, "--timeout=180s"); err != nil {
			t.Fatalf("kubectl rollout status %s: %v: %s", d, err, out)
		}
	}
	back := time.Now()
	t.Log("both nodes of shard 0 run again")
	var serr error
	for deadline := back.Add(3 * time.Minute); ; time.Sleep(time.Second) {
		rc := redis.NewClusterClient(&redis.ClusterOptions{Addrs: []string{healthyPrimary}, MaxRetries: -1,
			DialTimeout: 3 * time.Second, ReadTimeout: 3 * time.Second})
		serr = rc.Set(ctx, fmt.Sprintf("k-%d", downKey), "back", 0).Err()
		_ = rc.Close()
		if serr == nil || time.Now().After(deadline) {
			break
		}
	}
	if serr != nil {
		t.Fatalf("shard 0 does not serve 3 minutes after its nodes ran again: %v", serr)
	}
	t.Logf("shard 0 serves again %v after its nodes ran again", time.Since(back).Round(100*time.Millisecond))
	if got := clusterTopology(t, ctx, "after", mustGetValkey(t, ctx, c, inst.GetName()), 2, 2); fmt.Sprint(got) != fmt.Sprint(before) {
		t.Errorf("slot ranges %v after shard 0 restarted, %v before", got, before)
	}
	after := redis.NewClusterClient(&redis.ClusterOptions{Addrs: []string{healthyPrimary}, MaxRetries: 3})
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
			t.Errorf("GET %s of shard 1 = %q, %v; want %s", k, v, err, latest[i])
		default:
			kept++
		}
	}
	t.Logf("after shard 0 restarted: shard 1 kept %d of %d keys, shard 0's %d gone", kept, keys-len(inDown), gone)
	if p := healthyOps(after, "after"); len(p) > 0 {
		t.Errorf("shard 1 after shard 0 rejoined:\n%s", strings.Join(p, "\n"))
	}
}
