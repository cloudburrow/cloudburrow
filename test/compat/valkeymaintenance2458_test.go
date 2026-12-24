//go:build compat

package compat

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	memorystorepb "cloud.google.com/go/memorystore/apiv1/memorystorepb"
	"github.com/redis/go-redis/v9"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// setValkeyRelease puts a Memorystore for Valkey instance on release
// through CloudBurrow's control endpoint (:setMaintenanceVersion with
// "api":"memorystore", #2458), not a Memorystore API, and waits until the
// instance is ACTIVE on it.
func setValkeyRelease(t *testing.T, h *Harness, get func() *memorystorepb.Instance, name, release string) {
	t.Helper()
	url := "http://" + h.Endpoint(EnvMemorystoreAdmin) + "/cloudburrow/v1/" + name + ":setMaintenanceVersion"
	res, err := instanceHTTP.Post(url, "application/json", bytes.NewBufferString(`{"maintenanceVersion":"`+release+`","api":"memorystore"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var out struct{ Name, Operation string }
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil || res.StatusCode != http.StatusOK || out.Operation == "" {
		t.Fatalf("setMaintenanceVersion %s: %d %+v %v", release, res.StatusCode, out, err)
	}
	for deadline := time.Now().Add(5 * time.Minute); ; time.Sleep(time.Second) {
		inst := get()
		if inst.GetState() == memorystorepb.Instance_ACTIVE && inst.GetEffectiveMaintenanceVersion() == release {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("instance %s is %s on %q, not ACTIVE on %s", name, inst.GetState(), inst.GetEffectiveMaintenanceVersion(), release)
		}
	}
}

// covers: google.cloud.memorystore.v1.Memorystore/UpdateInstance, google.cloud.memorystore.v1.Memorystore/GetInstance, google.cloud.memorystore.v1.Memorystore/CreateInstance
//
// TestValkeyMaintenanceVersions2458 (#2458), with
// cloud.google.com/go/memorystore/apiv1, gcloud and go-redis, as
// docs.cloud.google.com/memorystore/docs/valkey/self-service-maintenance
// gives self-service maintenance: a new instance runs its engine line's
// newest release (effectiveMaintenanceVersion 20261201_00_00, no
// availableMaintenanceVersions), and a create asking for the previous one
// is refused. A CLUSTER_DISABLED VALKEY_9_1 instance put on the previous
// release (CloudBurrow's control endpoint) runs Valkey 9.1.3 and lists
// 20261201_00_00; the Go client's UpdateInstance of maintenance_version
// moves it onto Valkey 9.1.4 (UPDATING until its nodes are replaced), the
// key written before kept, and an older version is refused. A CLUSTER
// mode VALKEY_7_2 instance of 2 shards on the previous release runs Valkey
// 7.2.13; `gcloud memorystore instances describe` lists the newer release,
// and `gcloud memorystore instances update --maintenance-version` (a
// read-modify-write) moves every node onto 7.2.14 with the keys of both
// shards.
func TestValkeyMaintenanceVersions2458(t *testing.T) {
	h := New(t)
	vc, project := valkeyAdminClient(t, h) // skips without the admin API
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	g := newGcloudSession(t, h)
	parent := "projects/" + project + "/locations/us-central1"
	sfx := time.Now().UnixNano() % 1e7
	getter := func(name string) func() *memorystorepb.Instance {
		return func() *memorystorepb.Instance {
			t.Helper()
			inst, err := vc.GetInstance(ctx, &memorystorepb.GetInstanceRequest{Name: name})
			if err != nil {
				t.Fatalf("GetInstance %s: %v", name, err)
			}
			return inst
		}
	}

	// A create takes the newest release only.
	_, err := vc.CreateInstance(ctx, &memorystorepb.CreateInstanceRequest{Parent: parent, InstanceId: fmt.Sprintf("vmold-%d", sfx),
		Instance: &memorystorepb.Instance{Mode: memorystorepb.Instance_CLUSTER_DISABLED, ReplicaCount: proto.Int32(0),
			NodeType: memorystorepb.Instance_SHARED_CORE_NANO, MaintenanceVersion: proto.String(previousRedisRelease),
			PscAutoConnections: []*memorystorepb.PscAutoConnection{{ProjectId: project, Network: "projects/" + project + "/global/networks/default"}}}})
	if err == nil || !strings.Contains(err.Error(), "InvalidArgument") {
		t.Errorf("CreateInstance with maintenance_version %s: %v, want InvalidArgument", previousRedisRelease, err)
	}

	// A CLUSTER_DISABLED instance of VALKEY_9_1, moved by the Go client.
	id := fmt.Sprintf("vmd-%d", sfx)
	inst := valkeyDisabled(t, ctx, vc, project, id, func(in *memorystorepb.Instance) { in.EngineVersion = "VALKEY_9_1" })
	name := inst.GetName()
	get := getter(name)
	if inst.GetEffectiveMaintenanceVersion() != currentRedisRelease || len(inst.GetAvailableMaintenanceVersions()) != 0 {
		t.Errorf("a new instance: effective %q available %v, want %s and none", inst.GetEffectiveMaintenanceVersion(), inst.GetAvailableMaintenanceVersions(), currentRedisRelease)
	}
	if v := valkeyServerVersion(t, ctx, valkeyPrimary(t, inst).Info); v != "9.1.4" {
		t.Errorf("a new VALKEY_9_1 instance runs Valkey %s, want 9.1.4", v)
	}
	setValkeyRelease(t, h, get, name, previousRedisRelease)
	inst = get()
	if av := inst.GetAvailableMaintenanceVersions(); len(av) != 1 || av[0] != currentRedisRelease {
		t.Errorf("on the previous release availableMaintenanceVersions = %v, want [%s]", av, currentRedisRelease)
	}
	rc := valkeyPrimary(t, inst)
	if v := valkeyServerVersion(t, ctx, rc.Info); v != "9.1.3" {
		t.Errorf("on the previous release the instance runs Valkey %s, want 9.1.3", v)
	}
	if err := rc.Set(ctx, "before-move", "kept", 0).Err(); err != nil {
		t.Fatal(err)
	}
	op, err := vc.UpdateInstance(ctx, &memorystorepb.UpdateInstanceRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"maintenance_version"}},
		Instance: &memorystorepb.Instance{Name: name, MaintenanceVersion: proto.String(currentRedisRelease)}})
	if err != nil {
		t.Fatalf("UpdateInstance maintenance_version: %v", err)
	}
	if st := get().GetState(); st != memorystorepb.Instance_UPDATING {
		t.Errorf("while its nodes are replaced the instance is %s, want UPDATING", st)
	}
	moved, err := op.Wait(ctx)
	if err != nil {
		t.Fatalf("the update's operation: %v", err)
	}
	if moved.GetState() != memorystorepb.Instance_ACTIVE || moved.GetEffectiveMaintenanceVersion() != currentRedisRelease || len(moved.GetAvailableMaintenanceVersions()) != 0 {
		t.Errorf("the operation's instance: %s, effective %q, available %v", moved.GetState(), moved.GetEffectiveMaintenanceVersion(), moved.GetAvailableMaintenanceVersions())
	}
	rc = valkeyPrimary(t, get())
	if v := valkeyServerVersion(t, ctx, rc.Info); v != "9.1.4" {
		t.Errorf("after the update the instance runs Valkey %s, want 9.1.4", v)
	}
	valkeyEventually(t, ctx, rc, "before-move", "kept")
	if _, err := vc.UpdateInstance(ctx, &memorystorepb.UpdateInstanceRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"maintenance_version"}},
		Instance: &memorystorepb.Instance{Name: name, MaintenanceVersion: proto.String(previousRedisRelease)}}); err == nil || !strings.Contains(err.Error(), "InvalidArgument") {
		t.Errorf("an update to an older version: %v, want InvalidArgument", err)
	}

	// A CLUSTER mode instance of VALKEY_7_2, moved by gcloud.
	cid := fmt.Sprintf("vmc-%d", sfx)
	cl := valkeyCluster(t, ctx, vc, project, cid, "VALKEY_7_2")
	cget := getter(cl.GetName())
	setValkeyRelease(t, h, cget, cl.GetName(), previousRedisRelease)
	cc := valkeyClusterClient(t, cget())
	keys := []string{"k-a", "k-b", "k-c", "k-d", "k-e", "k-f"}
	for _, k := range keys {
		if err := cc.Set(ctx, k, "v-"+k, 0).Err(); err != nil {
			t.Fatalf("SET %s: %v", k, err)
		}
	}
	every := func(cc *redis.ClusterClient, want string) {
		t.Helper()
		if err := cc.ForEachShard(ctx, func(c2 context.Context, n *redis.Client) error {
			if v := valkeyServerVersion(t, c2, n.Info); v != want {
				return fmt.Errorf("a node runs Valkey %s, want %s", v, want)
			}
			return nil
		}); err != nil {
			t.Error(err)
		}
	}
	every(cc, "7.2.13")
	p, loc := "--project="+project, "--location=us-central1"
	if got := strings.TrimSpace(g.must("memorystore", "instances", "describe", cid, p, loc, "--format=value(effectiveMaintenanceVersion,availableMaintenanceVersions)")); got != previousRedisRelease+"\t"+currentRedisRelease {
		t.Errorf("gcloud describe's effective and available maintenance versions = %q", got)
	}
	g.must("memorystore", "instances", "update", cid, p, loc, "--maintenance-version="+currentRedisRelease, "--quiet")
	// gcloud waits for the operation, done once every node runs the newer
	// release.
	after := cget()
	if after.GetState() != memorystorepb.Instance_ACTIVE || after.GetEffectiveMaintenanceVersion() != currentRedisRelease {
		t.Errorf("after gcloud's update: %s on %q", after.GetState(), after.GetEffectiveMaintenanceVersion())
	}
	cc2 := valkeyClusterClient(t, after)
	every(cc2, "7.2.14")
	for _, k := range keys {
		if got, err := cc2.Get(ctx, k).Result(); err != nil || got != "v-"+k {
			t.Errorf("after gcloud's update GET %s = %q, %v", k, got, err)
		}
	}
}
