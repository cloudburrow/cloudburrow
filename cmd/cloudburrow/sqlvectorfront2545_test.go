package main

import (
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/service/sqladmin"
)

// TestSQLVectorFront2545 (#2545): a MySQL server with cloudsql_vector on
// runs the vector front, which the Service's 3306 targets, so every path
// to the server comes through it; with the thread pool too, the front
// relays to the pool, which relays to mysqld. Without the flag, or on
// PostgreSQL, there is none.
func TestSQLVectorFront2545(t *testing.T) {
	p := &sqlProvisioner{poolImage: "dev.local/cloudburrow-storage:test"}
	on := []sqladmin.Flag{{Name: sqladmin.VectorFlag, Value: "on"}}
	pooled := map[string]any{"connectionPoolConfig": map[string]any{"connectionPoolingEnabled": true}}
	for _, c := range []struct {
		spec     sqladmin.Spec
		upstream string // "" without the front
	}{
		{sqladmin.Spec{Name: "my", DatabaseVersion: "MYSQL_8_0", RootPassword: "pw", Flags: on}, "127.0.0.1:3306"},
		{sqladmin.Spec{Name: "my", DatabaseVersion: "MYSQL_8_4", RootPassword: "pw", Flags: on, Settings: pooled}, "127.0.0.1:13306"},
		{sqladmin.Spec{Name: "my", DatabaseVersion: "MYSQL_8_0", RootPassword: "pw"}, ""},
		{sqladmin.Spec{Name: "my", DatabaseVersion: "MYSQL_8_0", RootPassword: "pw", Flags: []sqladmin.Flag{{Name: sqladmin.VectorFlag, Value: "off"}}}, ""},
	} {
		b := p.backend(c.spec)
		var front *components.Sidecar
		for i := range b.Sidecars {
			if b.Sidecars[i].Name == components.MySQLVectorFrontContainer {
				front = &b.Sidecars[i]
			}
		}
		m := b.Manifest("cloudburrow", "w")
		if c.upstream == "" {
			if front != nil || strings.Contains(m, "mysql-vector-front") {
				t.Errorf("%s %v: a vector front", c.spec.DatabaseVersion, c.spec.Flags)
			}
			continue
		}
		if front == nil {
			t.Fatalf("%s %v: no vector front in\n%s", c.spec.DatabaseVersion, c.spec.Flags, m)
		}
		args := strings.Join(front.Args, " ")
		if want := "mysql-vector-front --listen 0.0.0.0:13308 --upstream " + c.upstream + " --server 127.0.0.1:3306"; args != want {
			t.Errorf("%s: the front's args %q, want %q", c.spec.DatabaseVersion, args, want)
		}
		// The management account is the one the instance's server is made
		// with (mysqlSystemAccounts), root's password the fallback.
		pw, ok := front.Env["CLOUDSQL_ADMIN_PASSWORD"]
		if front.Env["CLOUDSQL_ADMIN_USER"] != sqladmin.MySQLAdminUser || !ok || pw != postgresAdminPassword(p.cfg) || front.Env["MYSQL_ROOT_PASSWORD"] != "pw" {
			t.Errorf("%s: the front's management account: user %q, its password given %v, root %q", c.spec.DatabaseVersion,
				front.Env["CLOUDSQL_ADMIN_USER"], ok && pw == postgresAdminPassword(p.cfg), front.Env["MYSQL_ROOT_PASSWORD"])
		}
		if !strings.Contains(m, "port: 3306\n      targetPort: 13308\n") {
			t.Errorf("%s: the Service's 3306 does not target the front:\n%s", c.spec.DatabaseVersion, m)
		}
	}
	if (&sqlProvisioner{poolImage: "x"}).backend(sqladmin.Spec{Name: "pg", DatabaseVersion: "POSTGRES_16", Flags: on}).ServiceTargetPort == components.MySQLVectorFrontPort {
		t.Error("PostgreSQL got the MySQL vector front")
	}
}
