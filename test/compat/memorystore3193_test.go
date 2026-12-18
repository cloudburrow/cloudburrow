//go:build compat

package compat

import (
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
// TestMemorystoreValkeyClusterDiscoveryShardDown3193 (#3193), with
// cloud.google.com/go/memorystore/apiv1 and go-redis: a CLUSTER mode
// instance of two shards without replicas. Shard 0's only node, the first
// shard's primary (the node the discovery endpoint went to first), is
// stopped (its Deployment, this test's own only). GCP: "Your instance's
// discovery endpoint remains unchanged throughout the lifecycle of the
// instance", it is "the primary network address that your application
// uses to connect", and "each shard is designed to fail independently".
// So while shard 0 is down, every new connection through the discovery
// endpoint answers (PING, CLUSTER SLOTS: shard 1's slots, on shard 1's
// node), and a new cluster client given only the discovery endpoint
// bootstraps and reads and writes every key of shard 1. Once shard 0's
// node runs again and rejoins, such a client reaches both shards again.
func TestMemorystoreValkeyClusterDiscoveryShardDown3193(t *testing.T) {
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
	inst := valkeyClusterMode(t, ctx, c, project, fmt.Sprintf("dsd-%d", time.Now().UnixNano()%1e7), 2, func(in *memorystorepb.Instance) {
		in.ReplicaCount = proto.Int32(0)
	})
	addr := discovery3188(inst)
	before := clusterTopology(t, ctx, "before", inst, 2, 1)

	rc := redis.NewClient(&redis.Options{Addr: addr})
	slots, err := rc.ClusterSlots(ctx).Result()
	_ = rc.Close()
	if err != nil {
		t.Fatalf("CLUSTER SLOTS: %v", err)
	}
	downHi, healthyAddr := -1, ""
	for _, s := range slots {
		if s.Start == 0 {
			downHi = s.End
		} else {
			healthyAddr = s.Nodes[0].Addr
		}
	}
	if downHi < 0 || healthyAddr == "" {
		t.Fatalf("CLUSTER SLOTS %v: want shard 0 holding slot 0 and shard 1", slots)
	}

	const keys = 40
	cc := redis.NewClusterClient(&redis.ClusterOptions{Addrs: []string{addr}, MaxRetries: 3})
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
	_ = cc.Close()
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
	// Shard 0's only node: the first server, its Deployment named as it.
	dep := redisadmin.ValkeyServerBase(inst.GetName()) + "-0"
	ns, err := kubectl("get", "deployments", "-A", "--field-selector", "metadata.name="+dep, "-o", "jsonpath={.items[0].metadata.namespace}")
	if err != nil || ns == "" {
		t.Fatalf("the namespace of deployment %s: %q, %v", dep, ns, err)
	}
	t.Cleanup(func() {
		_ = exec.Command("kubectl", "--kubeconfig", kubeconfig, "-n", ns, "scale", "deployment/"+dep, "--replicas=1").Run()
	})
	if out, err := kubectl("-n", ns, "scale", "deployment/"+dep, "--replicas=0"); err != nil {
		t.Fatalf("kubectl scale %s to 0: %v: %s", dep, err, out)
	}
	if out, err := kubectl("-n", ns, "wait", "--for=delete", "pod", "-l", "app="+dep, "--timeout=120s"); err != nil {
		t.Fatalf("kubectl wait for %s's pod to go: %v: %s", dep, err, out)
	}
	downAt := time.Now()
	t.Log("shard 0's node stopped")

	// connOK is whether a new connection through the discovery endpoint
	// answers PING and CLUSTER SLOTS with shard 1's slots alone.
	connOK := func() error {
		rc := redis.NewClient(&redis.Options{Addr: addr, MaxRetries: -1, DialTimeout: 3 * time.Second, ReadTimeout: 3 * time.Second})
		defer rc.Close()
		if err := rc.Ping(ctx).Err(); err != nil {
			return fmt.Errorf("PING: %w", err)
		}
		s, err := rc.ClusterSlots(ctx).Result()
		if err != nil {
			return fmt.Errorf("CLUSTER SLOTS: %w", err)
		}
		if len(s) != 1 || s[0].Start != downHi+1 || s[0].End != 16383 {
			return fmt.Errorf("CLUSTER SLOTS %v; want shard 1's %d-16383", s, downHi+1)
		}
		return nil
	}
	// The health check finds the node down within a few seconds; shard 1
	// keeps serving alone (#3194).
	var lastErr error
	ready := false
	for deadline := downAt.Add(60 * time.Second); time.Now().Before(deadline); time.Sleep(500 * time.Millisecond) {
		if lastErr = connOK(); lastErr == nil {
			ready = true
			break
		}
	}
	if !ready {
		t.Fatalf("the discovery endpoint 60 s after shard 0's node stopped: %v", lastErr)
	}
	t.Logf("the discovery endpoint answers %v after shard 0's node stopped", time.Since(downAt).Round(100*time.Millisecond))
	for i := 0; i < 20; i++ {
		if err := connOK(); err != nil {
			t.Errorf("new connection %d through the discovery endpoint with shard 0 down: %v", i, err)
		}
	}
	// New cluster clients given only the discovery endpoint.
	for n := 0; n < 3; n++ {
		fresh := redis.NewClusterClient(&redis.ClusterOptions{Addrs: []string{addr}, MaxRetries: 3,
			DialTimeout: 3 * time.Second, ReadTimeout: 3 * time.Second})
		for i := 0; i < keys; i++ {
			if inDown[i] {
				continue
			}
			k := fmt.Sprintf("k-%d", i)
			want := fmt.Sprintf("%d-%d", i, n)
			if err := fresh.Set(ctx, k, want, 0).Err(); err != nil {
				t.Errorf("new client %d: SET %s with shard 0 down: %v", n, k, err)
				continue
			}
			if v, err := fresh.Get(ctx, k).Result(); err != nil || v != want {
				t.Errorf("new client %d: GET %s = %q, %v; want %q", n, k, v, err, want)
			}
		}
		_ = fresh.Close()
	}
	t.Logf("new clients bootstrapped from the discovery endpoint alone %v after shard 0's node stopped", time.Since(downAt).Round(100*time.Millisecond))

	if out, err := kubectl("-n", ns, "scale", "deployment/"+dep, "--replicas=1"); err != nil {
		t.Fatalf("kubectl scale %s to 1: %v: %s", dep, err, out)
	}
	if out, err := kubectl("-n", ns, "rollout", "status", "deployment/"+dep, "--timeout=180s"); err != nil {
		t.Fatalf("kubectl rollout status %s: %v: %s", dep, err, out)
	}
	back := time.Now()
	var serr error
	for deadline := back.Add(3 * time.Minute); ; time.Sleep(time.Second) {
		rc := redis.NewClusterClient(&redis.ClusterOptions{Addrs: []string{addr}, MaxRetries: -1,
			DialTimeout: 3 * time.Second, ReadTimeout: 3 * time.Second})
		serr = rc.Set(ctx, fmt.Sprintf("k-%d", downKey), "back", 0).Err()
		_ = rc.Close()
		if serr == nil || time.Now().After(deadline) {
			break
		}
	}
	if serr != nil {
		t.Fatalf("shard 0 does not serve through the discovery endpoint 3 minutes after its node ran again: %v", serr)
	}
	t.Logf("shard 0 serves through the discovery endpoint %v after its node ran again", time.Since(back).Round(100*time.Millisecond))
	if got := clusterTopology(t, ctx, "after", mustGetValkey(t, ctx, c, inst.GetName()), 2, 1); fmt.Sprint(got) != fmt.Sprint(before) {
		t.Errorf("slot ranges %v after shard 0 restarted, %v before", got, before)
	}
}
