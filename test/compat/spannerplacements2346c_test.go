//go:build compat

package compat

import (
	"context"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"cloud.google.com/go/spanner/admin/instance/apiv1/instancepb"
	"github.com/cloudburrow/cloudburrow/internal/localclient"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// TestSpannerRootPlacementTable2346 (#2346, round 3), GoogleSQL, through the
// official Go admin and data clients, on the patched emulator (patch 0007):
// the automatically-managed root placement table and remote indexes, as
// Google's "Global, local, and remote indexes" page makes them (re-read
// 2026-12-02):
//   - ALTER DATABASE ... SET OPTIONS (auto_managed_root_placement_table_name
//     = 'root_placement_table') creates the table, with a row for each
//     placement (and default), added and removed as placements are created
//     and dropped; GetDatabaseDdl prints the option, not the table, and
//     keeps per_placement_routing_metadata set before it;
//     INFORMATION_SCHEMA.DATABASE_OPTIONS lists it; the option can't be
//     changed; the table can't be written or dropped;
//   - Google's remote index (a customer table keyed by customerId, indexed
//     on (location, email), INTERLEAVE IN root_placement_table) is created
//     and answers a read-only query through FORCE_INDEX; a remote index not
//     led by the placement key, of a table without one, or of a placement
//     table under another table is refused;
//   - "You can't drop a placement key from a table. You also can't add a
//     placement key to a table after it has been created";
//   - a placement table is dropped only once its rows are deleted and the
//     version retention period has passed;
//   - a read-write transaction begun by a read's inline begin is held to
//     the WHERE rule ("The read-write transaction mode lets you reference
//     only the primary keys of a placement table in the WHERE clause").
//
// covers: google.spanner.admin.database.v1.DatabaseAdmin/UpdateDatabaseDdl, google.spanner.admin.database.v1.DatabaseAdmin/GetDatabaseDdl, google.spanner.v1.Spanner/StreamingRead, google.spanner.v1.Spanner/Commit
func TestSpannerRootPlacementTable2346(t *testing.T) {
	f := newSpannerAdmin(t, "cb-place-root", "placerootdb")
	ctx := f.ctx
	spannerEnterprisePlus(t, ctx, f.inst, f.instance)
	spannerPartition(t, f, "europe-partition", f.config())
	db := f.database[strings.LastIndex(f.database, "/")+1:]
	ddl := func(sts ...string) error { return pgDDL2343(f, f.database, sts...) }

	if err := ddl("ALTER DATABASE `" + db + "` SET OPTIONS (per_placement_routing_metadata = true)"); err != nil {
		t.Fatalf("per_placement_routing_metadata: %v", err)
	}
	if err := ddl(`CREATE PLACEMENT eu OPTIONS (instance_partition="europe-partition")`,
		`CREATE PLACEMENT asia OPTIONS (instance_partition="europe-partition")`); err != nil {
		t.Fatalf("placements: %v", err)
	}
	if err := ddl("ALTER DATABASE `" + db + "` SET OPTIONS (auto_managed_root_placement_table_name = 'root_placement_table')"); err != nil {
		t.Fatalf("auto_managed_root_placement_table_name: %v", err)
	}
	client, err := localclient.Spanner(ctx, f.database, spannerOpts(f.addr)...)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	roots := func() string {
		return placementRows(t, f, client, "SELECT location FROM root_placement_table ORDER BY location")
	}
	if got := roots(); got != `string_value:"asia"; string_value:"default"; string_value:"eu"` {
		t.Errorf("the root placement table's rows = %s, want asia, default and eu", got)
	}
	if err := ddl(`CREATE PLACEMENT us OPTIONS (instance_partition="europe-partition")`); err != nil {
		t.Fatal(err)
	}
	if got := roots(); !strings.Contains(got, `"us"`) {
		t.Errorf("after CREATE PLACEMENT us the rows are %s", got)
	}
	if err := ddl("DROP PLACEMENT us"); err != nil {
		t.Fatalf("DROP PLACEMENT us (its root row is Spanner's, not a use): %v", err)
	}
	if got := roots(); strings.Contains(got, `"us"`) {
		t.Errorf("after DROP PLACEMENT us the rows are %s", got)
	}
	if err := ddl("ALTER DATABASE `" + db + "` SET OPTIONS (auto_managed_root_placement_table_name = 'other_root')"); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("changing auto_managed_root_placement_table_name = %v, want FailedPrecondition", err)
	}
	if _, err := client.Apply(ctx, []*spanner.Mutation{spanner.InsertOrUpdate("root_placement_table", []string{"location"}, []any{"eu"})}); spanner.ErrCode(err) != codes.FailedPrecondition {
		t.Errorf("a write to the root placement table = %v, want FailedPrecondition", err)
	}
	if err := ddl("DROP TABLE root_placement_table"); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("DROP TABLE root_placement_table = %v, want FailedPrecondition", err)
	}

	// Google's remote index example
	if err := ddl("CREATE TABLE customer (customerId INT64 NOT NULL, email STRING(MAX), webcookie STRING(64), location STRING(MAX) NOT NULL PLACEMENT KEY) PRIMARY KEY (customerId)",
		"CREATE INDEX idx_customer_email_remote ON customer(location, email), INTERLEAVE IN root_placement_table"); err != nil {
		t.Fatalf("Google's remote index: %v", err)
	}
	for _, c := range []struct{ what, stmt string }{
		{"a remote index not led by the placement key", "CREATE INDEX idx_bad ON customer(email), INTERLEAVE IN root_placement_table"},
		{"a remote index of a table without a placement key", "CREATE INDEX idx_items ON Items(Name), INTERLEAVE IN root_placement_table"},
	} {
		if err := ddl(c.stmt); status.Code(err) != codes.FailedPrecondition {
			t.Errorf("%s = %v, want FailedPrecondition", c.what, err)
		}
	}
	if err := ddl("CREATE TABLE regions (location STRING(MAX) NOT NULL) PRIMARY KEY (location)"); err != nil {
		t.Fatal(err)
	}
	if err := ddl("CREATE INDEX idx_regions ON customer(location, email), INTERLEAVE IN regions"); status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "root placement table") {
		t.Errorf("a placement table's remote index in another table = %v, want FailedPrecondition (root placement table)", err)
	}
	if _, err := client.Apply(ctx, []*spanner.Mutation{
		spanner.Insert("customer", []string{"customerId", "email", "location"}, []any{int64(1), "ana@example.com", "eu"}),
		spanner.Insert("customer", []string{"customerId", "email", "location"}, []any{int64(2), "bo@example.com", "asia"}),
	}); err != nil {
		t.Fatalf("customer rows: %v", err)
	}
	if got := placementRows(t, f, client, "SELECT customerId FROM customer@{FORCE_INDEX=idx_customer_email_remote} WHERE location = 'asia' AND email = 'bo@example.com'"); got != `string_value:"2"` {
		t.Errorf("a query through the remote index = %s, want customer 2", got)
	}

	got, err := f.db.GetDatabaseDdl(ctx, &databasepb.GetDatabaseDdlRequest{Database: f.database})
	if err != nil {
		t.Fatal(err)
	}
	all := strings.Join(got.GetStatements(), "\n")
	for _, want := range []string{"auto_managed_root_placement_table_name = 'root_placement_table'", "per_placement_routing_metadata = true", "INTERLEAVE IN root_placement_table"} {
		if !strings.Contains(all, want) {
			t.Errorf("GetDatabaseDdl lacks %q:\n%s", want, all)
		}
	}
	if strings.Contains(all, "CREATE TABLE root_placement_table") {
		t.Errorf("GetDatabaseDdl prints the automatically-managed table:\n%s", all)
	}
	if got := placementRows(t, f, client, "SELECT OPTION_VALUE FROM INFORMATION_SCHEMA.DATABASE_OPTIONS WHERE OPTION_NAME = 'auto_managed_root_placement_table_name'"); got != `string_value:"root_placement_table"` {
		t.Errorf("DATABASE_OPTIONS = %s", got)
	}

	// the placement key can't be added or dropped
	if err := ddl("CREATE TABLE Singers (SingerId INT64 NOT NULL, SingerName STRING(1024), Location STRING(MAX) NOT NULL PLACEMENT KEY) PRIMARY KEY (SingerId)",
		"CREATE TABLE Albums (AlbumId INT64 NOT NULL, Location STRING(MAX) NOT NULL PLACEMENT KEY) PRIMARY KEY (AlbumId)"); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ what, stmt string }{
		{"ADD COLUMN ... PLACEMENT KEY", "ALTER TABLE Items ADD COLUMN Location STRING(MAX) NOT NULL PLACEMENT KEY"},
		{"DROP COLUMN of the placement key", "ALTER TABLE Singers DROP COLUMN Location"},
		{"ALTER COLUMN without PLACEMENT KEY", "ALTER TABLE Singers ALTER COLUMN Location STRING(MAX) NOT NULL"},
	} {
		if err := ddl(c.stmt); status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "placement key") {
			t.Errorf("%s = %v, want FailedPrecondition (placement key)", c.what, err)
		}
	}

	// a read-write transaction begun by a read
	if _, err := client.Apply(ctx, []*spanner.Mutation{spanner.Insert("Singers", []string{"SingerId", "SingerName", "Location"}, []any{int64(1), "Marc", "eu"})}); err != nil {
		t.Fatal(err)
	}
	_, err = client.ReadWriteTransaction(ctx, func(ctx context.Context, tx *spanner.ReadWriteTransaction) error {
		if _, err := tx.ReadRow(ctx, "Singers", spanner.Key{int64(1)}, []string{"SingerName"}); err != nil {
			return err
		}
		return tx.Query(ctx, spanner.Statement{SQL: "SELECT SingerId FROM Singers WHERE Location = 'eu'"}).Do(func(*spanner.Row) error { return nil })
	})
	if spanner.ErrCode(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "primary key") {
		t.Errorf("a WHERE on Location after a read began the transaction = %v, want InvalidArgument (primary key)", err)
	}

	// dropping a placement table
	if err := ddl("DROP TABLE Singers"); status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "rows") {
		t.Errorf("DROP TABLE of a placement table with a row = %v, want FailedPrecondition", err)
	}
	if _, err := client.Apply(ctx, []*spanner.Mutation{spanner.Delete("Singers", spanner.Key{int64(1)})}); err != nil {
		t.Fatal(err)
	}
	if err := ddl("DROP TABLE Singers"); status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "version_retention_period") {
		t.Errorf("DROP TABLE right after its rows were deleted = %v, want FailedPrecondition (version_retention_period)", err)
	}
	if err := ddl("DROP TABLE Albums"); err != nil {
		t.Errorf("DROP TABLE of a placement table never written: %v", err)
	}
	t.Logf("root placement table rows %s; GetDatabaseDdl has %d statements", roots(), len(got.GetStatements()))
}

// TestSpannerPostgreSQLRootPlacementTable2346 (#2346, round 3), PostgreSQL,
// through the official Go admin and data clients: "ALTER DATABASE ... SET
// spanner.auto_managed_root_placement_table_name='root_placement_table'"
// creates the root placement table, Google's PostgreSQL remote index is
// interleaved in it, GetDatabaseDdl prints the option and not the table, and
// a placement key can't be added to a table.
//
// covers: google.spanner.admin.database.v1.DatabaseAdmin/UpdateDatabaseDdl
func TestSpannerPostgreSQLRootPlacementTable2346(t *testing.T) {
	f := newSpannerAdmin(t, "cb-pgplace-root", "pgrootgsql")
	ctx := f.ctx
	spannerEnterprisePlus(t, ctx, f.inst, f.instance)
	spannerPartition(t, f, "europe-partition", f.config())
	db := spannerPGDatabase(t, f, "pgrootdb")
	ddl := func(sts ...string) error { return pgDDL2343(f, db, sts...) }
	if err := ddl("CREATE PLACEMENT europeplacement WITH (instance_partition='europe-partition')",
		"ALTER DATABASE pgrootdb SET spanner.auto_managed_root_placement_table_name = 'root_placement_table'",
		"CREATE TABLE customer (customerId BIGINT NOT NULL PRIMARY KEY, email varchar(1024), webcookie varchar(64), location varchar NOT NULL PLACEMENT KEY)",
		"CREATE INDEX idx_customer_email_remote ON customer(location, email) INTERLEAVE IN root_placement_table"); err != nil {
		t.Fatalf("Google's PostgreSQL remote index: %v", err)
	}
	client, err := localclient.Spanner(ctx, db, spannerOpts(f.addr)...)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if got := placementRows(t, f, client, "SELECT location FROM root_placement_table ORDER BY location"); got != `string_value:"default"; string_value:"europeplacement"` {
		t.Errorf("the root placement table's rows = %s", got)
	}
	got, err := f.db.GetDatabaseDdl(ctx, &databasepb.GetDatabaseDdlRequest{Database: db})
	if err != nil {
		t.Fatal(err)
	}
	all := strings.Join(got.GetStatements(), "\n")
	if !strings.Contains(all, "spanner.auto_managed_root_placement_table_name") || !strings.Contains(all, "INTERLEAVE IN root_placement_table") || strings.Contains(all, "CREATE TABLE root_placement_table") {
		t.Errorf("GetDatabaseDdl:\n%s", all)
	}
	if err := ddl("ALTER TABLE customer ADD COLUMN loc2 varchar NOT NULL PLACEMENT KEY"); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("ADD COLUMN ... PLACEMENT KEY = %v, want FailedPrecondition", err)
	}
	if err := ddl("ALTER TABLE customer DROP COLUMN webcookie"); err != nil {
		t.Errorf("dropping another column: %v", err)
	}
	t.Logf("GetDatabaseDdl:\n%s", all)
}

// TestSpannerPlacementBackupsAndRestores2346 (#2346, round 3), through the
// official Go admin and data clients (Geo-partitioning overview, "Backup and
// restore" and Limitations, re-read 2026-12-02):
//   - "You can't enable asymmetric read-only autoscaling on non-default
//     instance partitions": CreateInstancePartition refuses it;
//   - a backup of a database with placements lists the partitions they use
//     in instance_partitions;
//   - "You can't delete the instance partition if you use it in a backup";
//   - the backup restores in the same instance with its read_lease_regions,
//     its root placement table (made again, with its rows) and its rows;
//   - "The destination instance must use the same instance partition names
//     as the original backup": an instance without them is refused.
//
// covers: google.spanner.admin.instance.v1.InstanceAdmin/CreateInstancePartition, google.spanner.admin.database.v1.DatabaseAdmin/CreateBackup, google.spanner.admin.database.v1.DatabaseAdmin/RestoreDatabase, google.spanner.admin.instance.v1.InstanceAdmin/DeleteInstancePartition
func TestSpannerPlacementBackupsAndRestores2346(t *testing.T) {
	f := newSpannerAdmin(t, "cb-place-bk", "placebkdb")
	ctx := f.ctx
	spannerEnterprisePlus(t, ctx, f.inst, f.instance)
	cfg := func(id string) string { return "projects/" + f.project + "/instanceConfigs/" + id }
	// "You can't enable asymmetric read-only autoscaling on non-default
	// instance partitions"
	aop, err := f.inst.CreateInstancePartition(ctx, &instancepb.CreateInstancePartitionRequest{Parent: f.instance, InstancePartitionId: "asym-partition",
		InstancePartition: &instancepb.InstancePartition{Name: f.instance + "/instancePartitions/asym-partition", Config: cfg("eur3"), DisplayName: "asym-partition",
			AutoscalingConfig: &instancepb.AutoscalingConfig{
				AutoscalingLimits: &instancepb.AutoscalingConfig_AutoscalingLimits{
					MinLimit: &instancepb.AutoscalingConfig_AutoscalingLimits_MinNodes{MinNodes: 1},
					MaxLimit: &instancepb.AutoscalingConfig_AutoscalingLimits_MaxNodes{MaxNodes: 3}},
				AutoscalingTargets: &instancepb.AutoscalingConfig_AutoscalingTargets{HighPriorityCpuUtilizationPercent: 65, StorageUtilizationPercent: 95},
				AsymmetricAutoscalingOptions: []*instancepb.AutoscalingConfig_AsymmetricAutoscalingOption{{
					ReplicaSelection: &instancepb.ReplicaSelection{Location: "europe-west4"}}}}}})
	if err == nil {
		_, err = aop.Wait(ctx)
	}
	if status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "asymmetric") {
		t.Errorf("a partition with asymmetric autoscaling = %v, want InvalidArgument (asymmetric)", err)
	}
	if err := createPartition2346(f, "eur3-partition", cfg("eur3"), 1000); err != nil {
		t.Fatal(err)
	}
	if err := createPartition2346(f, "nam3-partition", cfg("nam3"), 1000); err != nil {
		t.Fatal(err)
	}
	db := f.database[strings.LastIndex(f.database, "/")+1:]
	if err := pgDDL2343(f, f.database,
		`CREATE PLACEMENT eu OPTIONS (instance_partition="eur3-partition", read_lease_regions="europe-west4")`,
		`CREATE PLACEMENT us OPTIONS (instance_partition="nam3-partition")`,
		"ALTER DATABASE `"+db+"` SET OPTIONS (auto_managed_root_placement_table_name = 'root_placement_table')",
		"CREATE TABLE Singers (SingerId INT64 NOT NULL, Location STRING(MAX) NOT NULL PLACEMENT KEY) PRIMARY KEY (SingerId)"); err != nil {
		t.Fatal(err)
	}
	client, err := localclient.Spanner(ctx, f.database, spannerOpts(f.addr)...)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if _, err := client.Apply(ctx, []*spanner.Mutation{spanner.Insert("Singers", []string{"SingerId", "Location"}, []any{int64(1), "eu"})}); err != nil {
		t.Fatal(err)
	}

	bop, err := f.db.CreateBackup(ctx, &databasepb.CreateBackupRequest{Parent: f.instance, BackupId: "geobk",
		Backup: &databasepb.Backup{Database: f.database, ExpireTime: timestamppb.New(time.Now().Add(24 * time.Hour))}})
	if err != nil {
		t.Fatal(err)
	}
	b, err := bop.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateBackup: %v", err)
	}
	var parts []string
	for _, p := range b.GetInstancePartitions() {
		parts = append(parts, p.GetInstancePartition())
	}
	if want := f.instance + "/instancePartitions/eur3-partition " + f.instance + "/instancePartitions/nam3-partition"; strings.Join(parts, " ") != want {
		t.Errorf("the backup's instance_partitions = %q, want %q", parts, want)
	}
	backupDeleted := false
	t.Cleanup(func() {
		if !backupDeleted {
			_ = f.db.DeleteBackup(context.Background(), &databasepb.DeleteBackupRequest{Name: b.GetName()})
		}
	})

	rop, err := f.db.RestoreDatabase(ctx, &databasepb.RestoreDatabaseRequest{Parent: f.instance, DatabaseId: "placebkrestored",
		Source: &databasepb.RestoreDatabaseRequest_Backup{Backup: b.GetName()}})
	if err == nil {
		_, err = rop.Wait(ctx)
	}
	if err != nil {
		t.Fatalf("RestoreDatabase in the same instance: %v", err)
	}
	restored := f.instance + "/databases/placebkrestored"
	got, err := f.db.GetDatabaseDdl(ctx, &databasepb.GetDatabaseDdlRequest{Database: restored})
	if all := strings.Join(got.GetStatements(), "\n"); err != nil || !strings.Contains(all, "read_lease_regions = 'europe-west4'") || !strings.Contains(all, "auto_managed_root_placement_table_name") {
		t.Errorf("the restored database's DDL = %v, %v; want the read_lease_regions and the root placement table option", got.GetStatements(), err)
	}
	rc, err := localclient.Spanner(ctx, restored, spannerOpts(f.addr)...)
	if err != nil {
		t.Fatal(err)
	}
	if got := placementRows(t, f, rc, "SELECT location FROM root_placement_table ORDER BY location"); got != `string_value:"default"; string_value:"eu"; string_value:"us"` {
		t.Errorf("the restored root placement table = %s", got)
	}
	if got := placementRows(t, f, rc, "SELECT SingerId FROM Singers"); got != `string_value:"1"` {
		t.Errorf("the restored rows = %s", got)
	}
	rc.Close()
	if err := f.db.DropDatabase(ctx, &databasepb.DropDatabaseRequest{Database: restored}); err != nil {
		t.Fatal(err)
	}

	other := newSpannerAdmin(t, "cb-place-bk2", "placebk2db")
	rop, err = f.db.RestoreDatabase(ctx, &databasepb.RestoreDatabaseRequest{Parent: other.instance, DatabaseId: "placebkelsewhere",
		Source: &databasepb.RestoreDatabaseRequest_Backup{Backup: b.GetName()}})
	if err == nil {
		_, err = rop.Wait(ctx)
	}
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "eur3-partition") {
		t.Errorf("RestoreDatabase into an instance without the partitions = %v, want FailedPrecondition naming eur3-partition", err)
	}

	// the partition us used: no placement uses it once us is dropped, but
	// the backup does
	if err := pgDDL2343(f, f.database, "DROP PLACEMENT us"); err != nil {
		t.Fatal(err)
	}
	nam3 := f.instance + "/instancePartitions/nam3-partition"
	if err := f.inst.DeleteInstancePartition(ctx, &instancepb.DeleteInstancePartitionRequest{Name: nam3}); status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "geobk") {
		t.Errorf("DeleteInstancePartition of a partition a backup uses = %v, want FailedPrecondition naming geobk", err)
	}
	if err := f.db.DeleteBackup(ctx, &databasepb.DeleteBackupRequest{Name: b.GetName()}); err != nil {
		t.Fatal(err)
	}
	backupDeleted = true
	if err := f.inst.DeleteInstancePartition(ctx, &instancepb.DeleteInstancePartitionRequest{Name: nam3}); err != nil {
		t.Errorf("DeleteInstancePartition once the backup is gone: %v", err)
	}
	t.Logf("backup %s listed partitions %q", b.GetName(), parts)
}
