//go:build compat

package compat

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"cloud.google.com/go/spanner/admin/instance/apiv1/instancepb"
	"github.com/cloudburrow/cloudburrow/internal/localclient"
	spannerdriver "github.com/googleapis/go-sql-spanner"
	"google.golang.org/api/option"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// createPartition2346 is CreateInstancePartition of id in config with
// units processing units, its operation waited for.
func createPartition2346(f *spannerAdminFixture, id, config string, units int32) error {
	op, err := f.inst.CreateInstancePartition(f.ctx, &instancepb.CreateInstancePartitionRequest{Parent: f.instance, InstancePartitionId: id,
		InstancePartition: &instancepb.InstancePartition{Name: f.instance + "/instancePartitions/" + id, Config: config,
			DisplayName: id, ComputeCapacity: &instancepb.InstancePartition_ProcessingUnits{ProcessingUnits: units}}})
	if err == nil {
		_, err = op.Wait(f.ctx)
	}
	return err
}

// TestSpannerPlacementLimits2346 (#2346, round 2): geo-partitioning's
// limits as Google's Geo-partitioning overview lists them (Limitations,
// re-read 2026-12-02) and its quotas page, through the official Go admin
// clients, on an Enterprise Plus instance:
//   - an instance partition must be in a multi-region configuration (a
//     regional one is refused), of at least one node (500 processing units
//     are refused, at creation and in UpdateInstancePartition), and an
//     instance can't have two partitions with the same base configuration;
//   - a placement's read_lease_regions (both DDL references) must name
//     replica regions of its partition's configuration, and GetDatabaseDdl
//     prints it back (the emulator refused it as an unknown option);
//   - "You can't alter a placement"; "You can't use named schemas"; 50
//     placements a database;
//   - a partition in use by a placement can't be deleted;
//   - "You can't create incremental backups or copy the backup" of a
//     database with placements;
//   - once its placement is dropped, the partition can be deleted.
//
// covers: google.spanner.admin.instance.v1.InstanceAdmin/CreateInstancePartition, google.spanner.admin.instance.v1.InstanceAdmin/UpdateInstancePartition, google.spanner.admin.instance.v1.InstanceAdmin/DeleteInstancePartition, google.spanner.admin.database.v1.DatabaseAdmin/UpdateDatabaseDdl, google.spanner.admin.database.v1.DatabaseAdmin/GetDatabaseDdl, google.spanner.admin.database.v1.DatabaseAdmin/CreateBackupSchedule, google.spanner.admin.database.v1.DatabaseAdmin/CopyBackup
func TestSpannerPlacementLimits2346(t *testing.T) {
	f := newSpannerAdmin(t, "cb-place-lim", "placelimdb")
	ctx := f.ctx
	spannerEnterprisePlus(t, ctx, f.inst, f.instance)
	cfg := func(id string) string { return "projects/" + f.project + "/instanceConfigs/" + id }

	if err := createPartition2346(f, "regional-partition", cfg("regional-us-central1"), 1000); status.Code(err) != codes.InvalidArgument {
		t.Errorf("a partition in a regional configuration = %v, want InvalidArgument", err)
	}
	if err := createPartition2346(f, "small-partition", cfg("nam3"), 500); status.Code(err) != codes.InvalidArgument {
		t.Errorf("a partition of 500 processing units = %v, want InvalidArgument", err)
	}
	if err := createPartition2346(f, "nam3-partition", cfg("nam3"), 1000); err != nil {
		t.Fatalf("a partition of one node in nam3: %v", err)
	}
	if err := createPartition2346(f, "nam3-again", cfg("nam3"), 1000); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("a second partition in nam3 = %v, want FailedPrecondition", err)
	}
	if err := createPartition2346(f, "eur3-partition", cfg("eur3"), 2000); err != nil {
		t.Fatalf("a partition of two nodes in eur3: %v", err)
	}
	op, err := f.inst.UpdateInstancePartition(ctx, &instancepb.UpdateInstancePartitionRequest{
		InstancePartition: &instancepb.InstancePartition{Name: f.instance + "/instancePartitions/eur3-partition",
			ComputeCapacity: &instancepb.InstancePartition_ProcessingUnits{ProcessingUnits: 500}},
		FieldMask: &fieldmaskpb.FieldMask{Paths: []string{"processing_units"}}})
	if err == nil {
		_, err = op.Wait(ctx)
	}
	if status.Code(err) != codes.InvalidArgument {
		t.Errorf("UpdateInstancePartition to 500 processing units = %v, want InvalidArgument", err)
	}

	ddl := func(sts ...string) error { return pgDDL2343(f, f.database, sts...) }
	if err := ddl(`CREATE PLACEMENT eu OPTIONS (instance_partition="eur3-partition", read_lease_regions="us-east1")`); status.Code(err) != codes.InvalidArgument {
		t.Errorf("read_lease_regions outside the partition's regions = %v, want InvalidArgument", err)
	}
	if err := ddl(`CREATE PLACEMENT eu OPTIONS (instance_partition="eur3-partition", read_lease_regions="europe-west4")`,
		"CREATE TABLE Singers (SingerId INT64 NOT NULL, SingerName STRING(1024), Location STRING(MAX) NOT NULL PLACEMENT KEY) PRIMARY KEY (SingerId)"); err != nil {
		t.Fatalf("CREATE PLACEMENT with read_lease_regions: %v", err)
	}
	got, err := f.db.GetDatabaseDdl(ctx, &databasepb.GetDatabaseDdlRequest{Database: f.database})
	if err != nil {
		t.Fatal(err)
	}
	if all := strings.Join(got.GetStatements(), "\n"); !strings.Contains(all, "read_lease_regions = 'europe-west4'") {
		t.Errorf("GetDatabaseDdl lacks the read_lease_regions:\n%s", all)
	}
	if err := ddl(`ALTER PLACEMENT eu SET OPTIONS (default_leader="europe-west4")`); status.Code(err) != codes.InvalidArgument {
		t.Errorf("ALTER PLACEMENT = %v, want InvalidArgument", err)
	}
	if err := ddl("CREATE SCHEMA sch"); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("a named schema in a database with placements = %v, want FailedPrecondition", err)
	}
	var many []string
	for i := 1; i < 50; i++ {
		many = append(many, fmt.Sprintf(`CREATE PLACEMENT p%02d OPTIONS (instance_partition="nam3-partition")`, i))
	}
	if err := ddl(many...); err != nil {
		t.Fatalf("49 more placements (50 in all): %v", err)
	}
	if err := ddl(`CREATE PLACEMENT p50 OPTIONS (instance_partition="nam3-partition")`); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("a 51st placement = %v, want FailedPrecondition", err)
	}
	if err := f.inst.DeleteInstancePartition(ctx, &instancepb.DeleteInstancePartitionRequest{Name: f.instance + "/instancePartitions/eur3-partition"}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("DeleteInstancePartition of a partition a placement uses = %v, want FailedPrecondition", err)
	}

	inc := &databasepb.BackupSchedule{
		Spec:              &databasepb.BackupScheduleSpec{ScheduleSpec: &databasepb.BackupScheduleSpec_CronSpec{CronSpec: &databasepb.CrontabSpec{Text: "0 */6 * * *"}}},
		RetentionDuration: durationpb.New(48 * time.Hour),
		BackupTypeSpec:    &databasepb.BackupSchedule_IncrementalBackupSpec{IncrementalBackupSpec: &databasepb.IncrementalBackupSpec{}}}
	if _, err := f.db.CreateBackupSchedule(ctx, &databasepb.CreateBackupScheduleRequest{Parent: f.database, BackupScheduleId: "inc", BackupSchedule: inc}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("an incremental backup schedule of a database with placements = %v, want FailedPrecondition", err)
	}
	bop, err := f.db.CreateBackup(ctx, &databasepb.CreateBackupRequest{Parent: f.instance, BackupId: "placebk",
		Backup: &databasepb.Backup{Database: f.database, ExpireTime: timestamppb.New(time.Now().Add(24 * time.Hour))}})
	if err == nil {
		_, err = bop.Wait(ctx)
	}
	if err != nil {
		t.Fatalf("a full backup of a database with placements: %v", err)
	}
	t.Cleanup(func() {
		_ = f.db.DeleteBackup(context.Background(), &databasepb.DeleteBackupRequest{Name: f.instance + "/backups/placebk"})
	})
	cop, err := f.db.CopyBackup(ctx, &databasepb.CopyBackupRequest{Parent: f.instance, BackupId: "placebk-copy", SourceBackup: f.instance + "/backups/placebk",
		ExpireTime: timestamppb.New(time.Now().Add(24 * time.Hour))})
	if err == nil {
		_, err = cop.Wait(ctx)
	}
	if status.Code(err) != codes.FailedPrecondition {
		t.Errorf("CopyBackup of a geo-partitioned database's backup = %v, want FailedPrecondition", err)
	}

	if err := ddl("DROP PLACEMENT eu"); err != nil {
		t.Fatalf("DROP PLACEMENT eu: %v", err)
	}
	if got, err := f.db.GetDatabaseDdl(ctx, &databasepb.GetDatabaseDdlRequest{Database: f.database}); err != nil || strings.Contains(strings.Join(got.GetStatements(), "\n"), "read_lease_regions") {
		t.Errorf("after DROP PLACEMENT, GetDatabaseDdl = %v, %v; want no read_lease_regions", got.GetStatements(), err)
	}
	// "You can't delete the instance partition if you use it in a backup"
	// (round 3): placebk lists it
	if err := f.db.DeleteBackup(ctx, &databasepb.DeleteBackupRequest{Name: f.instance + "/backups/placebk"}); err != nil {
		t.Fatal(err)
	}
	if err := f.inst.DeleteInstancePartition(ctx, &instancepb.DeleteInstancePartitionRequest{Name: f.instance + "/instancePartitions/eur3-partition"}); err != nil {
		t.Errorf("DeleteInstancePartition once no placement or backup uses it: %v", err)
	}
}

// TestSpannerPlacementTableTransactions2346 (#2346, round 2), GoogleSQL,
// through the official Go client: "If you use an INSERT or DELETE DML
// statement for a placement table, that statement must be the only
// statement in the transaction", and "The read-write transaction mode lets
// you reference only the primary keys of a placement table in the WHERE
// clause" (Geo-partitioning, Limitations, re-read 2026-12-02):
//   - an INSERT alone commits; an INSERT then an UPDATE, or a batch of
//     both, is refused and nothing is written;
//   - a read-write query whose WHERE names Location is refused; the same
//     query in a read-only transaction answers;
//   - partitioned DML moves the rows of one placement to another (Google's
//     way to replace a placement), after which the first is dropped.
//
// The Go client's experimental location-aware routing
// (GOOGLE_SPANNER_EXPERIMENTAL_LOCATION_API=true, which makes it fetch and
// follow FetchCacheUpdate's routing cache) is run against the same table:
// with one server, its writes and reads go where the client's do without it.
//
// covers: google.spanner.v1.Spanner/ExecuteSql, google.spanner.v1.Spanner/ExecuteBatchDml, google.spanner.v1.Spanner/BeginTransaction
func TestSpannerPlacementTableTransactions2346(t *testing.T) {
	f := newSpannerAdmin(t, "cb-place-tx", "placetxdb")
	ctx := f.ctx
	spannerEnterprisePlus(t, ctx, f.inst, f.instance)
	spannerPartition(t, f, "europe-partition", f.config())
	if err := pgDDL2343(f, f.database, `CREATE PLACEMENT europeplacement OPTIONS (instance_partition="europe-partition")`,
		`CREATE PLACEMENT asiaplacement OPTIONS (instance_partition="europe-partition")`,
		"CREATE TABLE Singers (SingerId INT64 NOT NULL, SingerName STRING(1024), Location STRING(MAX) NOT NULL PLACEMENT KEY) PRIMARY KEY (SingerId)"); err != nil {
		t.Fatalf("placements and a placement table: %v", err)
	}
	client, err := localclient.Spanner(ctx, f.database, spannerOpts(f.addr)...)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	insert := func(id int64, loc string) spanner.Statement {
		return spanner.Statement{SQL: "INSERT INTO Singers (SingerId, SingerName, Location) VALUES (@id, @name, @loc)",
			Params: map[string]any{"id": id, "name": fmt.Sprintf("singer %d", id), "loc": loc}}
	}
	rw := func(f func(ctx context.Context, tx *spanner.ReadWriteTransaction) error) error {
		_, err := client.ReadWriteTransaction(ctx, f)
		return err
	}

	if err := rw(func(ctx context.Context, tx *spanner.ReadWriteTransaction) error {
		_, err := tx.Update(ctx, insert(1, "europeplacement"))
		return err
	}); err != nil {
		t.Fatalf("an INSERT alone in its transaction: %v", err)
	}
	err = rw(func(ctx context.Context, tx *spanner.ReadWriteTransaction) error {
		if _, err := tx.Update(ctx, insert(2, "europeplacement")); err != nil {
			return err
		}
		_, err := tx.Update(ctx, spanner.Statement{SQL: "UPDATE Singers SET SingerName = 'renamed' WHERE SingerId = 1"})
		return err
	})
	if spanner.ErrCode(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "only statement") {
		t.Errorf("an INSERT then an UPDATE in one transaction = %v, want InvalidArgument (only statement)", err)
	}
	err = rw(func(ctx context.Context, tx *spanner.ReadWriteTransaction) error {
		_, err := tx.BatchUpdate(ctx, []spanner.Statement{insert(3, "europeplacement"), {SQL: "UPDATE Singers SET SingerName = 'renamed' WHERE SingerId = 1"}})
		return err
	})
	if spanner.ErrCode(err) != codes.InvalidArgument {
		t.Errorf("a batch of an INSERT and an UPDATE = %v, want InvalidArgument", err)
	}
	if got := placementRows(t, f, client, "SELECT SingerId FROM Singers ORDER BY SingerId"); got != `string_value:"1"` {
		t.Errorf("rows after the refused transactions = %s, want singer 1 alone", got)
	}

	nonKey := spanner.Statement{SQL: "SELECT SingerId FROM Singers WHERE Location = 'europeplacement'"}
	err = rw(func(ctx context.Context, tx *spanner.ReadWriteTransaction) error {
		return tx.Query(ctx, nonKey).Do(func(*spanner.Row) error { return nil })
	})
	if spanner.ErrCode(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "primary key") {
		t.Errorf("a read-write query whose WHERE names Location = %v, want InvalidArgument (primary key)", err)
	}
	if got := placementRows(t, f, client, nonKey.SQL); got != `string_value:"1"` {
		t.Errorf("the same query, read-only = %s, want singer 1", got)
	}
	if err := rw(func(ctx context.Context, tx *spanner.ReadWriteTransaction) error {
		_, err := tx.Update(ctx, spanner.Statement{SQL: "UPDATE Singers SET SingerName = 'by key' WHERE SingerId = 1"})
		return err
	}); err != nil {
		t.Errorf("an UPDATE by primary key: %v", err)
	}

	// Google's recipe to replace a placement: move its rows with
	// partitioned DML, then drop it.
	if _, err := client.PartitionedUpdate(ctx, spanner.Statement{SQL: "UPDATE Singers SET Location = 'asiaplacement' WHERE Location = 'europeplacement'"}); err != nil {
		t.Fatalf("partitioned DML moving the rows to another placement: %v", err)
	}
	if err := pgDDL2343(f, f.database, "DROP PLACEMENT europeplacement"); err != nil {
		t.Errorf("DROP PLACEMENT once its rows moved: %v", err)
	}

	// the Go client's location-aware routing, on the same table
	t.Setenv("GOOGLE_SPANNER_EXPERIMENTAL_LOCATION_API", "true")
	routed, err := localclient.Spanner(ctx, f.database, spannerOpts(f.addr)...)
	if err != nil {
		t.Fatal(err)
	}
	defer routed.Close()
	if _, err := routed.ReadWriteTransaction(ctx, func(ctx context.Context, tx *spanner.ReadWriteTransaction) error {
		_, err := tx.Update(ctx, insert(4, "asiaplacement"))
		return err
	}); err != nil {
		t.Fatalf("an INSERT through the location-aware client: %v", err)
	}
	row, err := routed.Single().ReadRow(ctx, "Singers", spanner.Key{int64(4)}, []string{"Location"})
	if err != nil {
		t.Fatalf("a read by key through the location-aware client: %v", err)
	}
	var loc string
	if err := row.Columns(&loc); err != nil || loc != "asiaplacement" {
		t.Errorf("the row read through the location-aware client = %q, %v", loc, err)
	}
	if _, err := routed.ReadWriteTransaction(ctx, func(ctx context.Context, tx *spanner.ReadWriteTransaction) error {
		if _, err := tx.Update(ctx, insert(5, "asiaplacement")); err != nil {
			return err
		}
		_, err := tx.Update(ctx, insert(6, "asiaplacement"))
		return err
	}); spanner.ErrCode(err) != codes.InvalidArgument {
		t.Errorf("two INSERTs through the location-aware client = %v, want InvalidArgument", err)
	}
}

// TestSpannerPostgreSQLPlacementsDatabaseSQL2346 (#2346, round 2): a
// PostgreSQL-dialect database through Google's database/sql driver for
// Spanner (github.com/googleapis/go-sql-spanner): CREATE PLACEMENT ... WITH
// (instance_partition=..., read_lease_regions=...) run as a statement,
// which GetDatabaseDdl prints back; an INSERT then another statement in one
// sql.Tx refused, an autocommit INSERT written; a read-write sql.Tx query
// whose WHERE names location refused, the same in a read-only sql.Tx
// answered; and partitioned DML (AUTOCOMMIT_DML_MODE
// PARTITIONED_NON_ATOMIC) moving rows between placements.
//
// covers: google.spanner.v1.Spanner/ExecuteStreamingSql
func TestSpannerPostgreSQLPlacementsDatabaseSQL2346(t *testing.T) {
	f := newSpannerAdmin(t, "cb-place-pgsql", "placepgsqlgsql")
	ctx := f.ctx
	spannerEnterprisePlus(t, ctx, f.inst, f.instance)
	spannerPartition(t, f, "eur3-partition", "projects/"+f.project+"/instanceConfigs/eur3")
	name := spannerPGDatabase(t, f, "placepgsql")
	instanceID := strings.TrimPrefix(f.instance, "projects/"+f.project+"/instances/")
	connector, err := spannerdriver.CreateConnector(spannerdriver.ConnectorConfig{
		Host: f.addr, Project: f.project, Instance: instanceID, Database: "placepgsql",
		Params: map[string]string{"usePlainText": "true"},
		Configurator: func(cfg *spanner.ClientConfig, opts *[]option.ClientOption) {
			*cfg = localclient.SpannerConfig(*cfg)
			*opts = append(*opts, spannerOpts(f.addr)...)
		}})
	if err != nil {
		t.Fatal(err)
	}
	db := sql.OpenDB(connector)
	defer db.Close()

	for _, st := range []string{
		"CREATE PLACEMENT europeplacement WITH (instance_partition='eur3-partition', read_lease_regions='europe-west4')",
		"CREATE PLACEMENT westplacement WITH (instance_partition='eur3-partition', default_leader='europe-west1')",
		"CREATE TABLE singers (singerid bigint PRIMARY KEY, singername varchar(1024), location varchar(1024) NOT NULL PLACEMENT KEY)",
	} {
		if _, err := db.ExecContext(ctx, st); err != nil {
			t.Fatalf("%s: %v", st, err)
		}
	}
	got, err := f.db.GetDatabaseDdl(ctx, &databasepb.GetDatabaseDdlRequest{Database: name})
	if err != nil {
		t.Fatal(err)
	}
	if all := strings.Join(got.GetStatements(), "\n"); !strings.Contains(all, "read_lease_regions = 'europe-west4'") {
		t.Errorf("GetDatabaseDdl lacks the read_lease_regions:\n%s", all)
	}

	ins := "INSERT INTO singers (singerid, singername, location) VALUES ($1, $2, $3)"
	if _, err := db.ExecContext(ctx, ins, 1, "Marc Richards", "europeplacement"); err != nil {
		t.Fatalf("an autocommit INSERT: %v", err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, ins, 2, "Catalina Smith", "europeplacement"); err != nil {
		t.Fatalf("an INSERT in a sql.Tx: %v", err)
	}
	if _, err := tx.ExecContext(ctx, "UPDATE singers SET singername = 'x' WHERE singerid = 1"); spanner.ErrCode(err) != codes.InvalidArgument {
		t.Errorf("a statement after an INSERT in a sql.Tx = %v, want InvalidArgument", err)
	}
	_ = tx.Rollback()

	scan := func(q interface {
		QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	}) ([]int64, error) {
		rows, err := q.QueryContext(ctx, "SELECT singerid FROM singers WHERE location = $1 ORDER BY singerid", "europeplacement")
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var ids []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				return nil, err
			}
			ids = append(ids, id)
		}
		return ids, rows.Err()
	}
	tx, err = db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := scan(tx); spanner.ErrCode(err) != codes.InvalidArgument {
		t.Errorf("a read-write sql.Tx query whose WHERE names location = %v, want InvalidArgument", err)
	}
	_ = tx.Rollback()
	ro, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if ids, err := scan(ro); err != nil || fmt.Sprint(ids) != "[1]" {
		t.Errorf("the same query in a read-only sql.Tx = %v, %v; want [1]", ids, err)
	}
	_ = ro.Commit()

	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.Raw(func(dc any) error {
		return dc.(spannerdriver.SpannerConn).SetAutocommitDMLMode(spannerdriver.PartitionedNonAtomic)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, "UPDATE singers SET location = 'westplacement' WHERE location = 'europeplacement'"); err != nil {
		t.Fatalf("partitioned DML moving rows between placements: %v", err)
	}
	var loc string
	if err := db.QueryRowContext(ctx, "SELECT location FROM singers WHERE singerid = 1").Scan(&loc); err != nil || loc != "westplacement" {
		t.Errorf("singer 1 after the partitioned DML = %q, %v; want westplacement", loc, err)
	}
}
