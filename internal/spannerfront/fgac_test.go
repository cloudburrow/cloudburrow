package spannerfront

import (
	"context"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// fgacFront is a front whose database db has the role statements stmts.
func fgacFront(t *testing.T, stmts []string, pg bool) *Instances {
	t.Helper()
	s := &Instances{roleStmts: map[string][]string{}, sessionRoles: map[string]string{}}
	kept, err := applyRoles(nil, stmts, pg)
	if err != nil {
		t.Fatal(err)
	}
	s.roleStmts["projects/p/instances/i/databases/d"] = kept
	return s
}

const fgacDB = "projects/p/instances/i/databases/d"

func TestFGACPrivileges(t *testing.T) {
	s := fgacFront(t, []string{
		"CREATE ROLE hr_rep", "CREATE ROLE hr_manager", "CREATE ROLE pii",
		"GRANT SELECT(name, address) ON TABLE employees, contractors TO ROLE hr_rep",
		"GRANT ROLE hr_rep TO ROLE hr_manager",
		"GRANT INSERT, UPDATE(salary), DELETE ON TABLE employees TO ROLE hr_manager",
		"GRANT SELECT ON TABLE departments TO ROLE public",
		"GRANT SELECT ON CHANGE STREAM ordersStream TO ROLE pii",
		"GRANT EXECUTE ON TABLE FUNCTION READ_ordersStream TO ROLE pii",
		"GRANT ROLE spanner_sys_reader TO ROLE pii",
		"GRANT SELECT ON SEQUENCE seq TO ROLE pii",
		"GRANT UPDATE ON SEQUENCE seq TO ROLE hr_manager",
		"GRANT SELECT ON VIEW v TO ROLE pii",
		"GRANT USAGE ON SCHEMA sch TO ROLE pii",
		"GRANT SELECT ON TABLE sch.t TO ROLE pii",
	}, false)
	check := func(role string, acc []sqlAccess) error {
		p, err := s.privilegesOf(fgacDB, role, false)
		if err != nil {
			return err
		}
		return s.checkAccesses(context.Background(), "", p, acc, 0)
	}
	for _, c := range []struct {
		name string
		role string
		acc  []sqlAccess
		want codes.Code
	}{
		{"column granted", "hr_rep", []sqlAccess{{"TABLE", "employees", "name", "SELECT"}}, codes.OK},
		{"column not granted", "hr_rep", []sqlAccess{{"TABLE", "employees", "salary", "SELECT"}}, codes.PermissionDenied},
		{"count star on a column grant", "hr_rep", []sqlAccess{{"TABLE", "contractors", "", "SELECT"}}, codes.OK},
		{"inherited from a member role", "hr_manager", []sqlAccess{{"TABLE", "employees", "address", "SELECT"}}, codes.OK},
		{"own column update", "hr_manager", []sqlAccess{{"TABLE", "employees", "salary", "UPDATE"}}, codes.OK},
		{"update on another column", "hr_manager", []sqlAccess{{"TABLE", "employees", "name", "UPDATE"}}, codes.PermissionDenied},
		{"parent lacks child's privileges", "hr_rep", []sqlAccess{{"TABLE", "employees", "", "DELETE"}}, codes.PermissionDenied},
		{"public's privileges", "pii", []sqlAccess{{"TABLE", "departments", "id", "SELECT"}}, codes.OK},
		{"next value needs UPDATE", "pii", []sqlAccess{{"SEQUENCE", "seq", "", "get_next_sequence_value"}}, codes.PermissionDenied},
		{"next value with UPDATE", "hr_manager", []sqlAccess{{"SEQUENCE", "seq", "", "get_next_sequence_value"}}, codes.OK},
		{"sequence state with SELECT", "pii", []sqlAccess{{"SEQUENCE", "seq", "", "get_internal_sequence_state"}}, codes.OK},
		{"a GoogleSQL udf has no grant", "hr_rep", []sqlAccess{{"FUNCTION", "add_one", "", "EXECUTE"}}, codes.OK},
		{"named schema", "pii", []sqlAccess{{"TABLE", "sch.t", "c", "SELECT"}}, codes.OK},
		{"spanner_sys", "pii", []sqlAccess{{"TABLE", "SPANNER_SYS.QUERY_STATS_TOP_MINUTE", "TEXT", "SELECT"}}, codes.OK},
		{"spanner_sys denied", "hr_rep", []sqlAccess{{"TABLE", "SPANNER_SYS.QUERY_STATS_TOP_MINUTE", "TEXT", "SELECT"}}, codes.PermissionDenied},
		{"information_schema", "hr_rep", []sqlAccess{{"TABLE", "INFORMATION_SCHEMA.TABLES", "TABLE_NAME", "SELECT"}}, codes.OK},
		{"graph", "pii", []sqlAccess{{"GRAPH", "g", "", "SELECT"}}, codes.Unimplemented},
		{"insert mode alone", "hr_manager", []sqlAccess{{"TABLE", "employees", "", "INSERT_MODE:OR_UPDATE"}}, codes.OK},
	} {
		if got := status.Code(check(c.role, c.acc)); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
	if _, err := s.privilegesOf(fgacDB, "nobody", false); status.Code(err) != codes.NotFound {
		t.Errorf("unknown role: %v", err)
	}
	p, _ := s.privilegesOf(fgacDB, "hr_rep", false)
	err := p.denied("table", "employees")
	if want := "Role hr_rep does not have required privileges on table employees."; status.Convert(err).Message() != want {
		t.Errorf("message %q", status.Convert(err).Message())
	}
}

func TestFGACPostgreSQLRevokeColumn(t *testing.T) {
	s := fgacFront(t, []string{
		"CREATE ROLE Analyst",
		"GRANT SELECT(name, phone) ON TABLE singers TO analyst",
		"REVOKE SELECT(phone) ON TABLE singers FROM analyst",
		"GRANT USAGE ON SCHEMA sales TO analyst",
		"GRANT SELECT ON ALL TABLES IN SCHEMA sales TO analyst",
	}, true)
	p, err := s.privilegesOf(fgacDB, "analyst", true)
	if err != nil {
		t.Fatal(err)
	}
	if !p.has("SELECT", "TABLE", "public.singers", "NAME") {
		t.Error("name revoked with phone")
	}
	if p.has("SELECT", "TABLE", "singers", "phone") {
		t.Error("phone kept after its REVOKE")
	}
	if !p.has("SELECT", "TABLE", "sales.orders", "id") {
		t.Error("ALL TABLES IN SCHEMA not applied")
	}
	if p.has("SELECT", "TABLE", "orders", "id") {
		t.Error("ALL TABLES IN SCHEMA sales applied to public")
	}
	if _, err := s.privilegesOf(fgacDB, "Analyst", true); status.Code(err) != codes.NotFound {
		t.Errorf("PostgreSQL role names are exact once folded: %v", err)
	}
}

func TestFGACSplitSchema(t *testing.T) {
	for in, want := range map[string][2]string{"t": {"", "t"}, "public.t": {"", "t"}, "s.t": {"s", "t"}, "spanner.read_json_s": {"", "read_json_s"}} {
		sc, o := splitSchema(in, true)
		if sc != want[0] || o != want[1] {
			t.Errorf("%s: %q %q", in, sc, o)
		}
	}
	c := &fgacCatalog{changeStreams: map[string]string{"ordersstream": "OrdersStream"}}
	if got := c.changeStreamOf("READ_OrdersStream", false); got != "OrdersStream" {
		t.Errorf("gsql read function: %q", got)
	}
	if got := c.changeStreamOf("spanner.read_json_ordersstream", true); got != "OrdersStream" {
		t.Errorf("pg read function: %q", got)
	}
	if got := c.changeStreamOf("ML.PREDICT", false); got != "" {
		t.Errorf("not a read function: %q", got)
	}
}

func TestFGACInformationSchemaViews(t *testing.T) {
	s := fgacFront(t, []string{
		"CREATE ROLE hr_rep", "CREATE ROLE hr_manager", "CREATE ROLE other", "CREATE ROLE reader",
		"GRANT SELECT(Name) ON TABLE Employees TO ROLE hr_rep",
		"GRANT ROLE hr_rep TO ROLE hr_manager",
		"GRANT DELETE ON TABLE Employees TO ROLE hr_manager",
		"GRANT SELECT ON TABLE Secret TO ROLE other",
		"GRANT SELECT ON TABLE Public1 TO ROLE public",
		"GRANT SELECT ON CHANGE STREAM S TO ROLE hr_rep",
		"GRANT EXECUTE ON TABLE FUNCTION READ_S TO ROLE hr_rep",
		"GRANT ROLE spanner_info_reader TO ROLE reader",
	}, false)
	names := func(role, view, col string) []string {
		var out []string
		for _, r := range s.fgacInfoRows(fgacDB, role, view, false) {
			out = append(out, r[col].(string))
		}
		return out
	}
	if got := names("", "roles", "role_name"); len(got) != 7 {
		t.Errorf("ROLES for IAM = %v, want 4 roles and 3 system roles", got)
	}
	if got := strings.Join(names("hr_manager", "roles", "role_name"), ","); got != "hr_manager,hr_rep,public" {
		t.Errorf("ROLES for hr_manager = %s", got)
	}
	if got := names("reader", "roles", "role_name"); len(got) != 7 {
		t.Errorf("ROLES for a spanner_info_reader member = %v", got)
	}
	if got := strings.Join(names("hr_manager", "role_grantees", "grantee"), ","); got != "hr_manager" {
		t.Errorf("ROLE_GRANTEES for hr_manager = %s", got)
	}
	if got := strings.Join(names("hr_rep", "table_privileges", "table_name"), ","); got != "Employees,Public1" {
		t.Errorf("TABLE_PRIVILEGES for hr_rep = %s (the table its column grant is on, public's)", got)
	}
	if got := strings.Join(names("hr_manager", "role_table_grants", "grantee"), ","); got != "hr_manager" {
		t.Errorf("ROLE_TABLE_GRANTS for hr_manager = %s", got)
	}
	if got := strings.Join(names("hr_manager", "role_column_grants", "column_name"), ","); got != "Name" {
		t.Errorf("ROLE_COLUMN_GRANTS for hr_manager = %s", got)
	}
	if got := names("hr_manager", "change_stream_privileges", "change_stream_name"); len(got) != 0 {
		t.Errorf("CHANGE_STREAM_PRIVILEGES for hr_manager = %v, want only its own", got)
	}
	if got := strings.Join(names("hr_rep", "routine_privileges", "specific_name"), ","); got != "READ_S" {
		t.Errorf("ROUTINE_PRIVILEGES for hr_rep = %s", got)
	}
	if sql := fgacRowsSQL(fgacViewColumns[false]["roles"], nil, false); !strings.Contains(sql, "LIMIT 0") {
		t.Errorf("an empty view = %s", sql)
	}
	sql := fgacRowsSQL([]string{"role_name", "is_system"}, []map[string]any{{"role_name": "a'b", "is_system": true}}, false)
	if sql != `(SELECT 'a\'b' AS role_name, TRUE AS is_system)` {
		t.Errorf("rows = %s", sql)
	}
}

func TestFGACColumnGrantsForTheEmulator(t *testing.T) {
	got := forEmulator([]string{"CREATE ROLE r", "GRANT SELECT(a, b), SELECT, UPDATE(c) ON TABLE t TO ROLE r",
		"REVOKE SELECT(a) ON TABLE t FROM ROLE r"}, false)
	want := []string{"CREATE ROLE r", "GRANT SELECT, UPDATE ON TABLE t TO ROLE r", "REVOKE SELECT ON TABLE t FROM ROLE r"}
	if strings.Join(got, ";") != strings.Join(want, ";") {
		t.Errorf("forEmulator = %q", got)
	}
	if forEmulator([]string{"GRANT SELECT ON TABLE t TO ROLE r"}, false) != nil || forEmulator([]string{"GRANT SELECT(a) ON t TO r"}, true) != nil {
		t.Error("rewrote a statement the emulator takes")
	}
}
