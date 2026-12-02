package spannerfront

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"cloud.google.com/go/spanner/apiv1/spannerpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestWithInfoSchemaColumns(t *testing.T) {
	s := &Instances{}
	ctx := context.Background()
	// DataflowTemplates' InformationSchemaScanner.listColumnOptionsSQL.
	q := "SELECT t.table_schema, t.table_name, t.column_name, t.option_name, t.option_type, t.option_value, t.is_inherited" +
		" FROM information_schema.column_options AS t WHERE t.table_schema NOT IN ('INFORMATION_SCHEMA', 'SPANNER_SYS')"
	req := &spannerpb.ExecuteSqlRequest{Session: "projects/p/instances/i/databases/d/sessions/s", Sql: q}
	refused := status.Error(codes.InvalidArgument, "Name is_inherited not found inside t [at 1:101]")
	r, ok := s.withInfoSchemaColumns(ctx, req, refused)
	want := "SELECT t.table_schema, t.table_name, t.column_name, t.option_name, t.option_type, t.option_value, t.is_inherited" +
		" FROM (SELECT *, FALSE AS is_inherited FROM information_schema.column_options) AS t WHERE t.table_schema NOT IN ('INFORMATION_SCHEMA', 'SPANNER_SYS')"
	if !ok || r.GetSql() != want {
		t.Fatalf("rewritten = %v %q; want %q", ok, r.GetSql(), want)
	}
	if req.GetSql() != q {
		t.Error("the request was changed in place")
	}
	lg := &spannerpb.ExecuteSqlRequest{Sql: "SELECT t.locality_group_name, t.is_inherited FROM INFORMATION_SCHEMA.LOCALITY_GROUP_OPTIONS AS t"}
	if r, ok := s.withInfoSchemaColumns(ctx, lg, status.Error(codes.InvalidArgument, "column t.is_inherited does not exist")); !ok ||
		r.GetSql() != "SELECT t.locality_group_name, t.is_inherited FROM (SELECT *, FALSE AS is_inherited FROM INFORMATION_SCHEMA.LOCALITY_GROUP_OPTIONS) AS t" {
		t.Errorf("locality groups rewritten = %v %q", ok, r.GetSql())
	}
	// listTableOptionsSQL: the emulator has no TABLE_OPTIONS.
	to := &spannerpb.ExecuteSqlRequest{Sql: "SELECT t.table_schema, t.table_name, t.option_name, t.option_type, t.option_value" +
		" FROM information_schema.table_options AS t WHERE t.table_schema NOT IN ('INFORMATION_SCHEMA', 'SPANNER_SYS')"}
	if r, ok := s.withInfoSchemaColumns(ctx, to, status.Error(codes.InvalidArgument, "Table not found: information_schema.table_options [at 1:88]")); !ok ||
		r.GetSql() != "SELECT t.table_schema, t.table_name, t.option_name, t.option_type, t.option_value FROM (SELECT CAST(NULL AS STRING) AS table_catalog,"+
			" CAST(NULL AS STRING) AS table_schema, CAST(NULL AS STRING) AS table_name, CAST(NULL AS STRING) AS option_name,"+
			" CAST(NULL AS STRING) AS option_type, CAST(NULL AS STRING) AS option_value LIMIT 0) AS t WHERE t.table_schema NOT IN ('INFORMATION_SCHEMA', 'SPANNER_SYS')" {
		t.Errorf("table options rewritten = %v %q", ok, r.GetSql())
	}
	// listPlacements joins two views the emulator lacks: refused for each.
	pl := &spannerpb.ExecuteSqlRequest{Sql: "SELECT p.placement_name, p.is_default, po.option_name FROM information_schema.placements AS p" +
		" LEFT JOIN information_schema.placement_options AS po ON p.placement_name = po.placement_name"}
	r1, ok := s.withInfoSchemaColumns(ctx, pl, status.Error(codes.InvalidArgument, "Table not found: information_schema.placements [at 1:70]"))
	if !ok {
		t.Fatal("placements not rewritten")
	}
	r2, ok := s.withInfoSchemaColumns(ctx, r1, status.Error(codes.InvalidArgument, "Table not found: information_schema.placement_options [at 1:200]"))
	if want := "SELECT p.placement_name, p.is_default, po.option_name FROM (SELECT CAST(NULL AS STRING) AS placement_name, CAST(NULL AS BOOL) AS is_default LIMIT 0) AS p" +
		" LEFT JOIN (SELECT CAST(NULL AS STRING) AS placement_name, CAST(NULL AS STRING) AS option_name, CAST(NULL AS STRING) AS option_type," +
		" CAST(NULL AS STRING) AS option_value LIMIT 0) AS po ON p.placement_name = po.placement_name"; !ok || r2.GetSql() != want {
		t.Errorf("placements rewritten = %v %q; want %q", ok, r2.GetSql(), want)
	}
	if _, ok := s.withInfoSchemaColumns(ctx, to, status.Error(codes.InvalidArgument, "Table not found: information_schema.nope")); ok {
		t.Error("an unknown view was rewritten")
	}
	for name, c := range map[string]struct {
		sql string
		err error
	}{
		"no error":           {q, nil},
		"another code":       {q, status.Error(codes.NotFound, "Name is_inherited not found inside t")},
		"another column":     {q, status.Error(codes.InvalidArgument, "Name nope not found inside t")},
		"another view":       {"SELECT is_inherited FROM information_schema.columns", refused},
		"not a status error": {q, errors.New("Name is_inherited not found inside t")},
	} {
		if _, ok := s.withInfoSchemaColumns(ctx, &spannerpb.ExecuteSqlRequest{Sql: c.sql}, c.err); ok {
			t.Errorf("%s: rewritten", name)
		}
	}
}

// TestPlacementsFromDDL (#2342): the placements CREATE PLACEMENT made, in
// the emulator's DDL form and Google's two examples
// (<https://docs.cloud.google.com/spanner/docs/create-manage-data-placements>),
// then the database's default placement first.
func TestPlacementsFromDDL(t *testing.T) {
	ddl := []string{
		"CREATE TABLE Singers (\n  SingerId INT64 NOT NULL,\n) PRIMARY KEY(SingerId)",
		"CREATE PLACEMENT europeplacement OPTIONS ( instance_partition = 'europe-partition' )",
		"CREATE PLACEMENT `nam8placement` OPTIONS (instance_partition=\"nam8-partition\", default_leader=\"us-west1\")",
		"CREATE PLACEMENT apac WITH (default_leader='asia-east1', instance_partition='it''s')",
		"CREATE PLACEMENT bare",
	}
	got := placementsFromDDL(ddl)
	want := []placement{
		{name: "default", isDefault: true},
		{name: "europeplacement", options: [][2]string{{"instance_partition", "europe-partition"}}},
		{name: "nam8placement", options: [][2]string{{"instance_partition", "nam8-partition"}, {"default_leader", "us-west1"}}},
		{name: "apac", options: [][2]string{{"instance_partition", "it's"}, {"default_leader", "asia-east1"}}},
		{name: "bare"},
	}
	if len(got) != len(want) {
		t.Fatalf("placements = %+v; want %+v", got, want)
	}
	for i := range want {
		if got[i].name != want[i].name || got[i].isDefault != want[i].isDefault || fmt.Sprint(got[i].options) != fmt.Sprint(want[i].options) {
			t.Errorf("placement %d = %+v; want %+v", i, got[i], want[i])
		}
	}
	if ps := placementsFromDDL([]string{"CREATE TABLE T (K INT64) PRIMARY KEY (K)"}); ps != nil {
		t.Errorf("a database without placements has %+v; want none (no default placement either)", ps)
	}
}

func TestPlacementViewSQL(t *testing.T) {
	ps := []placement{{name: "default", isDefault: true}, {name: "eu", options: [][2]string{{"instance_partition", "eu-p"}, {"default_leader", "europe-west1"}}}}
	if got, want := placementViewSQL(ps, "placements", false),
		"(SELECT 'default' AS placement_name, TRUE AS is_default UNION ALL SELECT 'eu' AS placement_name, FALSE AS is_default)"; got != want {
		t.Errorf("placements = %q; want %q", got, want)
	}
	if got, want := placementViewSQL(ps, "placement_options", false),
		"(SELECT 'eu' AS placement_name, 'instance_partition' AS option_name, 'STRING(MAX)' AS option_type, 'eu-p' AS option_value"+
			" UNION ALL SELECT 'eu' AS placement_name, 'default_leader' AS option_name, 'STRING(MAX)' AS option_type, 'europe-west1' AS option_value)"; got != want {
		t.Errorf("placement options = %q; want %q", got, want)
	}
	if got, want := placementViewSQL(ps[:1], "placements", true), "(SELECT 'default' AS placement_name, 'YES' AS is_default)"; got != want {
		t.Errorf("PostgreSQL placements = %q; want %q", got, want)
	}
	if got := placementViewSQL(ps[:1], "placement_options", false); got != "" {
		t.Errorf("the default placement's options = %q; want none", got)
	}
	if got, want := sqlString(`a'b\c`, false), `'a\'b\\c'`; got != want {
		t.Errorf("GoogleSQL literal = %s; want %s", got, want)
	}
	if got, want := sqlString(`a'b`, true), `'a''b'`; got != want {
		t.Errorf("PostgreSQL literal = %s; want %s", got, want)
	}
}
