//go:build compat

package compat

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	memorystore "cloud.google.com/go/memorystore/apiv1"
	memorystorepb "cloud.google.com/go/memorystore/apiv1/memorystorepb"
	memorystorebeta "cloud.google.com/go/memorystore/apiv1beta"
	memorystorebetapb "cloud.google.com/go/memorystore/apiv1beta/memorystorepb"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// valkeyPrimaryRunID is the primary's INFO server run_id: a new server has a new one.
func valkeyPrimaryRunID(t *testing.T, ctx context.Context, inst *memorystorepb.Instance) string {
	t.Helper()
	info, err := valkeyPrimary(t, inst).Info(ctx, "server").Result()
	if err != nil {
		t.Fatalf("INFO server: %v", err)
	}
	return serverVersion(info, "run_id")
}

// covers: google.cloud.memorystore.v1beta.Memorystore/CreateInstance, google.cloud.memorystore.v1beta.Memorystore/GetInstance, google.cloud.memorystore.v1beta.Memorystore/ListInstances, google.cloud.memorystore.v1beta.Memorystore/UpdateInstance, google.cloud.memorystore.v1beta.Memorystore/DeleteInstance, google.cloud.memorystore.v1.Memorystore/UpdateInstance
//
// TestValkeyMaintenanceV1Beta2467 (#2467), with Google's
// cloud.google.com/go/memorystore apiv1beta (gRPC and REST) and apiv1
// clients, gcloud and go-redis:
//
//   - memorystore.googleapis.com/v1beta: the v1beta gRPC client creates a
//     CLUSTER_DISABLED VALKEY_8_0 instance, waited on with the client's
//     Wait (a v1beta Instance), gets and lists it; put on the previous
//     release (8.1.9) it lists 20261201_00_00, and the v1beta client's
//     UpdateInstance of maintenance_version moves it onto Valkey 8.1.10
//     with its key, UPDATING meanwhile; the v1beta REST client reads the
//     same instance; the v1beta client deletes it;
//   - a VALKEY_9_0 instance on the previous release (9.0.5): `gcloud beta
//     memorystore instances describe` (v1beta) reads both versions, and
//     `gcloud beta memorystore instances update --maintenance-version` (a
//     read-modify-write over v1beta) moves it onto 9.0.6 with its key;
//   - `gcloud memorystore instances update --simulate-maintenance-event`
//     runs a maintenance event now: the primary is a new server (a new
//     run_id) on the same release, the key kept.
func TestValkeyMaintenanceV1Beta2467(t *testing.T) {
	h := New(t)
	vc, project := valkeyAdminClient(t, h) // skips without the admin API
	endpoint := h.Endpoint(EnvMemorystoreAdmin)
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	defer cancel()
	beta, err := memorystorebeta.NewClient(ctx, option.WithEndpoint(endpoint), option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	defer beta.Close()
	betaREST, err := memorystorebeta.NewRESTClient(ctx, option.WithEndpoint("http://"+stripScheme(endpoint)+"/memorystore"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	defer betaREST.Close()
	g := newGcloudSession(t, h)
	parent := "projects/" + project + "/locations/us-central1"
	sfx := time.Now().UnixNano() % 1e7
	getter := func(c *memorystore.Client, name string) func() *memorystorepb.Instance {
		return func() *memorystorepb.Instance {
			t.Helper()
			inst, err := c.GetInstance(ctx, &memorystorepb.GetInstanceRequest{Name: name})
			if err != nil {
				t.Fatalf("GetInstance %s: %v", name, err)
			}
			return inst
		}
	}

	// VALKEY_8_0 through v1beta.
	id := fmt.Sprintf("vb8-%d", sfx)
	name := parent + "/instances/" + id
	cop, err := beta.CreateInstance(ctx, &memorystorebetapb.CreateInstanceRequest{Parent: parent, InstanceId: id,
		Instance: &memorystorebetapb.Instance{Mode: memorystorebetapb.Instance_CLUSTER_DISABLED, ReplicaCount: proto.Int32(0),
			NodeType: memorystorebetapb.Instance_SHARED_CORE_NANO, EngineVersion: "VALKEY_8_0",
			PscAutoConnections: []*memorystorebetapb.PscAutoConnection{{ProjectId: project, Network: "projects/" + project + "/global/networks/default"}}}})
	if err != nil {
		t.Fatalf("v1beta CreateInstance: %v", err)
	}
	deleted := false
	t.Cleanup(func() {
		if deleted {
			return
		}
		if op, err := vc.DeleteInstance(context.Background(), &memorystorepb.DeleteInstanceRequest{Name: name}); err == nil {
			_ = waitLRODone(context.Background(), op)
		}
	})
	created, err := cop.Wait(ctx)
	if err != nil {
		t.Fatalf("v1beta CreateInstance's Wait: %v", err)
	}
	if created.GetState() != memorystorebetapb.Instance_ACTIVE || created.GetEffectiveMaintenanceVersion() != currentRedisRelease {
		t.Errorf("v1beta created instance: %s on %q", created.GetState(), created.GetEffectiveMaintenanceVersion())
	}
	if md, err := cop.Metadata(); err != nil || md.GetApiVersion() != "v1beta" {
		t.Errorf("v1beta create's metadata = %v, %v; want api_version v1beta", md, err)
	}
	found := false
	for it := beta.ListInstances(ctx, &memorystorebetapb.ListInstancesRequest{Parent: parent}); ; {
		inst, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatalf("v1beta ListInstances: %v", err)
		}
		found = found || inst.GetName() == name
	}
	if !found {
		t.Errorf("v1beta ListInstances does not list %s", name)
	}
	get := getter(vc, name)
	setValkeyRelease(t, h, get, name, previousRedisRelease)
	bget, err := beta.GetInstance(ctx, &memorystorebetapb.GetInstanceRequest{Name: name})
	if err != nil || bget.GetEffectiveMaintenanceVersion() != previousRedisRelease || strings.Join(bget.GetAvailableMaintenanceVersions(), ",") != currentRedisRelease {
		t.Fatalf("v1beta GetInstance on the previous release = %v, %v", bget, err)
	}
	rc := valkeyPrimary(t, get())
	if v := valkeyServerVersion(t, ctx, rc.Info); v != "8.1.9" {
		t.Errorf("VALKEY_8_0 on the previous release runs Valkey %s, want 8.1.9", v)
	}
	if err := rc.Set(ctx, "before-move", "kept-8", 0).Err(); err != nil {
		t.Fatal(err)
	}
	uop, err := beta.UpdateInstance(ctx, &memorystorebetapb.UpdateInstanceRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"maintenance_version"}},
		Instance: &memorystorebetapb.Instance{Name: name, MaintenanceVersion: proto.String(currentRedisRelease)}})
	if err != nil {
		t.Fatalf("v1beta UpdateInstance maintenance_version: %v", err)
	}
	if st := get().GetState(); st != memorystorepb.Instance_UPDATING {
		t.Errorf("while its nodes are replaced the instance is %s, want UPDATING", st)
	}
	moved, err := uop.Wait(ctx)
	if err != nil || moved.GetEffectiveMaintenanceVersion() != currentRedisRelease || len(moved.GetAvailableMaintenanceVersions()) != 0 {
		t.Fatalf("v1beta update's Wait = %v, %v", moved, err)
	}
	rc = valkeyPrimary(t, get())
	if v := valkeyServerVersion(t, ctx, rc.Info); v != "8.1.10" {
		t.Errorf("after the v1beta update VALKEY_8_0 runs Valkey %s, want 8.1.10", v)
	}
	valkeyEventually(t, ctx, rc, "before-move", "kept-8")
	if r, err := betaREST.GetInstance(ctx, &memorystorebetapb.GetInstanceRequest{Name: name}); err != nil ||
		r.GetEffectiveMaintenanceVersion() != currentRedisRelease || r.GetEngineVersion() != "VALKEY_8_0" {
		t.Errorf("v1beta REST GetInstance = %v, %v", r, err)
	}
	dop, err := beta.DeleteInstance(ctx, &memorystorebetapb.DeleteInstanceRequest{Name: name})
	if err != nil {
		t.Fatalf("v1beta DeleteInstance: %v", err)
	}
	if err := dop.Wait(ctx); err != nil {
		t.Fatalf("v1beta DeleteInstance's Wait: %v", err)
	}
	deleted = true

	// VALKEY_9_0 through gcloud beta, then a simulated maintenance event.
	id9 := fmt.Sprintf("vb9-%d", sfx)
	inst := valkeyDisabled(t, ctx, vc, project, id9, func(in *memorystorepb.Instance) { in.EngineVersion = "VALKEY_9_0" })
	get9 := getter(vc, inst.GetName())
	setValkeyRelease(t, h, get9, inst.GetName(), previousRedisRelease)
	rc = valkeyPrimary(t, get9())
	if v := valkeyServerVersion(t, ctx, rc.Info); v != "9.0.5" {
		t.Errorf("VALKEY_9_0 on the previous release runs Valkey %s, want 9.0.5", v)
	}
	if err := rc.Set(ctx, "before-move", "kept-9", 0).Err(); err != nil {
		t.Fatal(err)
	}
	p, loc := "--project="+project, "--location=us-central1"
	if got := strings.TrimSpace(g.must("beta", "memorystore", "instances", "describe", id9, p, loc,
		"--format=value(effectiveMaintenanceVersion,availableMaintenanceVersions)")); got != previousRedisRelease+"\t"+currentRedisRelease {
		t.Errorf("gcloud beta describe's effective and available maintenance versions = %q", got)
	}
	g.must("beta", "memorystore", "instances", "update", id9, p, loc, "--maintenance-version="+currentRedisRelease, "--quiet")
	after := get9()
	if after.GetState() != memorystorepb.Instance_ACTIVE || after.GetEffectiveMaintenanceVersion() != currentRedisRelease {
		t.Errorf("after gcloud beta's update: %s on %q", after.GetState(), after.GetEffectiveMaintenanceVersion())
	}
	rc = valkeyPrimary(t, after)
	if v := valkeyServerVersion(t, ctx, rc.Info); v != "9.0.6" {
		t.Errorf("after gcloud beta's update VALKEY_9_0 runs Valkey %s, want 9.0.6", v)
	}
	valkeyEventually(t, ctx, rc, "before-move", "kept-9")

	before := valkeyPrimaryRunID(t, ctx, after)
	g.must("memorystore", "instances", "update", id9, p, loc, "--simulate-maintenance-event", "--quiet")
	var now *memorystorepb.Instance
	replaced := false
	for deadline := time.Now().Add(5 * time.Minute); time.Now().Before(deadline); time.Sleep(time.Second) {
		if now = get9(); now.GetState() == memorystorepb.Instance_ACTIVE && valkeyPrimaryRunID(t, ctx, now) != before {
			replaced = true
			break
		}
	}
	if !replaced {
		t.Fatalf("after --simulate-maintenance-event the primary is the same server (run_id %s), %s", before, now.GetState())
	}
	if now.GetEffectiveMaintenanceVersion() != currentRedisRelease {
		t.Errorf("after the maintenance event the release is %q", now.GetEffectiveMaintenanceVersion())
	}
	rc = valkeyPrimary(t, now)
	if v := valkeyServerVersion(t, ctx, rc.Info); v != "9.0.6" {
		t.Errorf("after the maintenance event VALKEY_9_0 runs Valkey %s, want 9.0.6", v)
	}
	valkeyEventually(t, ctx, rc, "before-move", "kept-9")
}
