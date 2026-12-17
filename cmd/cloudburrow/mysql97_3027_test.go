package main

import (
	"slices"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/service/sqladmin"
)

// TestMySQL97Backend3027: every MySQL 9.7 server runs the vector front
// (USING VARBINARY, with or without cloudsql_vector), told its version
// and flag; skip_character_set_client_handshake is never passed to mysqld
// 8.4 or 9.7, which have no such option, and its front emulates it while
// it is on; 8.0's mysqld still takes it, and an 8.4 server without it or
// cloudsql_vector runs no front.
func TestMySQL97Backend3027(t *testing.T) {
	p := &sqlProvisioner{persistent: true, poolImage: "storage:dev"}
	front := func(b components.Backend) []string {
		for _, s := range b.Sidecars {
			if s.Name == components.MySQLVectorFrontContainer {
				return s.Args
			}
		}
		return nil
	}
	hs := sqladmin.Flag{Name: sqladmin.SkipCharsetHandshakeFlag, Value: "on"}
	vec := sqladmin.Flag{Name: "cloudsql_vector", Value: "on"}
	for _, c := range []struct {
		version  string
		flags    []sqladmin.Flag
		front    bool
		args     []string
		noArgs   []string
		mysqldHS bool
	}{
		{"MYSQL_9_7", nil, true, []string{"--mysql97", "--cloudsql-vector=off"}, []string{"--skip-character-set-client-handshake"}, false},
		{"MYSQL_9_7", []sqladmin.Flag{vec, hs}, true, []string{"--mysql97", "--skip-character-set-client-handshake"}, []string{"--cloudsql-vector=off"}, false},
		{"MYSQL_8_4", []sqladmin.Flag{hs}, true, []string{"--cloudsql-vector=off", "--skip-character-set-client-handshake"}, []string{"--mysql97"}, false},
		{"MYSQL_8_4", []sqladmin.Flag{{Name: sqladmin.SkipCharsetHandshakeFlag, Value: "off"}}, false, nil, nil, false},
		{"MYSQL_8_4", []sqladmin.Flag{vec}, true, nil, []string{"--mysql97", "--cloudsql-vector=off", "--skip-character-set-client-handshake"}, false},
		{"MYSQL_8_0", []sqladmin.Flag{hs}, false, nil, nil, true},
	} {
		spec := sqladmin.Spec{Name: "i", Project: "p", DatabaseVersion: c.version, Flags: c.flags}
		b := p.backend(spec)
		args := front(b)
		if (args != nil) != c.front {
			t.Errorf("%s %v: front %v, want %v", c.version, c.flags, args, c.front)
			continue
		}
		for _, a := range c.args {
			if !slices.Contains(args, a) {
				t.Errorf("%s %v: front args %v lack %s", c.version, c.flags, args, a)
			}
		}
		for _, a := range c.noArgs {
			if slices.Contains(args, a) {
				t.Errorf("%s %v: front args %v have %s", c.version, c.flags, args, a)
			}
		}
		if got := strings.Contains(strings.Join(b.Args, " "), "--skip_character_set_client_handshake="); got != c.mysqldHS {
			t.Errorf("%s %v: mysqld given the handshake flag %v, want %v (%v)", c.version, c.flags, got, c.mysqldHS, b.Args)
		}
	}
}

// TestMySQL97VectorUpgradeSQL3027: an upgrade to 9.7 ends its load with
// the vector columns' conversion, which makes, calls and drops its
// procedure in a DELIMITER block and prepares no DROP TRIGGER (MySQL's
// 1295 in a prepared statement); the triggers go by the second client's
// statements.
func TestMySQL97VectorUpgradeSQL3027(t *testing.T) {
	s := mysql97VectorUpgradeSQL
	for _, w := range []string{"DELIMITER $$", "CREATE DEFINER=`root`@`localhost` PROCEDURE mysql.cloudsql_vector_upgrade97()",
		"DELIMITER ;\nCALL mysql.cloudsql_vector_upgrade97();\nDROP PROCEDURE mysql.cloudsql_vector_upgrade97;", "` VECTOR(', v_len DIV 4, ')'"} {
		if !strings.Contains(s, w) {
			t.Errorf("the conversion lacks %q", w)
		}
	}
	if strings.Contains(s, "DROP TRIGGER") {
		t.Error("the conversion prepares DROP TRIGGER, which MySQL refuses in a prepared statement")
	}
	if !strings.HasPrefix(mysql97VectorTriggersSQL, "SELECT CONCAT('DROP TRIGGER `'") ||
		!strings.Contains(mysql97VectorTriggersSQL, `LIKE 'cloudsql\_vector\_mutations\_%'`) {
		t.Errorf("the triggers' statement: %s", mysql97VectorTriggersSQL)
	}
}
