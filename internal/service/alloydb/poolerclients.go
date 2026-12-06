package alloydb

// The poolers' clients' addresses (#2386). Google's statistics console
// answers SHOW CLIENTS with each client's address and port ("shows
// information about current client connections", PgBouncer's addr, "IP
// address of client", and port, "Source port of client";
// docs.cloud.google.com/alloydb/docs/configure-managed-connection-pooling
// and www.pgbouncer.org/usage.html, re-read 2026-12-02). Every client of a
// pooler here comes through this server's listeners, which reach the
// pooler through the CLI's port-forward, so PgBouncer sees the
// port-forward's end on the pod's loopback; PgBouncer has no PROXY
// protocol to be told otherwise. So each pooled sign-in is matched to
// PgBouncer's client: once the pooler has signed the client in (its first
// ReadyForQuery), the pooler's SHOW CLIENTS, read as
// components.PoolerStatsUser, has a new row of the client's user and
// database, and its id (PgBouncer's unique client ID) is recorded with
// the address the client connected from. Sign-ins of one user to one
// database through one pooler are matched one at a time, so the newest
// such row not yet matched is the client's. The ReadyForQuery is passed
// on once the match is made, so the client's own SHOW CLIENTS already
// shows it. The console's rows (statsconsole.go) then give a matched
// client its address.

import (
	"bufio"
	"context"
	"io"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/pgwire"
	"github.com/cloudburrow/cloudburrow/internal/poolstats"
)

// matchTimeout bounds a sign-in's wait for another of the same user and
// database through the same pooler, and the SHOW CLIENTS that matches it.
const matchTimeout = 15 * time.Second

// poolerClients are the poolers' matched clients.
type poolerClients struct {
	mu sync.Mutex
	// turns serialize the sign-ins of one user to one database through
	// one pooler (pooler, user and database, NUL-separated).
	turns map[string]chan struct{}
	// addrs are each pooler's matched clients' addresses, by PgBouncer's
	// client id.
	addrs map[string]map[string]string
	// seen are the ids each pooler's last SHOW CLIENTS had that are no
	// client of ours: a connection made before this server started, or
	// one whose match failed.
	seen map[string]map[string]bool
	// read is the pooler's SHOW CLIENTS (poolstats.Clients; tests fake it).
	read func(ctx context.Context, pooler string) ([]map[string]string, error)
}

// addrOf is the address pooler's client id connected from, when matched.
func (p *poolerClients) addrOf(pooler, id string) (host, port string, ok bool) {
	p.mu.Lock()
	a, ok := p.addrs[pooler][id]
	p.mu.Unlock()
	if !ok {
		return "", "", false
	}
	host, port, err := net.SplitHostPort(a)
	return host, port, err == nil
}

// clientMatch is one pooled sign-in being matched.
type clientMatch struct {
	p                *poolerClients
	pooler, user, db string
	from             string
	turn             chan struct{}
	release          sync.Once
	id               string
}

// track starts matching a sign-in with startup (as the pooler at pooler
// gets it) from the address from: it waits its turn. nil when pooler is
// none, or the turn does not come.
func (p *poolerClients) track(pooler string, startup []byte, from net.Addr) *clientMatch {
	if pooler == "" || from == nil {
		return nil
	}
	params := pgwire.StartupParams(startup)
	user, db := params["user"], params["database"]
	if db == "" {
		db = user
	}
	key := pooler + "\x00" + user + "\x00" + db
	p.mu.Lock()
	if p.turns == nil {
		p.turns = map[string]chan struct{}{}
	}
	turn := p.turns[key]
	if turn == nil {
		turn = make(chan struct{}, 1)
		p.turns[key] = turn
	}
	p.mu.Unlock()
	select {
	case turn <- struct{}{}:
	case <-time.After(matchTimeout):
		return nil
	}
	return &clientMatch{p: p, pooler: pooler, user: user, db: db, from: from.String(), turn: turn}
}

// done ends the sign-in's turn, and when its connection ends, its match.
func (m *clientMatch) done() {
	if m == nil {
		return
	}
	m.release.Do(func() { <-m.turn })
	m.p.mu.Lock()
	if m.id != "" {
		delete(m.p.addrs[m.pooler], m.id)
	}
	m.p.mu.Unlock()
}

// match reads the pooler's SHOW CLIENTS and records the newest row of
// the sign-in's user and database that is no other client's; then the
// turn passes on.
func (m *clientMatch) match() {
	defer m.release.Do(func() { <-m.turn })
	read := m.p.read
	if read == nil {
		read = poolstats.Clients
	}
	ctx, cancel := context.WithTimeout(context.Background(), matchTimeout)
	defer cancel()
	rows, err := read(ctx, m.pooler)
	if err != nil {
		return
	}
	m.p.mu.Lock()
	defer m.p.mu.Unlock()
	if m.p.addrs == nil {
		m.p.addrs, m.p.seen = map[string]map[string]string{}, map[string]map[string]bool{}
	}
	ours, seen := m.p.addrs[m.pooler], m.p.seen[m.pooler]
	best, bestN := "", int64(-1)
	now := map[string]bool{}
	for _, r := range rows {
		id := r["id"]
		if id == "" || r["type"] != "" && r["type"] != "C" {
			continue
		}
		now[id] = true
		if _, mine := ours[id]; mine || seen[id] || r["user"] != m.user || r["database"] != m.db {
			continue
		}
		if n, err := strconv.ParseInt(id, 10, 64); err == nil && n > bestN {
			best, bestN = id, n
		}
	}
	if ours == nil {
		ours = map[string]string{}
		m.p.addrs[m.pooler] = ours
	}
	if best != "" {
		ours[best] = m.from
		m.id = best
	}
	// Every other row is no client of ours now: it keeps its address.
	next := map[string]bool{}
	for id := range now {
		if _, mine := ours[id]; !mine {
			next[id] = true
		}
	}
	m.p.seen[m.pooler] = next
}

// watch is src, the pooler's answers, with its first ReadyForQuery held
// until the sign-in is matched; an ErrorResponse before it ends the turn.
func (m *clientMatch) watch(src io.Reader) io.Reader {
	if m == nil {
		return src
	}
	pr, pw := io.Pipe()
	go func() {
		r := bufio.NewReader(src)
		for {
			t, body, err := pgwire.ReadMsg(r)
			if err != nil {
				m.release.Do(func() { <-m.turn })
				_ = pw.CloseWithError(err)
				return
			}
			switch t {
			case 'Z':
				m.match()
			case 'E':
				m.release.Do(func() { <-m.turn })
			}
			if _, err := pw.Write(pgwire.Msg(t, body)); err != nil {
				_ = pw.CloseWithError(err)
				return
			}
			if t == 'Z' {
				_, err := io.Copy(pw, r)
				_ = pw.CloseWithError(err)
				return
			}
		}
	}()
	return pr
}

// isPoolerAddr is whether addr is a managed connection pooler's.
func (s *Server) isPoolerAddr(addr string) bool {
	if s.opts.Engine == nil {
		return false
	}
	s.mu.Lock()
	var servers []string
	for _, k := range sortedKeys(s.instances, "") {
		if s.instances[k].GetConnectionPoolConfig().GetEnabled() {
			servers = append(servers, serversOf(s.instances[k])...)
		}
	}
	s.mu.Unlock()
	for _, srv := range servers {
		if a := s.opts.Engine.PoolerAddr(srv, false); a != "" && a == addr {
			return true
		}
		if a := s.opts.Engine.PoolerAddr(srv, true); a != "" && a == addr {
			return true
		}
	}
	return false
}
