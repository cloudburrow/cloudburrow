package components

import (
	"strings"
	"testing"
)

// TestCloudSQLMySQLStandbyNoPostgresInit3271 (#3271): a MySQL standby's
// command runs the image's entrypoint without PostgreSQL's pgAuthPrelude,
// whose initialisation script (sourced by MySQL's entrypoint too) runs
// psql, which a MySQL image lacks: every new standby's initialisation
// failed after its temporary server had started ("psql: command not
// found", exit 127) and its container restarted. A PostgreSQL standby
// keeps the prelude.
func TestCloudSQLMySQLStandbyNoPostgresInit3271(t *testing.T) {
	for _, v := range []string{"MYSQL_8_4", "MYSQL_8_0", "MYSQL_5_7", "MYSQL_9_7"} {
		b := CloudSQLInstanceBackend("p", v, true, "pw", nil)
		cmd := strings.Join(CloudSQLMySQLStandbyBackend(b, "sqlinst-p", 1, 3).Command, " ")
		for _, bad := range []string{"psql", "docker-entrypoint-initdb.d", "cloudsql-auth"} {
			if strings.Contains(cmd, bad) {
				t.Errorf("%s standby's command has %q:\n%s", v, bad, cmd)
			}
		}
		if !strings.Contains(cmd, "exec docker-entrypoint.sh 'mysqld'") {
			t.Errorf("%s standby's command does not run the entrypoint with mysqld:\n%s", v, cmd)
		}
	}
	pg := CloudSQLStandbyBackend(CloudSQLInstanceBackend("p", "POSTGRES_17", true, "pw", nil), "sqlinst-p", 1)
	if cmd := strings.Join(pg.Command, " "); !strings.Contains(cmd, "zz-cloudburrow-auth.sh") {
		t.Errorf("a PostgreSQL standby lost its password set-up:\n%s", cmd)
	}
}
