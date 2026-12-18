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
// TestMemorystoreValkeyClusterAllNodesRestart3180 (#3180), with
// cloud.google.com/go/memorystore/apiv1 and go-redis's ClusterClient: two
// CLUSTER mode instances of two shards with a replica each, one with AOF
// persistence (appendfsync ALWAYS) and one without; every node of both is
// stopped (their Deployments scaled to 0, this test's own only) and
// started again, with new identities (a node's cluster configuration is
// not kept across a pod's start). Each instance serves again within three
// minutes of its pods running, its CLUSTER SLOTS the slot ranges it had
// and CLUSTER NODES a formed cluster of its four nodes, two primaries. GCP
// keeps the data a node's persistence keeps: "if both the primary and the
// replica fail simultaneously, then the nodes recover from the most recent
// snapshot" (about-rdb-persistence), with AOF "the server replays AOF file
// commands sequentially to restore your data" (about-aof-persistence); so
// the AOF instance has every key it had (in persistent mode, where a node's
// files are on a volume of its own; in ephemeral mode they are not kept),
// and the instance without persistence none.
func TestMemorystoreValkeyClusterAllNodesRestart3180(t *testing.T) {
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
	aof := valkeyClusterMode(t, ctx, c, project, fmt.Sprintf("acr-a-%d", sfx), 2, func(in *memorystorepb.Instance) {
		in.ReplicaCount = proto.Int32(1)
		in.PersistenceConfig = &memorystorepb.PersistenceConfig{Mode: memorystorepb.PersistenceConfig_AOF,
			AofConfig: &memorystorepb.PersistenceConfig_AOFConfig{AppendFsync: memorystorepb.PersistenceConfig_AOFConfig_ALWAYS}}
	})
	none := valkeyClusterMode(t, ctx, c, project, fmt.Sprintf("acr-n-%d", sfx), 2, func(in *memorystorepb.Instance) {
		in.ReplicaCount = proto.Int32(1)
	})
	insts := []*memorystorepb.Instance{aof, none}
	const keys = 40
	ranges := map[string][]string{}
	for _, inst := range insts {
		rc := crrClusterClient(t, inst)
		for i := 0; i < keys; i++ {
			if err := rc.Set(ctx, fmt.Sprintf("k-%d", i), strconv.Itoa(i), 0).Err(); err != nil {
				t.Fatalf("SET on %s: %v", inst.GetName(), err)
			}
		}
		ranges[inst.GetName()] = clusterTopology(t, ctx, inst.GetName()+" before", inst, 2, 2)
	}

	kubectl := func(args ...string) (string, error) {
		out, err := exec.CommandContext(ctx, "kubectl", append([]string{"--kubeconfig", kubeconfig}, args...)...).CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	// Each instance's nodes: a Deployment each, named as its server.
	var nodes []string
	for _, inst := range insts {
		base := redisadmin.ValkeyServerBase(inst.GetName())
		for i := 0; i < 4; i++ {
			nodes = append(nodes, base+"-"+strconv.Itoa(i))
		}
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
	t.Log("every node of both instances stopped")
	scale(1)
	for _, d := range nodes {
		if out, err := kubectl("-n", ns, "rollout", "status", "deployment/"+d, "--timeout=180s"); err != nil {
			t.Fatalf("kubectl rollout status %s: %v: %s", d, err, out)
		}
	}
	back := time.Now()
	t.Log("every node of both instances runs again")

	for _, inst := range insts {
		inst := mustGetValkey(t, ctx, c, inst.GetName())
		kept := inst.GetName() == aof.GetName() && persistent
		e := inst.GetDiscoveryEndpoints()[0]
		addr := net.JoinHostPort(e.GetAddress(), strconv.Itoa(int(e.GetPort())))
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
			t.Fatalf("%s does not serve 3 minutes after its nodes ran again: %v", inst.GetName(), serr)
		}
		t.Logf("%s serves again %v after its nodes ran again", inst.GetName(), time.Since(back).Round(100*time.Millisecond))
		got := clusterTopology(t, ctx, inst.GetName()+" after", inst, 2, 2)
		if fmt.Sprint(got) != fmt.Sprint(ranges[inst.GetName()]) {
			t.Errorf("%s: slot ranges %v after every node restarted, %v before", inst.GetName(), got, ranges[inst.GetName()])
		}
		rc := redis.NewClusterClient(&redis.ClusterOptions{Addrs: []string{addr}, MaxRetries: 3})
		found := 0
		for i := 0; i < keys; i++ {
			v, err := rc.Get(ctx, fmt.Sprintf("k-%d", i)).Result()
			switch {
			case err == nil && v == strconv.Itoa(i):
				found++
			case err == nil, !errors.Is(err, redis.Nil):
				t.Errorf("%s: GET k-%d = %q, %v", inst.GetName(), i, v, err)
			}
		}
		if v, err := rc.Get(ctx, "after").Result(); err != nil || v != "1" {
			t.Errorf("%s: GET after = %q, %v", inst.GetName(), v, err)
		}
		_ = rc.Close()
		want := 0
		if kept {
			want = keys
		}
		t.Logf("%s: %d of %d keys after every node restarted (want %d)", inst.GetName(), found, keys, want)
		if found != want {
			t.Errorf("%s: %d of %d keys kept, want %d (persistence %v, persistent mode %v)", inst.GetName(), found, keys, want,
				inst.GetPersistenceConfig().GetMode(), persistent)
		}
	}
}
