//go:build compat

package compat

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	memorystorepb "cloud.google.com/go/memorystore/apiv1/memorystorepb"
	"github.com/redis/go-redis/v9"
	"google.golang.org/protobuf/proto"

	"github.com/cloudburrow/cloudburrow/internal/service/redisadmin"
)

// clusterNodeLine is one node of a CLUSTER NODES reply.
type clusterNodeLine struct {
	id, master string
	primary    bool
	slots      string
}

// clusterNodeLines reads CLUSTER NODES through addr, by node ID.
func clusterNodeLines(ctx context.Context, addr string) (map[string]clusterNodeLine, error) {
	rc := redis.NewClient(&redis.Options{Addr: addr})
	defer rc.Close()
	out, err := rc.ClusterNodes(ctx).Result()
	if err != nil {
		return nil, err
	}
	nodes := map[string]clusterNodeLine{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 8 {
			continue
		}
		flags := "," + f[2] + ","
		nodes[f[0]] = clusterNodeLine{id: f[0], master: f[3], primary: strings.Contains(flags, ",master,"), slots: strings.Join(f[8:], " ")}
	}
	return nodes, nil
}

// covers: google.cloud.memorystore.v1.Memorystore/CreateInstance, google.cloud.memorystore.v1.Memorystore/GetInstance
//
// TestMemorystoreValkeyClusterOneShardRestart3184 (#3184), with
// cloud.google.com/go/memorystore/apiv1 and go-redis: two CLUSTER mode
// instances of two shards with a replica each, one with AOF persistence
// (appendfsync ALWAYS) and one without. Both nodes of shard 0 (the first
// shard's primary and replica: their Deployments, this test's own only)
// are stopped and started again, with new identities, while shard 1's keep
// running. GCP: "each shard is designed to fail independently"
// (ha-and-replicas), and "if both the primary and the replica fail
// simultaneously, then the nodes recover from the most recent snapshot"
// (about-rdb-persistence); with AOF "the server replays AOF file commands
// sequentially to restore your data" (about-aof-persistence). So each
// instance serves again within three minutes of the pods running, CLUSTER
// SLOTS the ranges it had and CLUSTER NODES four healthy nodes, two
// primaries; shard 1's nodes have the IDs, roles and slots they had and
// every key of theirs; shard 0's nodes have new IDs, and its keys are kept
// with AOF (in persistent mode, where a node's files are on a volume of
// its own) and gone without persistence.
func TestMemorystoreValkeyClusterOneShardRestart3184(t *testing.T) {
	h := New(t)
	c, project := valkeyAdminClient(t, h)
	kubeconfig := strings.TrimSpace(os.Getenv(envKubeconfig))
	if kubeconfig == "" {
		t.Skipf("%s is required to stop the instances' nodes", envKubeconfig)
	}
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl is required to stop the instances' nodes")
	}
	ctx := memorystoreWait(t)
	sfx := time.Now().UnixNano() % 1e7
	aof := valkeyClusterMode(t, ctx, c, project, fmt.Sprintf("osr-a-%d", sfx), 2, func(in *memorystorepb.Instance) {
		in.ReplicaCount = proto.Int32(1)
		in.PersistenceConfig = &memorystorepb.PersistenceConfig{Mode: memorystorepb.PersistenceConfig_AOF,
			AofConfig: &memorystorepb.PersistenceConfig_AOFConfig{AppendFsync: memorystorepb.PersistenceConfig_AOFConfig_ALWAYS}}
	})
	none := valkeyClusterMode(t, ctx, c, project, fmt.Sprintf("osr-n-%d", sfx), 2, func(in *memorystorepb.Instance) {
		in.ReplicaCount = proto.Int32(1)
	})
	insts := []*memorystorepb.Instance{aof, none}
	discovery := func(inst *memorystorepb.Instance) string {
		e := inst.GetDiscoveryEndpoints()[0]
		return net.JoinHostPort(e.GetAddress(), strconv.Itoa(int(e.GetPort())))
	}
	const keys = 60
	ranges := map[string][]string{}
	// shard1 are the IDs of shard 1's nodes (those that do not hold slot
	// 0) as CLUSTER NODES gave them before, inShard1 the keys they hold.
	shard1 := map[string]map[string]clusterNodeLine{}
	inShard1 := map[string]map[int]bool{}
	for _, inst := range insts {
		rc := crrClusterClient(t, inst)
		for i := 0; i < keys; i++ {
			if err := rc.Set(ctx, fmt.Sprintf("k-%d", i), strconv.Itoa(i), 0).Err(); err != nil {
				t.Fatalf("SET on %s: %v", inst.GetName(), err)
			}
		}
		ranges[inst.GetName()] = clusterTopology(t, ctx, inst.GetName()+" before", inst, 2, 2)
		nodes, err := clusterNodeLines(ctx, discovery(inst))
		if err != nil {
			t.Fatalf("CLUSTER NODES of %s: %v", inst.GetName(), err)
		}
		shard0 := ""
		for id, n := range nodes {
			if n.primary && strings.HasPrefix(n.slots, "0-") {
				shard0 = id
			}
		}
		shard1[inst.GetName()] = map[string]clusterNodeLine{}
		for id, n := range nodes {
			if id != shard0 && n.master != shard0 {
				shard1[inst.GetName()][id] = n
			}
		}
		if shard0 == "" || len(shard1[inst.GetName()]) != 2 {
			t.Fatalf("%s: shard 0's primary %q, shard 1's nodes %v", inst.GetName(), shard0, shard1[inst.GetName()])
		}
		var lo, hi int
		for _, n := range shard1[inst.GetName()] {
			if n.primary {
				if _, err := fmt.Sscanf(n.slots, "%d-%d", &lo, &hi); err != nil {
					t.Fatalf("%s: shard 1's slots %q: %v", inst.GetName(), n.slots, err)
				}
			}
		}
		inShard1[inst.GetName()] = map[int]bool{}
		for i := 0; i < keys; i++ {
			slot, err := rc.ClusterKeySlot(ctx, fmt.Sprintf("k-%d", i)).Result()
			if err != nil {
				t.Fatalf("CLUSTER KEYSLOT: %v", err)
			}
			if int(slot) >= lo && int(slot) <= hi {
				inShard1[inst.GetName()][i] = true
			}
		}
		if n := len(inShard1[inst.GetName()]); n == 0 || n == keys {
			t.Fatalf("%s: %d of %d keys in shard 1: the test needs keys in both shards", inst.GetName(), n, keys)
		}
	}

	kubectl := func(args ...string) (string, error) {
		out, err := exec.CommandContext(ctx, "kubectl", append([]string{"--kubeconfig", kubeconfig}, args...)...).CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	// Shard 0's nodes: the first two servers of each instance, a
	// Deployment each, named as its server.
	var nodes []string
	for _, inst := range insts {
		base := redisadmin.ValkeyServerBase(inst.GetName())
		nodes = append(nodes, base+"-0", base+"-1")
	}
	ns, err := kubectl("get", "deployments", "-A", "--field-selector", "metadata.name="+nodes[0], "-o", "jsonpath={.items[0].metadata.namespace}")
	if err != nil || ns == "" {
		t.Fatalf("the namespace of deployment %s: %q, %v", nodes[0], ns, err)
	}
	claim, err := kubectl("-n", ns, "get", "deployment", nodes[0], "-o", "jsonpath={.spec.template.spec.volumes[*].persistentVolumeClaim.claimName}")
	if err != nil {
		t.Fatalf("deployment %s's volumes: %v: %s", nodes[0], err, claim)
	}
	persistent := claim != ""
	t.Logf("persistent mode (a node's files on a volume of its own): %v", persistent)
	scale := func(n int) {
		t.Helper()
		for _, d := range nodes {
			if out, err := kubectl("-n", ns, "scale", "deployment/"+d, fmt.Sprintf("--replicas=%d", n)); err != nil {
				t.Fatalf("kubectl scale %s to %d: %v: %s", d, n, err, out)
			}
		}
	}
	t.Cleanup(func() {
		// Started again whatever happened, so the instances are deleted.
		for _, d := range nodes {
			_ = exec.Command("kubectl", "--kubeconfig", kubeconfig, "-n", ns, "scale", "deployment/"+d, "--replicas=1").Run()
		}
	})
	scale(0)
	for _, d := range nodes {
		if out, err := kubectl("-n", ns, "wait", "--for=delete", "pod", "-l", "app="+d, "--timeout=120s"); err != nil {
			t.Fatalf("kubectl wait for %s's pod to go: %v: %s", d, err, out)
		}
	}
	t.Log("both nodes of shard 0 of both instances stopped")
	scale(1)
	for _, d := range nodes {
		if out, err := kubectl("-n", ns, "rollout", "status", "deployment/"+d, "--timeout=180s"); err != nil {
			t.Fatalf("kubectl rollout status %s: %v: %s", d, err, out)
		}
	}
	back := time.Now()
	t.Log("both nodes of shard 0 of both instances run again")

	for _, inst := range insts {
		inst := mustGetValkey(t, ctx, c, inst.GetName())
		kept := inst.GetName() == aof.GetName() && persistent
		addr := discovery(inst)
		// Serves again: a write through a fresh client takes.
		var serr error
		for deadline := back.Add(3 * time.Minute); ; time.Sleep(time.Second) {
			rc := redis.NewClusterClient(&redis.ClusterOptions{Addrs: []string{addr}, MaxRetries: -1,
				DialTimeout: 3 * time.Second, ReadTimeout: 3 * time.Second})
			serr = rc.Set(ctx, "after", "1", 0).Err()
			_ = rc.Close()
			if serr == nil || time.Now().After(deadline) {
				break
			}
		}
		if serr != nil {
			t.Fatalf("%s does not serve 3 minutes after shard 0's nodes ran again: %v", inst.GetName(), serr)
		}
		t.Logf("%s serves again %v after shard 0's nodes ran again", inst.GetName(), time.Since(back).Round(100*time.Millisecond))
		got := clusterTopology(t, ctx, inst.GetName()+" after", inst, 2, 2)
		if fmt.Sprint(got) != fmt.Sprint(ranges[inst.GetName()]) {
			t.Errorf("%s: slot ranges %v after shard 0 restarted, %v before", inst.GetName(), got, ranges[inst.GetName()])
		}
		// Shard 1 undisturbed: its nodes' IDs, roles and slots as before;
		// shard 0's nodes new.
		after, err := clusterNodeLines(ctx, addr)
		if err != nil {
			t.Fatalf("CLUSTER NODES of %s: %v", inst.GetName(), err)
		}
		var fresh []string
		for id, n := range after {
			b, ok := shard1[inst.GetName()][id]
			if !ok {
				fresh = append(fresh, id)
				continue
			}
			if n.primary != b.primary || n.master != b.master || n.slots != b.slots {
				t.Errorf("%s: shard 1's node %s changed: primary %v master %s slots %q; before %v %s %q", inst.GetName(), id, n.primary, n.master, n.slots, b.primary, b.master, b.slots)
			}
		}
		for id := range shard1[inst.GetName()] {
			if _, ok := after[id]; !ok {
				t.Errorf("%s: shard 1's node %s is gone: %v", inst.GetName(), id, after)
			}
		}
		sort.Strings(fresh)
		if len(fresh) != 2 {
			t.Errorf("%s: %d nodes with new IDs after shard 0 restarted, want 2: %v", inst.GetName(), len(fresh), after)
		}
		rc := redis.NewClusterClient(&redis.ClusterOptions{Addrs: []string{addr}, MaxRetries: 3})
		found0, found1 := 0, 0
		for i := 0; i < keys; i++ {
			v, err := rc.Get(ctx, fmt.Sprintf("k-%d", i)).Result()
			switch {
			case err == nil && v == strconv.Itoa(i):
				if inShard1[inst.GetName()][i] {
					found1++
				} else {
					found0++
				}
			case err == nil, !errors.Is(err, redis.Nil):
				t.Errorf("%s: GET k-%d = %q, %v", inst.GetName(), i, v, err)
			}
		}
		if v, err := rc.Get(ctx, "after").Result(); err != nil || v != "1" {
			t.Errorf("%s: GET after = %q, %v", inst.GetName(), v, err)
		}
		_ = rc.Close()
		want1 := len(inShard1[inst.GetName()])
		want0 := 0
		if kept {
			want0 = keys - want1
		}
		t.Logf("%s: shard 0 %d keys (want %d), shard 1 %d keys (want %d) after shard 0 restarted", inst.GetName(), found0, want0, found1, want1)
		if found1 != want1 {
			t.Errorf("%s: shard 1 kept %d of its %d keys", inst.GetName(), found1, want1)
		}
		if found0 != want0 {
			t.Errorf("%s: shard 0 has %d keys, want %d (persistence %v, persistent mode %v)", inst.GetName(), found0, want0,
				inst.GetPersistenceConfig().GetMode(), persistent)
		}
	}
}
