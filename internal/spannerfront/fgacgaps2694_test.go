package spannerfront

import (
	"reflect"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TestGSQLRoleDDL2694: a GoogleSQL database's role statements as
// GetDatabaseDdl prints them: the privileges as they stand (no REVOKE),
// in GoogleSQL's documented form (TO ROLE, GRANT ROLE, ON VIEW).
func TestGSQLRoleDDL2694(t *testing.T) {
	views := func(o string) bool { return strings.EqualFold(o, "V") }
	for _, c := range []struct {
		name string
		kept []string
		want []string
	}{
		{"partial revoke", []string{"CREATE ROLE a", "CREATE ROLE b", "GRANT SELECT, INSERT ON TABLE t TO ROLE a, b", "REVOKE INSERT ON TABLE t FROM ROLE b"},
			[]string{"CREATE ROLE a", "CREATE ROLE b", "GRANT SELECT, INSERT ON TABLE t TO ROLE a", "GRANT SELECT ON TABLE t TO ROLE b"}},
		{"columns", []string{"CREATE ROLE hr", "GRANT SELECT(Name, Level), UPDATE(Location) ON TABLE Employees TO ROLE hr", "REVOKE SELECT(Level) ON TABLE Employees FROM ROLE hr"},
			[]string{"CREATE ROLE hr", "GRANT SELECT(Name), UPDATE(Location) ON TABLE Employees TO ROLE hr"}},
		{"view and other objects", []string{"CREATE ROLE r", "GRANT SELECT ON VIEW V TO ROLE r", "GRANT SELECT ON CHANGE STREAM cs TO ROLE r",
			"GRANT EXECUTE ON TABLE FUNCTION READ_cs TO ROLE r", "GRANT USAGE ON SCHEMA sch TO ROLE r"},
			[]string{"CREATE ROLE r", "GRANT SELECT ON VIEW V TO ROLE r", "GRANT SELECT ON CHANGE STREAM cs TO ROLE r",
				"GRANT EXECUTE ON TABLE FUNCTION READ_cs TO ROLE r", "GRANT USAGE ON SCHEMA sch TO ROLE r"}},
		{"memberships", []string{"CREATE ROLE a", "CREATE ROLE b", "GRANT ROLE a, spanner_info_reader TO ROLE b", "REVOKE ROLE spanner_info_reader FROM ROLE b"},
			[]string{"CREATE ROLE a", "CREATE ROLE b", "GRANT ROLE a TO ROLE b"}},
		{"reserved name", []string{"CREATE ROLE r", "GRANT SELECT ON TABLE `Order` TO ROLE r"},
			[]string{"CREATE ROLE r", "GRANT SELECT ON TABLE `Order` TO ROLE r"}},
		{"revoked whole", []string{"CREATE ROLE a", "GRANT SELECT ON TABLE t TO ROLE a", "REVOKE SELECT ON TABLE t FROM ROLE a"}, []string{"CREATE ROLE a"}},
	} {
		kept, err := applyRoles(nil, c.kept, false)
		if err != nil {
			t.Fatal(err)
		}
		if got := roleDDLAsItStands(kept, false, views); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s:\n got %q\nwant %q", c.name, got, c.want)
		}
	}
}

func testCatalog(pg bool) *roleCatalog {
	c := newRoleCatalog(pg)
	c.tables["Singers"], c.tables["sch.Albums"], c.views["SingerNames"] = true, true, true
	c.changeStreams["Stream1"], c.sequences["Seq1"], c.schemas["sch"] = true, true, true
	c.models["M"] = true
	c.columns["Singers"] = []string{"SingerId", "Name"}
	return c
}

// TestSchemaGrantsAreOneTime2694: ON ALL ... IN SCHEMA grants on the
// objects the schema has when it runs ("a one-time bulk grant"), and a
// GRANT or REVOKE names objects that exist.
func TestSchemaGrantsAreOneTime2694(t *testing.T) {
	got, err := expandSchemaGrants(testCatalog(false), []string{
		"CREATE ROLE r",
		"GRANT SELECT ON ALL TABLES IN SCHEMA DEFAULT TO ROLE r",
		"CREATE TABLE Later (Id INT64) PRIMARY KEY (Id)",
		"GRANT SELECT ON ALL CHANGE STREAMS IN SCHEMA DEFAULT TO ROLE r",
		"GRANT SELECT ON ALL VIEWS IN SCHEMA DEFAULT TO ROLE r",
		"GRANT SELECT ON ALL TABLES IN SCHEMA sch TO ROLE r",
		"GRANT SELECT, UPDATE ON ALL SEQUENCES IN SCHEMA DEFAULT TO ROLE r",
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"CREATE ROLE r", "GRANT SELECT ON TABLE Singers TO ROLE r", "CREATE TABLE Later (Id INT64) PRIMARY KEY (Id)",
		"GRANT SELECT ON CHANGE STREAM Stream1 TO ROLE r", "GRANT SELECT ON VIEW SingerNames TO ROLE r",
		"GRANT SELECT ON TABLE sch.Albums TO ROLE r", "GRANT SELECT, UPDATE ON SEQUENCE Seq1 TO ROLE r"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("expanded:\n got %q\nwant %q", got, want)
	}
	// a table created later is not covered
	s := fgacFront(t, got, false)
	p, err := s.privilegesOf(fgacDB, "r", false)
	if err != nil {
		t.Fatal(err)
	}
	if !p.has("SELECT", "TABLE", "Singers", "Name") || p.has("SELECT", "TABLE", "Later", "Id") {
		t.Errorf("SELECT on Singers %v (want true), on Later %v (want false)", p.has("SELECT", "TABLE", "Singers", "Name"), p.has("SELECT", "TABLE", "Later", "Id"))
	}
	// a schema with nothing in it grants nothing
	if got, _ := expandSchemaGrants(newRoleCatalog(false), []string{"GRANT SELECT ON ALL TABLES IN SCHEMA DEFAULT TO ROLE r"}, false); got[0] != "" {
		t.Errorf("empty schema: %q", got)
	}
	// PostgreSQL: ALL TABLES covers views too, names quoted when needed
	pg := newRoleCatalog(true)
	pg.tables["singers"], pg.views["Names"] = true, true
	got, err = expandSchemaGrants(pg, []string{"GRANT SELECT ON ALL TABLES IN SCHEMA public TO r"}, true)
	if err != nil || got[0] != `GRANT SELECT ON TABLE singers, "Names" TO r` {
		t.Errorf("PostgreSQL: %q %v", got, err)
	}

	for _, c := range []struct {
		pg   bool
		stmt string
		want codes.Code
	}{
		{false, "GRANT SELECT ON CHANGE STREAM Nope TO ROLE r", codes.NotFound},
		{false, "GRANT SELECT ON CHANGE STREAM stream1 TO ROLE r", codes.NotFound}, // the case it was created in
		{false, "GRANT SELECT ON CHANGE STREAM Stream1 TO ROLE r", codes.OK},
		{false, "GRANT EXECUTE ON TABLE FUNCTION READ_Stream1 TO ROLE r", codes.OK},
		{false, "GRANT EXECUTE ON TABLE FUNCTION READ_Nope TO ROLE r", codes.NotFound},
		{false, "GRANT EXECUTE ON TABLE FUNCTION read_Stream1 TO ROLE r", codes.NotFound},
		{false, "GRANT SELECT ON SEQUENCE Seq2 TO ROLE r", codes.NotFound},
		{false, "GRANT USAGE ON SCHEMA nope TO ROLE r", codes.NotFound},
		{false, "GRANT USAGE ON SCHEMA sch TO ROLE r", codes.OK},
		{false, "GRANT EXECUTE ON MODEL Other TO ROLE r", codes.NotFound},
		{false, "GRANT SELECT ON ALL TABLES IN SCHEMA nope TO ROLE r", codes.NotFound},
		{false, "REVOKE SELECT ON CHANGE STREAM Nope FROM ROLE r", codes.NotFound},
		{false, "CREATE CHANGE STREAM Nope FOR ALL\x00GRANT SELECT ON CHANGE STREAM Nope TO ROLE r", codes.OK},
	} {
		_, err := expandSchemaGrants(testCatalog(c.pg), strings.Split(c.stmt, "\x00"), c.pg)
		if got := status.Code(err); got != c.want {
			t.Errorf("%s: %v (%v), want %v", c.stmt, got, err, c.want)
		}
	}
	pgc := newRoleCatalog(true)
	pgc.changeStreams["cs"] = true
	for stmt, want := range map[string]codes.Code{
		"GRANT EXECUTE ON FUNCTION spanner.read_json_cs TO r":   codes.OK,
		"GRANT EXECUTE ON FUNCTION spanner.read_json_nope TO r": codes.NotFound,
		"GRANT SELECT ON CHANGE STREAM nope TO r":               codes.NotFound,
	} {
		if _, err := expandSchemaGrants(pgc, []string{stmt}, true); status.Code(err) != want {
			t.Errorf("PostgreSQL %s: %v, want %v", stmt, err, want)
		}
	}
}

// TestRoleColumnGrantsInherit2694: ROLE_COLUMN_GRANTS includes the SELECT,
// INSERT and UPDATE privileges a column inherits from its table.
func TestRoleColumnGrantsInherit2694(t *testing.T) {
	s := fgacFront(t, []string{"CREATE ROLE r", "GRANT SELECT, DELETE ON TABLE Singers TO ROLE r", "GRANT UPDATE(Name) ON TABLE Singers TO ROLE r"}, false)
	cols := func(tbl string) []string {
		if tbl == "Singers" {
			return []string{"SingerId", "Name"}
		}
		return nil
	}
	var got []string
	for _, row := range s.fgacInfoRows(fgacDB, "r", "role_column_grants", false, cols) {
		got = append(got, row["column_name"].(string)+":"+row["privilege_type"].(string))
	}
	want := "Name:SELECT,Name:UPDATE,SingerId:SELECT"
	if strings.Join(got, ",") != want {
		t.Errorf("ROLE_COLUMN_GRANTS = %v, want %s (no DELETE: a column has none)", got, want)
	}
}

// TestInfoSchemaRowFilterRewrite2694: each row-filtered view a query reads
// becomes a subquery of the rows the role may see, keeping the query's
// alias or the view's name.
func TestInfoSchemaRowFilterRewrite2694(t *testing.T) {
	cond := func(v string) string { return "c_" + v }
	for in, want := range map[string]string{
		"SELECT TABLE_NAME FROM INFORMATION_SCHEMA.TABLES WHERE TABLE_SCHEMA = ''":                               "SELECT TABLE_NAME FROM (SELECT * FROM INFORMATION_SCHEMA.TABLES WHERE c_tables) AS TABLES WHERE TABLE_SCHEMA = ''",
		"SELECT t.table_name FROM information_schema.tables t":                                                   "SELECT t.table_name FROM (SELECT * FROM information_schema.tables WHERE c_tables) t",
		"SELECT * FROM INFORMATION_SCHEMA.COLUMNS AS c JOIN INFORMATION_SCHEMA.INDEX_COLUMNS USING (TABLE_NAME)": "SELECT * FROM (SELECT * FROM INFORMATION_SCHEMA.COLUMNS WHERE c_columns) AS c JOIN (SELECT * FROM INFORMATION_SCHEMA.INDEX_COLUMNS WHERE c_index_columns) AS INDEX_COLUMNS USING (TABLE_NAME)",
		"SELECT * FROM INFORMATION_SCHEMA.TABLE_PRIVILEGES":                                                      "SELECT * FROM INFORMATION_SCHEMA.TABLE_PRIVILEGES",
		"SELECT * FROM INFORMATION_SCHEMA.CHANGE_STREAM_TABLES":                                                  "SELECT * FROM (SELECT * FROM INFORMATION_SCHEMA.CHANGE_STREAM_TABLES WHERE c_change_stream_tables) AS CHANGE_STREAM_TABLES",
	} {
		if got := rewriteInfoViews(in, cond); got != want {
			t.Errorf("%s:\n got %s\nwant %s", in, got, want)
		}
	}
}

// TestGraphFallback2694: a graph query the front cannot write as SQL needs
// SELECT on each element table's keys and property columns.
func TestGraphFallback2694(t *testing.T) {
	g := &graphMeta{Name: "G"}
	n := graphElement{Name: "Person", BaseTableName: "Person", KeyColumns: []string{"id"}}
	n.PropertyDefs = append(n.PropertyDefs, struct {
		Name string `json:"propertyDeclarationName"`
		SQL  string `json:"valueExpressionSql"`
	}{"name", "name"}, struct {
		Name string `json:"propertyDeclarationName"`
		SQL  string `json:"valueExpressionSql"`
	}{"upper", "UPPER(name)"})
	g.NodeTables = []graphElement{n}
	acc := graphFallback([]string{"g"}, map[string]*graphMeta{"g": g})
	var got []string
	for _, a := range acc {
		got = append(got, a.kind+" "+a.object+"."+a.column+" "+a.privilege)
	}
	if strings.Join(got, "; ") != "TABLE Person.id SELECT; TABLE Person.name SELECT" {
		t.Errorf("graph accesses = %q", got)
	}
	s := fgacFront(t, []string{"CREATE ROLE r", "CREATE ROLE k", "GRANT SELECT ON TABLE Person TO ROLE r", "GRANT SELECT(id) ON TABLE Person TO ROLE k"}, false)
	for role, want := range map[string]codes.Code{"r": codes.OK, "k": codes.PermissionDenied} {
		p, _ := s.privilegesOf(fgacDB, role, false)
		var err error
		for _, a := range acc {
			if err == nil {
				err = s.checkTableAccess(p, a)
			}
		}
		if status.Code(err) != want {
			t.Errorf("%s: %v, want %v", role, err, want)
		}
	}
}

// TestGSQLSchemaGrantsForTheEmulator2694: the emulator's GoogleSQL parser
// refuses ON SCHEMA and ON ALL ... IN SCHEMA, so it is given the expanded
// statements, or a membership in public when there are none.
func TestGSQLSchemaGrantsForTheEmulator2694(t *testing.T) {
	stmts := []string{"CREATE ROLE r", "GRANT USAGE ON SCHEMA sch TO ROLE r", "GRANT SELECT ON ALL TABLES IN SCHEMA sch TO ROLE r",
		"GRANT SELECT ON ALL CHANGE STREAMS IN SCHEMA sch TO ROLE r"}
	each, err := expandSchemaGrantsEach(testCatalog(false), stmts, false)
	if err != nil {
		t.Fatal(err)
	}
	got := gsqlForEmulator(stmts, each)
	want := []string{"CREATE ROLE r", "GRANT ROLE public TO ROLE r", "GRANT SELECT ON TABLE sch.Albums TO ROLE r", "GRANT ROLE public TO ROLE r"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("for the emulator:\n got %q\nwant %q", got, want)
	}
	if gsqlForEmulator([]string{"GRANT SELECT ON TABLE t TO ROLE r"}, nil) != nil {
		t.Error("rewrote a statement the emulator takes")
	}
}
