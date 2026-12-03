package ipsec

import (
	"context"
	"log"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

// multiConn is a socket of a host holding several addresses, bound to
// none (a site's VPN device, #2451): it reads what reaches any of them,
// with the address reached (as IP_PKTINFO reports it), and sends from the
// address asked for, or from the first one (the kernel's choice).
type multiConn struct {
	conns []*fakeConn
	ch    chan multiDgram
	done  chan struct{}
	once  sync.Once
}

type multiDgram struct {
	dgram
	local net.IP
}

func newMultiConn(n *fakeNet, port string, ips ...string) *multiConn {
	m := &multiConn{ch: make(chan multiDgram, 4096), done: make(chan struct{})}
	for _, ip := range ips {
		c := n.listen(ip + ":" + port)
		m.conns = append(m.conns, c)
		go func() {
			buf := make([]byte, 65536)
			for {
				k, from, err := c.ReadFrom(buf)
				if err != nil {
					return
				}
				m.ch <- multiDgram{dgram{append([]byte(nil), buf[:k]...), from.(*net.UDPAddr)}, c.addr.IP}
			}
		}()
	}
	return m
}

func (m *multiConn) ReadFromLocal(p []byte) (int, net.Addr, net.IP, error) {
	select {
	case d := <-m.ch:
		return copy(p, d.b), d.from, d.local, nil
	case <-m.done:
		return 0, nil, nil, net.ErrClosed
	}
}

func (m *multiConn) ReadFrom(p []byte) (int, net.Addr, error) {
	n, a, _, err := m.ReadFromLocal(p)
	return n, a, err
}

func (m *multiConn) WriteToFrom(p []byte, addr net.Addr, src net.IP) (int, error) {
	for _, c := range m.conns {
		if c.addr.IP.Equal(src) {
			return c.WriteTo(p, addr)
		}
	}
	return m.WriteTo(p, addr)
}

func (m *multiConn) WriteTo(p []byte, addr net.Addr) (int, error) { return m.conns[0].WriteTo(p, addr) }
func (m *multiConn) LocalAddr() net.Addr                         { return &net.UDPAddr{IP: net.IPv4zero, Port: m.conns[0].addr.Port} }
func (m *multiConn) Close() error {
	m.once.Do(func() { close(m.done) })
	for _, c := range m.conns {
		c.Close()
	}
	return nil
}

// TestRepliesFromTheReachedAddress (#2451): a responder holding two
// addresses on unbound sockets ends one tunnel at each, both to peers
// reaching it from one address (several HA VPN tunnels on one gateway
// interface over Cloud Interconnect, the site's side), and answers each
// tunnel, IKE and ESP, from the address its peer reached.
func TestRepliesFromTheReachedAddress(t *testing.T) {
	n := newFakeNet()
	var mu sync.Mutex
	sent := map[string]bool{}
	n.setTap(func(from, to string, _ []byte) {
		mu.Lock()
		sent[from+">"+to] = true
		mu.Unlock()
	})
	devs := &devSet{m: map[string]*fakeDev{}}
	d := NewDaemon(newMultiConn(n, "500", "10.0.0.21", "10.0.0.22"), newMultiConn(n, "4500", "10.0.0.21", "10.0.0.22"), devs.open)
	d.tm = testTiming()
	d.log = log.New(&syncBuf{}, "resp ", 0)
	d.Apply(Config{Tunnels: []TunnelConfig{
		{Name: "a", LocalID: "10.0.0.21", RemoteID: "10.0.0.1", PSK: "pa", Device: "vpna"},
		{Name: "b", LocalID: "10.0.0.22", RemoteID: "10.0.0.1", PSK: "pb", Device: "vpnb"}}})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	resp := &host{d: d, devs: devs}
	// The two tunnels' far ends share an address (one gateway interface);
	// each has its own endpoint, so they are two hosts here, of which
	// only the one whose peer is reached gets its packets.
	a := startHost(t, n, "10.0.0.1", Config{Tunnels: []TunnelConfig{
		{Name: "x", Initiator: true, LocalID: "10.0.0.1", RemoteID: "10.0.0.21", Remote: "10.0.0.21", PSK: "pa", Device: "vpn0"},
		{Name: "y", Initiator: true, LocalID: "10.0.0.1", RemoteID: "10.0.0.22", Remote: "10.0.0.22", PSK: "pb", Device: "vpn1"}}}, nil)
	waitStatus(t, a, "x", StatusEstablished)
	waitStatus(t, a, "y", StatusEstablished)
	waitStatus(t, resp, "a", StatusEstablished)
	waitStatus(t, resp, "b", StatusEstablished)
	carry(t, resp, "vpnb", a, "vpn1", ipv4Packet("172.16.0.1", "192.168.2.1", []byte("to b")))
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	for _, w := range []string{"10.0.0.21:500>10.0.0.1:500", "10.0.0.22:500>10.0.0.1:500", "10.0.0.22:4500>10.0.0.1:4500"} {
		if !sent[w] {
			t.Errorf("the responder never sent %s: %v", w, sent)
		}
	}
	for k := range sent {
		if strings.HasPrefix(k, "10.0.0.2") && !strings.HasPrefix(k, "10.0.0.21:") && !strings.HasPrefix(k, "10.0.0.22:") {
			t.Errorf("a reply from another address: %s", k)
		}
	}
}
