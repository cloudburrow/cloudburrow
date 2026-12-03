package ipsec

import (
	"bytes"
	"context"
	"io"
	"log"
	"net"
	"sync"
	"testing"
	"time"
)

// fakeNet is an in-memory UDP network. nat rewrites a sender's
// "ip:port" to a public one (and back for packets sent to the public
// one), like a masquerading router in front of that host.
type fakeNet struct {
	mu    sync.Mutex
	conns map[string]*fakeConn
	nat   map[string]string
	rnat  map[string]string
	tap   func(from, to string, p []byte)
}

func newFakeNet() *fakeNet {
	return &fakeNet{conns: map[string]*fakeConn{}, nat: map[string]string{}, rnat: map[string]string{}}
}

func (n *fakeNet) addNAT(private, public string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.nat[private], n.rnat[public] = public, private
}

func (n *fakeNet) setTap(f func(from, to string, p []byte)) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.tap = f
}

type dgram struct {
	b    []byte
	from *net.UDPAddr
}

type fakeConn struct {
	n        *fakeNet
	addr     *net.UDPAddr
	ch       chan dgram
	done     chan struct{}
	once     sync.Once
	mu       sync.Mutex
	detached bool
}

func (n *fakeNet) listen(addr string) *fakeConn {
	ua, err := net.ResolveUDPAddr("udp4", addr)
	if err != nil {
		panic(err)
	}
	c := &fakeConn{n: n, addr: ua, ch: make(chan dgram, 4096), done: make(chan struct{})}
	n.mu.Lock()
	n.conns[ua.String()] = c
	n.mu.Unlock()
	return c
}

// detach cuts a host off the network: nothing it sends arrives and
// nothing reaches it, as when a machine dies without a word.
func (c *fakeConn) detach() {
	c.mu.Lock()
	c.detached = true
	c.mu.Unlock()
	c.n.mu.Lock()
	if c.n.conns[c.addr.String()] == c {
		delete(c.n.conns, c.addr.String())
	}
	c.n.mu.Unlock()
}

func (c *fakeConn) ReadFrom(p []byte) (int, net.Addr, error) {
	select {
	case d := <-c.ch:
		return copy(p, d.b), d.from, nil
	case <-c.done:
		return 0, nil, net.ErrClosed
	}
}

func (c *fakeConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	c.mu.Lock()
	det := c.detached
	c.mu.Unlock()
	if det {
		return len(p), nil
	}
	src, dst := c.addr.String(), addr.String()
	n := c.n
	n.mu.Lock()
	if pub, ok := n.nat[src]; ok {
		src = pub
	}
	if priv, ok := n.rnat[dst]; ok {
		dst = priv
	}
	to, tap := n.conns[dst], n.tap
	n.mu.Unlock()
	b := append([]byte(nil), p...)
	if tap != nil {
		tap(src, dst, b)
	}
	if to != nil {
		from, _ := net.ResolveUDPAddr("udp4", src)
		select {
		case to.ch <- dgram{b, from}:
		default:
		}
	}
	return len(p), nil
}

func (c *fakeConn) LocalAddr() net.Addr { return c.addr }

func (c *fakeConn) Close() error {
	c.once.Do(func() { close(c.done) })
	c.n.mu.Lock()
	if c.n.conns[c.addr.String()] == c {
		delete(c.n.conns, c.addr.String())
	}
	c.n.mu.Unlock()
	return nil
}

// fakeDev is a channel-backed TUN device: the test writes into in what
// the daemon reads, and reads from out what the daemon writes.
type fakeDev struct {
	in   chan []byte
	out  chan []byte
	done chan struct{}
	once sync.Once
}

func (f *fakeDev) Read(p []byte) (int, error) {
	select {
	case b := <-f.in:
		return copy(p, b), nil
	case <-f.done:
		return 0, io.EOF
	}
}

func (f *fakeDev) Write(p []byte) (int, error) {
	select {
	case f.out <- append([]byte(nil), p...):
	default:
	}
	return len(p), nil
}

func (f *fakeDev) Close() error {
	f.once.Do(func() { close(f.done) })
	return nil
}

type devSet struct {
	mu sync.Mutex
	m  map[string]*fakeDev
}

func (s *devSet) open(name string, mtu int) (Device, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := &fakeDev{in: make(chan []byte, 64), out: make(chan []byte, 64), done: make(chan struct{})}
	s.m[name] = f
	return f, nil
}

func (s *devSet) get(t *testing.T, name string) *fakeDev {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.m[name]
	if f == nil {
		t.Fatalf("device %s was never opened", name)
	}
	return f
}

// syncBuf collects a host's log, printed when the test fails.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func testTiming() timing {
	return timing{
		tick:           5 * time.Millisecond,
		retransmitBase: 40 * time.Millisecond,
		retransmits:    5,
		retry:          150 * time.Millisecond,
		dpd:            300 * time.Millisecond,
		keepalive:      100 * time.Millisecond,
		grace:          2 * time.Second,
		lifetimeUnit:   time.Second,
		dropLog:        10 * time.Second,
	}
}

// host is one daemon on the fake network.
type host struct {
	d         *Daemon
	devs      *devSet
	ike, natt *fakeConn
	cancel    context.CancelFunc
	done      chan error
	stopOnce  sync.Once
}

func startHost(t *testing.T, n *fakeNet, ip string, cfg Config, tune func(*timing)) *host {
	t.Helper()
	h := &host{devs: &devSet{m: map[string]*fakeDev{}}, done: make(chan error, 1)}
	h.ike, h.natt = n.listen(ip+":500"), n.listen(ip+":4500")
	h.d = NewDaemon(h.ike, h.natt, h.devs.open)
	h.d.tm = testTiming()
	if tune != nil {
		tune(&h.d.tm)
	}
	logs := &syncBuf{}
	h.d.log = log.New(logs, ip+" ", log.Lmicroseconds)
	h.d.Apply(cfg)
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	go func() { h.done <- h.d.Run(ctx) }()
	t.Cleanup(func() {
		h.stop()
		if t.Failed() {
			t.Logf("log of %s:\n%s", ip, logs.String())
		}
	})
	return h
}

func (h *host) stop() {
	h.stopOnce.Do(func() {
		h.cancel()
		<-h.done
	})
}

// kill makes the host vanish without deleting its SAs.
func (h *host) kill() {
	h.ike.detach()
	h.natt.detach()
	h.stop()
}

func waitStatus(t *testing.T, h *host, tunnel, status string) TunnelState {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var st TunnelState
	for time.Now().Before(deadline) {
		st = h.d.State().Tunnels[tunnel]
		if st.Status == status {
			return st
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("tunnel %s: status %s (%s), want %s", tunnel, st.Status, st.Detail, status)
	return st
}

// ipv4Packet is a minimal IPv4 packet carrying payload.
func ipv4Packet(src, dst string, payload []byte) []byte {
	p := make([]byte, 20, 20+len(payload))
	p[0] = 0x45
	l := 20 + len(payload)
	p[2], p[3] = byte(l>>8), byte(l)
	p[8] = 64
	p[9] = 17
	copy(p[12:16], net.ParseIP(src).To4())
	copy(p[16:20], net.ParseIP(dst).To4())
	return append(p, payload...)
}

// carry writes pkt into one device and expects it, unchanged, out of the
// other.
func carry(t *testing.T, from *host, fromDev string, to *host, toDev string, pkt []byte) {
	t.Helper()
	src, dst := from.devs.get(t, fromDev), to.devs.get(t, toDev)
	deadline := time.After(3 * time.Second)
	resend := time.NewTicker(100 * time.Millisecond)
	defer resend.Stop()
	src.in <- pkt
	for {
		select {
		case got := <-dst.out:
			if !bytes.Equal(got, pkt) {
				t.Fatalf("packet changed in transit:\n got %x\nwant %x", got, pkt)
			}
			return
		case <-resend.C:
			// The far end may still be installing the CHILD SA it has
			// just answered with.
			src.in <- pkt
		case <-deadline:
			t.Fatalf("packet from %s did not reach %s", fromDev, toDev)
		}
	}
}

// drain empties a device's output.
func drain(f *fakeDev) {
	for {
		select {
		case <-f.out:
		default:
			return
		}
	}
}
