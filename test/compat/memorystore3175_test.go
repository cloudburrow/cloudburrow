//go:build compat

package compat

import (
	"context"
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

// covers: google.cloud.memorystore.v1.Memorystore/CreateInstance, google.cloud.memorystore.v1.Memorystore/UpdateInstance, google.cloud.memorystore.v1.Memorystore/GetInstance
//
// TestMemorystoreValkeyClusterSwitchoverPrimaryDown3175 (#3175), the
// CLUSTER mode counterpart of TestMemorystoreValkeySwitchoverPrimaryDown3167,
// with cloud.google.com/go/memorystore/apiv1 and go-redis's ClusterClient:
// Google's About cross-region replication page says "You can perform a
// switchover to promote a secondary instance, even if the primary instance
// isn't available because of an outage. When the outage is resolved, the
// unavailable primary instance becomes a secondary instance", and
// "Primary and secondary instances have the same number of shards and slot
// assignments". A CLUSTER mode primary instance of two shards with a
// replica each, and its secondary; every node of the primary instance is
// stopped (its Deployments scaled to 0, this test's own only). The
// switchover completes without waiting for them: the promoted instance
// takes writes, its CLUSTER SLOTS and CLUSTER NODES show its own two
// shards, and it reports the former primary as its secondary. Once the
// former primary's nodes run again (new identities: a node's cluster
// configuration is not kept across a pod's start) it is formed again and
// rejoins as a secondary: it serves the keys written to the new primary
// while it was down and after, refuses writes, and its CLUSTER SLOTS
// assign the slots as the new primary's, CLUSTER NODES a formed cluster
// of its four nodes.
func TestMemorystoreValkeyClusterSwitchoverPrimaryDown3175(t *testing.T) {
	h := New(t)
	c, project := valkeyAdminClient(t, h)
	kubeconfig := strings.TrimSpace(os.Getenv(envKubeconfig))
	if kubeconfig == "" {
		t.Skipf("%s is required to stop the primary instance's nodes", envKubeconfig)
	}
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl is required to stop the primary instance's nodes")
	}
	ctx := memorystoreWait(t)
	sfx := time.Now().UnixNano() % 1e7
	p := valkeyClusterMode(t, ctx, c, project, fmt.Sprintf("ccdn-p-%d", sfx), 2, func(in *memorystorepb.Instance) {
		in.ReplicaCount = proto.Int32(1)
	})
	s := valkeyClusterMode(t, ctx, c, project, fmt.Sprintf("ccdn-s-%d", sfx), 2, func(in *memorystorepb.Instance) {
		in.CrossInstanceReplicationConfig = &memorystorepb.CrossInstanceReplicationConfig{
			InstanceRole:    memorystorepb.CrossInstanceReplicationConfig_SECONDARY,
			PrimaryInstance: &memorystorepb.CrossInstanceReplicationConfig_RemoteInstance{Instance: p.GetName()}}
	})
	pc, sc := crrClusterClient(t, p), crrClusterClient(t, s)
	for i := 0; i < 10; i++ {
		if err := pc.Set(ctx, fmt.Sprintf("before-%d", i), strconv.Itoa(i), 0).Err(); err != nil {
			t.Fatalf("SET on the primary instance: %v", err)
		}
	}
	for i := 0; i < 10; i++ {
		clusterEventually(t, ctx, sc, fmt.Sprintf("before-%d", i), strconv.Itoa(i))
	}

	kubectl := func(args ...string) (string, error) {
		out, err := exec.CommandContext(ctx, "kubectl", append([]string{"--kubeconfig", kubeconfig}, args...)...).CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	// The primary instance's nodes: a Deployment each, named as its
	// server, the shards' primaries and replicas.
	base := redisadmin.ValkeyServerBase(p.GetName())
	var nodes []string
	for i := 0; i < 4; i++ {
		nodes = append(nodes, base+"-"+strconv.Itoa(i))
	}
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
	stopped := time.Now()
	t.Logf("every node of %s stopped", p.GetName())

	// Switchover, while the primary instance is unavailable, sent again
	// while the automatic failover's attempts mark it busy.
	start := time.Now()
	inst := cirUpdateRetry(t, ctx, c, s.GetName(), &memorystorepb.CrossInstanceReplicationConfig{
		InstanceRole:       memorystorepb.CrossInstanceReplicationConfig_PRIMARY,
		SecondaryInstances: []*memorystorepb.CrossInstanceReplicationConfig_RemoteInstance{{Instance: p.GetName()}}})
	took := time.Since(start)
	t.Logf("switchover with the primary instance down took %v (%v after its nodes stopped)", took.Round(100*time.Millisecond), time.Since(stopped).Round(100*time.Millisecond))
	if took > 2*time.Minute {
		t.Errorf("the switchover took %v: it waited for the unavailable primary instance", took)
	}
	cfg := inst.GetCrossInstanceReplicationConfig()
	if cfg.GetInstanceRole() != memorystorepb.CrossInstanceReplicationConfig_PRIMARY || len(cfg.GetSecondaryInstances()) != 1 ||
		cfg.GetSecondaryInstances()[0].GetInstance() != p.GetName() {
		t.Errorf("the promoted instance's cross_instance_replication_config: %v", cfg)
	}
	if fc := mustGetValkey(t, ctx, c, p.GetName()).GetCrossInstanceReplicationConfig(); fc.GetInstanceRole() != memorystorepb.CrossInstanceReplicationConfig_SECONDARY ||
		fc.GetPrimaryInstance().GetInstance() != s.GetName() {
		t.Errorf("the former primary's cross_instance_replication_config: %v", fc)
	}
	// Writes go to the new primary.
	for i := 0; i < 10; i++ {
		if err := sc.Set(ctx, fmt.Sprintf("switched-%d", i), strconv.Itoa(i), 0).Err(); err != nil {
			t.Fatalf("SET on the new primary instance: %v", err)
		}
	}
	if v, err := sc.Get(ctx, "before-3").Result(); err != nil || v != "3" {
		t.Errorf("GET before-3 on the new primary = %q, %v; want 3", v, err)
	}
	sInst := mustGetValkey(t, ctx, c, s.GetName())
	newRanges := clusterTopology(t, ctx, "the new primary", sInst, 2, 1+int(sInst.GetReplicaCount()))

	// The former primary comes back, and becomes a secondary.
	scale(1)
	for _, d := range nodes {
		if out, err := kubectl("-n", ns, "rollout", "status", "deployment/"+d, "--timeout=180s"); err != nil {
			t.Fatalf("kubectl rollout status %s: %v: %s", d, err, out)
		}
	}
	back := time.Now()
	if err := sc.Set(ctx, "later", "3", 0).Err(); err != nil {
		t.Fatalf("SET on the new primary instance after the former came back: %v", err)
	}
	pInst := mustGetValkey(t, ctx, c, p.GetName())
	want := map[string]string{"later": "3", "switched-9": "9", "before-1": "1"}
	for k, v := range want {
		clusterFormerEventually(t, ctx, pInst, k, v)
	}
	t.Logf("the former primary serves the new primary's keys %v after its nodes ran again", time.Since(back).Round(100*time.Millisecond))
	pc2 := crrClusterClient(t, pInst)
	for i := 0; i < 10; i++ {
		clusterEventually(t, ctx, pc2, fmt.Sprintf("switched-%d", i), strconv.Itoa(i))
	}
	if err := pc2.Set(ctx, "x", "y", 0).Err(); err == nil {
		t.Error("SET on the former primary after it rejoined succeeded, want it refused")
	} else {
		t.Logf("SET on the rejoined former primary: %v", err)
	}
	formerRanges := clusterTopology(t, ctx, "the rejoined former primary", pInst, 2, 2)
	if fmt.Sprint(formerRanges) != fmt.Sprint(newRanges) {
		t.Errorf("the rejoined former primary's slots %v, the new primary's %v: want the same slot assignments", formerRanges, newRanges)
	}
	if fc := mustGetValkey(t, ctx, c, p.GetName()).GetCrossInstanceReplicationConfig(); fc.GetInstanceRole() != memorystorepb.CrossInstanceReplicationConfig_SECONDARY ||
		fc.GetPrimaryInstance().GetInstance() != s.GetName() {
		t.Errorf("the former primary's cross_instance_replication_config once back: %v", fc)
	}
	// Detached, so both are deleted.
	cirUpdate(t, ctx, c, s.GetName(), &memorystorepb.CrossInstanceReplicationConfig{
		InstanceRole: memorystorepb.CrossInstanceReplicationConfig_NONE})
}

// clusterFormerEventually reads k from a fresh ClusterClient of inst's
// discovery endpoint until it is want, over four minutes: a former
// primary whose nodes started again refuses every key (CLUSTERDOWN) until
// it is formed again and linked.
func clusterFormerEventually(t *testing.T, ctx context.Context, inst *memorystorepb.Instance, k, want string) {
	t.Helper()
	e := inst.GetDiscoveryEndpoints()[0]
	addr := net.JoinHostPort(e.GetAddress(), strconv.Itoa(int(e.GetPort())))
	var got string
	var err error
	for deadline := time.Now().Add(4 * time.Minute); time.Now().Before(deadline); time.Sleep(time.Second) {
		rc := redis.NewClusterClient(&redis.ClusterOptions{Addrs: []string{addr}, MaxRetries: -1,
			DialTimeout: 3 * time.Second, ReadTimeout: 3 * time.Second})
		got, err = rc.Get(ctx, k).Result()
		_ = rc.Close()
		if got == want {
			return
		}
	}
	t.Fatalf("GET %s on the former primary = %q, %v; want %q", k, got, err, want)
}

// clusterTopology checks inst's CLUSTER SLOTS and CLUSTER NODES, through
// its discovery endpoint, until they hold, over 90 seconds (a replica
// still syncing is left out of CLUSTER SLOTS): every slot assigned, in
// shards ranges of perShard nodes each, and a formed cluster of
// shards*perShard nodes, none failing or in a handshake. It returns the
// slot ranges, sorted.
func clusterTopology(t *testing.T, ctx context.Context, what string, inst *memorystorepb.Instance, shards, perShard int) []string {
	t.Helper()
	e := inst.GetDiscoveryEndpoints()[0]
	rc := redis.NewClient(&redis.Options{Addr: net.JoinHostPort(e.GetAddress(), strconv.Itoa(int(e.GetPort())))})
	defer rc.Close()
	var problems []string
	var ranges []string
	var lines, masters int
	for deadline := time.Now().Add(90 * time.Second); ; time.Sleep(time.Second) {
		ranges, lines, masters, problems = topologyOnce(ctx, rc, shards, perShard)
		if len(problems) == 0 || time.Now().After(deadline) {
			break
		}
	}
	for _, p := range problems {
		t.Errorf("%s: %s", what, p)
	}
	t.Logf("%s: CLUSTER SLOTS %v, CLUSTER NODES %d nodes (%d primaries)", what, ranges, lines, masters)
	return ranges
}

// topologyOnce reads CLUSTER SLOTS and CLUSTER NODES once, and what in
// them is not as clusterTopology wants.
func topologyOnce(ctx context.Context, rc *redis.Client, shards, perShard int) (ranges []string, lines, masters int, problems []string) {
	slots, err := rc.ClusterSlots(ctx).Result()
	if err != nil {
		return nil, 0, 0, []string{fmt.Sprintf("CLUSTER SLOTS: %v", err)}
	}
	covered := 0
	for _, s := range slots {
		ranges = append(ranges, fmt.Sprintf("%d-%d", s.Start, s.End))
		covered += s.End - s.Start + 1
		if len(s.Nodes) != perShard {
			problems = append(problems, fmt.Sprintf("CLUSTER SLOTS: slots %d-%d served by %d nodes, want %d: %v", s.Start, s.End, len(s.Nodes), perShard, s.Nodes))
		}
	}
	sort.Strings(ranges)
	if len(slots) != shards || covered != 16384 {
		problems = append(problems, fmt.Sprintf("CLUSTER SLOTS: %d ranges covering %d slots, want %d covering 16384: %v", len(slots), covered, shards, ranges))
	}
	out, err := rc.ClusterNodes(ctx).Result()
	if err != nil {
		return ranges, 0, 0, append(problems, fmt.Sprintf("CLUSTER NODES: %v", err))
	}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 8 {
			continue
		}
		lines++
		flags := "," + f[2] + ","
		if strings.Contains(flags, ",fail") || strings.Contains(flags, ",handshake,") || strings.Contains(flags, ",noaddr,") || f[7] != "connected" {
			problems = append(problems, "CLUSTER NODES: node not healthy: "+line)
		}
		if strings.Contains(flags, ",master,") {
			masters++
		}
	}
	if lines != shards*perShard || masters != shards {
		problems = append(problems, fmt.Sprintf("CLUSTER NODES: %d nodes, %d primaries; want %d, %d:\n%s", lines, masters, shards*perShard, shards, out))
	}
	return ranges, lines, masters, problems
}
