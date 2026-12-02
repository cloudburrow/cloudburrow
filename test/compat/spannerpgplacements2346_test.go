//go:build compat

package compat

import (
	"context"
	"strings"
	"testing"

	"cloud.google.com/go/spanner"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"cloud.google.com/go/spanner/admin/instance/apiv1/instancepb"
	"github.com/cloudburrow/cloudburrow/internal/localclient"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// spannerPartition creates the instance partition id of f's instance in
// the configuration config.
func spannerPartition(t *testing.T, f *spannerAdminFixture, id, config string) {
	t.Helper()
	op, err := f.inst.CreateInstancePartition(f.ctx, &instancepb.CreateInstancePartitionRequest{Parent: f.instance, InstancePartitionId: id,
		InstancePartition: &instancepb.InstancePartition{Name: f.instance + "/instancePartitions/" + id, Config: config,
			DisplayName: id, ComputeCapacity: &instancepb.InstancePartition_NodeCount{NodeCount: 1}}})
	if err == nil {
		_, err = op.Wait(f.ctx)
	}
	if err != nil {
		t.Fatalf("CreateInstancePartition %s: %v", id, err)
	}
}

// placementRows is the rows sql answers on client, each row's columns
// joined by spaces and the rows by "; ".
func placementRows(t *testing.T, f *spannerAdminFixture, client *spanner.Client, sql string) string {
	t.Helper()
	var rows []string
	err := client.Single().Query(f.ctx, spanner.Statement{SQL: sql}).Do(func(r *spanner.Row) error {
		var cells []string
		for i := 0; i < r.Size(); i++ {
			var v spanner.GenericColumnValue
			if err := r.Column(i, &v); err != nil {
				return err
			}
			cells = append(cells, strings.Trim(v.Value.String(), " "))
		}
		rows = append(rows, strings.Join(cells, " "))
		return nil
	})
	if err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return strings.Join(rows, "; ")
}

// TestSpannerPostgreSQLPlacements (#2346): geo-partitioning in a
// PostgreSQL-dialect database, as Google's guide makes it (Create and manage
// data placements, PostgreSQL tabs, re-read 2026-11-30), through the
// official Go admin and data clients:
//   - CREATE PLACEMENT is refused below the Enterprise Plus edition ("This
//     feature is available with the Spanner Enterprise Plus edition"), and
//     for an instance partition the instance doesn't have;
//   - a default_leader must be one of the read-write regions of the
//     partition's multi-region configuration;
//   - CREATE PLACEMENT europeplacement WITH (instance_partition=...), one
//     with a default_leader, and a table with "location varchar(1024) NOT
//     NULL PLACEMENT KEY" are accepted (Google's emulator answered "syntax
//     error at or near PLACEMENT") and kept in GetDatabaseDdl;
//   - information_schema.placements lists them and table_constraints the
//     PLACEMENT KEY constraint;
//   - rows go to a placement, to default, or are refused for a placement
//     that doesn't exist; an UPDATE moves a row;
//   - DROP PLACEMENT is refused while a row is in the placement, with
//     Google's message, and succeeds once the rows are gone.
//
// covers: google.spanner.admin.database.v1.DatabaseAdmin/UpdateDatabaseDdl
func TestSpannerPostgreSQLPlacements(t *testing.T) {
	f := newSpannerAdmin(t, "cb-pgplace", "pgplacegsql")
	ctx := f.ctx
	db := spannerPGDatabase(t, f, "pgplace")
	europe := "CREATE PLACEMENT europeplacement WITH (instance_partition='europe-partition')"

	if err := pgDDL2343(f, db, europe); status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "ENTERPRISE_PLUS") {
		t.Errorf("CREATE PLACEMENT on a Standard instance = %v, want FailedPrecondition naming ENTERPRISE_PLUS", err)
	}
	spannerEnterprisePlus(t, ctx, f.inst, f.instance)
	if err := pgDDL2343(f, db, europe); status.Code(err) != codes.NotFound {
		t.Errorf("CREATE PLACEMENT for a partition the instance doesn't have = %v, want NotFound", err)
	}
	spannerPartition(t, f, "europe-partition", f.config())
	spannerPartition(t, f, "nam3-partition", "projects/"+f.project+"/instanceConfigs/nam3")
	if err := pgDDL2343(f, db, "CREATE PLACEMENT nam3placement WITH (instance_partition='nam3-partition', default_leader='europe-west1')"); status.Code(err) != codes.InvalidArgument {
		t.Errorf("a default_leader outside the partition's read-write regions = %v, want InvalidArgument", err)
	}
	if err := pgDDL2343(f, db, europe,
		"CREATE PLACEMENT nam3placement WITH (instance_partition='nam3-partition', default_leader='us-east4')",
		"CREATE TABLE singers (singerid bigint PRIMARY KEY, singername varchar(1024), location varchar(1024) NOT NULL PLACEMENT KEY)"); err != nil {
		t.Fatalf("CREATE PLACEMENT and a PLACEMENT KEY table in a PostgreSQL database: %v", err)
	}
	got, err := f.db.GetDatabaseDdl(ctx, &databasepb.GetDatabaseDdlRequest{Database: db})
	if err != nil {
		t.Fatal(err)
	}
	all := strings.Join(got.GetStatements(), "\n")
	for _, want := range []string{"CREATE PLACEMENT europeplacement WITH (instance_partition='europe-partition')",
		"CREATE PLACEMENT nam3placement WITH (instance_partition='nam3-partition', default_leader='us-east4')",
		"location character varying(1024) NOT NULL PLACEMENT KEY"} {
		if !strings.Contains(all, want) {
			t.Errorf("GetDatabaseDdl lacks %q:\n%s", want, all)
		}
	}

	client, err := localclient.Spanner(ctx, db, spannerOpts(f.addr)...)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if got, want := placementRows(t, f, client, "SELECT placement_name FROM information_schema.placements ORDER BY placement_name"),
		`string_value:"default"; string_value:"europeplacement"; string_value:"nam3placement"`; got != want {
		t.Errorf("information_schema.placements = %s\nwant %s", got, want)
	}
	if got, want := placementRows(t, f, client, "SELECT table_name, constraint_type FROM information_schema.table_constraints WHERE constraint_type = 'PLACEMENT KEY'"),
		`string_value:"singers" string_value:"PLACEMENT KEY"`; got != want {
		t.Errorf("table_constraints' PLACEMENT KEY = %s\nwant %s", got, want)
	}

	cols := []string{"singerid", "singername", "location"}
	if _, err := client.Apply(ctx, []*spanner.Mutation{
		spanner.Insert("singers", cols, []any{int64(1), "Marc Richards", "europeplacement"}),
		spanner.Insert("singers", cols, []any{int64(2), "Catalina Smith", "nam3placement"}),
		spanner.Insert("singers", cols, []any{int64(3), "Alice Trentor", "default"}),
	}); err != nil {
		t.Fatalf("writing rows to the placements and to default: %v", err)
	}
	if _, err := client.Apply(ctx, []*spanner.Mutation{spanner.Insert("singers", cols, []any{int64(4), "Lea Martin", "asiaplacement"})}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("a row for a placement that doesn't exist = %v, want InvalidArgument", err)
	}
	// "UPDATE ... SET location='asiaplacement'" moves a row; here to nam3.
	if _, err := client.ReadWriteTransaction(ctx, func(ctx context.Context, tx *spanner.ReadWriteTransaction) error {
		_, err := tx.Update(ctx, spanner.Statement{SQL: "UPDATE singers SET location = 'nam3placement' WHERE singerid = 1"})
		return err
	}); err != nil {
		t.Fatalf("moving a row to another placement: %v", err)
	}
	if got, want := placementRows(t, f, client, "SELECT singerid, location FROM singers ORDER BY singerid"),
		`string_value:"1" string_value:"nam3placement"; string_value:"2" string_value:"nam3placement"; string_value:"3" string_value:"default"`; got != want {
		t.Errorf("rows = %s\nwant %s", got, want)
	}

	// europeplacement is empty now: it can be dropped. nam3placement has
	// rows: it can't, until they are deleted.
	if err := pgDDL2343(f, db, "DROP PLACEMENT europeplacement"); err != nil {
		t.Errorf("DROP PLACEMENT of an empty placement: %v", err)
	}
	err = pgDDL2343(f, db, "DROP PLACEMENT nam3placement")
	if want := "Placement nam3placement can't be dropped because it is in use by placement table singers."; err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("DROP PLACEMENT of a placement with rows = %v, want %q", err, want)
	}
	if _, err := client.Apply(ctx, []*spanner.Mutation{spanner.Delete("singers", spanner.KeySetFromKeys(spanner.Key{int64(1)}, spanner.Key{int64(2)}))}); err != nil {
		t.Fatal(err)
	}
	if err := pgDDL2343(f, db, "DROP PLACEMENT nam3placement"); err != nil {
		t.Errorf("DROP PLACEMENT once its rows are deleted: %v", err)
	}
	if got := placementRows(t, f, client, "SELECT placement_name FROM information_schema.placements ORDER BY placement_name"); got != "" {
		t.Errorf("with no placement left, information_schema.placements = %s, want none", got)
	}
}

// TestSpannerPlacementRoutingMetadataAndKeys (#2346), GoogleSQL: the
// per_placement_routing_metadata database option ("ALTER DATABASE
// DATABASE_NAME SET OPTIONS (per_placement_routing_metadata =
// METADATA_BOOLEAN)", Google's prerequisite, which the emulator refused as
// unknown) is set before any placement and refused after one ("Setting this
// option fails if there are already existing data placements"); a CREATE
// PLACEMENT is refused below Enterprise Plus; TABLE_CONSTRAINTS lists the
// PLACEMENT KEY; a row may name the default placement; DROP PLACEMENT is
// refused while a row is in it.
//
// covers: google.spanner.admin.database.v1.DatabaseAdmin/GetDatabaseDdl
func TestSpannerPlacementRoutingMetadataAndKeys(t *testing.T) {
	f := newSpannerAdmin(t, "cb-placekeys", "placekeysdb")
	ctx := f.ctx
	id := f.database[strings.LastIndex(f.database, "/")+1:]
	if err := pgDDL2343(f, f.database, "ALTER DATABASE `"+id+"` SET OPTIONS (per_placement_routing_metadata = true)"); err != nil {
		t.Fatalf("per_placement_routing_metadata before any placement: %v", err)
	}
	got, err := f.db.GetDatabaseDdl(ctx, &databasepb.GetDatabaseDdlRequest{Database: f.database})
	if err != nil || !strings.Contains(strings.Join(got.GetStatements(), "\n"), "per_placement_routing_metadata = true") {
		t.Errorf("GetDatabaseDdl = %v, %v; want per_placement_routing_metadata = true", got.GetStatements(), err)
	}
	place := `CREATE PLACEMENT europeplacement OPTIONS (instance_partition="europe-partition")`
	if err := pgDDL2343(f, f.database, place); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("CREATE PLACEMENT on a Standard instance = %v, want FailedPrecondition", err)
	}
	spannerEnterprisePlus(t, ctx, f.inst, f.instance)
	spannerPartition(t, f, "europe-partition", f.config())
	if err := pgDDL2343(f, f.database, place,
		"CREATE TABLE Singers (SingerId INT64 NOT NULL, SingerName STRING(1024), Location STRING(MAX) NOT NULL PLACEMENT KEY) PRIMARY KEY (SingerId)"); err != nil {
		t.Fatalf("CREATE PLACEMENT and a PLACEMENT KEY table: %v", err)
	}
	if err := pgDDL2343(f, f.database, "ALTER DATABASE `"+id+"` SET OPTIONS (per_placement_routing_metadata = false)"); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("per_placement_routing_metadata with a placement = %v, want FailedPrecondition", err)
	}

	client, err := localclient.Spanner(ctx, f.database, spannerOpts(f.addr)...)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if got, want := placementRows(t, f, client, "SELECT TABLE_NAME, CONSTRAINT_TYPE, ENFORCED FROM INFORMATION_SCHEMA.TABLE_CONSTRAINTS WHERE CONSTRAINT_TYPE = 'PLACEMENT KEY'"),
		`string_value:"Singers" string_value:"PLACEMENT KEY" string_value:"YES"`; got != want {
		t.Errorf("TABLE_CONSTRAINTS' PLACEMENT KEY = %s\nwant %s", got, want)
	}
	cols := []string{"SingerId", "SingerName", "Location"}
	if _, err := client.Apply(ctx, []*spanner.Mutation{
		spanner.Insert("Singers", cols, []any{int64(1), "Marc Richards", "europeplacement"}),
		spanner.Insert("Singers", cols, []any{int64(2), "Catalina Smith", "default"}),
	}); err != nil {
		t.Fatalf("rows in a placement and in default: %v", err)
	}
	err = pgDDL2343(f, f.database, "DROP PLACEMENT europeplacement")
	if want := "Placement europeplacement can't be dropped because it is in use by placement table Singers."; status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), want) {
		t.Errorf("DROP PLACEMENT with a row in it = %v, want FailedPrecondition %q", err, want)
	}
	if _, err := client.Apply(ctx, []*spanner.Mutation{spanner.Delete("Singers", spanner.Key{int64(1)})}); err != nil {
		t.Fatal(err)
	}
	if err := pgDDL2343(f, f.database, "DROP PLACEMENT europeplacement"); err != nil {
		t.Errorf("DROP PLACEMENT once its row is deleted: %v", err)
	}
}
