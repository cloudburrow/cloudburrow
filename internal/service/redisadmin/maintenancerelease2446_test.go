package redisadmin

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	redispb "cloud.google.com/go/redis/apiv1/redispb"
	clusterpb "cloud.google.com/go/redis/cluster/apiv1/clusterpb"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// TestSecondReleasePerLine2446: every Redis line and the cluster nodes
// have the previous release and the newest, so a resource on the previous
// one lists the newest as available, and moves to it.
func TestSecondReleasePerLine2446(t *testing.T) {
	for _, line := range append(append([]string(nil), Versions...), clusterLine) {
		if rs := maintenanceReleases[line]; len(rs) != 2 || rs[0] != PreviousRelease || rs[1] != CurrentRelease {
			t.Errorf("%s's releases = %v", line, rs)
		}
		if av := availableReleases(line, PreviousRelease); len(av) != 1 || av[0] != CurrentRelease {
			t.Errorf("%s: available from the previous release = %v", line, av)
		}
		if got, err := moveRelease(line, PreviousRelease, CurrentRelease); err != nil || got != CurrentRelease {
			t.Errorf("%s: move to the newer release = %q, %v", line, got, err)
		}
		if _, err := moveRelease(line, CurrentRelease, PreviousRelease); err == nil {
			t.Errorf("%s: a move to an older release was accepted", line)
		}
		if _, err := createRelease(line, PreviousRelease); err == nil {
			t.Errorf("%s: a create on the previous release was accepted", line)
		}
	}
	// A Redis cluster's nodes run its release, and since #2458 a Valkey
	// instance's run theirs too, of their engine version's line: the
	// newest when they kept none.
	r := &clusterRecord{Release: PreviousRelease}
	if got := r.nodeRelease(); got != PreviousRelease {
		t.Errorf("Redis cluster node release = %q", got)
	}
	v := &clusterRecord{Release: PreviousRelease, Valkey: &valkeyFields{EngineVersion: "VALKEY_7_2"}}
	if got, line := v.nodeRelease(), v.releaseLine(); got != PreviousRelease || line != "VALKEY_7_2" {
		t.Errorf("Valkey node release = %q of line %q", got, line)
	}
	if got := (&clusterRecord{Valkey: &valkeyFields{EngineVersion: "VALKEY_9_1"}}).nodeRelease(); got != CurrentRelease {
		t.Errorf("a Valkey instance that kept no release runs %q", got)
	}
}

// TestInstanceMovesOntoTheNewerImage2446: the control endpoint puts an
// instance on the previous release, its server started again on that
// release with its data; a self-service update then moves it onto the
// newer one, data kept, and availableMaintenanceVersions empties.
func TestInstanceMovesOntoTheNewerImage2446(t *testing.T) {
	s, io, _, _ := newIO(t)
	ctx := context.Background()
	name := parent + "/instances/cache"
	prov := s.created.prov.(shellProv)
	server := ServerName(name)
	if got := prov.running[server].Release; got != CurrentRelease {
		t.Fatalf("a new instance runs release %q", got)
	}

	// CloudBurrow's control endpoint: an unknown release is refused.
	h := http.HandlerFunc(s.ServeMaintenanceControl)
	post := func(body string) (int, map[string]any) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, MaintenanceControlPath+name+":setMaintenanceVersion", strings.NewReader(body)))
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}
	if code, _ := post(`{"maintenanceVersion":"20200101_00_00"}`); code != http.StatusBadRequest {
		t.Errorf("an unknown release: HTTP %d", code)
	}
	code, out := post(`{"maintenanceVersion":"` + PreviousRelease + `"}`)
	if code != http.StatusOK {
		t.Fatalf("setMaintenanceVersion: HTTP %d %v", code, out)
	}
	op, err := s.operation(out["operation"].(string))
	if err != nil {
		t.Fatal(err)
	}
	if op = wait(t, s, op); op.GetError() != nil {
		t.Fatal(op.GetError())
	}
	if got := prov.running[server].Release; got != PreviousRelease {
		t.Fatalf("after setMaintenanceVersion the server runs release %q", got)
	}
	if io.data != "REDIS0011 one" {
		t.Fatalf("the data after the move to the previous release: %q", io.data)
	}
	inst, err := s.GetInstance(ctx, &redispb.GetInstanceRequest{Name: name})
	if err != nil {
		t.Fatal(err)
	}
	if inst.GetMaintenanceVersion() != PreviousRelease || len(inst.GetAvailableMaintenanceVersions()) != 1 || inst.GetAvailableMaintenanceVersions()[0] != CurrentRelease {
		t.Fatalf("on the previous release: maintenanceVersion %q, available %v", inst.GetMaintenanceVersion(), inst.GetAvailableMaintenanceVersions())
	}

	// Self-service maintenance to the newer release.
	io.data = "REDIS0011 kept"
	op, err = s.UpdateInstance(ctx, &redispb.UpdateInstanceRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"maintenance_version"}},
		Instance: &redispb.Instance{Name: name, MaintenanceVersion: CurrentRelease}})
	if err != nil {
		t.Fatal(err)
	}
	// The move may finish before GetInstance runs (the provisioner here is
	// a fake), so the operation's state is read after the instance's: an
	// instance that is not UPDATING is wrong only while its move is still
	// running.
	if inst, _ := s.GetInstance(ctx, &redispb.GetInstanceRequest{Name: name}); inst.GetState() != redispb.Instance_UPDATING {
		cur, err := s.operation(op.GetName())
		if err != nil {
			t.Fatal(err)
		}
		if !cur.GetDone() {
			t.Errorf("during the move the instance is %s", inst.GetState())
		}
	}
	if op = wait(t, s, op); op.GetError() != nil {
		t.Fatal(op.GetError())
	}
	if got := prov.running[server].Release; got != CurrentRelease {
		t.Errorf("after the update the server runs release %q", got)
	}
	if io.data != "REDIS0011 kept" || io.saves < 2 {
		t.Errorf("the data after the move: %q (%d snapshots)", io.data, io.saves)
	}
	inst, _ = s.GetInstance(ctx, &redispb.GetInstanceRequest{Name: name})
	if inst.GetState() != redispb.Instance_READY || inst.GetMaintenanceVersion() != CurrentRelease || len(inst.GetAvailableMaintenanceVersions()) != 0 {
		t.Errorf("after the move: %s, maintenanceVersion %q, available %v", inst.GetState(), inst.GetMaintenanceVersion(), inst.GetAvailableMaintenanceVersions())
	}
	// The newest is not newer than itself.
	if _, err := s.UpdateInstance(ctx, &redispb.UpdateInstanceRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"maintenance_version"}},
		Instance: &redispb.Instance{Name: name, MaintenanceVersion: CurrentRelease}}); err == nil {
		t.Error("a move to the running release was accepted")
	}
}

// TestNestedClusterDiscoveryFields2446: PscConnection.port, a backup
// collection's counts and times, an ACL policy's version and
// UpdateInfo.targetNodeType.
func TestNestedClusterDiscoveryFields2446(t *testing.T) {
	api := NewServer(Instance{Project: "p"}, nil)
	const name = "projects/p/locations/us-central1/clusters/c"
	const col = "projects/p/locations/us-central1/backupCollections/u1"
	const pol = "projects/p/locations/us-central1/aclPolicies/readers"
	created := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	c := &clusters{api: api, byName: map[string]*clusterRecord{}, busy: map[string]string{}, now: time.Now,
		collections: map[string]*collectionRecord{col: {Name: col, Owner: name, Created: created}},
		backups: map[string]*backupRecord{
			col + "/backups/b1": {Name: col + "/backups/b1", Created: created.Add(time.Hour), Files: []backupFile{{Size: 100}, {Size: 20}}},
			col + "/backups/b2": {Name: col + "/backups/b2", Created: created.Add(2 * time.Hour), Files: []backupFile{{Size: 5}}},
		}}
	api.clusters = c
	c.byName[name] = &clusterRecord{Name: name, ShardCount: 1, state: clusterpb.Cluster_UPDATING, pendingNodeType: "REDIS_HIGHMEM_XLARGE"}
	c.acl().byName[pol] = &aclPolicyRecord{Name: pol, Revisions: []aclRevision{{Number: 1}, {Number: 2}}}

	cluster := map[string]any{"name": name, "shardCount": 1.0,
		"discoveryEndpoints": []any{map[string]any{"address": "127.0.0.1", "port": 31000.0}},
		"pscConnections":     []any{map[string]any{"pscConnectionId": "x", "connectionType": "CONNECTION_TYPE_DISCOVERY"}},
		"clusterEndpoints": []any{map[string]any{"connections": []any{
			map[string]any{"pscConnection": map[string]any{"pscConnectionId": "y", "connectionType": "CONNECTION_TYPE_DISCOVERY"}},
			// The internal service attachment's: no connection type, no port (#2458).
			map[string]any{"pscConnection": map[string]any{"pscConnectionId": "z"}}}}},
		"stateInfo": map[string]any{"updateInfo": map[string]any{"targetShardCount": 2.0}}}
	if !api.injectDiscovery(context.Background(), cluster, "v1") {
		t.Fatal("nothing injected into the cluster")
	}
	if p := cluster["pscConnections"].([]any)[0].(map[string]any)["port"]; p != 31000.0 {
		t.Errorf("pscConnections[0].port = %v", p)
	}
	ep := cluster["clusterEndpoints"].([]any)[0].(map[string]any)["connections"].([]any)[0].(map[string]any)["pscConnection"].(map[string]any)
	if ep["port"] != 31000.0 {
		t.Errorf("clusterEndpoints pscConnection port = %v", ep["port"])
	}
	internal := cluster["clusterEndpoints"].([]any)[0].(map[string]any)["connections"].([]any)[1].(map[string]any)["pscConnection"].(map[string]any)
	if p, has := internal["port"]; has {
		t.Errorf("the internal connection's port = %v, want none: Google sets it only for Primary/Reader or Discovery endpoint connections", p)
	}
	if got := cluster["stateInfo"].(map[string]any)["updateInfo"].(map[string]any)["targetNodeType"]; got != "REDIS_HIGHMEM_XLARGE" {
		t.Errorf("targetNodeType = %v", got)
	}

	// A read-modify-write (gcloud redis clusters update, #2458) sends the
	// cluster read back: the nested output fields are taken out before
	// the body reaches the proto, whose PscConnection has no port.
	body, err := json.Marshal(cluster)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPatch, "/v1/"+name, bytes.NewReader(body))
	_, stripped, err := takeExtras(req, "v1", "clusters")
	if err != nil {
		t.Fatal(err)
	}
	var back clusterpb.Cluster
	if err := protojson.Unmarshal(stripped, &back); err != nil {
		t.Errorf("the cluster read back is not a valid Cluster once its outputs are taken out: %v\n%s", err, stripped)
	}
	if strings.Count(string(stripped), `"port"`) != 1 || strings.Contains(string(stripped), "targetNodeType") {
		t.Errorf("nested outputs left in the body: %s", stripped)
	}

	collection := map[string]any{"name": col}
	if !api.injectDiscovery(context.Background(), collection, "v1") {
		t.Fatal("nothing injected into the backup collection")
	}
	if collection["totalBackupCount"] != "2" || collection["totalBackupSizeBytes"] != "125" ||
		collection["createTime"] != created.Format(time.RFC3339Nano) || collection["lastBackupTime"] != created.Add(2*time.Hour).Format(time.RFC3339Nano) {
		t.Errorf("backup collection = %v", collection)
	}

	policy := map[string]any{"name": pol, "rules": []any{}}
	if !api.injectDiscovery(context.Background(), policy, "v1") || policy["version"] != "2" {
		t.Errorf("acl policy = %v", policy)
	}
}
