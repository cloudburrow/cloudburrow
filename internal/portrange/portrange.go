// Package portrange hands out the host ports an instance listens on that
// no setting fixes: its internal listeners (the local mail sink, the
// tunnels' kubectl ports, Docker's published helper ports, the kind node's
// API server), and every --port-* set to 0 (#2376).
//
// Without a range they are the OS's choice, as they always were: random
// ports from its ephemeral range, where any outgoing connection on the
// machine can hold one first, and nothing confines an instance to the
// block of ports its owner gave it. Configure gives the process one range,
// and from then on every port this package hands out is in it, is never
// one of the fixed ports Configure was told to leave alone, and is never
// handed out twice while it is in use: one allocator for the whole
// process, so the allocations cannot collide with each other either.
//
// Two ways to take a port:
//
//   - Listen and ListenPacket bind it here and return the socket. A port
//     that is bound here is never released and bound again by someone
//     else: a listener that must change hands is passed on (net.Listener),
//     not closed and re-bound.
//   - Pick is for another process that binds the port itself (kubectl
//     port-forward, Docker's published ports, kind's API server): the port
//     is free when Pick returns it, and stays this caller's until Free.
//     Inside the range nothing else of this process takes it meanwhile,
//     and a range below the OS's ephemeral range is not where outgoing
//     connections take theirs; a caller whose binder still finds it taken
//     Picks again.
package portrange

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// Range is an inclusive range of ports.
type Range struct{ Lo, Hi int }

func (r Range) String() string { return fmt.Sprintf("%d-%d", r.Lo, r.Hi) }

// Contains reports whether p is in r.
func (r Range) Contains(p int) bool { return p >= r.Lo && p <= r.Hi }

// Size is the number of ports in r.
func (r Range) Size() int { return r.Hi - r.Lo + 1 }

// Parse reads "LO-HI".
func Parse(s string) (Range, error) {
	lo, hi, ok := strings.Cut(strings.TrimSpace(s), "-")
	if !ok {
		return Range{}, fmt.Errorf("port range %q is not LO-HI", s)
	}
	l, err1 := strconv.Atoi(strings.TrimSpace(lo))
	h, err2 := strconv.Atoi(strings.TrimSpace(hi))
	if err1 != nil || err2 != nil {
		return Range{}, fmt.Errorf("port range %q is not LO-HI", s)
	}
	if l < 1 || h > 65535 || h < l {
		return Range{}, fmt.Errorf("port range %q must be LO-HI with 1 <= LO <= HI <= 65535", s)
	}
	return Range{l, h}, nil
}

// ErrExhausted is returned when every port of the range is in use.
var ErrExhausted = errors.New("no free port left in the instance's port range")

// allocator is the process's one allocator.
type allocator struct {
	mu sync.Mutex
	// r is the range; zero when unconfigured.
	r Range
	// fixed are the instance's fixed ports, never handed out.
	fixed map[int]bool
	// used are the ports handed out and not yet freed. Unconfigured, a
	// port the OS chose is kept here forever, so it is not handed out
	// twice (netfwd's freePort, CI run 44326182935).
	used map[int]bool
	// next is where the next search starts, so a freed port is not the
	// first one handed out again.
	next int
}

var global = &allocator{used: map[int]bool{}}

// Configure confines every port this package hands out from now on to r,
// leaving out the fixed ports. It is called once, by `up`, before anything
// listens.
func Configure(r Range, fixed []int) {
	global.mu.Lock()
	defer global.mu.Unlock()
	global.r = r
	global.fixed = map[int]bool{}
	for _, p := range fixed {
		global.fixed[p] = true
	}
	global.next = r.Lo
}

// Reset forgets the range and every port handed out: for tests.
func Reset() {
	global.mu.Lock()
	defer global.mu.Unlock()
	global.r, global.fixed, global.used, global.next = Range{}, nil, map[int]bool{}, 0
}

// Current returns the configured range; ok is false when there is none.
func Current() (Range, bool) {
	global.mu.Lock()
	defer global.mu.Unlock()
	return global.r, global.r != Range{}
}

// Listen is net.Listen, except that a TCP address with port 0 is given a
// port from the range when one is configured. The port returns to the
// range when the listener is closed.
func Listen(network, addr string) (net.Listener, error) {
	return ListenContext(context.Background(), network, addr)
}

// ListenContext is Listen with a context, as net.ListenConfig's.
func ListenContext(ctx context.Context, network, addr string) (net.Listener, error) {
	var lc net.ListenConfig
	host, port, err := net.SplitHostPort(addr)
	if err != nil || port != "0" || !strings.HasPrefix(network, "tcp") {
		return lc.Listen(ctx, network, addr)
	}
	ln, _, err := global.bind(false, func(p int) (any, error) {
		return lc.Listen(ctx, network, net.JoinHostPort(host, strconv.Itoa(p)))
	})
	if err != nil {
		return nil, err
	}
	if ln == nil { // unconfigured
		return lc.Listen(ctx, network, addr)
	}
	return ln.(net.Listener), nil
}

// ListenPacket is net.ListenPacket, with Listen's port 0 rule for UDP.
func ListenPacket(network, addr string) (net.PacketConn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || port != "0" || !strings.HasPrefix(network, "udp") {
		return net.ListenPacket(network, addr)
	}
	pc, _, err := global.bind(false, func(p int) (any, error) {
		return net.ListenPacket(network, net.JoinHostPort(host, strconv.Itoa(p)))
	})
	if err != nil {
		return nil, err
	}
	if pc == nil {
		return net.ListenPacket(network, addr)
	}
	return pc.(net.PacketConn), nil
}

// Reserve is Listen on host:0 that also returns the port.
func Reserve(host string) (int, net.Listener, error) {
	ln, err := Listen("tcp", net.JoinHostPort(host, "0"))
	if err != nil {
		return 0, nil, err
	}
	return ln.Addr().(*net.TCPAddr).Port, ln, nil
}

// ReserveKept is Reserve for a port a resource keeps across restarts of
// the instance (a Memorystore or Cloud SQL instance's tunnel, recorded in
// its state and bound again by the next `up` as a fixed port). It is taken
// from the top of the range down, where everything else is taken from the
// bottom up: the next `up` hands out its own ports from the bottom again,
// before it restores those resources, and does not hand out theirs.
func ReserveKept(host string) (int, net.Listener, error) {
	global.mu.Lock()
	configured := global.r != Range{}
	global.mu.Unlock()
	if !configured {
		return Reserve(host)
	}
	ln, p, err := global.bind(true, func(p int) (any, error) {
		return net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(p)))
	})
	if err != nil {
		return 0, nil, err
	}
	return p, ln.(net.Listener), nil
}

// ListenKept is ReserveKept's listener for a port a resource keeps across
// restarts that the process records itself (the AlloyDB connectors'
// listener, #2376): prev, the port it had before, when that is in the
// range, not handed out and free to bind, so an application's redirect
// to it still holds after a restart; else a port ReserveKept chooses. The
// port returns to the range when the listener is closed.
func ListenKept(host string, prev int) (net.Listener, error) {
	if prev > 0 && Claim(prev) {
		ln, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(prev)))
		if err == nil {
			return &listener{Listener: ln, port: prev}, nil
		}
		Free(prev)
	}
	_, ln, err := ReserveKept(host)
	return ln, err
}

// Claim marks p, a port something of this process binds as a fixed port
// (a restored resource's tunnel), as in use, so the range does not hand it
// out to anything else until Free. It reports whether it did: false for a
// port outside the range, an instance's fixed port, or one in use already.
func Claim(p int) bool {
	global.mu.Lock()
	defer global.mu.Unlock()
	if global.r == (Range{}) || !global.r.Contains(p) || global.fixed[p] || global.used[p] {
		return false
	}
	global.used[p] = true
	return true
}

// Pick returns a port free on host for another process to bind; it is the
// caller's until Free. Unconfigured, it is the OS's choice, never one
// handed out before.
func Pick(host string) (int, error) {
	global.mu.Lock()
	configured := global.r != Range{}
	global.mu.Unlock()
	if !configured {
		return global.pickOS(host)
	}
	_, p, err := global.bind(false, func(p int) (any, error) {
		l, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(p)))
		if err != nil {
			return nil, err
		}
		_ = l.Close()
		return struct{}{}, nil
	})
	return p, err
}

// Free returns a port Pick handed out to the range, once whatever bound it
// has let it go. Unconfigured it does nothing: an OS-chosen port is never
// handed out twice. A listener from Listen frees its port on Close.
func Free(p int) {
	global.mu.Lock()
	defer global.mu.Unlock()
	if global.r != (Range{}) && global.r.Contains(p) {
		delete(global.used, p)
	}
}

// pickOS is Pick without a range: the OS's choice, skipping a port handed
// out already.
func (a *allocator) pickOS(host string) (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for range 64 {
		l, err := net.Listen("tcp", net.JoinHostPort(host, "0"))
		if err != nil {
			return 0, err
		}
		p := l.Addr().(*net.TCPAddr).Port
		_ = l.Close()
		if !a.used[p] {
			a.used[p] = true
			return p, nil
		}
	}
	return 0, fmt.Errorf("no port on %s that this process has not handed out already", host)
}

// bind tries try on each port of the range not fixed or in use, from where
// the last search stopped, and keeps the first that succeeds. It returns a
// nil value when no range is configured. A socket it returns frees its port
// when closed.
// From the top of the range down when down is set (ReserveKept), without
// moving where the next upward search starts.
func (a *allocator) bind(down bool, try func(int) (any, error)) (any, int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.r == (Range{}) {
		return nil, 0, nil
	}
	var last error
	n := a.r.Size()
	for i := range n {
		p := a.r.Lo + (a.next-a.r.Lo+i)%n
		if down {
			p = a.r.Hi - i
		}
		if a.fixed[p] || a.used[p] {
			continue
		}
		v, err := try(p)
		if err != nil {
			last = err
			continue
		}
		a.used[p] = true
		if !down {
			a.next = p + 1
			if a.next > a.r.Hi {
				a.next = a.r.Lo
			}
		}
		switch s := v.(type) {
		case net.Listener:
			v = &listener{Listener: s, port: p}
		case net.PacketConn:
			v = &packetConn{PacketConn: s, port: p}
		}
		return v, p, nil
	}
	inUse := 0
	for p := range a.used {
		if a.r.Contains(p) {
			inUse++
		}
	}
	if last != nil {
		return nil, 0, fmt.Errorf("%w %s: %d handed out, %d fixed, the rest taken by other processes (last: %v); widen it with --port-range",
			ErrExhausted, a.r, inUse, len(a.fixed), last)
	}
	return nil, 0, fmt.Errorf("%w %s: %d handed out, %d fixed; widen it with --port-range", ErrExhausted, a.r, inUse, len(a.fixed))
}

// listener frees its port when closed.
type listener struct {
	net.Listener
	port int
	once sync.Once
}

func (l *listener) Close() error {
	err := l.Listener.Close()
	l.once.Do(func() { Free(l.port) })
	return err
}

// packetConn frees its port when closed.
type packetConn struct {
	net.PacketConn
	port int
	once sync.Once
}

func (c *packetConn) Close() error {
	err := c.PacketConn.Close()
	c.once.Do(func() { Free(c.port) })
	return err
}

// Use is the range and what of it is handed out now (Usage).
type Use struct {
	// Range is "LO-HI", or "" when none is configured.
	Range string `json:"range"`
	// Size is the number of ports in the range; Fixed of them are the
	// instance's fixed ports (or others' layouts), never handed out.
	Size  int `json:"size"`
	Fixed int `json:"fixed"`
	// InUse are the ports handed out and not yet freed, ascending.
	InUse []int `json:"inUse"`
	// Free is Size less Fixed and len(InUse): what is left to hand out,
	// before ports other processes hold.
	Free int `json:"free"`
}

// Usage reports the range and the ports of it handed out now.
func Usage() Use {
	global.mu.Lock()
	defer global.mu.Unlock()
	u := Use{InUse: []int{}}
	if global.r == (Range{}) {
		return u
	}
	u.Range, u.Size = global.r.String(), global.r.Size()
	for p := range global.fixed {
		if global.r.Contains(p) {
			u.Fixed++
		}
	}
	for p := range global.used {
		if global.r.Contains(p) && !global.fixed[p] {
			u.InUse = append(u.InUse, p)
		}
	}
	slices.Sort(u.InUse)
	u.Free = u.Size - u.Fixed - len(u.InUse)
	return u
}
