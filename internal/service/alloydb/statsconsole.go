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
// database. PgBouncer's own name, pgbouncer, is the server's database of
// that name through these listeners: the poolers know it as
// components.AlloyDBPgBouncerAlias, and the console's rows name it
// pgbouncer. A client's address in SHOW CLIENTS is the one it connected
// to these listeners from (poolerclients.go).
// UNVERIFIED (re-read 2026-12-03: docs.cloud.google.com/alloydb/docs/configure-managed-connection-pooling):
// Google documents no error of the console; these are PgBouncer's (an
// unlisted user's "not allowed", SQLSTATE 08P01; a command a stats user
// may not run, "admin access needed").

import (
	"bufio"
	"bytes"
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
		// The server's database pgbouncer, which the poolers know by
		// another name: PgBouncer keeps pgbouncer for its console.
		return withStartupParam(startup, "database", components.AlloyDBPgBouncerAlias), addr, "", nil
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

// consoleReader is src, the answers of the console of the pooler at
// pooler, as the client sees them (consoleRows).
func (s *Server) consoleReader(src io.Reader, name, pooler string) io.Reader {
	pr, pw := io.Pipe()
	go func() { _ = pw.CloseWithError(s.consoleRows(pw, src, name, pooler)) }()
	return pr
}

// consoleRows copies the console's messages from src to dst as the
// client sees them: PgBouncer's console database pgbouncer named as the
// client did (name), the server's database pgbouncer by its name rather
// than components.AlloyDBPgBouncerAlias, and a client's address and port
// (SHOW CLIENTS, SHOW SOCKETS) the address it connected to this server's
// listeners from, rather than the port-forward's (poolerclients.go).
func (s *Server) consoleRows(dst io.Writer, src io.Reader, name, pooler string) error {
	r := bufio.NewReader(src)
	var cols map[string]int
	for {
		t, body, err := pgwire.ReadMsg(r)
		if err != nil {
			return err
		}
		switch t {
		case 'T':
			cols = columnIndexes(body)
		case 'D':
			if cols != nil {
				if vals, ok := rowValues(body); ok {
					s.consoleRow(vals, cols, name, pooler)
					body = encodeRow(vals)
				}
			}
		}
		if _, err := dst.Write(pgwire.Msg(t, body)); err != nil {
			return err
		}
	}
}

// consoleRow rewrites one row of a result whose columns are cols (by name).
func (s *Server) consoleRow(vals [][]byte, cols map[string]int, name, pooler string) {
	get := func(col string) (string, bool) {
		i, ok := cols[col]
		if !ok || i >= len(vals) || vals[i] == nil {
			return "", false
		}
		return string(vals[i]), true
	}
	set := func(col, v string) {
		if i, ok := cols[col]; ok && i < len(vals) && vals[i] != nil {
			vals[i] = []byte(v)
		}
	}
	db, hasDB := get("database")
	if n, ok := get("name"); ok && hasDB {
		// SHOW DATABASES: name is the pooler's, database the server's.
		switch n {
		case pgbouncerConsole:
			set("name", name)
			if db == pgbouncerConsole {
				set("database", name)
			}
		case components.AlloyDBPgBouncerAlias:
			set("name", pgbouncerConsole)
		}
	} else if hasDB {
		switch db {
		case pgbouncerConsole:
			set("database", name)
		case components.AlloyDBPgBouncerAlias:
			set("database", pgbouncerConsole)
		}
	}
	if typ, ok := get("type"); ok && typ != "C" {
		return
	}
	id, ok := get("id")
	if !ok {
		return
	}
	if _, ok := cols["addr"]; !ok {
		return
	}
	if host, port, ok := s.clients.addrOf(pooler, id); ok {
		set("addr", host)
		set("port", port)
	}
}

// columnIndexes is a RowDescription's columns by name, nil when none
// is one consoleRow rewrites.
func columnIndexes(body []byte) map[string]int {
	if len(body) < 2 {
		return nil
	}
	n := int(binary.BigEndian.Uint16(body))
	rest := body[2:]
	out := map[string]int{}
	for i := 0; i < n; i++ {
		end := bytes.IndexByte(rest, 0)
		if end < 0 || len(rest) < end+1+18 {
			return nil
		}
		if _, dup := out[string(rest[:end])]; !dup {
			out[string(rest[:end])] = i
		}
		rest = rest[end+1+18:]
	}
	_, db := out["database"]
	_, addr := out["addr"]
	if !db && !addr {
		return nil
	}
	return out
}

// rowValues is a DataRow's values, nil for NULL.
func rowValues(body []byte) ([][]byte, bool) {
	if len(body) < 2 {
		return nil, false
	}
	n := int(binary.BigEndian.Uint16(body))
	rest := body[2:]
	out := make([][]byte, 0, n)
	for i := 0; i < n; i++ {
		if len(rest) < 4 {
			return nil, false
		}
		l := int32(binary.BigEndian.Uint32(rest))
		rest = rest[4:]
		if l < 0 {
			out = append(out, nil)
			continue
		}
		if int(l) > len(rest) {
			return nil, false
		}
		out = append(out, rest[:l:l])
		rest = rest[l:]
	}
	return out, true
}

// encodeRow is the DataRow of vals.
func encodeRow(vals [][]byte) []byte {
	out := binary.BigEndian.AppendUint16(nil, uint16(len(vals)))
	for _, v := range vals {
		if v == nil {
			out = binary.BigEndian.AppendUint32(out, 0xFFFFFFFF)
			continue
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
