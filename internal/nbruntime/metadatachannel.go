package nbruntime

// A Workbench instance's metadata server answers its own notebook alone
// (#3398), as a Compute Engine VM's answers only that VM.
//
// The server listens on the host's loopback, which every local process,
// and on Docker Desktop every container through host.docker.internal,
// can reach; and the instance's relay, which carries the notebook's
// connections to it, is also on Docker's default bridge, where any
// container can dial it. So, as the instance's node relays do for the
// instance's own metadata server (internal/metadata's podchannel.go,
// #3388), the relay begins each connection it carries to the metadata
// server with a PROXY protocol version 2 header (internal/vmrelay's
// format): the client's address on the instance's internal network as
// its source, and the relay's token, a random secret made for this launch
// and given to the relay container alone (never to the notebook's), in
// the token TLV. The listener closes, unanswered, every connection that
// does not begin with such a header, whose token is not this launch's, or
// whose source is not the notebook's own address on its network: a local
// process, another user's, a pod, or another container that reached the
// relay over the default bridge gets nothing, not even the metadata
// values.
//
// What this does not stop: a process running as the same macOS user can
// read the relay's token with `docker inspect`, as it can drive Docker
// and the notebook itself; the boundary is the macOS user, as for every
// other credential on the machine (ADR-0004's #3388 amendment).

import (
	"bufio"
	"crypto/subtle"
	"errors"
	"net"
	"net/netip"
	"sync"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/vmrelay"
)

// relayHeaderTimeout bounds how long a connection may take to send its
// PROXY header.
const relayHeaderTimeout = 10 * time.Second

// peerWait bounds how long a relayed connection waits for the notebook's
// address to be known (it is read once the container has started).
const peerWait = 30 * time.Second

// notebookPeer is the notebook container's address on its internal
// network, once known.
type notebookPeer struct {
	once  sync.Once
	ready chan struct{}
	ip    netip.Addr
}

func newNotebookPeer() *notebookPeer { return &notebookPeer{ready: make(chan struct{})} }

// set records the notebook's address; later calls are ignored.
func (p *notebookPeer) set(ip netip.Addr) {
	p.once.Do(func() {
		p.ip = ip
		close(p.ready)
	})
}

// is reports whether ip is the notebook's address, waiting up to wait
// for it to be known.
func (p *notebookPeer) is(ip netip.Addr, wait time.Duration, done <-chan struct{}) bool {
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-p.ready:
		return p.ip.IsValid() && p.ip == ip.Unmap()
	case <-t.C:
	case <-done:
	}
	return false
}

// relayedListener accepts only the connections the instance's relay
// carries for its notebook, telling them apart off the accept loop, so a
// slow client holds up nobody.
type relayedListener struct {
	net.Listener
	token string
	peer  *notebookPeer
	acc   chan net.Conn
	errc  chan error
	done  chan struct{}
	once  sync.Once
}

func newRelayedListener(ln net.Listener, token string, peer *notebookPeer) *relayedListener {
	l := &relayedListener{Listener: ln, token: token, peer: peer, acc: make(chan net.Conn), errc: make(chan error, 1), done: make(chan struct{})}
	go l.loop()
	return l
}

func (l *relayedListener) loop() {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			l.errc <- err
			return
		}
		go l.classify(c)
	}
}

func (l *relayedListener) classify(c net.Conn) {
	_ = c.SetReadDeadline(time.Now().Add(relayHeaderTimeout))
	br := bufio.NewReader(c)
	h, err := vmrelay.Read(br)
	if err != nil || h.UDP || l.token == "" || subtle.ConstantTimeCompare([]byte(h.Token), []byte(l.token)) != 1 ||
		!l.peer.is(h.Src.Addr(), peerWait, l.done) {
		_ = c.Close()
		return
	}
	_ = c.SetReadDeadline(time.Time{})
	select {
	case l.acc <- vmrelay.NewConn(c, br, h.Src, h.Dst):
	case <-l.done:
		_ = c.Close()
	}
}

func (l *relayedListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.acc:
		return c, nil
	case err := <-l.errc:
		l.errc <- err
		return nil, err
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *relayedListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return l.Listener.Close()
}
