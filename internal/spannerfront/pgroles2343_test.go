package spannerfront

import (
	"reflect"
	"testing"
)

// TestPGRoleDDL (#2343): a PostgreSQL database's role statements as
// GetDatabaseDdl prints them: the privileges as they are, in the
// documented form (ON TABLE, no REVOKE), names quoted only when needed.
func TestPGRoleDDL(t *testing.T) {
	for _, c := range []struct {
		name string
		kept []string
		want []string
	}{
		{"documented form", []string{"create role Hr_Analyst", "grant select, insert,update on employees,contractors to hr_analyst"},
			[]string{"CREATE ROLE hr_analyst", "GRANT SELECT, INSERT, UPDATE ON TABLE employees, contractors TO hr_analyst"}},
		{"partial revoke", []string{"CREATE ROLE a", "CREATE ROLE b", "GRANT SELECT, INSERT ON TABLE t TO a, b", "REVOKE INSERT ON TABLE t FROM b"},
			[]string{"CREATE ROLE a", "CREATE ROLE b", "GRANT SELECT, INSERT ON TABLE t TO a", "GRANT SELECT ON TABLE t TO b"}},
		{"columns", []string{"CREATE ROLE hr", "GRANT SELECT(Name, level), UPDATE(location) ON TABLE employees TO hr", "REVOKE SELECT(level) ON employees FROM hr"},
			[]string{"CREATE ROLE hr", "GRANT SELECT(name), UPDATE(location) ON TABLE employees TO hr"}},
		{"quoted names", []string{`CREATE ROLE "Mixed"`, `GRANT SELECT ON TABLE "Singers", "user" TO "Mixed"`},
			[]string{`CREATE ROLE "Mixed"`, `GRANT SELECT ON TABLE "Singers", "user" TO "Mixed"`}},
		{"other objects", []string{"CREATE ROLE r", "GRANT USAGE ON SCHEMA sch TO r", "GRANT SELECT ON CHANGE STREAM cs TO r",
			"GRANT EXECUTE ON FUNCTION spanner.read_json_cs TO r", "GRANT SELECT, UPDATE ON SEQUENCE seq TO r"},
			[]string{"CREATE ROLE r", "GRANT USAGE ON SCHEMA sch TO r", "GRANT SELECT ON CHANGE STREAM cs TO r",
				"GRANT EXECUTE ON FUNCTION spanner.read_json_cs TO r", "GRANT SELECT, UPDATE ON SEQUENCE seq TO r"}},
		{"memberships", []string{"CREATE ROLE a", "CREATE ROLE b", "GRANT a, spanner_info_reader TO b", "GRANT a TO b"},
			[]string{"CREATE ROLE a", "CREATE ROLE b", "GRANT a, spanner_info_reader TO b"}},
		{"revoked whole", []string{"CREATE ROLE a", "GRANT SELECT ON TABLE t TO a", "REVOKE SELECT ON TABLE t FROM a"}, []string{"CREATE ROLE a"}},
	} {
		if got := pgRoleDDL(c.kept); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s:\n got %q\nwant %q", c.name, got, c.want)
		}
	}
}
