//go:build compat

package compat

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// TestAlloyDBPoolerStatsConsole2386 (#2386): managed connection pooling's
// statistics console, as Google's "Monitor managed connection pooling"
// describes it (docs.cloud.google.com/alloydb/docs/configure-managed-
// connection-pooling, re-read 2026-12-02), through the official AlloyDB
// Go client, the AlloyDB Go connector, pgx and psql. A primary created
// with connection_pool_config on and the stats_users flag naming one user:
//   - pooler_count is 1, the one pooler running;
//   - through the connector (the Auth Proxy pooler's side), the listed
//     user signs in to alloydb_mcp_stats_authproxy_pooler1 and runs SHOW
//     POOLS, SHOW STATS and SHOW CLIENTS, PgBouncer's columns, whose rows
//     name the console's database as the client did, and show a pooled
//     client's postgres database and the user's own connection, each
//     client at the address and port it connected from;
//   - a user stats_users does not list, with the right password, is
//     refused ("not allowed"); the listed user's wrong password is
//     refused (PgBouncer's "SASL authentication failed"); a command a
//     stats user may not run is refused ("admin access needed");
//   - 6432's pooler's database, alloydb_mcp_stats_1, is no console
//     through the connector: the server has no such database;
//   - a database named pgbouncer is reached through the pooler, and the
//     console names its pool pgbouncer;
//   - a role with the REPLICATION attribute is refused by the pooler
//     (Google: "aren't supported"; PgBouncer's "no such user") and signs
//     in on 5432;
//   - on port 6432, at the host port of the instance's private IP that
//     the console's Instances list shows (its public IP's 6432 pools
//     nothing, #2574), the user reads alloydb_mcp_stats_1 with pgx and
//     psql, its own SHOW CLIENTS row at its own address; the Auth Proxy
//     pooler's database is no console there.
//
// covers: google.cloud.alloydb.v1.AlloyDBAdmin/CreateInstance, google.cloud.alloydb.v1.AlloyDBAdmin/CreateUser, google.cloud.alloydb.v1.AlloyDBAdmin/GetInstance
func TestAlloyDBPoolerStatsConsole2386(t *testing.T) {
	h := New(t)
	c := alloyDBClients(t, h)["grpc"]
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()

	name, primary := alloyDBCluster(ctx, t, h, c, "us-central1", "ps", &alloydbpb.Instance{
		ConnectionPoolConfig: &alloydbpb.Instance_ConnectionPoolConfig{Enabled: true,
			Flags: map[string]string{"pool_mode": "transaction", "stats_users": "statsreader"}}})
	if pc := primary.GetConnectionPoolConfig(); !pc.GetEnabled() || pc.GetPoolerCount() != 1 || pc.GetFlags()["stats_users"] != "statsreader" {
		t.Fatalf("connection_pool_config %v; want enabled, stats_users statsreader, pooler_count 1", pc)
	}
	if _, err := c.CreateUser(ctx, &alloydbpb.CreateUserRequest{Parent: name, UserId: "statsreader", User: &alloydbpb.User{
		UserType: alloydbpb.User_ALLOYDB_BUILT_IN, Password: "stats-pw"}}); err != nil {
		t.Fatal(err)
	}
	if in, err := c.GetInstance(ctx, &alloydbpb.GetInstanceRequest{Name: primary.GetName()}); err != nil || in.GetConnectionPoolConfig().GetPoolerCount() != 1 {
		t.Fatalf("GetInstance: pooler_count %d, %v; want 1", in.GetConnectionPoolConfig().GetPoolerCount(), err)
	}

	d := alloyDBDialer(t, h)
	const authProxyStats = "alloydb_mcp_stats_authproxy_pooler1"
	// viaConnector signs in through the connector; from is the address the
	// connection came from, as the server's listener sees it.
	viaConnector := func(user, password, db string) (conn *pgx.Conn, from net.Addr, err error) {
		cfg, err := pgx.ParseConfig(fmt.Sprintf("user=%s password=%s dbname=%s sslmode=disable", user, password, db))
		if err != nil {
			return nil, nil, err
		}
		cfg.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
		cfg.DialFunc = func(ctx context.Context, _, _ string) (net.Conn, error) {
			c, err := d.Dial(ctx, primary.GetName())
			if err == nil {
				from = c.LocalAddr()
			}
			return c, err
		}
		conn, err = pgx.ConnectConfig(ctx, cfg)
		return conn, from, err
	}
	// A client pooled on the Auth Proxy pooler's side, held open.
	app, appFrom, err := viaConnector("postgres", "burrow-pw", "postgres")
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close(context.Background())
	var one int
	if err := app.QueryRow(ctx, "SELECT 1").Scan(&one); err != nil {
		t.Fatal(err)
	}

	stats, statsFrom, err := viaConnector("statsreader", "stats-pw", authProxyStats)
	if err != nil {
		t.Fatalf("statsreader to %s through the connector: %v", authProxyStats, err)
	}
	defer stats.Close(context.Background())
	checkConsole(ctx, t, stats, authProxyStats, "the Auth Proxy pooler")
	checkClientAddr(ctx, t, stats, "the Auth Proxy pooler", "postgres", "postgres", appFrom)
	checkClientAddr(ctx, t, stats, "the Auth Proxy pooler", "statsreader", authProxyStats, statsFrom)

	// Refusals.
	if _, _, err := viaConnector("postgres", "burrow-pw", authProxyStats); !pgErr(err, "08P01", "not allowed") {
		t.Errorf("postgres, not in stats_users, to the console: %v; want FATAL 08P01 not allowed", err)
	}
	// PgBouncer checks the password against the server's SCRAM secret,
	// and refuses a wrong one in its own words.
	if _, _, err := viaConnector("statsreader", "wrong", authProxyStats); !pgErr(err, "08P01", "authentication failed") {
		t.Errorf("statsreader's wrong password: %v; want PgBouncer's FATAL 08P01 SASL authentication failed", err)
	}
	if _, err := stats.Exec(ctx, "RELOAD"); !pgErr(err, "", "admin access needed") {
		t.Errorf("RELOAD as a stats user: %v; want admin access needed", err)
	}
	if _, _, err := viaConnector("statsreader", "stats-pw", "alloydb_mcp_stats_1"); !pgErr(err, "3D000", "alloydb_mcp_stats_1") {
		t.Errorf("6432's console through the connector: %v; want the server's 3D000 database does not exist", err)
	}

	// A database named pgbouncer, through the pooler; the console names
	// its pool pgbouncer.
	if _, err := app.Exec(ctx, "CREATE DATABASE pgbouncer"); err != nil {
		t.Fatal(err)
	}
	pb, _, err := viaConnector("postgres", "burrow-pw", "pgbouncer")
	if err != nil {
		t.Fatalf("the database pgbouncer through the connector: %v", err)
	}
	var db string
	if err := pb.QueryRow(ctx, "SELECT current_database()").Scan(&db); err != nil || db != "pgbouncer" {
		t.Errorf("the database pgbouncer through the connector is %q, %v", db, err)
	}
	if dbs := showDatabases(ctx, t, stats, "SHOW POOLS"); !dbs["pgbouncer"] || dbs["cloudburrow_pgbouncer_database"] {
		t.Errorf("SHOW POOLS databases %v; want pgbouncer, by that name", dbs)
	}
	pb.Close(ctx)

	// A role with the REPLICATION attribute is not pooled.
	if _, err := app.Exec(ctx, "CREATE ROLE replicator LOGIN REPLICATION PASSWORD 'repl-pw'"); err != nil {
		t.Fatal(err)
	}
	// PgBouncer finds no password for it: its "no such user".
	if _, _, err := viaConnector("replicator", "repl-pw", "postgres"); !pgErr(err, "08P01", "no such user") {
		t.Errorf("a REPLICATION role through the pooler: %v; want PgBouncer's FATAL 08P01 no such user", err)
	}

	direct, pooler := alloyDBInstancePorts(t, h, name, primary)
	t.Logf("the primary's 5432 is at %s, its 6432 at %s", direct, pooler)
	dial := func(addr, user, password, db string) (*pgx.Conn, error) {
		host, port, _ := net.SplitHostPort(addr)
		cfg, err := pgx.ParseConfig(fmt.Sprintf("host=%s port=%s user=%s password=%s dbname=%s sslmode=require connect_timeout=10",
			host, port, user, password, db))
		if err != nil {
			return nil, err
		}
		cfg.TLSConfig = &tls.Config{InsecureSkipVerify: true}
		cfg.Fallbacks = nil
		cfg.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
		return pgx.ConnectConfig(ctx, cfg)
	}
	// The REPLICATION role signs in to the server itself on 5432.
	if r, err := dial(direct, "replicator", "repl-pw", "postgres"); err != nil {
		t.Errorf("the REPLICATION role on 5432: %v", err)
	} else {
		r.Close(ctx)
	}
	// A client of 6432's pooler, so its pools show a database.
	x, err := dial(pooler, "postgres", "burrow-pw", "postgres")
	if err != nil {
		t.Fatal(err)
	}
	defer x.Close(context.Background())
	if err := x.QueryRow(ctx, "SELECT 1").Scan(&one); err != nil {
		t.Fatal(err)
	}
	ds, err := dial(pooler, "statsreader", "stats-pw", "alloydb_mcp_stats_1")
	if err != nil {
		t.Fatalf("statsreader to alloydb_mcp_stats_1 on 6432: %v", err)
	}
	defer ds.Close(context.Background())
	checkConsole(ctx, t, ds, "alloydb_mcp_stats_1", "6432's pooler")
	checkClientAddr(ctx, t, ds, "6432's pooler", "postgres", "postgres", x.PgConn().Conn().LocalAddr())
	checkClientAddr(ctx, t, ds, "6432's pooler", "statsreader", "alloydb_mcp_stats_1", ds.PgConn().Conn().LocalAddr())
	if _, err := dial(pooler, "statsreader", "stats-pw", authProxyStats); !pgErr(err, "3D000", authProxyStats) {
		t.Errorf("the Auth Proxy pooler's console on 6432: %v; want 3D000", err)
	}
	if pb, err := dial(pooler, "postgres", "burrow-pw", "pgbouncer"); err != nil {
		t.Errorf("the database pgbouncer on 6432: %v", err)
	} else {
		if err := pb.QueryRow(ctx, "SELECT current_database()").Scan(&db); err != nil || db != "pgbouncer" {
			t.Errorf("the database pgbouncer on 6432 is %q, %v", db, err)
		}
		pb.Close(ctx)
	}
	if _, err := dial(pooler, "replicator", "repl-pw", "postgres"); !pgErr(err, "08P01", "no such user") {
		t.Errorf("a REPLICATION role on 6432: %v; want PgBouncer's FATAL 08P01 no such user", err)
	}

	// psql, PostgreSQL's own client, reads the console on 6432.
	out := alloyDBPsql(ctx, t, pooler, "statsreader", "stats-pw", "alloydb_mcp_stats_1", "SHOW POOLS", "SHOW CLIENTS")
	if !strings.Contains(out, "|alloydb_mcp_stats_1|") || !strings.Contains(out, "|postgres|") || strings.Contains(out, "|pgbouncer|statsreader") {
		t.Errorf("psql's SHOW POOLS and SHOW CLIENTS on alloydb_mcp_stats_1:\n%s", out)
	}
}

// alloyDBInstancePorts are where the instance in of cluster serves 5432
// and 6432 (host:port): its own address's 5432, or, with none of its own,
// the port of its own that the console's Instances list shows (#2386);
// and the pooler's 6432 the list shows, which for an instance with
// public IP is its private IP's: managed connection pooling isn't
// supported for public IP connections (#2574).
func alloyDBInstancePorts(t *testing.T, h *Harness, cluster string, in *alloydbpb.Instance) (direct, pooler string) {
	t.Helper()
	fields := alloyDBInstanceFields(t, h, cluster, in)
	direct, pooler = fields["Port 5432 (direct)"], fields["Port 6432 (connection pooling)"]
	if alloyDBOwnAddress(in) {
		direct = net.JoinHostPort(in.GetPublicIpAddress(), "5432")
	}
	if !strings.Contains(direct, ":") || !strings.Contains(pooler, ":") {
		t.Fatalf("the console's Instances list shows no ports for %s (5432 %q, 6432 %q)", in.GetName(), direct, pooler)
	}
	return direct, pooler
}

// alloyDBInstanceFields are the fields of in's row in the console's
// Instances list of cluster, its hidden columns among them.
func alloyDBInstanceFields(t *testing.T, h *Harness, cluster string, in *alloydbpb.Instance) map[string]string {
	t.Helper()
	var page struct {
		Sections []struct {
			Listing struct {
				Items []struct {
					Name   string            `json:"name"`
					Fields map[string]string `json:"fields"`
				} `json:"items"`
			} `json:"listing"`
		} `json:"sections"`
	}
	q := url.Values{"project": {h.Project()}, "name": {cluster}}
	consoleJSON(t, consoleAddr(t, h), http.MethodGet, "/api/detail/alloydb?"+q.Encode(), "", &page)
	id := in.GetName()[strings.LastIndex(in.GetName(), "/")+1:]
	for _, s := range page.Sections {
		for _, it := range s.Listing.Items {
			if it.Name == id {
				return it.Fields
			}
		}
	}
	t.Fatalf("the console's Instances list has no row for %s", in.GetName())
	return nil
}

// alloyDBPsql runs psql (the official postgres image's) with each command
// of cmds (-c) against db at addr, unaligned, and returns its output, each
// line between bars. On an instance address
// of its own (Linux) it shares the host's network; else it runs on an
// internal Docker network, with no route out, whose only peer is a relay
// to addr on the host (loopbackNetwork). The pooler's 127.0.0.1 port is
// its private IP's (#2574), a listener on the host's loopback alone that
// `up` does not publish to the cluster: internalNetwork's relay dialled
// the kind network's gateway at that port on Docker Engine, where nothing
// listens, and its close of the accepted connection reached psql as
// "server closed the connection unexpectedly" (main runs 49063106371,
// 49075073682 and 49089741994).
func alloyDBPsql(ctx context.Context, t *testing.T, addr, user, password, db string, cmds ...string) string {
	t.Helper()
	if exec.Command("docker", "info").Run() != nil {
		t.Skip("docker is not available for psql")
	}
	host, port, _ := net.SplitHostPort(addr)
	image := dmsPostgresImage(ctx, t)
	args := []string{"run", "--rm", dmsNoPull, "-e", "PGPASSWORD=" + password, "-e", "PGCONNECT_TIMEOUT=20"}
	if host == "127.0.0.1" {
		args = append(args, "--network", loopbackNetwork(t, ctx, image, addr))
		host = "host.docker.internal"
	} else {
		args = append(args, "--network", "host")
	}
	args = append(args, "--entrypoint", "psql", image,
		fmt.Sprintf("host=%s port=%s user=%s dbname=%s sslmode=require", host, port, user, db), "-At")
	for _, c := range cmds {
		args = append(args, "-c", c)
	}
	out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("psql: %v\n%s", err, out)
	}
	return "\n" + strings.ReplaceAll(string(out), "\n", "|\n|")
}

// checkClientAddr checks that conn's console's SHOW CLIENTS has a row of
// user on db at from's address and port: the address the client
// connected from, not the pooler's port-forward's.
func checkClientAddr(ctx context.Context, t *testing.T, conn *pgx.Conn, which, user, db string, from net.Addr) {
	t.Helper()
	host, port, err := net.SplitHostPort(from.String())
	if err != nil {
		t.Fatalf("%s: the client's address %v: %v", which, from, err)
	}
	rows, err := conn.Query(ctx, "SHOW CLIENTS")
	if err != nil {
		t.Fatalf("%s's SHOW CLIENTS: %v", which, err)
	}
	var seen []string
	for rows.Next() {
		r := map[string]string{}
		for i, f := range rows.FieldDescriptions() {
			r[f.Name] = string(rows.RawValues()[i])
		}
		if r["user"] == user && r["database"] == db {
			seen = append(seen, r["addr"]+":"+r["port"])
			if r["addr"] == host && r["port"] == port {
				rows.Close()
				return
			}
		}
	}
	rows.Close()
	t.Errorf("%s's SHOW CLIENTS has %s on %s at %v; want %s:%s, where it connected from", which, user, db, seen, host, port)
}

// showDatabases is the database column's values of conn's console's cmd.
func showDatabases(ctx context.Context, t *testing.T, conn *pgx.Conn, cmd string) map[string]bool {
	t.Helper()
	rows, err := conn.Query(ctx, cmd)
	if err != nil {
		t.Fatalf("%s: %v", cmd, err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		for i, f := range rows.FieldDescriptions() {
			if f.Name == "database" {
				out[string(rows.RawValues()[i])] = true
			}
		}
	}
	return out
}

// checkConsole runs SHOW POOLS, SHOW STATS and SHOW CLIENTS on a pooler's
// statistics console db, and checks PgBouncer's columns and that the rows
// name db and the pooled postgres database.
func checkConsole(ctx context.Context, t *testing.T, conn *pgx.Conn, db, which string) {
	t.Helper()
	for _, c := range []struct {
		cmd  string
		cols []string
	}{
		{"SHOW POOLS", []string{"database", "user", "cl_active", "cl_waiting", "sv_active", "sv_idle", "sv_used", "maxwait", "pool_mode"}},
		{"SHOW STATS", []string{"database", "total_xact_count", "total_query_count", "total_wait_time", "avg_wait_time"}},
		{"SHOW CLIENTS", []string{"type", "user", "database", "state", "addr", "port"}},
	} {
		rows, err := conn.Query(ctx, c.cmd)
		if err != nil {
			t.Errorf("%s's %s: %v", which, c.cmd, err)
			continue
		}
		var have []string
		for _, f := range rows.FieldDescriptions() {
			have = append(have, f.Name)
		}
		dbs := map[string]bool{}
		users := map[string]bool{}
		for rows.Next() {
			vals := rows.RawValues()
			for i, f := range rows.FieldDescriptions() {
				switch f.Name {
				case "database":
					dbs[string(vals[i])] = true
				case "user":
					users[string(vals[i])] = true
				}
			}
		}
		if err := rows.Err(); err != nil {
			t.Errorf("%s's %s: %v", which, c.cmd, err)
			continue
		}
		for _, col := range c.cols {
			if !contains(have, col) {
				t.Errorf("%s's %s has no column %s: %v", which, c.cmd, col, have)
			}
		}
		if dbs["pgbouncer"] {
			t.Errorf("%s's %s names PgBouncer's console database: %v", which, c.cmd, dbs)
		}
		switch c.cmd {
		case "SHOW POOLS", "SHOW STATS":
			if !dbs["postgres"] || !dbs[db] {
				t.Errorf("%s's %s databases %v; want postgres and %s", which, c.cmd, dbs, db)
			}
		case "SHOW CLIENTS":
			if !dbs[db] || !users["statsreader"] {
				t.Errorf("%s's SHOW CLIENTS: databases %v, users %v; want statsreader on %s", which, dbs, users, db)
			}
		}
	}
}

// pgErr is whether err is a PostgreSQL error with code (any when "") whose
// message contains msg.
func pgErr(err error, code, msg string) bool {
	var pe *pgconn.PgError
	if !errors.As(err, &pe) {
		return false
	}
	return (code == "" || pe.Code == code) && strings.Contains(pe.Message, msg)
}
