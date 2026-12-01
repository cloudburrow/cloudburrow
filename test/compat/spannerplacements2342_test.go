//go:build compat

package compat

import (
	"strings"
	"testing"

	"cloud.google.com/go/spanner"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"cloud.google.com/go/spanner/admin/instance/apiv1/instancepb"
	"github.com/cloudburrow/cloudburrow/internal/localclient"
	"google.golang.org/api/iterator"
)

// covers: google.spanner.v1.Spanner/ExecuteStreamingSql
//
// TestSpannerPlacementsInformationSchema (#2342): geo-partitioning
// placements, as Google's guide makes them
// (<https://docs.cloud.google.com/spanner/docs/create-manage-data-placements>,
// read 2026-11-30): on an Enterprise Plus instance with two instance
// partitions, CREATE PLACEMENT europeplacement and `nam8placement` (with a
// default leader) and a table with a PLACEMENT KEY column, through the
// official Go admin client. INFORMATION_SCHEMA.PLACEMENTS, read through the
// official Go client, lists the database's default placement (IS_DEFAULT)
// and both placements, and PLACEMENT_OPTIONS each one's instance_partition
// and default_leader (STRING(MAX)); after DROP PLACEMENT nam8placement only
// europeplacement and the default are left. The emulator keeps the
// statements but has neither view: the Spanner front answers them from the
// database's DDL.
func TestSpannerPlacementsInformationSchema(t *testing.T) {
	f := newSpannerAdmin(t, "cb-placements", "placementsdb")
	ctx := f.ctx
	spannerEnterprisePlus(t, ctx, f.inst, f.instance)
	for _, id := range []string{"europe-partition", "nam8-partition"} {
		op, err := f.inst.CreateInstancePartition(ctx, &instancepb.CreateInstancePartitionRequest{Parent: f.instance, InstancePartitionId: id,
			InstancePartition: &instancepb.InstancePartition{Name: f.instance + "/instancePartitions/" + id, Config: f.config(),
				DisplayName: id, ComputeCapacity: &instancepb.InstancePartition_NodeCount{NodeCount: 1}}})
		if err == nil {
			_, err = op.Wait(ctx)
		}
		if err != nil {
			t.Fatalf("CreateInstancePartition %s: %v", id, err)
		}
	}
	ddl := func(sts ...string) {
		t.Helper()
		op, err := f.db.UpdateDatabaseDdl(ctx, &databasepb.UpdateDatabaseDdlRequest{Database: f.database, Statements: sts})
		if err == nil {
			err = op.Wait(ctx)
		}
		if err != nil {
			t.Fatalf("UpdateDatabaseDdl %q: %v", sts, err)
		}
	}
	ddl(`CREATE PLACEMENT europeplacement OPTIONS (instance_partition="europe-partition")`,
		"CREATE PLACEMENT `nam8placement` OPTIONS (instance_partition=\"nam8-partition\", default_leader=\"us-west1\")",
		"CREATE TABLE Singers (SingerId INT64 NOT NULL, Location STRING(MAX) NOT NULL PLACEMENT KEY, Name STRING(MAX)) PRIMARY KEY (SingerId)")

	sp, err := localclient.Spanner(ctx, f.database, spannerOpts(f.addr)...)
	if err != nil {
		t.Fatal(err)
	}
	defer sp.Close()
	read := func(sql string) string {
		t.Helper()
		it := sp.Single().Query(ctx, spanner.Statement{SQL: sql})
		defer it.Stop()
		var rows []string
		for {
			r, err := it.Next()
			if err == iterator.Done {
				break
			}
			if err != nil {
				t.Fatalf("%s: %v", sql, err)
			}
			var cells []string
			for i := 0; i < r.Size(); i++ {
				var v spanner.GenericColumnValue
				if err := r.Column(i, &v); err != nil {
					t.Fatal(err)
				}
				cells = append(cells, strings.Trim(v.Value.String(), " "))
			}
			rows = append(rows, strings.Join(cells, " "))
		}
		return strings.Join(rows, "; ")
	}
	placements := "SELECT PLACEMENT_NAME, IS_DEFAULT FROM INFORMATION_SCHEMA.PLACEMENTS ORDER BY PLACEMENT_NAME"
	if got, want := read(placements), `string_value:"default" bool_value:true; string_value:"europeplacement" bool_value:false; `+
		`string_value:"nam8placement" bool_value:false`; got != want {
		t.Errorf("PLACEMENTS = %s\nwant %s", got, want)
	}
	options := "SELECT PLACEMENT_NAME, OPTION_NAME, OPTION_TYPE, OPTION_VALUE FROM INFORMATION_SCHEMA.PLACEMENT_OPTIONS ORDER BY PLACEMENT_NAME, OPTION_NAME"
	want := []string{
		`string_value:"europeplacement" string_value:"instance_partition" string_value:"STRING(MAX)" string_value:"europe-partition"`,
		`string_value:"nam8placement" string_value:"default_leader" string_value:"STRING(MAX)" string_value:"us-west1"`,
		`string_value:"nam8placement" string_value:"instance_partition" string_value:"STRING(MAX)" string_value:"nam8-partition"`,
	}
	if got := read(options); got != strings.Join(want, "; ") {
		t.Errorf("PLACEMENT_OPTIONS = %s\nwant %s", got, strings.Join(want, "; "))
	}
	// The join Google's import and export templates make
	// (InformationSchemaScanner.listPlacements).
	if got := read("SELECT p.placement_name, po.option_value FROM information_schema.placements AS p" +
		" LEFT JOIN information_schema.placement_options AS po ON p.placement_name = po.placement_name" +
		" WHERE po.option_name = 'instance_partition' ORDER BY p.placement_name"); got !=
		`string_value:"europeplacement" string_value:"europe-partition"; string_value:"nam8placement" string_value:"nam8-partition"` {
		t.Errorf("the placements joined to their partitions = %s", got)
	}

	ddl("DROP PLACEMENT nam8placement")
	if got, want := read(placements), `string_value:"default" bool_value:true; string_value:"europeplacement" bool_value:false`; got != want {
		t.Errorf("after DROP PLACEMENT, PLACEMENTS = %s\nwant %s", got, want)
	}
	if got := read(options); got != want[0] {
		t.Errorf("after DROP PLACEMENT, PLACEMENT_OPTIONS = %s\nwant %s", got, want[0])
	}
}
