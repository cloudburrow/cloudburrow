//go:build compat

package compat

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	cloudsqlmysql "cloud.google.com/go/cloudsqlconn/mysql/mysql"
	sqladmin "google.golang.org/api/sqladmin/v1"
)

// TestCloudSQLMySQLMLEveryServer2732 (#2732): a fresh MYSQL_8_0 server
// that never had settings.enableGoogleMlIntegration has mysql.ml_embedding
// and mysql.ml_predict_row, and a call fails "Failed to connect to remote
// host: Connection refused.", as Google's troubleshooting table for
// integrate-cloud-sql-with-vertex-ai answers a call without the
// integration (re-read 2026-12-12). The functions are the server's own:
// its binary log has none of their statements, so a read replica, which
// has them too and follows its primary, holds no GTID its primary lacks,
// and still has them, with no GTID of its own, after a restart with
// super_read_only on. (Whether a MySQL 8 replica resumes replicating
// after its restart is #2737, not checked here.)
// covers: sql.instances.insert, sql.instances.get, sql.instances.restart, sql.instances.delete
func TestCloudSQLMySQLMLEveryServer2732(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvCloudSQL) == "" || os.Getenv(EnvMySQL) == "" {
		t.Skip("needs --services cloudsql,cloudsql-mysql")
	}
	svc := sqlAdminService(t, h)
	project := h.Project()
	sfx := fmt.Sprint(time.Now().UnixNano() % 1e6)
	name := "myml-every-" + sfx
	in := createSQLInstance(t, svc, project, &sqladmin.DatabaseInstance{Name: name, DatabaseVersion: "MYSQL_8_0",
		Region: "us-central1", RootPassword: "Root-pass1", Settings: &sqladmin.Settings{Tier: "db-custom-2-7680"}})
	if in.Settings.EnableGoogleMlIntegration {
		t.Fatal("a server created without enableGoogleMlIntegration has it")
	}

	drv := "cloudsql-myml-every-" + sfx
	cleanup, err := cloudsqlmysql.RegisterDriver(drv, connectorOptions(h)...)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cleanup() }()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	open := func(conn string) *sql.DB {
		t.Helper()
		db, err := sql.Open(drv, fmt.Sprintf("root:Root-pass1@%s(%s)/", drv, conn))
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	functions := func(db *sql.DB, what string) {
		t.Helper()
		var n int
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.ROUTINES WHERE ROUTINE_SCHEMA = 'mysql' AND ROUTINE_NAME IN ('ml_embedding', 'ml_predict_row')").Scan(&n); err != nil || n != 2 {
			t.Errorf("%s: %d of the two functions, %v", what, n, err)
		}
		var reply sql.NullString
		for _, q := range []string{"SELECT mysql.ml_embedding('" + embeddingModel + "', 'x')", "SELECT mysql.ml_predict_row('publishers/google/models/gemini-2.0-flash:generateContent', '{}')"} {
			if err := db.QueryRowContext(ctx, q).Scan(&reply); err == nil || !strings.Contains(err.Error(), "Failed to connect to remote host: Connection refused.") {
				t.Errorf("%s: %s: %v %v", what, q, reply, err)
			}
		}
	}
	primary := open(in.ConnectionName)
	functions(primary, "a server that never had the setting")

	// None of the functions' statements is in the binary log.
	rows, err := primary.QueryContext(ctx, "SHOW BINARY LOGS")
	if err != nil {
		t.Fatal(err)
	}
	var logs []string
	for rows.Next() {
		vals := make([]any, len(must2732(rows.Columns())))
		var file string
		vals[0] = &file
		for i := 1; i < len(vals); i++ {
			vals[i] = new(sql.RawBytes)
		}
		if err := rows.Scan(vals...); err != nil {
			t.Fatal(err)
		}
		logs = append(logs, file)
	}
	_ = rows.Close()
	for _, f := range logs {
		ev, err := primary.QueryContext(ctx, "SHOW BINLOG EVENTS IN '"+f+"'")
		if err != nil {
			t.Fatal(err)
		}
		cols := must2732(ev.Columns())
		for ev.Next() {
			vals := make([]sql.RawBytes, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := ev.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			if info := string(vals[len(vals)-1]); strings.Contains(info, "ml_embedding") || strings.Contains(info, "cloudsql_ml_call") {
				t.Errorf("binary log %s: %s", f, info)
			}
		}
		_ = ev.Close()
	}

	if _, err := primary.ExecContext(ctx, "CREATE DATABASE app"); err != nil {
		t.Fatal(err)
	}
	if _, err := primary.ExecContext(ctx, "CREATE TABLE app.t (v varchar(20) PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}
	r := createSQLInstance(t, svc, project, &sqladmin.DatabaseInstance{Name: name + "-r", MasterInstanceName: name,
		InstanceType: "READ_REPLICA_INSTANCE", Settings: &sqladmin.Settings{Tier: "db-custom-1-3840"}})
	replica := open(r.ConnectionName)
	functions(replica, "its read replica")
	// The replica follows its primary and holds no GTID its primary lacks.
	if _, err := primary.ExecContext(ctx, "INSERT INTO app.t VALUES ('after')"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Minute)
	for {
		var n int
		err := replica.QueryRowContext(ctx, "SELECT COUNT(*) FROM app.t WHERE v = 'after'").Scan(&n)
		if err == nil && n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the replica does not follow its primary: %d, %v; %s", n, err, replicaStatus2732(ctx, replica))
		}
		time.Sleep(2 * time.Second)
	}
	var mine string
	if err := replica.QueryRowContext(ctx, "SELECT @@GLOBAL.gtid_executed").Scan(&mine); err != nil {
		t.Fatal(err)
	}
	var subset int
	if err := primary.QueryRowContext(ctx, "SELECT GTID_SUBSET(?, @@GLOBAL.gtid_executed)", mine).Scan(&subset); err != nil || subset != 1 {
		t.Errorf("the replica holds GTIDs its primary lacks: %q, %d %v", mine, subset, err)
	}

	// A restart: super_read_only is on, persisted, when the start's SQL
	// runs, which must neither fail (mysqld would stop) nor leave it off.
	op, err := svc.Instances.Restart(project, r.Name).Do()
	if err != nil {
		t.Fatal(err)
	}
	waitSQLOp(t, svc, project, op)
	replica = open(r.ConnectionName)
	functions(replica, "the replica after a restart")
	var sro int
	if err := replica.QueryRowContext(ctx, "SELECT @@GLOBAL.super_read_only").Scan(&sro); err != nil || sro != 1 {
		t.Errorf("the replica's super_read_only after its restart: %d, %v", sro, err)
	}
	if err := replica.QueryRowContext(ctx, "SELECT @@GLOBAL.gtid_executed").Scan(&mine); err != nil {
		t.Fatal(err)
	}
	if err := primary.QueryRowContext(ctx, "SELECT GTID_SUBSET(?, @@GLOBAL.gtid_executed)", mine).Scan(&subset); err != nil || subset != 1 {
		t.Errorf("after its restart the replica holds GTIDs its primary lacks: %q, %d %v", mine, subset, err)
	}
}

func must2732[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// replicaStatus2732 is SHOW REPLICA STATUS's state and errors, for a failure's message.
func replicaStatus2732(ctx context.Context, db *sql.DB) string {
	rows, err := db.QueryContext(ctx, "SHOW REPLICA STATUS")
	if err != nil {
		return err.Error()
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	if !rows.Next() {
		return "no replica status"
	}
	vals := make([]sql.NullString, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	if err := rows.Scan(ptrs...); err != nil {
		return err.Error()
	}
	var out []string
	for i, c := range cols {
		switch c {
		case "Replica_IO_Running", "Replica_SQL_Running", "Last_IO_Error", "Last_SQL_Error", "Source_Host", "Source_Port", "Retrieved_Gtid_Set", "Executed_Gtid_Set":
			out = append(out, c+"="+vals[i].String)
		}
	}
	return strings.Join(out, " ")
}
