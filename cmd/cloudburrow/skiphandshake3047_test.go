package main

import (
	"slices"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/service/sqladmin"
)

// TestSkipCharsetHandshakeBackend3047: skip_character_set_client_handshake
// is never passed to mysqld 8.4, which has no such option (removed in
// 8.3.0) and would not start; while it is on, 8.4's vector front emulates
// it (with cloudsql_vector off, rewriting nothing). 8.0's mysqld still
// takes it and runs no front for it; an 8.4 server with it off, or with
// neither flag, runs no front.
func TestSkipCharsetHandshakeBackend3047(t *testing.T) {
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
	hsOff := sqladmin.Flag{Name: sqladmin.SkipCharsetHandshakeFlag, Value: "off"}
	vec := sqladmin.Flag{Name: "cloudsql_vector", Value: "on"}
	for _, c := range []struct {
		version  string
		flags    []sqladmin.Flag
		front    bool
		args     []string
		noArgs   []string
		mysqldHS bool
	}{
		{"MYSQL_8_4", []sqladmin.Flag{hs}, true, []string{"--cloudsql-vector=off", "--skip-character-set-client-handshake"}, nil, false},
		{"MYSQL_8_4", []sqladmin.Flag{vec, hs}, true, []string{"--skip-character-set-client-handshake"}, []string{"--cloudsql-vector=off"}, false},
		{"MYSQL_8_4", []sqladmin.Flag{hsOff}, false, nil, nil, false},
		{"MYSQL_8_4", nil, false, nil, nil, false},
		{"MYSQL_8_4", []sqladmin.Flag{vec}, true, nil, []string{"--cloudsql-vector=off", "--skip-character-set-client-handshake"}, false},
		{"MYSQL_8_0", []sqladmin.Flag{hs}, false, nil, nil, true},
		{"MYSQL_8_0_41", []sqladmin.Flag{hs}, false, nil, nil, true},
		{"MYSQL_8_0", []sqladmin.Flag{vec, hs}, true, nil, []string{"--cloudsql-vector=off", "--skip-character-set-client-handshake"}, true},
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
		if c.front && b.ServiceTargetPort != components.MySQLVectorFrontPort {
			t.Errorf("%s %v: the Service targets %d, not the front", c.version, c.flags, b.ServiceTargetPort)
		}
	}
}
