//go:build compat

package compat

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	filev1beta1 "google.golang.org/api/file/v1beta1"
)

// covers: google.cloud.filestore.v1beta1.CloudFilestoreManager/CreateSnapshot, google.cloud.filestore.v1beta1.CloudFilestoreManager/GetSnapshot, google.cloud.filestore.v1beta1.CloudFilestoreManager/ListSnapshots, google.cloud.filestore.v1beta1.CloudFilestoreManager/UpdateSnapshot, google.cloud.filestore.v1beta1.CloudFilestoreManager/DeleteSnapshot, google.cloud.filestore.v1beta1.CloudFilestoreManager/RevertInstance, google.cloud.filestore.v1beta1.CloudFilestoreManager/CreateBackup, google.cloud.filestore.v1beta1.CloudFilestoreManager/GetBackup, google.cloud.filestore.v1beta1.CloudFilestoreManager/ListBackups, google.cloud.filestore.v1beta1.CloudFilestoreManager/UpdateBackup, google.cloud.filestore.v1beta1.CloudFilestoreManager/DeleteBackup, google.cloud.filestore.v1beta1.CloudFilestoreManager/RestoreInstance, google.cloud.filestore.v1beta1.CloudFilestoreManager/PromoteReplica
//
// TestFilestoreV1Beta1SnapshotsBackupsAndReplicas (#2623): Google's
// v1beta1 REST client (google.golang.org/api/file/v1beta1) takes a
// snapshot of a zonal instance, reads, lists, relabels and reverts to it,
// and deletes it; backs up the instance into its region, reads, lists and
// relabels the backup; restores a Basic HDD instance in place from its own
// backup, while a zonal instance restored in place is refused (only Basic
// tiers restore in place, docs.cloud.google.com/filestore/docs/backups);
// refuses a snapshot of a Basic instance and of a multishare instance
// ("Snapshots are not yet supported for Filestore multishares",
// docs.cloud.google.com/filestore/docs/multishares); and promotes the
// STANDBY replica of a Regional instance, after which neither has a
// replication. Every operation's response names v1beta1's types.
func TestFilestoreV1Beta1SnapshotsBackupsAndReplicas(t *testing.T) {
	h := New(t)
	if h.Endpoint(EnvFilestore) == "" {
		t.Skip("no Filestore endpoint")
	}
	svc, _ := fsBeta(t, h)
	project := h.Project()
	sfx := fmt.Sprintf("%d", time.Now().UnixNano()%1e6)
	zone := "projects/" + project + "/locations/us-central1-a"
	region := "projects/" + project + "/locations/us-central1"
	inst := svc.Projects.Locations.Instances
	net := []*filev1beta1.NetworkConfig{{Network: "default"}}

	// wait polls op, returning its final state, and checks a response
	// names v1beta1's types.
	wait := func(what string) func(*filev1beta1.Operation, error) *filev1beta1.Operation {
		return func(op *filev1beta1.Operation, err error) *filev1beta1.Operation {
			t.Helper()
			if err != nil {
				t.Fatalf("%s: %v", what, err)
			}
			for deadline := time.Now().Add(5 * time.Minute); !op.Done; time.Sleep(time.Second) {
				if time.Now().After(deadline) {
					t.Fatalf("%s: operation %s did not finish", what, op.Name)
				}
				if op, err = svc.Projects.Locations.Operations.Get(op.Name).Do(); err != nil {
					t.Fatalf("%s: operations.get: %v", what, err)
				}
			}
			if op.Error != nil {
				t.Fatalf("%s: %s", what, op.Error.Message)
			}
			if r := string(op.Response); r != "" && !strings.Contains(r, "google.cloud.filestore.v1beta1.") && !strings.Contains(r, "google.protobuf.Empty") {
				t.Errorf("%s: the response names %s, want a v1beta1 type", what, r[:min(len(r), 120)])
			}
			return op
		}
	}
	mkInstance := func(parent, id string, in *filev1beta1.Instance) string {
		t.Helper()
		name := parent + "/instances/" + id
		op, err := inst.Create(parent, in).InstanceId(id).Do()
		wait("create "+id)(op, err)
		t.Cleanup(func() {
			op, err := inst.Delete(name).Force(true).Do()
			_ = betaWait(t, svc, op, err)
		})
		return name
	}
	want400 := func(what string, err error) {
		t.Helper()
		if fsHTTPCode(err) != http.StatusBadRequest {
			t.Errorf("%s: %v, want 400", what, err)
		}
	}

	// Snapshots of a zonal instance.
	zonal := mkInstance(zone, "ct-b1z-"+sfx, &filev1beta1.Instance{Tier: "ZONAL", Networks: net,
		FileShares: []*filev1beta1.FileShareConfig{{Name: "vol1", CapacityGb: 1024}}})
	snaps := inst.Snapshots
	snapName := zonal + "/snapshots/ct-snap"
	wait("snapshots.create")(snaps.Create(zonal, &filev1beta1.Snapshot{Description: "first", Labels: map[string]string{"k": "a"}}).SnapshotId("ct-snap").Do())
	if s, err := snaps.Get(snapName).Do(); err != nil || s.State != "READY" || s.Description != "first" || s.Labels["k"] != "a" {
		t.Fatalf("snapshots.get = %+v, %v", s, err)
	}
	_, err := snaps.Create(zonal, &filev1beta1.Snapshot{}).SnapshotId("ct-snap").Do()
	if fsHTTPCode(err) != http.StatusConflict {
		t.Errorf("a duplicate snapshot: %v, want 409", err)
	}
	_, err = snaps.Create(zonal, &filev1beta1.Snapshot{}).SnapshotId("Bad_ID").Do()
	want400("a snapshot ID with capitals", err)
	if l, err := snaps.List(zonal).Do(); err != nil || len(l.Snapshots) != 1 || l.Snapshots[0].Name != snapName {
		t.Fatalf("snapshots.list = %+v, %v", l, err)
	}
	wait("snapshots.patch")(snaps.Patch(snapName, &filev1beta1.Snapshot{Description: "renamed", Labels: map[string]string{"k": "b"}}).UpdateMask("description,labels").Do())
	if s, err := snaps.Get(snapName).Do(); err != nil || s.Description != "renamed" || s.Labels["k"] != "b" {
		t.Errorf("after snapshots.patch, get = %+v, %v", s, err)
	}
	if got := wait("instances.revert")(inst.Revert(zonal, &filev1beta1.RevertInstanceRequest{TargetSnapshotId: "ct-snap"}).Do()); !strings.Contains(string(got.Response), "READY") {
		t.Errorf("revert's response = %s", got.Response)
	}
	_, err = inst.Revert(zonal, &filev1beta1.RevertInstanceRequest{TargetSnapshotId: "no-such-snap"}).Do()
	if c := fsHTTPCode(err); c != http.StatusNotFound && c != http.StatusBadRequest {
		t.Errorf("revert to a snapshot that does not exist: %v, want 404 or 400", err)
	}

	// A backup of the zonal instance, and an in-place restore refused.
	backups := svc.Projects.Locations.Backups
	bName := region + "/backups/ct-b1b-" + sfx
	_, err = backups.Create(zone, &filev1beta1.Backup{SourceInstance: zonal, SourceFileShare: "vol1"}).BackupId("ct-b1b-" + sfx).Do()
	want400("a backup in a zone", err)
	_, err = backups.Create(region, &filev1beta1.Backup{SourceInstance: zonal, SourceFileShare: "nope"}).BackupId("ct-b1b-" + sfx).Do()
	want400("a backup of a share the instance does not have", err)
	wait("backups.create")(backups.Create(region, &filev1beta1.Backup{SourceInstance: zonal, SourceFileShare: "vol1", Description: "b"}).BackupId("ct-b1b-" + sfx).Do())
	t.Cleanup(func() {
		op, err := backups.Delete(bName).Do()
		_ = betaWait(t, svc, op, err)
	})
	if b, err := backups.Get(bName).Do(); err != nil || b.State != "READY" || b.SourceInstance != zonal || b.SourceInstanceTier != "ZONAL" || b.CapacityGb != 1024 {
		t.Fatalf("backups.get = %+v, %v", b, err)
	}
	found := false
	if l, err := backups.List("projects/" + project + "/locations/-").Do(); err != nil {
		t.Fatalf("backups.list: %v", err)
	} else {
		for _, b := range l.Backups {
			found = found || b.Name == bName
		}
	}
	if !found {
		t.Error("backups.list over every location does not list the backup")
	}
	wait("backups.patch")(backups.Patch(bName, &filev1beta1.Backup{Labels: map[string]string{"k": "v"}}).UpdateMask("labels").Do())
	if b, err := backups.Get(bName).Do(); err != nil || b.Labels["k"] != "v" {
		t.Errorf("after backups.patch, get = %+v, %v", b, err)
	}
	_, err = inst.Restore(zonal, &filev1beta1.RestoreInstanceRequest{FileShare: "vol1", SourceBackup: bName}).Do()
	want400("a zonal instance restored in place", err)

	// The snapshot is deleted; then it is gone.
	wait("snapshots.delete")(snaps.Delete(snapName).Do())
	if _, err := snaps.Get(snapName).Do(); fsHTTPCode(err) != http.StatusNotFound {
		t.Errorf("snapshots.get after delete: %v, want 404", err)
	}

	// A Basic HDD instance: no snapshots; restored in place from its backup.
	basic := mkInstance(zone, "ct-b1h-"+sfx, &filev1beta1.Instance{Tier: "BASIC_HDD", Networks: net,
		FileShares: []*filev1beta1.FileShareConfig{{Name: "share1", CapacityGb: 1024}}})
	_, err = snaps.Create(basic, &filev1beta1.Snapshot{}).SnapshotId("s").Do()
	want400("a snapshot of a Basic HDD instance", err)
	bbName := region + "/backups/ct-b1hb-" + sfx
	wait("backups.create (basic)")(backups.Create(region, &filev1beta1.Backup{SourceInstance: basic, SourceFileShare: "share1"}).BackupId("ct-b1hb-" + sfx).Do())
	t.Cleanup(func() {
		op, err := backups.Delete(bbName).Do()
		_ = betaWait(t, svc, op, err)
	})
	got := wait("instances.restore")(inst.Restore(basic, &filev1beta1.RestoreInstanceRequest{FileShare: "share1", SourceBackup: bbName}).Do())
	if !strings.Contains(string(got.Response), bbName) {
		t.Errorf("restore's response does not name the backup as the share's source: %s", got.Response)
	}
	if in, err := inst.Get(basic).Do(); err != nil || in.FileShares[0].SourceBackup != bbName || in.State != "READY" {
		t.Errorf("after instances.restore, get = %+v, %v", in, err)
	}
	_, err = inst.Restore(basic, &filev1beta1.RestoreInstanceRequest{FileShare: "share1", SourceBackup: bName}).Do()
	want400("a zonal backup restored to a Basic instance", err)
	wait("backups.delete")(backups.Delete(bbName).Do())
	if _, err := backups.Get(bbName).Do(); fsHTTPCode(err) != http.StatusNotFound {
		t.Errorf("backups.get after delete: %v, want 404", err)
	}

	// A multishare instance takes no snapshot.
	multi := mkInstance(region, "ct-b1m-"+sfx, &filev1beta1.Instance{Tier: "ENTERPRISE", MultiShareEnabled: true, CapacityGb: 1024, Networks: net})
	_, err = snaps.Create(multi, &filev1beta1.Snapshot{}).SnapshotId("s").Do()
	want400("a snapshot of a multishare instance", err)

	// A STANDBY replica of a Regional instance, promoted.
	active := mkInstance(region, "ct-b1a-"+sfx, &filev1beta1.Instance{Tier: "REGIONAL", Networks: net,
		FileShares: []*filev1beta1.FileShareConfig{{Name: "vol1", CapacityGb: 1024}}})
	replica := mkInstance("projects/"+project+"/locations/us-east1", "ct-b1r-"+sfx, &filev1beta1.Instance{Tier: "REGIONAL", Networks: net,
		FileShares:  []*filev1beta1.FileShareConfig{{Name: "vol1", CapacityGb: 1024}},
		Replication: &filev1beta1.Replication{Role: "STANDBY", Replicas: []*filev1beta1.ReplicaConfig{{PeerInstance: active}}}})
	r, err := inst.Get(replica).Do()
	if err != nil || r.Replication == nil || r.Replication.Role != "STANDBY" || r.Replication.Replicas[0].PeerInstance != active || r.Replication.Replicas[0].State != "READY" {
		t.Fatalf("the replica = %+v, %v", r, err)
	}
	if a, err := inst.Get(active).Do(); err != nil || a.Replication == nil || a.Replication.Role != "ACTIVE" {
		t.Fatalf("the active instance = %+v, %v", a, err)
	}
	_, err = inst.PromoteReplica(active, &filev1beta1.PromoteReplicaRequest{}).Do()
	if c := fsHTTPCode(err); c != http.StatusBadRequest {
		t.Errorf("promoting the active instance: %v, want 400", err)
	}
	wait("instances.promoteReplica")(inst.PromoteReplica(replica, &filev1beta1.PromoteReplicaRequest{}).Do())
	for _, n := range []string{replica, active} {
		if in, err := inst.Get(n).Do(); err != nil || in.Replication != nil || in.State != "READY" {
			t.Errorf("after promotion, %s = %+v, %v", n, in, err)
		}
	}
}
