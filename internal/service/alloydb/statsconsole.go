package alloydb

// Managed connection pooling's statistics console (#2386), as Google
// documents it (docs.cloud.google.com/alloydb/docs/configure-managed-
// connection-pooling, "Monitor managed connection pooling", re-read
// 2026-12-02): "Each individual connection pooler instance maintains its
// own metrics in a uniquely numbered database", alloydb_mcp_stats_{ID}
// for the poolers on port 6432 ("The ID is 1, up to the number of poolers
// running on the instance") and alloydb_mcp_stats_authproxy_pooler1 for
// the Auth Proxy pooler, "reachable only by connecting using the Auth
// Proxy client". "By default, no database users are authorized to access
// the stats console": the users the stats_users flag lists are, and they
// run PgBouncer's SHOW commands there (SHOW STATS, SHOW POOLS, SHOW
// CLIENTS, and the rest of PgBouncer's list).
//
// Each pooler here is PgBouncer, whose console is its database pgbouncer;
// the flag is its stats_users (components.CloudSQLPooler). Every client
// of a pooler reaches it through this server's listeners (listeners.go),
// so a sign-in to a pooler's statistics database is sent to that pooler's
// console: to the pooler of that ID's node, on the same side (6432's, or
// the connectors' and Auth Proxy's), with the database renamed pgbouncer,
// and the console's rows name the database as the client did. PgBouncer
// checks the password, as for any sign-in through it, and then the user:
// one stats_users does not list is refused with its "not allowed". A
// statistics database of another pooler, or of the other side, is no
// console here: the sign-in goes on to the server, which has no such
// database. PgBouncer's own name, pgbouncer, is not its console through
// these listeners.
// UNVERIFIED (re-read 2026-12-02: docs.cloud.google.com/alloydb/docs/configure-managed-connection-pooling):
// Google documents no error of the console; these are PgBouncer's (an
// unlisted user's "not allowed", SQLSTATE 08P01; a command a stats user
// may not run, "admin access needed"). A client's address in SHOW CLIENTS
// is the pooler's port-forward's here.

import (
	"bufio"
	"encoding/binary"
	"io"
	"strings"

	alloydbpb "cloud.google.com/go/alloydb/apiv1/alloydbpb"

	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/pgwire"
)

// StatsDatabasePrefix is the start of a pooler's statistics database's
// name: alloydb_mcp_stats_ and its ID (PoolerID).
const StatsDatabasePrefix = "alloydb_mcp_stats_"

// pgbouncerConsole is PgBouncer's name for its console database.
const pgbouncerConsole = "pgbouncer"

// StatsDatabase is node's pooler's statistics database: its direct
// clients', or the connectors' and Auth Proxy's when connectors.
func StatsDatabase(node int, connectors bool) string {
	return StatsDatabasePrefix + PoolerID(node, connectors)
}

// poolerAt is the instance, node and side (the connectors' when
// connectors) whose pooler is at addr.
func (s *Server) poolerAt(addr string) (in *alloydbpb.Instance, node int, connectors, ok bool) {
	if s.opts.Engine == nil || addr == "" {
		return nil, 0, false, false
	}
	s.mu.Lock()
	var pooled []*alloydbpb.Instance
	for _, k := range sortedKeys(s.instances, "") {
		if poolerOf(s.instances[k]) != nil {
			pooled = append(pooled, clone(s.instances[k]))
		}
	}
	s.mu.Unlock()
	for _, p := range pooled {
		for i, srv := range serversOf(p) {
			for _, c := range []bool{false, true} {
				if s.opts.Engine.PoolerAddr(srv, c) == addr {
					return p, i, c, true
				}
			}
		}
	}
	return nil, 0, false, false
}

// statsConsole routes a sign-in to the pooler at addr: when its startup
// message asks for a statistics database of that side of the instance's
// poolers, the startup message to send that pooler's console and its
// address, with console the database's name; otherwise startup and addr
// as they are, and console "". refusal is a FATAL to answer with instead.
func (s *Server) statsConsole(startup []byte, addr string) (out []byte, to, console string, refusal []byte) {
	p := pgwire.StartupParams(startup)
	db := p["database"]
	if db == "" {
		db = p["user"]
	}
	if db != pgbouncerConsole && !strings.HasPrefix(db, StatsDatabasePrefix) {
		return startup, addr, "", nil
	}
	in, _, connectors, ok := s.poolerAt(addr)
	if !ok {
		return startup, addr, "", nil
	}
	if db == pgbouncerConsole {
		// The server's answer for a database it does not have.
		return nil, "", "", pgwire.Fatal("3D000", "database \""+db+"\" does not exist")
	}
	for i, srv := range serversOf(in) {
		if StatsDatabase(i, connectors) != db {
			continue
		}
		a := s.opts.Engine.PoolerAddr(srv, connectors)
		if a == "" {
			break
		}
		if p["user"] == components.PoolerStatsUser {
			// CloudBurrow's own metrics reader is trusted on the pod's
			// loopback, where this server's port-forwards arrive: no
			// client signs in as it.
			return nil, "", "", pgwire.Fatal("08P01", "not allowed")
		}
		return withStartupParam(startup, "database", pgbouncerConsole), a, db, nil
	}
	return startup, addr, "", nil
}

// consoleReader is src, the console's messages, with the rows that name
// PgBouncer's console database naming it as the client did (name).
func consoleReader(src io.Reader, name string) io.Reader {
	pr, pw := io.Pipe()
	go func() { _ = pw.CloseWithError(consoleRows(pw, src, name)) }()
	return pr
}

// consoleRows copies the console's messages from src to dst, renaming
// pgbouncer to name in the columns that name a database: each result's
// database column, and its name column beside one (SHOW DATABASES).
func consoleRows(dst io.Writer, src io.Reader, name string) error {
	r := bufio.NewReader(src)
	var cols []bool
	for {
		t, body, err := pgwire.ReadMsg(r)
		if err != nil {
			return err
		}
		switch t {
		case 'T':
			cols = databaseColumns(body)
		case 'D':
			if cols != nil {
				body = renameInRow(body, cols, pgbouncerConsole, name)
			}
		}
		if _, err := dst.Write(pgwire.Msg(t, body)); err != nil {
			return err
		}
	}
}

// databaseColumns marks a RowDescription's columns that name a database,
// nil when none does.
func databaseColumns(body []byte) []bool {
	if len(body) < 2 {
		return nil
	}
	n := int(binary.BigEndian.Uint16(body))
	rest := body[2:]
	names := make([]string, 0, n)
	for i := 0; i < n; i++ {
		end := strings.IndexByte(string(rest), 0)
		if end < 0 || len(rest) < end+1+18 {
			return nil
		}
		names = append(names, string(rest[:end]))
		rest = rest[end+1+18:]
	}
	var out []bool
	for _, c := range names {
		if c == "database" {
			out = make([]bool, n)
		}
	}
	if out == nil {
		return nil
	}
	for i, c := range names {
		out[i] = c == "database" || c == "name"
	}
	return out
}

// renameInRow is a DataRow with the marked columns' value from renamed to.
func renameInRow(body []byte, cols []bool, from, to string) []byte {
	if len(body) < 2 {
		return body
	}
	n := int(binary.BigEndian.Uint16(body))
	out := append([]byte{}, body[:2]...)
	rest := body[2:]
	for i := 0; i < n; i++ {
		if len(rest) < 4 {
			return body
		}
		l := int32(binary.BigEndian.Uint32(rest))
		rest = rest[4:]
		if l < 0 {
			out = binary.BigEndian.AppendUint32(out, uint32(l))
			continue
		}
		if int(l) > len(rest) {
			return body
		}
		v := rest[:l]
		rest = rest[l:]
		if i < len(cols) && cols[i] && string(v) == from {
			v = []byte(to)
		}
		out = binary.BigEndian.AppendUint32(out, uint32(len(v)))
		out = append(out, v...)
	}
	return out
}

// withStartupParam is a startup message with key set to value (the
// console's database, #2386; #2354 dropped its other caller).
func withStartupParam(startup []byte, key, value string) []byte {
	if len(startup) < 8 {
		return startup
	}
	body := startup[8:]
	var out []byte
	out = append(out, startup[:8]...)
	for len(body) > 0 && body[0] != 0 {
		k, rest, ok := cutNul(body)
		if !ok {
			return startup
		}
		v, rest2, ok := cutNul(rest)
		if !ok {
			return startup
		}
		body = rest2
		if k == key {
			continue
		}
		out = append(append(append(append(out, k...), 0), v...), 0)
	}
	out = append(append(append(append(out, key...), 0), value...), 0)
	out = append(out, 0)
	n := len(out)
	out[0], out[1], out[2], out[3] = byte(n>>24), byte(n>>16), byte(n>>8), byte(n)
	return out
}

func cutNul(b []byte) (string, []byte, bool) {
	for i, c := range b {
		if c == 0 {
			return string(b[:i]), b[i+1:], true
		}
	}
	return "", nil, false
}
