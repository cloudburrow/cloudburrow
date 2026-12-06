package netfwd

import (
	"io"
	"net"
	"sync"
	"time"
)

// The gate in front of a raw TCP tunnel (#1524).
//
// A Gated tunnel's kubectl listens on a loopback port nothing publishes
// (kubeAddr), and the published host address is this gate, which copies
// each connection it accepts to kubectl's port unless Refuse says no. It
// is how a Cloud SQL instance with connectorEnforcement REQUIRED refuses
// direct clients while CloudBurrow's own clients, which dial InternalAddr,
// go on reaching the server: the connectors on 3307, the Admin API, Cloud
// SQL Studio. Refuse is asked when a connection arrives, so a connection
// made before it said no is kept.

// tcpGate is the listener on a Gated tunnel's host port.
type tcpGate struct {
	ln       net.Listener
	upstream func() string
	refuse   func() bool
	// wait is how long a connection waits for the tunnel behind the gate
	// while it is re-established (upstreamWait), or 0 to close it at once
	// (Target.ResetWhileDown).
	wait time.Duration

	mu     sync.Mutex
	closed bool
	conns  map[net.Conn]struct{}
	wg     sync.WaitGroup
}

// startGate serves on held, the listener New reserved the host port with,
// or, when there is none (a tunnel started again after Stop), listens on
// addr, trying for a few seconds while another process briefly holds it.
// It copies each connection it accepts to upstream(), unless refuse
// returns true, when it closes it at once. Taking over the reservation
// leaves no moment in which another process can bind the published port.
// A connection that finds no tunnel behind the gate waits up to wait for
// it, or, with 0, is closed at once.
func startGate(addr string, held net.Listener, upstream func() string, refuse func() bool, wait time.Duration) (*tcpGate, error) {
	ln := held
	if ln == nil {
		var err error
		if ln, err = listenRetrying(addr); err != nil {
			return nil, err
		}
	}
	g := &tcpGate{ln: ln, upstream: upstream, refuse: refuse, wait: wait, conns: map[net.Conn]struct{}{}}
	g.wg.Add(1)
	go g.serve()
	return g, nil
}

func (g *tcpGate) serve() {
	defer g.wg.Done()
	for {
		c, err := g.ln.Accept()
		if err != nil {
			return
		}
		if g.refuse != nil && g.refuse() {
			_ = c.Close()
			continue
		}
		if !g.track(c) {
			_ = c.Close()
			return
		}
		g.wg.Add(1)
		go func() {
			defer g.wg.Done()
			defer g.untrack(c)
			g.pipe(c)
		}()
	}
}

func (g *tcpGate) track(c net.Conn) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return false
	}
	g.conns[c] = struct{}{}
	return true
}

func (g *tcpGate) untrack(c net.Conn) {
	g.mu.Lock()
	delete(g.conns, c)
	g.mu.Unlock()
	_ = c.Close()
}

// pipe copies c to the upstream and back, each direction closing its
// write side when its reader ends.
func (g *tcpGate) pipe(c net.Conn) {
	u, err := dialUpstream(g.upstream, g.isClosed, g.wait)
	if err != nil {
		return
	}
	if !g.track(u) {
		_ = u.Close()
		return
	}
	defer g.untrack(u)
	done := make(chan struct{}, 2)
	cp := func(dst, src net.Conn) {
		_, _ = io.Copy(dst, src)
		if tc, ok := dst.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		} else {
			_ = dst.Close()
		}
		done <- struct{}{}
	}
	go cp(u, c)
	go cp(c, u)
	<-done
	<-done
}

// upstreamWait is how long a connection the gate accepted waits for the
// tunnel behind it while the supervisor re-establishes it (#2521): the
// client is held rather than reset, and carried once the tunnel is back.
var upstreamWait = 10 * time.Second

// dialUpstream dials the tunnel's current address (upstream is read
// again on each try: a relaunch may move kubectl's port), trying again
// while nothing listens there, for up to wait; with wait 0 it dials once.
func dialUpstream(upstream func() string, closed func() bool, wait time.Duration) (net.Conn, error) {
	if wait <= 0 {
		return net.DialTimeout("tcp", upstream(), 10*time.Second)
	}
	deadline := time.Now().Add(wait)
	for {
		left := time.Until(deadline)
		if left <= 0 {
			left = 100 * time.Millisecond
		}
		u, err := net.DialTimeout("tcp", upstream(), left)
		if err == nil || time.Now().After(deadline) || closed() {
			return u, err
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (g *tcpGate) isClosed() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.closed
}

// close stops the listener and drops every connection through it.
func (g *tcpGate) close() {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.closed = true
	conns := make([]net.Conn, 0, len(g.conns))
	for c := range g.conns {
		conns = append(conns, c)
	}
	g.mu.Unlock()
	_ = g.ln.Close()
	for _, c := range conns {
		_ = c.Close()
	}
	g.wg.Wait()
}

// listenRetrying listens on addr, a published host port, trying for a few
// seconds while another process briefly holds it: a tunnel started again
// after Stop, or one with a fixed port, whose last listener may still be
// closing.
func listenRetrying(addr string) (net.Listener, error) {
	for i := 0; ; i++ {
		ln, err := net.Listen("tcp", addr)
		if err == nil || i == 20 {
			return ln, err
		}
		time.Sleep(250 * time.Millisecond)
	}
}
