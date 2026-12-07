package filestore

import (
	"context"
	"path/filepath"
	"testing"

	"cloud.google.com/go/filestore/apiv1/filestorepb"
	longrunningpb "cloud.google.com/go/longrunning/autogen/longrunningpb"
	commonpb "google.golang.org/genproto/googleapis/cloud/common"

	betapb "github.com/cloudburrow/cloudburrow/internal/service/filestore/filestorev1beta1pb"
)

// An operation a v1beta1 call starts names v1beta1's types and api_version
// (#2623), though v1's handlers run it; a v1 call's stays v1's.
func TestV1Beta1OperationsNameV1Beta1Types2623(t *testing.T) {
	ctx := context.Background()
	s, err := NewServer(filepath.Join(t.TempDir(), "filestore.json"), Options{Backend: &MemoryBackend{}})
	if err != nil {
		t.Fatal(err)
	}
	zone := "projects/p/locations/us-central1-a"
	b := s.Beta()
	check := func(what, version, typ string, started, done *longrunningpb.Operation) {
		t.Helper()
		for _, op := range []*longrunningpb.Operation{started, done} {
			md := &commonpb.OperationMetadata{}
			if err := op.GetMetadata().UnmarshalTo(md); err != nil || md.GetApiVersion() != version {
				t.Errorf("%s: metadata api_version = %q (%v), want %q", what, md.GetApiVersion(), err, version)
			}
		}
		if got := done.GetResponse().GetTypeUrl(); got != "type.googleapis.com/"+typ {
			t.Errorf("%s: response type = %q, want %q", what, got, typ)
		}
	}
	op, err := b.CreateInstance(ctx, &betapb.CreateInstanceRequest{Parent: zone, InstanceId: "z",
		Instance: &betapb.Instance{Tier: betapb.Instance_ZONAL, FileShares: []*betapb.FileShareConfig{{Name: "vol1", CapacityGb: 1024}},
			Networks: []*betapb.NetworkConfig{{Network: "default"}}}})
	check("v1beta1 CreateInstance", "v1beta1", "google.cloud.filestore.v1beta1.Instance", op, wait(t, s, op, err))
	op, err = b.CreateSnapshot(ctx, &betapb.CreateSnapshotRequest{Parent: zone + "/instances/z", SnapshotId: "s"})
	check("v1beta1 CreateSnapshot", "v1beta1", "google.cloud.filestore.v1beta1.Snapshot", op, wait(t, s, op, err))
	op, err = b.RevertInstance(ctx, &betapb.RevertInstanceRequest{Name: zone + "/instances/z", TargetSnapshotId: "s"})
	check("v1beta1 RevertInstance", "v1beta1", "google.cloud.filestore.v1beta1.Instance", op, wait(t, s, op, err))
	op, err = b.CreateBackup(ctx, &betapb.CreateBackupRequest{Parent: "projects/p/locations/us-central1", BackupId: "bk",
		Backup: &betapb.Backup{SourceInstance: zone + "/instances/z", SourceFileShare: "vol1"}})
	done := wait(t, s, op, err)
	check("v1beta1 CreateBackup", "v1beta1", "google.cloud.filestore.v1beta1.Backup", op, done)
	bk := &betapb.Backup{}
	if err := done.GetResponse().UnmarshalTo(bk); err != nil || bk.GetSourceInstanceTier() != betapb.Instance_ZONAL || bk.GetCapacityGb() != 1024 {
		t.Errorf("the backup in the response = %v, %v", bk, err)
	}
	op, err = s.CreateSnapshot(ctx, &filestorepb.CreateSnapshotRequest{Parent: zone + "/instances/z", SnapshotId: "s1"})
	check("v1 CreateSnapshot", "v1", "google.cloud.filestore.v1.Snapshot", op, wait(t, s, op, err))
}
