//go:build compat

package compat

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	memorystore "cloud.google.com/go/memorystore/apiv1"
	memorystorepb "cloud.google.com/go/memorystore/apiv1/memorystorepb"
	"github.com/redis/go-redis/v9"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/cloudburrow/cloudburrow/internal/service/redisadmin"
)

// covers: google.cloud.memorystore.v1.Memorystore/CreateInstance, google.cloud.memorystore.v1.Memorystore/UpdateInstance, google.cloud.memorystore.v1.Memorystore/GetInstance
//
// TestMemorystoreValkeySwitchoverPrimaryDown3167 (#3167), with cloud.
// google.com/go/memorystore/apiv1 and go-redis over TLS: Google's About
// cross-region replication page says "You can perform a switchover to
// promote a secondary instance, even if the primary instance isn't
// available because of an outage. When the outage is resolved, the
// unavailable primary instance becomes a secondary instance." A primary
// instance with a replica and its secondary, both with in-transit
// encryption; every node of the primary instance is stopped (its
// Deployments scaled to 0, this test's own only). The switchover then
// completes without waiting for them: the promoted instance takes writes
// and reports the former primary as its secondary, which reports it as
// its primary. Once the former primary's nodes run again it rejoins as a
// secondary: its primary endpoint serves the keys written to the new
// primary while it was down and after, and refuses writes (READONLY).
func TestMemorystoreValkeySwitchoverPrimaryDown3167(t *testing.T) {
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
	tlsMode := func(in *memorystorepb.Instance) {
		in.TransitEncryptionMode = memorystorepb.Instance_SERVER_AUTHENTICATION
	}
	p := valkeyDisabled(t, ctx, c, project, fmt.Sprintf("cirdn-p-%d", sfx), func(in *memorystorepb.Instance) {
		in.ReplicaCount = proto.Int32(1)
		tlsMode(in)
	})
	s := valkeyDisabled(t, ctx, c, project, fmt.Sprintf("cirdn-s-%d", sfx), func(in *memorystorepb.Instance) {
		tlsMode(in)
		in.CrossInstanceReplicationConfig = &memorystorepb.CrossInstanceReplicationConfig{
			InstanceRole:    memorystorepb.CrossInstanceReplicationConfig_SECONDARY,
			PrimaryInstance: &memorystorepb.CrossInstanceReplicationConfig_RemoteInstance{Instance: p.GetName()}}
	})
	ptc, stc := trustCA(t, valkeyCA(t, ctx, c, p)), trustCA(t, valkeyCA(t, ctx, c, s))
	pc := valkeyTLSPrimary(t, p, ptc)
	sc := valkeyTLSPrimary(t, s, stc)
	if err := pc.Set(ctx, "before", "1", 0).Err(); err != nil {
		t.Fatalf("SET on the primary instance: %v", err)
	}
	valkeyEventually(t, ctx, sc, "before", "1")

	kubectl := func(args ...string) (string, error) {
		out, err := exec.CommandContext(ctx, "kubectl", append([]string{"--kubeconfig", kubeconfig}, args...)...).CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	// The primary instance's nodes: a Deployment each, named as its
	// server.
	base := redisadmin.ValkeyServerBase(p.GetName())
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

	// Switchover, while the primary instance is unavailable. An update is
	// refused FAILED_PRECONDITION while an instance has an operation in
	// progress (the automatic failover's attempts on the stopped primary
	// mark it for a moment): it is sent again, as a client would.
	start := time.Now()
	inst := cirUpdateRetry(t, ctx, c, s.GetName(), &memorystorepb.CrossInstanceReplicationConfig{
		InstanceRole:       memorystorepb.CrossInstanceReplicationConfig_PRIMARY,
		SecondaryInstances: []*memorystorepb.CrossInstanceReplicationConfig_RemoteInstance{{Instance: p.GetName()}}})
	took := time.Since(start)
	t.Logf("switchover with the primary instance down took %v (%v after its nodes stopped)", took.Round(100*time.Millisecond), time.Since(stopped).Round(100*time.Millisecond))
	// A switchover that waited for the stopped nodes would take at least
	// #3165's three minutes, and then fail.
	if took > 2*time.Minute {
		t.Errorf("the switchover took %v: it waited for the unavailable primary instance", took)
	}
	cfg := inst.GetCrossInstanceReplicationConfig()
	if cfg.GetInstanceRole() != memorystorepb.CrossInstanceReplicationConfig_PRIMARY || len(cfg.GetSecondaryInstances()) != 1 ||
		cfg.GetSecondaryInstances()[0].GetInstance() != p.GetName() {
		t.Errorf("the promoted instance's cross_instance_replication_config: %v", cfg)
	}
	former, err := c.GetInstance(ctx, &memorystorepb.GetInstanceRequest{Name: p.GetName()})
	if err != nil {
		t.Fatal(err)
	}
	if fc := former.GetCrossInstanceReplicationConfig(); fc.GetInstanceRole() != memorystorepb.CrossInstanceReplicationConfig_SECONDARY ||
		fc.GetPrimaryInstance().GetInstance() != s.GetName() {
		t.Errorf("the former primary's cross_instance_replication_config: %v", fc)
	}
	// Writes go to the new primary.
	sw := valkeyTLSPrimary(t, s, stc)
	if err := sw.Set(ctx, "switched", "2", 0).Err(); err != nil {
		t.Fatalf("SET on the new primary instance: %v", err)
	}
	if v, err := sw.Get(ctx, "before").Result(); err != nil || v != "1" {
		t.Errorf("GET before on the new primary = %q, %v; want 1", v, err)
	}

	// The former primary comes back, and becomes a secondary.
	scale(1)
	for _, d := range nodes {
		if out, err := kubectl("-n", ns, "rollout", "status", "deployment/"+d, "--timeout=180s"); err != nil {
			t.Fatalf("kubectl rollout status %s: %v: %s", d, err, out)
		}
	}
	back := time.Now()
	if err := sw.Set(ctx, "later", "3", 0).Err(); err != nil {
		t.Fatalf("SET on the new primary instance after the former came back: %v", err)
	}
	pc2 := valkeyTLSPrimary(t, p, ptc)
	for _, kv := range [][2]string{{"switched", "2"}, {"later", "3"}, {"before", "1"}} {
		valkeyFormerEventually(t, ctx, pc2, kv[0], kv[1])
	}
	t.Logf("the former primary serves the new primary's keys %v after its nodes ran again", time.Since(back).Round(100*time.Millisecond))
	if err := pc2.Set(ctx, "x", "y", 0).Err(); err == nil || !strings.Contains(err.Error(), "READONLY") {
		t.Errorf("SET on the former primary after it rejoined = %v, want READONLY", err)
	}
	if fc := mustGetValkey(t, ctx, c, p.GetName()).GetCrossInstanceReplicationConfig(); fc.GetInstanceRole() != memorystorepb.CrossInstanceReplicationConfig_SECONDARY ||
		fc.GetPrimaryInstance().GetInstance() != s.GetName() {
		t.Errorf("the former primary's cross_instance_replication_config once back: %v", fc)
	}
	// Detached, so both are deleted.
	cirUpdate(t, ctx, c, s.GetName(), &memorystorepb.CrossInstanceReplicationConfig{
		InstanceRole: memorystorepb.CrossInstanceReplicationConfig_NONE})
}

func mustGetValkey(t *testing.T, ctx context.Context, c *memorystore.Client, name string) *memorystorepb.Instance {
	t.Helper()
	inst, err := c.GetInstance(ctx, &memorystorepb.GetInstanceRequest{Name: name})
	if err != nil {
		t.Fatalf("GetInstance %s: %v", name, err)
	}
	return inst
}

// valkeyFormerEventually is valkeyEventually over three minutes, for a
// former primary whose nodes are starting again: its endpoint carries no
// connections until it has rejoined.
func valkeyFormerEventually(t *testing.T, ctx context.Context, rc *redis.Client, k, want string) {
	t.Helper()
	var got string
	var err error
	for deadline := time.Now().Add(3 * time.Minute); time.Now().Before(deadline); time.Sleep(500 * time.Millisecond) {
		if got, err = rc.Get(ctx, k).Result(); got == want {
			return
		}
	}
	t.Errorf("GET %s on the former primary = %q, %v; want %q", k, got, err, want)
}

// cirUpdateRetry is cirUpdate, sent again while it is refused
// FAILED_PRECONDITION for an operation in progress, for up to a minute.
func cirUpdateRetry(t *testing.T, ctx context.Context, c *memorystore.Client, name string, cfg *memorystorepb.CrossInstanceReplicationConfig) *memorystorepb.Instance {
	t.Helper()
	for end := time.Now().Add(time.Minute); ; time.Sleep(500 * time.Millisecond) {
		op, err := c.UpdateInstance(ctx, &memorystorepb.UpdateInstanceRequest{
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"cross_instance_replication_config"}},
			Instance:   &memorystorepb.Instance{Name: name, CrossInstanceReplicationConfig: cfg}})
		if status.Code(err) == codes.FailedPrecondition && strings.Contains(err.Error(), "operation in progress") && time.Now().Before(end) {
			t.Logf("UpdateInstance of %s: %v; sending it again", name, err)
			continue
		}
		if err != nil {
			t.Fatalf("UpdateInstance cross_instance_replication_config of %s: %v", name, err)
		}
		inst, err := waitLRO(ctx, op)
		if err != nil {
			t.Fatalf("UpdateInstance cross_instance_replication_config of %s operation: %v", name, err)
		}
		return inst
	}
}
