//go:build compat

package compat

import (
	"database/sql"
	"fmt"
	"os"
	"testing"
	"time"

	"cloud.google.com/go/cloudsqlconn"
	cloudsqlmysql "cloud.google.com/go/cloudsqlconn/mysql/mysql"
	"cloud.google.com/go/cloudsqlconn/postgres/pgxv5"
	sqladmin "google.golang.org/api/sqladmin/v1"
)

// TestCloudSQLReplicaOfReplicaOfUpsServer1524 (#1524), with
// google.golang.org/api/sqladmin/v1 and the Cloud SQL Go connector: a
// read replica whose masterInstanceName is a replica of a server `up`
// runs (a cascading replica, 501 before) is created RUNNABLE, is listed
// in that replica's replicaNames, and serves through the connector, as
// the server's own superuser `cloudburrow`, a row written on the server
// after it was made; promoted, it takes that user's writes. Deleting it
// leaves the intermediate replica with none.
// covers: sql.instances.insert, sql.instances.get, sql.instances.promoteReplica, sql.instances.delete
func TestCloudSQLReplicaOfReplicaOfUpsServer1524(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvCloudSQL) == "" && os.Getenv(EnvMySQL) == "" {
		t.Skip("needs --services cloudsql or cloudsql-mysql")
	}
	svc := sqlAdminService(t, h)
	project := h.Project()
	suffix := fmt.Sprint(time.Now().UnixNano() % 1e6)
	type engine struct {
		up       string
		register func(string, ...cloudsqlconn.Option) (func() error, error)
		dsn      func(drv, conn string) string
		create   string
		insert   string
		count    string
	}
	var engines []engine
	if os.Getenv(EnvCloudSQL) != "" {
		engines = append(engines, engine{up: "postgres",
			register: func(n string, o ...cloudsqlconn.Option) (func() error, error) { return pgxv5.RegisterDriver(n, o...) },
			dsn: func(_, conn string) string {
				return fmt.Sprintf("host=%s user=cloudburrow password=%s dbname=cloudburrow sslmode=disable", conn, upPGPassword())
			},
			create: "CREATE TABLE IF NOT EXISTS cascade1524_" + suffix + " (v text)",
			insert: "INSERT INTO cascade1524_" + suffix + " VALUES ('x')",
			count:  "SELECT count(*) FROM cascade1524_" + suffix})
	}
	if os.Getenv(EnvMySQL) != "" {
		engines = append(engines, engine{up: "mysql",
			register: func(n string, o ...cloudsqlconn.Option) (func() error, error) {
				return cloudsqlmysql.RegisterDriver(n, o...)
			},
			dsn: func(drv, conn string) string {
				return fmt.Sprintf("cloudburrow:%s@%s(%s)/cloudburrow", os.Getenv(EnvMySQLPassword), drv, conn)
			},
			create: "CREATE TABLE IF NOT EXISTS cascade1524_" + suffix + " (v varchar(8))",
			insert: "INSERT INTO cascade1524_" + suffix + " VALUES ('x')",
			count:  "SELECT count(*) FROM cascade1524_" + suffix})
	}
	for _, e := range engines {
		t.Run(e.up, func(t *testing.T) {
			h := h.For(t)
			mid, leaf := e.up+"-c1-"+suffix, e.up+"-c2-"+suffix
			del := func(n string) {
				if d, err := svc.Instances.Delete(project, n).Do(); err == nil {
					waitSQLOp(t, svc, project, d)
				}
			}
			defer del(mid)
			defer del(leaf)
			drv := "cloudsql-upc-" + e.up + suffix
			cleanup, err := e.register(drv, connectorOptions(h)...)
			if err != nil {
				t.Fatal(err)
			}
			defer cleanup()
			open := func(conn string) *sql.DB {
				db, err := sql.Open(drv, e.dsn(drv, conn))
				if err != nil {
					t.Fatal(err)
				}
				return db
			}
			upInst, err := svc.Instances.Get(project, e.up).Do()
			if err != nil {
				t.Fatalf("get %s: %v", e.up, err)
			}
			upDB := open(upInst.ConnectionName)
			defer upDB.Close()
			if _, err := upDB.Exec(e.create); err != nil {
				t.Fatalf("create on %s: %v", e.up, err)
			}

			op, err := svc.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: mid, MasterInstanceName: e.up}).Do()
			if err != nil {
				t.Fatal(err)
			}
			waitSQLOp(t, svc, project, op)
			op, err = svc.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: leaf, MasterInstanceName: mid}).Do()
			if err != nil {
				t.Fatalf("insert a replica of %s (a replica of %s): %v", mid, e.up, err)
			}
			waitSQLOp(t, svc, project, op)
			r, err := svc.Instances.Get(project, leaf).Do()
			if err != nil || r.State != "RUNNABLE" || r.InstanceType != "READ_REPLICA_INSTANCE" || r.MasterInstanceName != project+":"+mid {
				t.Fatalf("cascading replica: %+v %v", r, err)
			}
			if m, err := svc.Instances.Get(project, mid).Do(); err != nil || len(m.ReplicaNames) != 1 || m.ReplicaNames[0] != leaf {
				t.Errorf("%s's replicaNames: %v (%v)", mid, m.ReplicaNames, err)
			}

			if _, err := upDB.Exec(e.insert); err != nil {
				t.Fatalf("insert on %s: %v", e.up, err)
			}
			leafDB := open(r.ConnectionName)
			defer leafDB.Close()
			deadline := time.Now().Add(2 * time.Minute)
			for {
				var n int
				err := leafDB.QueryRow(e.count).Scan(&n)
				if err == nil && n == 1 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("the row written on %s never reached %s as user cloudburrow: n=%d %v", e.up, leaf, n, err)
				}
				time.Sleep(2 * time.Second)
			}
			if _, err := leafDB.Exec(e.insert); err == nil {
				t.Errorf("a write on the cascading replica %s succeeded", leaf)
			}

			pop, err := svc.Instances.PromoteReplica(project, leaf).Do()
			if err != nil {
				t.Fatalf("promoteReplica: %v", err)
			}
			waitSQLOp(t, svc, project, pop)
			if p, err := svc.Instances.Get(project, leaf).Do(); err != nil || p.InstanceType != "CLOUD_SQL_INSTANCE" || p.MasterInstanceName != "" {
				t.Errorf("promoted: %+v %v", p, err)
			}
			_ = leafDB.Close()
			promoted := open(r.ConnectionName)
			defer promoted.Close()
			deadline = time.Now().Add(time.Minute)
			for {
				_, err := promoted.Exec(e.insert)
				if err == nil {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("the promoted replica refuses cloudburrow's write: %v", err)
				}
				time.Sleep(2 * time.Second)
			}
			del(leaf)
			if m, err := svc.Instances.Get(project, mid).Do(); err != nil || len(m.ReplicaNames) != 0 {
				t.Errorf("after the delete %s lists %v (%v)", mid, m.ReplicaNames, err)
			}
			_, _ = upDB.Exec("DROP TABLE cascade1524_" + suffix)
		})
	}
}
