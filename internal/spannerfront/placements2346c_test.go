package spannerfront

import (
	"slices"
	"testing"
	"time"

	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestRootPlacementTableOfReadsBothDialects(t *testing.T) {
	for _, c := range []struct {
		ddl  []string
		want string
	}{
		{[]string{"ALTER DATABASE db SET OPTIONS (auto_managed_root_placement_table_name = 'root_placement_table')", "CREATE TABLE T (A INT64) PRIMARY KEY (A)"}, "root_placement_table"},
		{[]string{`ALTER DATABASE db SET OPTIONS (per_placement_routing_metadata = true)`, `ALTER DATABASE db SET OPTIONS (auto_managed_root_placement_table_name="r")`}, "r"},
		{[]string{"ALTER DATABASE db SET spanner.auto_managed_root_placement_table_name = 'root'"}, "root"},
		{[]string{"ALTER DATABASE db SET spanner.auto_managed_root_placement_table_name TO 'root'"}, "root"},
		{[]string{"CREATE TABLE auto_managed_root_placement_table_name (A INT64) PRIMARY KEY (A)"}, ""},
		{nil, ""},
	} {
		if got := rootPlacementTableOf(c.ddl); got != c.want {
			t.Errorf("rootPlacementTableOf(%q) = %q, want %q", c.ddl, got, c.want)
		}
	}
}

func TestBackupPartitionsAreThePlacementsPartitions(t *testing.T) {
	ddl := []string{
		`CREATE PLACEMENT eu OPTIONS (instance_partition="europe-partition")`,
		`CREATE PLACEMENT eu2 OPTIONS (instance_partition="europe-partition", default_leader="europe-west1")`,
		"CREATE PLACEMENT asia WITH (instance_partition='asia-partition')",
		"CREATE TABLE T (A INT64) PRIMARY KEY (A)",
	}
	if got := partitionsOfDDL(ddl); !slices.Equal(got, []string{"europe-partition", "asia-partition"}) {
		t.Errorf("partitionsOfDDL = %q", got)
	}
	bp := backupPartitions("projects/p/instances/i", ddl)
	if len(bp) != 2 || bp[0].GetInstancePartition() != "projects/p/instances/i/instancePartitions/europe-partition" ||
		bp[1].GetInstancePartition() != "projects/p/instances/i/instancePartitions/asia-partition" {
		t.Errorf("backupPartitions = %v", bp)
	}
	if bp := backupPartitions("projects/p/instances/i", ddl[3:]); bp != nil {
		t.Errorf("a database without placements: %v", bp)
	}
}

func TestPartitionBackedUpFindsTheBackup(t *testing.T) {
	part := "projects/p/instances/i/instancePartitions/eu"
	now := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	expire := timestamppb.New(now.Add(time.Hour))
	s := &Instances{now: func() time.Time { return now }, backups: map[string]*backup{}}
	for name, parts := range map[string][]string{"b2": {part}, "b1": {part}, "b0": nil} {
		pb := &databasepb.Backup{Name: "projects/p/instances/i/backups/" + name, ExpireTime: expire}
		for _, p := range parts {
			pb.InstancePartitions = append(pb.InstancePartitions, &databasepb.BackupInstancePartition{InstancePartition: p})
		}
		s.backups[pb.Name] = &backup{pb: pb}
	}
	if got := s.partitionBackedUp(part); got != "b1" {
		t.Errorf("partitionBackedUp = %q, want b1", got)
	}
	if got := s.partitionBackedUp("projects/p/instances/i/instancePartitions/asia"); got != "" {
		t.Errorf("an unused partition: %q", got)
	}
	s.now = func() time.Time { return now.Add(2 * time.Hour) }
	if got := s.partitionBackedUp(part); got != "" {
		t.Errorf("an expired backup still holds the partition: %q", got)
	}
}
