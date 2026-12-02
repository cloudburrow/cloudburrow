package spannerfront

import (
	"reflect"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TestApplyRoles (#2343): role statements as Google describes them, in
// both dialects. PostgreSQL folds an unquoted role name to lower case; a
// REVOKE takes back its GRANT (neither is left in the DDL); a role with
// privileges can't be dropped; dropping a role takes its memberships.
func TestApplyRoles(t *testing.T) {
	for _, c := range []struct {
		name  string
		pg    bool
		stmts []string
		want  []string
		err   codes.Code
	}{
		{"pg folds", true, []string{"CREATE ROLE Analyst", `CREATE ROLE "Mixed"`}, []string{"CREATE ROLE analyst", `CREATE ROLE "Mixed"`}, codes.OK},
		{"gsql keeps case", false, []string{"CREATE ROLE Analyst"}, []string{"CREATE ROLE Analyst"}, codes.OK},
		{"pg grant kept", true, []string{"CREATE ROLE analyst", "GRANT SELECT ON TABLE singers TO analyst"},
			[]string{"CREATE ROLE analyst", "GRANT SELECT ON TABLE singers TO analyst"}, codes.OK},
		{"pg revoke takes back", true, []string{"CREATE ROLE analyst", "GRANT SELECT, INSERT ON TABLE singers TO analyst",
			"REVOKE SELECT, INSERT ON TABLE singers FROM analyst"}, []string{"CREATE ROLE analyst"}, codes.OK},
		{"pg partial revoke", true, []string{"CREATE ROLE analyst", "GRANT SELECT, INSERT ON singers TO analyst",
			"REVOKE INSERT ON TABLE singers FROM analyst"},
			[]string{"CREATE ROLE analyst", "GRANT SELECT, INSERT ON singers TO analyst", "REVOKE INSERT ON TABLE singers FROM analyst"}, codes.OK},
		{"pg drop with privileges", true, []string{"CREATE ROLE analyst", "GRANT SELECT ON TABLE singers TO analyst", "DROP ROLE analyst"}, nil, codes.FailedPrecondition},
		{"pg drop takes memberships", true, []string{"CREATE ROLE analyst", "CREATE ROLE hr", "GRANT analyst TO hr", "DROP ROLE analyst"},
			[]string{"CREATE ROLE hr"}, codes.OK},
		{"pg column privileges revoked", true, []string{"CREATE ROLE hr", "GRANT INSERT, UPDATE(name) ON singers TO hr",
			"REVOKE INSERT, UPDATE(name) ON singers FROM hr", "DROP ROLE hr"}, nil, codes.OK},
		{"gsql revoke then drop", false, []string{"CREATE ROLE analyst", "GRANT SELECT ON TABLE Items TO ROLE analyst",
			"REVOKE SELECT ON TABLE Items FROM ROLE analyst", "DROP ROLE analyst"}, nil, codes.OK},
		{"gsql drop with privileges", false, []string{"CREATE ROLE analyst", "GRANT SELECT ON TABLE Items TO ROLE analyst", "DROP ROLE analyst"}, nil, codes.FailedPrecondition},
	} {
		got, err := applyRoles(nil, c.stmts, c.pg)
		if status.Code(err) != c.err {
			t.Errorf("%s: err = %v, want %v", c.name, err, c.err)
			continue
		}
		if err == nil && !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: kept %q, want %q", c.name, got, c.want)
		}
	}
}
