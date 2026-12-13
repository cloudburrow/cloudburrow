package redisadmin

import (
	"io"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/portrange"
)

// endpoint is a host address an instance's clients connect to that stays
// the same while the servers behind it change (#1385): the primary
// endpoint (host and port) carries each connection to the current
// primary's server, and the read endpoint spreads connections over the
// replicas', one each in turn. A failover changes the servers behind it
// and drops the connections it carries, as Memorystore's does: a client
// reconnects to the same address and reaches the new primary.
type endpoint struct {
	ln net.Listener
	// ln6 is the same port on [::1], for an endpoint on 127.0.0.1: an
	// IPv6 PSC auto connection's address (#2513). Nil when the host has
	// no [::1] or the port is taken there.
	ln6 net.Listener

	// resolve, when set, gives the servers each new connection may go to,
	// read at the time it comes in, in place of set's, in the order it
	// tries them, with no turns (a cluster's discovery endpoint,
	// clusterdiscovery.go, #2746).
	resolve func() []string

	mu    sync.Mutex
	ups   []string
	next  int
	conns map[net.Conn]struct{}
	done  bool
}

// listen opens an endpoint on host, on a port the OS assigns.
func listen(host string) (*endpoint, error) { return listenKept(host, 0, nil) }

// listenKept opens an endpoint on host at prev, the port it had before a
// restart, when that is free, else on a port the range keeps for
// resources that outlive a restart (portrange.ListenKept); prev 0 and
// resolve nil are listen's port the OS assigns. resolve, when not nil, is
// the endpoint's resolve.
func listenKept(host string, prev int, resolve func() []string) (*endpoint, error) {
	var ln net.Listener
	var err error
	switch {
	case prev == 0 && resolve == nil:
		ln, err = portrange.Listen("tcp", net.JoinHostPort(host, "0"))
	default:
		if _, ranged := portrange.Current(); !ranged && prev > 0 {
			// No range: the port itself, when it is free.
			ln, err = portrange.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(prev)))
		}
		if ln == nil {
			ln, err = portrange.ListenKept(host, prev)
		}
	}
	if err != nil {
		return nil, err
	}
	e := &endpoint{ln: ln, resolve: resolve, conns: map[net.Conn]struct{}{}}
	go e.serve(ln)
	if host == "127.0.0.1" {
		_, port, _ := net.SplitHostPort(ln.Addr().String())
		if ln6, err := portrange.Listen("tcp", net.JoinHostPort("::1", port)); err == nil {
			e.ln6 = ln6
			go e.serve(ln6)
		}
	}
	return e, nil
}

// Addr is the endpoint's host:port.
func (e *endpoint) Addr() string { return e.ln.Addr().String() }

// set points the endpoint at ups, and with drop closes the connections it
// carries to the servers it pointed at before.
func (e *endpoint) set(ups []string, drop bool) {
	e.mu.Lock()
	e.ups = append([]string(nil), ups...)
	var old []net.Conn
	if drop {
		for c := range e.conns {
			old = append(old, c)
		}
	}
	e.mu.Unlock()
	for _, c := range old {
		_ = c.Close()
	}
}

// pick is the servers a connection may go to, in the order it tries
// them: resolve's order, or set's next one in turn first, then the
// others; none for none.
func (e *endpoint) pick() []string {
	if e.resolve != nil {
		return e.resolve()
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	ups := e.ups
	if len(ups) == 0 {
		return nil
	}
	first := e.next % len(ups)
	e.next++
	return append(append([]string(nil), ups[first:]...), ups[:first]...)
}

func (e *endpoint) track(c net.Conn, on bool) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if on {
		if e.done {
			return false
		}
		e.conns[c] = struct{}{}
	} else {
		delete(e.conns, c)
	}
	return true
}

func (e *endpoint) serve(ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go e.carry(c)
	}
}

func (e *endpoint) carry(c net.Conn) {
	defer c.Close()
	// A server that does not answer is passed over for the next: a node
	// being replaced (#2746), a replica the reader endpoint still names.
	var u net.Conn
	for _, up := range e.pick() {
		var err error
		if u, err = net.DialTimeout("tcp", up, endpointDialTimeout); err == nil {
			break
		}
	}
	if u == nil {
		return
	}
	defer u.Close()
	if !e.track(c, true) {
		return
	}
	defer e.track(c, false)
	if !e.track(u, true) {
		return
	}
	defer e.track(u, false)
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(u, c); done <- struct{}{} }()
	go func() { _, _ = io.Copy(c, u); done <- struct{}{} }()
	<-done
}

// endpointDialTimeout bounds each server a connection tries.
const endpointDialTimeout = 5 * time.Second

// close stops the endpoint and every connection it carries.
func (e *endpoint) close() {
	if e == nil {
		return
	}
	_ = e.ln.Close()
	if e.ln6 != nil {
		_ = e.ln6.Close()
	}
	e.mu.Lock()
	e.done = true
	var all []net.Conn
	for c := range e.conns {
		all = append(all, c)
	}
	e.mu.Unlock()
	for _, c := range all {
		_ = c.Close()
	}
}
