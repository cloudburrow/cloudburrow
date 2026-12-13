//go:build compat

package compat

import (
	"database/sql"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	cloudsqlmysql "cloud.google.com/go/cloudsqlconn/mysql/mysql"
	sqladmin "google.golang.org/api/sqladmin/v1"
)

// TestCloudSQLMySQLReplicaRestart2737 (#2737): a MySQL 8.0 and a MySQL
// 8.4 read replica keep replicating across instances.restart, of the
// replica and of its primary, as Cloud SQL's do: through the official Go
// client each primary gets a replica, and through the official connector
// a row written on the primary after each restart arrives on the replica.
// Before #2737 a replica's relay log was named after its pod, which a
// restart renames, so the restarted replica's replication threads stayed
// stopped, with no error, and no row written after arrived.
// covers: sql.instances.insert, sql.instances.restart, sql.connect.get, sql.connect.generateEphemeral
func TestCloudSQLMySQLReplicaRestart2737(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvMySQL) == "" {
		t.Skip("needs --services cloudsql-mysql")
	}
	svc := sqlAdminService(t, h)
	project := h.Project()
	suffix := fmt.Sprint(time.Now().UnixNano() % 1e6)
	for _, version := range []string{"MYSQL_8_0", "MYSQL_8_4"} {
		t.Run(version, func(t *testing.T) {
			t.Parallel()
			h := h.For(t)
			short := strings.ToLower(strings.ReplaceAll(strings.TrimPrefix(version, "MYSQL_"), "_", ""))
			primary, replica := "my"+short+"-rp-"+suffix, "my"+short+"-rr-"+suffix
			del := func(n string) {
				if d, err := svc.Instances.Delete(project, n).Do(); err == nil {
					waitSQLOp(t, svc, project, d)
				}
			}
			defer del(primary)
			defer del(replica)
			op, err := svc.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: primary, DatabaseVersion: version,
				RootPassword: "Root-pass1", Settings: &sqladmin.Settings{Tier: "db-custom-1-3840"}}).Do()
			if err != nil {
				t.Fatal(err)
			}
			waitSQLOp(t, svc, project, op)
			p, err := svc.Instances.Get(project, primary).Do()
			if err != nil {
				t.Fatal(err)
			}
			conn := func(connName string) *sql.DB {
				t.Helper()
				drv := "cloudsql-rr2737-" + short + "-" + fmt.Sprint(time.Now().UnixNano())
				cleanup, err := cloudsqlmysql.RegisterDriver(drv, connectorOptions(h)...)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = cleanup() })
				db, err := sql.Open(drv, fmt.Sprintf("root:Root-pass1@%s(%s)/mysql", drv, connName))
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = db.Close() })
				return db
			}
			pdb := conn(p.ConnectionName)
			for _, q := range []string{"CREATE DATABASE app", "CREATE TABLE app.t (v varchar(64))", "INSERT INTO app.t VALUES ('before')"} {
				if _, err := pdb.Exec(q); err != nil {
					t.Fatalf("%s: %v", q, err)
				}
			}
			op, err = svc.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: replica, MasterInstanceName: primary,
				InstanceType: "READ_REPLICA_INSTANCE", Settings: &sqladmin.Settings{Tier: "db-custom-1-3840"}}).Do()
			if err != nil {
				t.Fatal(err)
			}
			waitSQLOp(t, svc, project, op)
			r, err := svc.Instances.Get(project, replica).Do()
			if err != nil {
				t.Fatal(err)
			}
			rdb := conn(r.ConnectionName)

			// status is the replica's replication threads and their last
			// errors, for a failure's message.
			status := func() string {
				rows, err := rdb.Query("SHOW REPLICA STATUS")
				if err != nil {
					return err.Error()
				}
				defer rows.Close()
				cols, _ := rows.Columns()
				if !rows.Next() {
					return "no replication source"
				}
				vals := make([]sql.RawBytes, len(cols))
				ptrs := make([]any, len(cols))
				for i := range vals {
					ptrs[i] = &vals[i]
				}
				if err := rows.Scan(ptrs...); err != nil {
					return err.Error()
				}
				var b strings.Builder
				for i, c := range cols {
					switch c {
					case "Replica_IO_Running", "Replica_SQL_Running", "Last_IO_Error", "Last_SQL_Error", "Relay_Log_File":
						fmt.Fprintf(&b, "%s=%q ", c, vals[i])
					}
				}
				return b.String()
			}
			// write writes v on the primary, retrying while a restarted
			// primary comes back, and read waits for it on the replica.
			write := func(v string) {
				t.Helper()
				deadline := time.Now().Add(2 * time.Minute)
				for {
					_, err := pdb.Exec("INSERT INTO app.t VALUES ('" + v + "')")
					if err == nil {
						return
					}
					if time.Now().After(deadline) {
						t.Fatalf("writing %q on the primary: %v", v, err)
					}
					time.Sleep(time.Second)
				}
			}
			read := func(v string) {
				t.Helper()
				deadline := time.Now().Add(2 * time.Minute)
				for {
					var n int
					err := rdb.QueryRow("SELECT count(*) FROM app.t WHERE v = '" + v + "'").Scan(&n)
					if err == nil && n == 1 {
						return
					}
					if time.Now().After(deadline) {
						t.Fatalf("the replica does not have %q: %d %v; %s", v, n, err, status())
					}
					time.Sleep(time.Second)
				}
			}
			restart := func(name string) {
				t.Helper()
				op, err := svc.Instances.Restart(project, name).Do()
				if err != nil {
					t.Fatalf("restart %s: %v", name, err)
				}
				waitSQLOp(t, svc, project, op)
			}

			read("before")
			write("replicating")
			read("replicating")

			restart(replica)
			write("after-replica-restart")
			read("after-replica-restart")

			restart(primary)
			write("after-primary-restart")
			read("after-primary-restart")

			// A second restart of the replica: its relay log, made by the
			// restarted server, is found again.
			restart(replica)
			write("after-second-restart")
			read("after-second-restart")
		})
	}
}
