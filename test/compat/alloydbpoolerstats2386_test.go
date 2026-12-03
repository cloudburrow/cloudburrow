//go:build compat

package compat

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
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
// Go client, the AlloyDB Go connector and pgx. A primary created with
// connection_pool_config on and the stats_users flag naming one user:
//   - pooler_count is 1, the one pooler running;
//   - through the connector (the Auth Proxy pooler's side), the listed
//     user signs in to alloydb_mcp_stats_authproxy_pooler1 and runs SHOW
//     POOLS, SHOW STATS and SHOW CLIENTS, PgBouncer's columns, whose rows
//     name the console's database as the client did, and show a pooled
//     client's postgres database and the user's own connection;
//   - a user stats_users does not list, with the right password, is
//     refused ("not allowed"); the listed user's wrong password is
//     refused (PgBouncer's "SASL authentication failed"); a command a stats user may not run is refused ("admin
//     access needed");
//   - 6432's pooler's database, alloydb_mcp_stats_1, is no console
//     through the connector: the server has no such database;
//   - on port 6432 (where the instance has its own address), the user
//     reads alloydb_mcp_stats_1, and neither the Auth Proxy pooler's
//     database nor PgBouncer's own, pgbouncer, is a console there.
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
	// A client pooled on the Auth Proxy pooler's side, held open.
	app := alloyDBConn(ctx, t, d, primary.GetName(), "postgres", "burrow-pw")
	var one int
	if err := app.QueryRow(ctx, "SELECT 1", pgx.QueryExecModeSimpleProtocol).Scan(&one); err != nil {
		t.Fatal(err)
	}

	const authProxyStats = "alloydb_mcp_stats_authproxy_pooler1"
	viaConnector := func(user, password, db string) (*pgx.Conn, error) {
		cfg, err := pgx.ParseConfig(fmt.Sprintf("user=%s password=%s dbname=%s sslmode=disable", user, password, db))
		if err != nil {
			return nil, err
		}
		cfg.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
		cfg.DialFunc = func(ctx context.Context, _, _ string) (net.Conn, error) { return d.Dial(ctx, primary.GetName()) }
		return pgx.ConnectConfig(ctx, cfg)
	}
	stats, err := viaConnector("statsreader", "stats-pw", authProxyStats)
	if err != nil {
		t.Fatalf("statsreader to %s through the connector: %v", authProxyStats, err)
	}
	defer stats.Close(context.Background())
	checkConsole(ctx, t, stats, authProxyStats, "the Auth Proxy pooler")

	// Refusals.
	if _, err := viaConnector("postgres", "burrow-pw", authProxyStats); !pgErr(err, "08P01", "not allowed") {
		t.Errorf("postgres, not in stats_users, to the console: %v; want FATAL 08P01 not allowed", err)
	}
	// PgBouncer checks the password against the server's SCRAM secret,
	// and refuses a wrong one in its own words.
	if _, err := viaConnector("statsreader", "wrong", authProxyStats); !pgErr(err, "08P01", "authentication failed") {
		t.Errorf("statsreader's wrong password: %v; want PgBouncer's FATAL 08P01 SASL authentication failed", err)
	}
	if _, err := stats.Exec(ctx, "RELOAD"); !pgErr(err, "", "admin access needed") {
		t.Errorf("RELOAD as a stats user: %v; want admin access needed", err)
	}
	if _, err := viaConnector("statsreader", "stats-pw", "alloydb_mcp_stats_1"); !pgErr(err, "3D000", "alloydb_mcp_stats_1") {
		t.Errorf("6432's console through the connector: %v; want the server's 3D000 database does not exist", err)
	}

	if !alloyDBOwnAddress(primary) {
		t.Logf("the primary shares the host's address %s (no spare loopback address here): port 6432's console not checked", primary.GetPublicIpAddress())
		return
	}
	direct := func(user, password, db string) (*pgx.Conn, error) {
		cfg, err := pgx.ParseConfig(fmt.Sprintf("host=%s port=6432 user=%s password=%s dbname=%s sslmode=require connect_timeout=10",
			primary.GetPublicIpAddress(), user, password, db))
		if err != nil {
			return nil, err
		}
		cfg.TLSConfig = &tls.Config{InsecureSkipVerify: true}
		cfg.Fallbacks = nil
		cfg.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
		return pgx.ConnectConfig(ctx, cfg)
	}
	// A client of 6432's pooler, so its pools show a database.
	x, err := direct("postgres", "burrow-pw", "postgres")
	if err != nil {
		t.Fatal(err)
	}
	defer x.Close(context.Background())
	if err := x.QueryRow(ctx, "SELECT 1").Scan(&one); err != nil {
		t.Fatal(err)
	}
	ds, err := direct("statsreader", "stats-pw", "alloydb_mcp_stats_1")
	if err != nil {
		t.Fatalf("statsreader to alloydb_mcp_stats_1 on 6432: %v", err)
	}
	defer ds.Close(context.Background())
	checkConsole(ctx, t, ds, "alloydb_mcp_stats_1", "6432's pooler")
	if _, err := direct("statsreader", "stats-pw", authProxyStats); !pgErr(err, "3D000", authProxyStats) {
		t.Errorf("the Auth Proxy pooler's console on 6432: %v; want 3D000", err)
	}
	if _, err := direct("statsreader", "stats-pw", "pgbouncer"); !pgErr(err, "3D000", "pgbouncer") {
		t.Errorf("PgBouncer's own console name on 6432: %v; want 3D000", err)
	}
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
