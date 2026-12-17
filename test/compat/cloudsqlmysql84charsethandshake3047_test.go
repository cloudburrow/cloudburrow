//go:build compat

package compat

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	cloudsqlmysql "cloud.google.com/go/cloudsqlconn/mysql/mysql"
	sqladmin "google.golang.org/api/sqladmin/v1"
)

// TestCloudSQLMySQL84SkipCharsetHandshake3047 (#3047):
// skip_character_set_client_handshake, which Google's flags page lists
// for every MySQL version ("boolean | on | off | default: off", no version
// note; re-read 2026-12-16), on MySQL 8.4, whose mysqld no longer has the
// option (removed in 8.3.0) and failed to start with it. Through the mysql
// client behind Google's Cloud SQL Auth Proxy (on an internal Docker
// network) and the official Go connector:
//   - an 8.4 instance created with the flag on starts, and a session that
//     asks for latin1 gets the server's utf8mb4, as mysqld 8.0 does with
//     the option; a later SET NAMES still applies;
//   - patched off, the session keeps the latin1 it asked for;
//   - on 8.0, whose mysqld takes the option itself, the flag still gives
//     the session the server's utf8mb4.
//
// covers: sql.instances.insert, sql.instances.get, sql.instances.patch, sql.instances.delete, sql.operations.get, sql.connect.get, sql.connect.generateEphemeral
func TestCloudSQLMySQL84SkipCharsetHandshake3047(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvMySQL) == "" {
		t.Skip("needs --services cloudsql-mysql")
	}
	if os.Getenv(EnvCLI) == "" {
		t.Skipf("%s is not set", EnvCLI)
	}
	if exec.Command("docker", "info").Run() != nil {
		t.Skip("docker is not available")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	svc := sqlAdminService(t, h)
	p := h.Project()
	suffix := fmt.Sprint(time.Now().UnixNano() % 1e6)
	flagOn := []*sqladmin.DatabaseFlags{{Name: "skip_character_set_client_handshake", Value: "on"}}
	in84 := createSQLInstance(t, svc, p, &sqladmin.DatabaseInstance{Name: "ct-hs84-" + suffix, DatabaseVersion: "MYSQL_8_4", RootPassword: "Root-pass1",
		Region: "us-central1", Settings: &sqladmin.Settings{Tier: "db-custom-1-3840", DatabaseFlags: flagOn}})
	if in84.State != "RUNNABLE" {
		t.Fatalf("the 8.4 instance with the flag on: %s", in84.State)
	}
	in80 := createSQLInstance(t, svc, p, &sqladmin.DatabaseInstance{Name: "ct-hs80-" + suffix, DatabaseVersion: "MYSQL_8_0", RootPassword: "Root-pass1",
		Region: "us-central1", Settings: &sqladmin.Settings{Tier: "db-custom-1-3840", DatabaseFlags: flagOn}})

	run := mysqlClientSandbox(ctx, t)
	client := func(conn, port string) string {
		t.Helper()
		out, err := run(t, strings.Join([]string{
			"SELECT CONCAT('CS=', @@character_set_client, '|', @@collation_connection, '|', @@character_set_results);",
			"SET NAMES latin1;",
			"SELECT CONCAT('NAMES=', @@character_set_client, '|', @@character_set_results);",
			"",
		}, "\n"), []string{"-e", "MYSQL_PWD=Root-pass1"}, "proxy", conn, port,
			"mysql", "-h", "127.0.0.1", "-P", port, "-u", "root", "-N", "--force", "--default-character-set=latin1", "--get-server-public-key")
		t.Logf("the mysql client on %s:\n%s", conn, out)
		if err != nil {
			t.Fatalf("the client did not run: %v", err)
		}
		return out
	}
	drv := "cloudsql-hs3047-" + suffix
	cleanup, err := cloudsqlmysql.RegisterDriver(drv, connectorOptions(h)...)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cleanup() }()
	connector := func(conn string) string {
		t.Helper()
		db, err := sql.Open(drv, fmt.Sprintf("root:Root-pass1@%s(%s)/?collation=latin1_swedish_ci", drv, conn))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		db.SetMaxOpenConns(1)
		var cs string
		eventually(t, "the connector's session on "+conn, func() error { return db.QueryRowContext(ctx, "SELECT @@character_set_client").Scan(&cs) })
		return cs
	}

	// 8.4, the flag on: the server's character sets, as 8.0's mysqld does.
	wantLines3047(t, client(in84.ConnectionName, "6547"), "CS=utf8mb4|utf8mb4_0900_ai_ci|utf8mb4", "NAMES=latin1|latin1")
	if cs := connector(in84.ConnectionName); cs != "utf8mb4" {
		t.Errorf("the connector's session on 8.4 with the flag on: %q, want the server's utf8mb4", cs)
	}

	// 8.0, the flag on: mysqld's own option, unchanged.
	wantLines3047(t, client(in80.ConnectionName, "6548"), "CS=utf8mb4|utf8mb4_0900_ai_ci|utf8mb4", "NAMES=latin1|latin1")
	if cs := connector(in80.ConnectionName); cs != "utf8mb4" {
		t.Errorf("the connector's session on 8.0 with the flag on: %q, want the server's utf8mb4", cs)
	}

	// 8.4, the flag off: the client's own latin1.
	op, err := svc.Instances.Patch(p, in84.Name, &sqladmin.DatabaseInstance{Settings: &sqladmin.Settings{
		DatabaseFlags: []*sqladmin.DatabaseFlags{{Name: "skip_character_set_client_handshake", Value: "off"}}}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	if op = waitSQLOpDone(t, svc, p, op); op.Error != nil {
		t.Fatalf("patch: %+v", op.Error.Errors[0])
	}
	wantLines3047(t, client(in84.ConnectionName, "6549"), "CS=latin1|latin1_swedish_ci|latin1", "NAMES=latin1|latin1")
	if cs := connector(in84.ConnectionName); cs != "latin1" {
		t.Errorf("the connector's session on 8.4 with the flag off: %q, want its own latin1", cs)
	}

	// On again by a patch: the restarted 8.4 server starts and the front
	// gives the server's character sets again.
	op, err = svc.Instances.Patch(p, in84.Name, &sqladmin.DatabaseInstance{Settings: &sqladmin.Settings{DatabaseFlags: flagOn}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	if op = waitSQLOpDone(t, svc, p, op); op.Error != nil {
		t.Fatalf("patch: %+v", op.Error.Errors[0])
	}
	if got, err := svc.Instances.Get(p, in84.Name).Do(); err != nil || got.State != "RUNNABLE" {
		t.Fatalf("after the patch: %v %v", got, err)
	}
	wantLines3047(t, client(in84.ConnectionName, "6550"), "CS=utf8mb4|utf8mb4_0900_ai_ci|utf8mb4")
}

// wantLines3047 checks that out has each of want as a line of its own.
func wantLines3047(t *testing.T, out string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains("\n"+out, "\n"+w+"\n") {
			t.Errorf("the client's output lacks the line %q", w)
		}
	}
}
