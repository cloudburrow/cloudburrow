//go:build compat

package compat

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	sqladmin "google.golang.org/api/sqladmin/v1"
)

// TestCloudSQLMySQL97_2829 (#2829): Cloud SQL for MySQL 9.7 as Google
// documents it (db-versions, the 2026-08-13 release note, editions-intro,
// the flags page and upgrade-major-db-version-inplace, re-read 2026-12-16),
// through the official sqladmin client and connectors:
//   - a MYSQL_9_7 instance is created, RUNNABLE on 9.7.4 with its
//     maintenance version and no newer version to upgrade to; its server
//     takes a flag MySQL 9.7 added (activate_mandatory_roles), and one it
//     removed (innodb_log_file_size) is refused;
//   - flags.list MYSQL_9_7 lists 9.7's flags and not those it removed;
//   - the Go connector (cloudsqlconn) and the mysql client through Google's
//     Cloud SQL Auth Proxy, in a container on an internal Docker network,
//     each reach the 9.7.4 server;
//   - a MYSQL_8_4 instance upgrades to MYSQL_9_7 keeping its rows and its
//     caching_sha2_password user; an account still on
//     mysql_native_password is the precheck's ERROR, is kept by the
//     upgrade, and cannot sign in afterwards ("Plugin
//     'mysql_native_password' is not loaded"), as Google says.
//
// covers: sql.instances.insert, sql.instances.get, sql.instances.patch, sql.instances.delete, sql.instances.preCheckMajorVersionUpgrade, sql.flags.list, sql.users.insert, sql.operations.get, sql.connect.get, sql.connect.generateEphemeral
func TestCloudSQLMySQL97_2829(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvMySQL) == "" {
		t.Skip("needs --services cloudsql-mysql")
	}
	svc := sqlAdminService(t, h)
	project := h.Project()
	suffix := fmt.Sprint(time.Now().UnixNano() % 1e6)
	e := sqlEngine{mysql: true}

	t.Run("create", func(t *testing.T) {
		t.Parallel()
		_, err := svc.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: "bad97-" + suffix, DatabaseVersion: "MYSQL_9_7",
			RootPassword: "Root-pass1", Settings: &sqladmin.Settings{Tier: "db-perf-optimized-N-2",
				DatabaseFlags: []*sqladmin.DatabaseFlags{{Name: "innodb_log_file_size", Value: "4194304"}}}}).Do()
		wantHTTP(t, "insert MYSQL_9_7 with innodb_log_file_size", err, 404)
		name := "my97-" + suffix
		in := createSQLInstance(t, svc, project, &sqladmin.DatabaseInstance{Name: name, DatabaseVersion: "MYSQL_9_7",
			RootPassword: "Root-pass1", Settings: &sqladmin.Settings{Tier: "db-perf-optimized-N-2",
				DatabaseFlags: []*sqladmin.DatabaseFlags{{Name: "activate_mandatory_roles", Value: "off"}}}})
		if in.DatabaseVersion != "MYSQL_9_7" || in.DatabaseInstalledVersion != "MYSQL_9_7_4" || in.State != "RUNNABLE" ||
			in.MaintenanceVersion != "MYSQL_9_7_4.R20261214.00_00" || len(in.UpgradableDatabaseVersions) != 0 {
			t.Errorf("instance: version %s installed %s state %s maintenance %s upgradable %d", in.DatabaseVersion,
				in.DatabaseInstalledVersion, in.State, in.MaintenanceVersion, len(in.UpgradableDatabaseVersions))
		}
		fl, err := svc.Flags.List().DatabaseVersion("MYSQL_9_7").Do()
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, f := range fl.Items {
			names = append(names, f.Name)
		}
		if len(names) < 100 || !slices.Contains(names, "activate_mandatory_roles") || !slices.Contains(names, "table_open_cache_triggers") ||
			slices.Contains(names, "innodb_log_file_size") || slices.Contains(names, "replica_parallel_type") {
			t.Errorf("flags.list MYSQL_9_7: %d flags: %v", len(names), names)
		}
		// The Go connector.
		db := e.root(t, h, in.ConnectionName)
		var v string
		var roles int
		eventually(t, "SELECT version()", func() error {
			return db.QueryRow("SELECT version(), @@activate_mandatory_roles").Scan(&v, &roles)
		})
		if !strings.HasPrefix(v, "9.7.4") || roles != 0 {
			t.Errorf("through the connector: version %q, activate_mandatory_roles %d", v, roles)
		}
		// The Auth Proxy, in a sandbox.
		if os.Getenv(EnvCLI) == "" || exec.Command("docker", "info").Run() != nil {
			t.Logf("the Auth Proxy check needs %s and docker", EnvCLI)
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
		defer cancel()
		run := mysqlClientSandbox(ctx, t)
		out, err := run(t, "SELECT CONCAT('V=', VERSION());\n", []string{"-e", "MYSQL_PWD=Root-pass1"}, "proxy", in.ConnectionName, "6543",
			"mysql", "-h", "127.0.0.1", "-P", "6543", "-u", "root", "-N")
		t.Logf("the mysql client through the Auth Proxy:\n%s", out)
		if err != nil || !strings.Contains(out, "V=9.7.4") {
			t.Errorf("the Auth Proxy's client: %v", err)
		}
	})

	t.Run("upgrade from 8.4", func(t *testing.T) {
		t.Parallel()
		name := "up84-" + suffix
		in := createSQLInstance(t, svc, project, &sqladmin.DatabaseInstance{Name: name, DatabaseVersion: "MYSQL_8_4",
			RootPassword: "Root-pass1", Settings: &sqladmin.Settings{Tier: "db-perf-optimized-N-2"}})
		if len(in.UpgradableDatabaseVersions) != 1 || in.UpgradableDatabaseVersions[0].MajorVersion != "MYSQL_9_7" {
			t.Errorf("MYSQL_8_4's upgradableDatabaseVersions: %+v", in.UpgradableDatabaseVersions)
		}
		op, err := svc.Users.Insert(project, name, &sqladmin.User{Name: "app", Password: "App-pass1"}).Do()
		if err != nil {
			t.Fatal(err)
		}
		waitSQLOpDone(t, svc, project, op)
		db := e.root(t, h, in.ConnectionName)
		for _, q := range []string{"CREATE DATABASE app", "CREATE TABLE app.t (v varchar(20))", "INSERT INTO app.t VALUES ('kept')",
			"CREATE USER 'legacy'@'%' IDENTIFIED WITH mysql_native_password BY 'Legacy-pass1'", "GRANT SELECT ON app.* TO 'legacy'@'%'"} {
			eventually(t, q, func() error { _, err := db.Exec(q); return err })
		}
		if err := e.open(t, h, in.ConnectionName, "legacy", "Legacy-pass1", "app").Ping(); err != nil {
			t.Fatalf("legacy signs in on 8.4: %v", err)
		}
		op, err = svc.Instances.PreCheckMajorVersionUpgrade(project, name, &sqladmin.InstancesPreCheckMajorVersionUpgradeRequest{
			PreCheckMajorVersionUpgradeContext: &sqladmin.PreCheckMajorVersionUpgradeContext{TargetDatabaseVersion: "MYSQL_9_7"}}).Do()
		if err != nil {
			t.Fatal(err)
		}
		waitSQLOpDone(t, svc, project, op)
		got, err := svc.Operations.Get(project, op.Name).Do()
		if err != nil || got.PreCheckMajorVersionUpgradeContext == nil || len(got.PreCheckMajorVersionUpgradeContext.PreCheckResponse) != 1 ||
			got.PreCheckMajorVersionUpgradeContext.PreCheckResponse[0].MessageType != "ERROR" ||
			!strings.Contains(got.PreCheckMajorVersionUpgradeContext.PreCheckResponse[0].Message, "'legacy'@'%'") {
			t.Errorf("precheck to MYSQL_9_7: %v %+v", err, got.PreCheckMajorVersionUpgradeContext)
		}
		op, err = svc.Instances.Patch(project, name, &sqladmin.DatabaseInstance{DatabaseVersion: "MYSQL_9_7"}).Do()
		if err != nil {
			t.Fatal(err)
		}
		if op.OperationType != "MAJOR_VERSION_UPGRADE" {
			t.Errorf("operation type %s", op.OperationType)
		}
		if op = waitSQLOpDone(t, svc, project, op); op.Error != nil {
			t.Fatalf("upgrade: %+v", op.Error.Errors[0])
		}
		after, err := svc.Instances.Get(project, name).Do()
		if err != nil || after.DatabaseVersion != "MYSQL_9_7" || after.DatabaseInstalledVersion != "MYSQL_9_7_4" || after.State != "RUNNABLE" {
			t.Fatalf("after the upgrade: %+v %v", after, err)
		}
		db = e.root(t, h, in.ConnectionName)
		var v string
		eventually(t, "SELECT version()", func() error { return db.QueryRow("SELECT version()").Scan(&v) })
		var n int
		if err := db.QueryRow("SELECT count(*) FROM app.t WHERE v = 'kept'").Scan(&n); err != nil || n != 1 || !strings.HasPrefix(v, "9.7.4") {
			t.Errorf("after the upgrade: version %q, the row %d %v", v, n, err)
		}
		var plugin string
		if err := db.QueryRow("SELECT plugin FROM mysql.user WHERE user = 'legacy' AND host = '%'").Scan(&plugin); err != nil || plugin != "mysql_native_password" {
			t.Errorf("legacy after the upgrade: plugin %q %v", plugin, err)
		}
		if err := e.open(t, h, in.ConnectionName, "app", "App-pass1", "app").Ping(); err != nil {
			t.Errorf("the user app after the upgrade: %v", err)
		}
		if err := e.open(t, h, in.ConnectionName, "legacy", "Legacy-pass1", "app").Ping(); err == nil ||
			!strings.Contains(err.Error(), "mysql_native_password") {
			t.Errorf("legacy signed in on 9.7, or failed otherwise: %v", err)
		}
	})
}
