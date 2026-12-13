package components

import (
	"slices"
	"strings"
	"testing"
)

// TestCloudSQLMySQLRelayLogFixed2737 (#2737): every MySQL server of a
// created instance, of every version, runs with a fixed relay log name
// and relay_log_recovery, so a read replica, a standby or a former
// primary that replicates keeps replicating after its pod is replaced:
// MySQL's default relay log name is the host's, which a restart changes.
// A PostgreSQL server gets neither.
func TestCloudSQLMySQLRelayLogFixed2737(t *testing.T) {
	want := []string{"--relay-log=relay-bin", "--relay-log-recovery=ON"}
	for _, v := range []string{"MYSQL_8_4", "MYSQL_8_0", "MYSQL_8_0_41", "MYSQL_5_7", "MYSQL_5_6"} {
		b := CloudSQLInstanceBackend("p", v, true, "pw", nil)
		replica := CloudSQLReplicaBackend(b, true, SQLReplicaSource{Host: "sqlinst-p", Password: "x", ServerID: 7})
		standby := CloudSQLMySQLStandbyBackend(b, "sqlinst-p", 1, 3)
		for name, args := range map[string][]string{"primary": b.Args, "replica": replica.Args, "standby": standby.Command} {
			all := strings.Join(args, " ")
			for _, w := range want {
				if !strings.Contains(all, w) {
					t.Errorf("%s %s lacks %s: %s", v, name, w, all)
				}
			}
			if strings.Count(all, "--relay-log=") != 1 {
				t.Errorf("%s %s names its relay log %d times: %s", v, name, strings.Count(all, "--relay-log="), all)
			}
		}
	}
	pg := CloudSQLInstanceBackend("p", "POSTGRES_17", true, "pw", nil)
	if slices.ContainsFunc(pg.Args, func(a string) bool { return strings.HasPrefix(a, "--relay-log") }) {
		t.Errorf("a PostgreSQL server's arguments: %v", pg.Args)
	}
}
