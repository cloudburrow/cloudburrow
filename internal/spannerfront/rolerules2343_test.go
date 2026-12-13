package spannerfront

import (
	"fmt"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TestCheckRoleRules (#2343): Google's rules for role statements, which
// the emulator does not enforce: names, the reserved names, duplicates,
// the 100-role limit, system roles that can't be dropped, and grants that
// name roles the database does not have.
func TestCheckRoleRules(t *testing.T) {
	var hundred []string
	for i := range maxRoles {
		hundred = append(hundred, fmt.Sprintf("CREATE ROLE r%d", i))
	}
	for _, c := range []struct {
		name  string
		pg    bool
		kept  []string
		stmts []string
		err   codes.Code
	}{
		{"pg ok", true, nil, []string{"CREATE ROLE a", "GRANT SELECT ON TABLE t TO a", "GRANT a, spanner_info_reader TO public"}, codes.OK},
		{"gsql ok", false, nil, []string{"CREATE ROLE a", "GRANT SELECT ON TABLE t TO ROLE a", "GRANT ROLE a TO ROLE public"}, codes.OK},
		{"hyphen", true, nil, []string{`CREATE ROLE "has-hyphen"`}, codes.InvalidArgument},
		{"leading underscore", false, nil, []string{"CREATE ROLE _x"}, codes.InvalidArgument},
		{"129 characters", true, nil, []string{"CREATE ROLE a" + strings.Repeat("b", 128)}, codes.InvalidArgument},
		{"128 characters", true, nil, []string{"CREATE ROLE a" + strings.Repeat("b", 127)}, codes.OK},
		{"gsql public", false, nil, []string{"CREATE ROLE PUBLIC"}, codes.InvalidArgument},
		{"gsql spanner_", false, nil, []string{"CREATE ROLE spanner_x"}, codes.FailedPrecondition},
		{"pg pg_", true, nil, []string{"CREATE ROLE pg_x"}, codes.FailedPrecondition},
		{"pg duplicate folded", true, []string{"CREATE ROLE r"}, []string{"CREATE ROLE R"}, codes.FailedPrecondition},
		{"pg duplicate in capitalization", true, []string{"CREATE ROLE r"}, []string{`CREATE ROLE "R"`}, codes.FailedPrecondition},
		{"gsql duplicate in one batch", false, nil, []string{"CREATE ROLE r", "CREATE ROLE R"}, codes.FailedPrecondition},
		{"recreate after drop", true, []string{"CREATE ROLE r"}, []string{"DROP ROLE r", "CREATE ROLE r"}, codes.OK},
		{"limit", true, hundred, []string{"CREATE ROLE one_more"}, codes.FailedPrecondition},
		{"limit reached exactly", true, hundred[1:], []string{"CREATE ROLE one_more"}, codes.OK},
		{"drop missing", true, nil, []string{"DROP ROLE nosuch"}, codes.NotFound},
		{"drop system", true, nil, []string{"DROP ROLE spanner_sys_reader"}, codes.FailedPrecondition},
		{"gsql drop public", false, nil, []string{"DROP ROLE public"}, codes.FailedPrecondition},
		{"grant to missing", true, nil, []string{"GRANT SELECT ON TABLE t TO nosuch"}, codes.NotFound},
		{"revoke from missing", false, nil, []string{"REVOKE SELECT ON TABLE t FROM ROLE nosuch"}, codes.NotFound},
		{"grant missing role", true, []string{"CREATE ROLE r"}, []string{"GRANT nosuch TO r"}, codes.NotFound},
		{"pg grantee case", true, []string{`CREATE ROLE "Mixed"`}, []string{"GRANT SELECT ON TABLE t TO mixed"}, codes.NotFound},
		{"gsql grantee case", false, []string{"CREATE ROLE Mixed"}, []string{"GRANT SELECT ON TABLE t TO ROLE mixed"}, codes.OK},
	} {
		if err := checkRoleRules(c.kept, c.stmts, c.pg); status.Code(err) != c.err {
			t.Errorf("%s: err = %v, want %v", c.name, err, c.err)
		}
	}
}

// TestCheckRoleObjects (#2343): a GRANT names tables and columns the
// database has, in the case they were created with.
func TestCheckRoleObjects(t *testing.T) {
	sc := &planSchema{tables: map[string]*planTable{
		"t":       {name: "t", cols: []string{"id", "a"}},
		"u":       {name: "u", cols: []string{"id"}},
		"singers": {name: "Singers", cols: []string{"SingerId"}},
	}, views: map[string]string{"v": "SELECT 1"}}
	for _, c := range []struct {
		name  string
		pg    bool
		sc    *planSchema
		stmts []string
		err   codes.Code
	}{
		{"table", true, sc, []string{"GRANT SELECT ON TABLE t TO r"}, codes.OK},
		{"public schema", true, sc, []string{"GRANT SELECT ON TABLE public.t TO r"}, codes.OK},
		{"view", true, sc, []string{"GRANT SELECT ON TABLE v TO r"}, codes.OK},
		{"missing table", true, sc, []string{"GRANT SELECT ON TABLE nosuch TO r"}, codes.NotFound},
		{"created in the batch", true, sc, []string{"CREATE TABLE n (id bigint PRIMARY KEY)", "GRANT SELECT(id) ON n TO r"}, codes.OK},
		{"column", true, sc, []string{"GRANT SELECT(a), UPDATE(a) ON TABLE t TO r"}, codes.OK},
		{"missing column", true, sc, []string{"GRANT SELECT(zz) ON TABLE t TO r"}, codes.NotFound},
		{"column on each table", true, sc, []string{"GRANT SELECT(a) ON TABLE t, u TO r"}, codes.NotFound},
		{"gsql case as created", false, sc, []string{"GRANT SELECT ON TABLE Singers TO ROLE r"}, codes.OK},
		{"gsql other case", false, sc, []string{"GRANT SELECT ON TABLE singers TO ROLE r"}, codes.NotFound},
		{"gsql column case", false, sc, []string{"GRANT SELECT(singerid) ON TABLE Singers TO ROLE r"}, codes.NotFound},
		{"pg quoted", true, sc, []string{`GRANT SELECT ON TABLE "Singers" TO r`}, codes.OK},
		{"pg folded", true, sc, []string{`GRANT SELECT ON TABLE Singers TO r`}, codes.NotFound},
		{"other objects left to the emulator", true, sc, []string{"GRANT SELECT ON CHANGE STREAM nosuch TO r"}, codes.OK},
		{"new database", true, nil, []string{"CREATE TABLE t (id bigint PRIMARY KEY)", "GRANT SELECT ON t TO r"}, codes.OK},
		{"new database missing", false, nil, []string{"GRANT SELECT ON TABLE t TO ROLE r"}, codes.NotFound},
	} {
		if err := checkRoleObjects(c.sc, c.stmts, c.pg); status.Code(err) != c.err {
			t.Errorf("%s: err = %v, want %v", c.name, err, c.err)
		}
	}
}
