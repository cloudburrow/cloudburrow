// Package poolstats reads a managed connection pooler's figures: PgBouncer's
// SHOW POOLS (each pool's clients active and waiting, its server
// connections active and idle) and SHOW STATS (each database's average
// wait), on its own pgbouncer database, as components.PoolerStatsUser.
// Cloud SQL's per_database/conn_pool metrics (#2163) and AlloyDB's
// database/conn_pool metrics (#2261) are read from them.
package poolstats

import (
	"context"
	"fmt"
	"net"
	"strconv"

	"github.com/jackc/pgx/v5"

	"github.com/cloudburrow/cloudburrow/internal/components"
)

// Database is one database's pools now.
type Database struct {
	Database string
	// Pools is the pools of the database: one a user.
	Pools int64
	// ClientActive are the clients linked to a server connection or idle
	// with none needed; ClientWaiting those waiting for one.
	ClientActive, ClientWaiting int64
	// ServerActive are the server connections linked to a client;
	// ServerIdle those unused (idle, or used and awaiting a check).
	ServerActive, ServerIdle int64
	// AvgWaitUs is the clients' average wait for a server connection over
	// the pooler's last stats period, in microseconds.
	AvgWaitUs int64
}

// ErrUnreachable wraps the error of a pooler that could not be reached.
type ErrUnreachable struct{ Err error }

func (e ErrUnreachable) Error() string { return "cannot reach the connection pooler: " + e.Err.Error() }
func (e ErrUnreachable) Unwrap() error { return e.Err }

// Read reads the pools and stats by database of the pooler at addr
// (host:port), whose console trusts PoolerStatsUser there.
func Read(ctx context.Context, addr string) ([]Database, error) {
	c, err := console(ctx, addr)
	if err != nil {
		return nil, err
	}
	defer c.Close(context.Background())
	pools, err := showRows(ctx, c, "SHOW POOLS")
	if err != nil {
		return nil, err
	}
	stats, err := showRows(ctx, c, "SHOW STATS")
	if err != nil {
		return nil, err
	}
	return ByDatabase(pools, stats), nil
}

// Clients is the SHOW CLIENTS rows, by column, of the pooler at addr
// (host:port), whose console trusts PoolerStatsUser there.
func Clients(ctx context.Context, addr string) ([]map[string]string, error) {
	c, err := console(ctx, addr)
	if err != nil {
		return nil, err
	}
	defer c.Close(context.Background())
	return showRows(ctx, c, "SHOW CLIENTS")
}

// console signs in to the console of the pooler at addr as
// PoolerStatsUser.
func console(ctx context.Context, addr string) (*pgx.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	cfg, err := pgx.ParseConfig(fmt.Sprintf("postgres://%s@%s:%s/pgbouncer?sslmode=disable", components.PoolerStatsUser, host, port))
	if err != nil {
		return nil, err
	}
	// The pooler's console speaks the simple query protocol alone.
	cfg.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	c, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return nil, ErrUnreachable{err}
	}
	return c, nil
}

// ByDatabase sums SHOW POOLS' rows by database, with SHOW STATS'
// avg_wait_time; the pooler's own database is left out, and a server
// database named pgbouncer, which an AlloyDB pooler knows by
// components.AlloyDBPgBouncerAlias (#2386), is named pgbouncer.
func ByDatabase(pools, stats []map[string]string) []Database {
	num := func(r map[string]string, k string) int64 {
		n, _ := strconv.ParseInt(r[k], 10, 64)
		return n
	}
	byDB := map[string]*Database{}
	var order []string
	get := func(db string) *Database {
		if d := byDB[db]; d != nil {
			return d
		}
		d := &Database{Database: db}
		byDB[db] = d
		order = append(order, db)
		return d
	}
	for _, r := range pools {
		db := r["database"]
		if db == "" || db == "pgbouncer" {
			continue
		}
		d := get(ServerDatabase(db))
		d.Pools++
		d.ClientActive += num(r, "cl_active")
		d.ClientWaiting += num(r, "cl_waiting")
		d.ServerActive += num(r, "sv_active")
		d.ServerIdle += num(r, "sv_idle") + num(r, "sv_used")
	}
	for _, r := range stats {
		if d := byDB[ServerDatabase(r["database"])]; d != nil && r["database"] != "pgbouncer" {
			d.AvgWaitUs = num(r, "avg_wait_time")
		}
	}
	out := make([]Database, 0, len(order))
	for _, db := range order {
		out = append(out, *byDB[db])
	}
	return out
}

// ServerDatabase is the server's database a pooler's pool of db is of:
// pgbouncer for components.AlloyDBPgBouncerAlias, else db.
func ServerDatabase(db string) string {
	if db == components.AlloyDBPgBouncerAlias {
		return "pgbouncer"
	}
	return db
}

// showRows runs one of the console's SHOW commands, each row by column.
func showRows(ctx context.Context, c *pgx.Conn, cmd string) ([]map[string]string, error) {
	rows, err := c.Query(ctx, cmd)
	if err != nil {
		return nil, fmt.Errorf("the pooler's %s: %w", cmd, err)
	}
	defer rows.Close()
	var out []map[string]string
	for rows.Next() {
		fields := rows.FieldDescriptions()
		r := map[string]string{}
		for i, v := range rows.RawValues() {
			if i < len(fields) && v != nil {
				r[fields[i].Name] = string(v)
			}
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("the pooler's %s: %w", cmd, err)
	}
	return out, nil
}
