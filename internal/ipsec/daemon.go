package ipsec

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"log"
	"net"
	"os"
	"reflect"
	"sort"
	"sync"
	"time"
)

// Device is a TUN device: whole IPv4 packets, no packet-info header.
type Device interface {
	Read(p []byte) (int, error)
	Write(p []byte) (int, error)
	Close() error
}

// PacketConn is the subset of net.PacketConn the daemon uses (so tests can
// use in-memory pipes).
type PacketConn interface {
	ReadFrom(p []byte) (n int, addr net.Addr, err error)
	WriteTo(p []byte, addr net.Addr) (n int, err error)
	LocalAddr() net.Addr
	Close() error
}

// localConn is a PacketConn that reports each datagram's destination
// address and sends from a given source address (IP_PKTINFO on Linux,
// pktinfo_linux.go).
type localConn interface {
	ReadFromLocal(p []byte) (n int, addr net.Addr, local net.IP, err error)
	WriteToFrom(p []byte, addr net.Addr, src net.IP) (int, error)
}

// writeTo sends p to addr on c, from src when c can choose it.
func writeTo(c PacketConn, p []byte, addr *net.UDPAddr, src net.IP) (int, error) {
	if lc, ok := c.(localConn); ok && src != nil {
		return lc.WriteToFrom(p, addr, src)
	}
	return c.WriteTo(p, addr)
}

// timing holds every interval the daemon uses, so that tests can shrink
// them.
type timing struct {
	tick time.Duration
	// retransmitBase is the first retransmission timeout; each next one
	// doubles, and after retransmits timeouts the request is given up
	// (RFC 7296 §2.4): 0.5, 1, 2, 4 and 8 s.
	retransmitBase time.Duration
	retransmits    int
	// retry is how long a tunnel waits after an authentication or
	// negotiation failure before trying again.
	retry time.Duration
	// dpd is how long an established SA may go without an authenticated
	// packet before a liveness check (an empty INFORMATIONAL) is sent.
	dpd time.Duration
	// keepalive is the NAT keepalive interval (RFC 3948 §2.3).
	keepalive time.Duration
	// grace is how long a half-open responder SA, a failed one kept to
	// answer retransmissions, or a replaced one lives.
	grace time.Duration
	// lifetimeUnit is what a lifetime of 1 in the config means.
	lifetimeUnit time.Duration
	// dropLog is the shortest interval between two logs of dropped ESP.
	dropLog time.Duration
}

func defaultTiming() timing {
	return timing{
		tick:           100 * time.Millisecond,
		retransmitBase: 500 * time.Millisecond,
		retransmits:    5,
		retry:          10 * time.Second,
		dpd:            15 * time.Second,
		keepalive:      20 * time.Second,
		grace:          30 * time.Second,
		lifetimeUnit:   time.Second,
		dropLog:        10 * time.Second,
	}
}

type sockKind int

const (
	sockIKE sockKind = iota
	sockNATT
)

// saState is where an IKE SA is in its life.
type saState int

const (
	stInitSent    saState = iota // initiator: IKE_SA_INIT sent
	stAuthSent                   // initiator: IKE_AUTH sent
	stInitDone                   // responder: IKE_SA_INIT answered
	stEstablished                // authenticated, with a CHILD SA
	stDead                       // failed; kept only to answer retransmissions
)

type reqKind int

const (
	reqInit reqKind = iota
	reqAuth
	reqDPD
	reqDelete
)

// request is the one outstanding request of an IKE SA (window size 1,
// RFC 7296 §2.3).
type request struct {
	id    uint32
	msg   []byte
	kind  reqKind
	tries int
	next  time.Time
}

// child is a CHILD SA: a pair of ESP SAs.
type child struct {
	prop    espProposal
	in, out *espSA
	created time.Time
}

// ikeSA is one IKE SA, from its IKE_SA_INIT until it is deleted.
type ikeSA struct {
	t         *tunnel // nil for a responder SA until IKE_AUTH names its tunnel
	initiator bool
	spiI      uint64
	spiR      uint64
	state     saState

	prop     ikeProposal
	dhGroup  uint16
	dh       dhKey
	ni, nr   []byte
	prf      prfFunc
	skD      []byte
	skPi     []byte
	skPr     []byte
	out, in  *cryptor // SK payload protection, outbound and inbound
	ivCount  uint64
	msg1     []byte // the IKE_SA_INIT request and response, signed by AUTH (§2.15)
	msg2     []byte
	initPl   []payload // initiator: the IKE_SA_INIT payloads, resent with a COOKIE
	asNext   bool      // initiator: this SA replaces the tunnel's current one
	inSPI    uint32    // initiator: the inbound ESP SPI offered in IKE_AUTH
	halfOpen halfOpenKey

	sock sockKind
	peer *net.UDPAddr
	// local is the address the peer reached this end at, which this end
	// sends from (nil: the kernel's choice). A responder holding several
	// addresses (a site's VPN device, HA VPN over Cloud Interconnect,
	// #2451) answers each tunnel from the address its peer sent to, as an
	// IKE daemon on a multi-homed host does.
	local net.IP

	nextID     uint32 // our next request's message ID
	req        *request
	peerNextID uint32 // the peer's next request's message ID
	lastResp   []byte // our response to the peer's last request, resent for a retransmission

	child    *child
	created  time.Time
	lastRecv time.Time
	expireAt time.Time // zero: lives until deleted
}

func (sa *ikeSA) localSPI() uint64 {
	if sa.initiator {
		return sa.spiI
	}
	return sa.spiR
}

type halfOpenKey struct {
	spiI uint64
	addr string
}

// inbound is the demultiplexing entry of an inbound ESP SA.
type inbound struct {
	t   *tunnel
	sa  *ikeSA
	esp *espSA
}

// tunnel is one configured tunnel.
type tunnel struct {
	cfg TunnelConfig
	set tunnelSettings

	dev      Device
	devErr   error
	devRetry time.Time

	st   TunnelState
	sa   *ikeSA   // the current IKE SA, established or negotiating
	next *ikeSA   // initiator: the SA replacing sa when its lifetime ends
	old  []*ikeSA // replaced SAs, kept until deleted so in-flight ESP lands

	peer          *net.UDPAddr // where ESP goes
	nextAttempt   time.Time
	nextRekey     time.Time
	lastKeepalive time.Time
}

// Daemon runs the IKE and ESP of every configured tunnel.
type Daemon struct {
	mu   sync.Mutex
	ike  PacketConn
	natt PacketConn
	open func(name string, mtu int) (Device, error)
	tm   timing
	now  func() time.Time
	log  *log.Logger

	ikePort  int
	nattPort int
	tunnels  map[string]*tunnel
	sas      map[uint64]*ikeSA
	halfOpen map[halfOpenKey]*ikeSA
	espIn    map[uint32]*inbound

	// rx is the destination address of the datagram being handled, nil
	// when the socket does not report it (localConn).
	rx net.IP

	drops       int
	dropReason  string
	lastDropLog time.Time
	closed      bool
}

// NewDaemon makes a daemon: ike is the socket on IKEPort, natt the one on
// NATTPort; open opens a tunnel's Device.
func NewDaemon(ike, natt PacketConn, open func(name string, mtu int) (Device, error)) *Daemon {
	return &Daemon{
		ike:      ike,
		natt:     natt,
		open:     open,
		tm:       defaultTiming(),
		now:      time.Now,
		log:      log.New(os.Stderr, "cbvpn: ", log.LstdFlags),
		ikePort:  DefaultIKEPort,
		nattPort: DefaultNATTPort,
		tunnels:  map[string]*tunnel{},
		sas:      map[uint64]*ikeSA{},
		halfOpen: map[halfOpenKey]*ikeSA{},
		espIn:    map[uint32]*inbound{},
	}
}

func (d *Daemon) logf(format string, args ...any) { d.log.Printf(format, args...) }

// Apply installs a configuration: new tunnels are added, missing ones
// removed, and a tunnel whose config changed is torn down and restarted.
// An unchanged tunnel keeps its SAs, and a changed one keeps its device
// when the device name and MTU stay the same.
func (d *Daemon) Apply(cfg Config) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.ikePort, d.nattPort = cfg.IKEPort, cfg.NATTPort
	if d.ikePort <= 0 {
		d.ikePort = DefaultIKEPort
	}
	if d.nattPort <= 0 {
		d.nattPort = DefaultNATTPort
	}
	now := d.now()
	seen := map[string]bool{}
	for _, c := range cfg.Tunnels {
		if c.Name == "" || seen[c.Name] {
			d.logf("config: skipping a tunnel with an empty or repeated name %q", c.Name)
			continue
		}
		seen[c.Name] = true
		c = c.normalize()
		old := d.tunnels[c.Name]
		if old != nil && reflect.DeepEqual(old.cfg, c) {
			continue
		}
		t := &tunnel{cfg: c, set: parseSettings(c, d.ikePort)}
		for _, s := range t.set.skipped {
			d.logf("tunnel %s: skipping %s", c.Name, s)
		}
		t.st.Status = StatusFirstHandshake
		t.st.Since = now
		if old != nil {
			d.logf("tunnel %s: config changed, restarting", c.Name)
			d.teardown(old)
			if old.dev != nil && old.cfg.Device == c.Device && old.cfg.MTU == c.MTU {
				t.dev, old.dev = old.dev, nil
			} else if old.dev != nil {
				old.dev.Close()
				old.dev = nil
			}
		} else {
			d.logf("tunnel %s: added", c.Name)
		}
		d.tunnels[c.Name] = t
		if t.dev == nil {
			d.openDevice(t, now)
		}
		d.initialStatus(t, now)
	}
	for name, t := range d.tunnels {
		if !seen[name] {
			d.logf("tunnel %s: removed", name)
			d.teardown(t)
			if t.dev != nil {
				t.dev.Close()
			}
			delete(d.tunnels, name)
		}
	}
}

func (d *Daemon) initialStatus(t *tunnel, now time.Time) {
	switch {
	case t.set.problem != "":
		d.setStatus(t, StatusNegotiationFailure, t.set.problem)
	case t.cfg.Initiator && t.set.remote == nil:
		d.setStatus(t, StatusFirstHandshake, "waiting for the peer's address")
	case t.cfg.Initiator:
		d.setStatus(t, StatusFirstHandshake, "connecting")
	default:
		d.setStatus(t, StatusFirstHandshake, "waiting for the peer to connect")
	}
}

func (d *Daemon) openDevice(t *tunnel, now time.Time) {
	dev, err := d.open(t.cfg.Device, t.cfg.MTU)
	if err != nil {
		if t.devErr == nil || t.devErr.Error() != err.Error() {
			d.logf("tunnel %s: opening device %s: %v", t.cfg.Name, t.cfg.Device, err)
		}
		t.devErr, t.devRetry = err, now.Add(d.tm.retry)
		return
	}
	t.dev, t.devErr = dev, nil
	go d.readDevice(t.cfg.Name, dev)
}

// teardown deletes a tunnel's SAs, telling the peer about the established
// ones (best effort: one INFORMATIONAL DELETE, not retransmitted).
func (d *Daemon) teardown(t *tunnel) {
	for _, sa := range append([]*ikeSA{t.sa, t.next}, t.old...) {
		if sa == nil {
			continue
		}
		if sa.state == stEstablished && !d.closed {
			msg := d.encrypt(sa, exchInformational, sa.nextID, false, []payload{{typ: plDelete, body: encodeDelete(protoIKE, nil)}})
			d.send(sa.sock, sa.local, sa.peer, msg)
		}
		d.removeSA(sa)
	}
	t.peer = nil
}

// State returns every tunnel's status; it is safe to call while Run runs.
func (d *Daemon) State() State {
	d.mu.Lock()
	defer d.mu.Unlock()
	s := State{Tunnels: map[string]TunnelState{}}
	for name, t := range d.tunnels {
		ts := t.st
		if t.peer != nil {
			ts.Remote = t.peer.String()
		}
		if ts.Status == StatusFirstHandshake && t.devErr != nil {
			ts.Detail = "device: " + t.devErr.Error()
		}
		s.Tunnels[name] = ts
	}
	return s
}

func (d *Daemon) setStatus(t *tunnel, status, detail string) {
	if t.st.Status == status && t.st.Detail == detail {
		return
	}
	if t.st.Status != status {
		t.st.Since = d.now()
	}
	t.st.Status, t.st.Detail = status, detail
	if status != StatusEstablished {
		t.st.IKE, t.st.ESP = "", ""
	}
	if detail != "" {
		d.logf("tunnel %s: %s (%s)", t.cfg.Name, status, detail)
	} else {
		d.logf("tunnel %s: %s", t.cfg.Name, status)
	}
}

// Run serves the sockets, the devices and the timers until ctx is done or
// a socket fails. When it returns it has sent DELETEs for the established
// SAs and closed the sockets and devices.
func (d *Daemon) Run(ctx context.Context) error {
	errc := make(chan error, 2)
	go d.readSocket(d.ike, sockIKE, errc)
	go d.readSocket(d.natt, sockNATT, errc)
	tk := time.NewTicker(d.tm.tick)
	defer tk.Stop()
	var err error
loop:
	for {
		select {
		case <-ctx.Done():
			break loop
		case err = <-errc:
			break loop
		case <-tk.C:
			d.mu.Lock()
			d.tick()
			d.mu.Unlock()
		}
	}
	d.mu.Lock()
	for _, t := range d.tunnels {
		d.teardown(t)
		if t.dev != nil {
			t.dev.Close()
			t.dev = nil
		}
	}
	d.closed = true
	d.mu.Unlock()
	d.ike.Close()
	d.natt.Close()
	return err
}

func (d *Daemon) readSocket(c PacketConn, kind sockKind, errc chan<- error) {
	buf := make([]byte, 65536)
	lc, _ := c.(localConn)
	for {
		var n int
		var addr net.Addr
		var local net.IP
		var err error
		if lc != nil {
			n, addr, local, err = lc.ReadFromLocal(buf)
		} else {
			n, addr, err = c.ReadFrom(buf)
		}
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			d.mu.Lock()
			closed := d.closed
			d.mu.Unlock()
			if !closed {
				errc <- err
			}
			return
		}
		ua, ok := addr.(*net.UDPAddr)
		if !ok {
			continue
		}
		pkt := append([]byte(nil), buf[:n]...)
		d.mu.Lock()
		if !d.closed {
			d.rx = local
			d.datagram(kind, pkt, ua)
			d.rx = nil
		}
		d.mu.Unlock()
	}
}

func (d *Daemon) readDevice(name string, dev Device) {
	buf := make([]byte, 65536)
	for {
		n, err := dev.Read(buf)
		if err != nil {
			if err != io.EOF && !errors.Is(err, os.ErrClosed) {
				d.mu.Lock()
				if t := d.tunnels[name]; t != nil && t.dev == dev {
					d.logf("tunnel %s: reading device: %v", name, err)
				}
				d.mu.Unlock()
			}
			return
		}
		d.mu.Lock()
		if t := d.tunnels[name]; t != nil && t.dev == dev && !d.closed {
			d.outbound(t, buf[:n])
		}
		d.mu.Unlock()
	}
}

// datagram dispatches one UDP datagram. On the NAT-T port (RFC 3948 §2.2)
// a single 0xFF octet is a NAT keepalive, four zero octets (the non-ESP
// marker) start an IKE message, and anything else is ESP; the IKE port
// carries bare IKE messages.
func (d *Daemon) datagram(kind sockKind, pkt []byte, addr *net.UDPAddr) {
	if kind == sockNATT {
		switch {
		case len(pkt) == 1 && pkt[0] == 0xff:
			return
		case len(pkt) >= 4 && u32(pkt) == 0:
			d.ikeMessage(kind, pkt[4:], addr)
		case len(pkt) >= 8:
			d.espPacket(pkt, addr)
		}
		return
	}
	d.ikeMessage(kind, pkt, addr)
}

// send writes an IKE message, prefixed with the non-ESP marker on the
// NAT-T port.
// send writes an IKE message from src (nil: the kernel's choice).
func (d *Daemon) send(kind sockKind, src net.IP, addr *net.UDPAddr, msg []byte) {
	if addr == nil || d.closed {
		return
	}
	c := d.ike
	if kind == sockNATT {
		c = d.natt
		msg = append([]byte{0, 0, 0, 0}, msg...)
	}
	if _, err := writeTo(c, msg, addr, src); err != nil {
		d.logf("send to %s: %v", addr, err)
	}
}

// sendRaw writes an ESP packet or a NAT keepalive to the NAT-T port.
func (d *Daemon) sendRaw(src net.IP, addr *net.UDPAddr, pkt []byte) {
	if addr == nil || d.closed {
		return
	}
	if _, err := writeTo(d.natt, pkt, addr, src); err != nil {
		d.dropped("send: " + err.Error())
	}
}

// dropped counts a dropped ESP packet, logging at most once per dropLog.
func (d *Daemon) dropped(reason string) {
	d.drops++
	d.dropReason = reason
	if now := d.now(); now.Sub(d.lastDropLog) >= d.tm.dropLog {
		d.logf("dropped %d ESP packet(s); last: %s", d.drops, reason)
		d.drops, d.lastDropLog = 0, now
	}
}

// outbound encrypts a packet read from a tunnel's device.
func (d *Daemon) outbound(t *tunnel, pkt []byte) {
	sa := t.sa
	if sa == nil || sa.state != stEstablished || sa.child == nil || t.peer == nil {
		return
	}
	if len(pkt) < 20 || pkt[0]>>4 != 4 {
		return
	}
	esp, ok := sa.child.out.seal(pkt)
	if !ok {
		// The sequence number space is spent: replace the SA.
		sa.child.created = time.Time{}
		return
	}
	d.sendRaw(sa.local, t.peer, esp)
	t.st.OutPackets++
	t.st.OutBytes += uint64(len(pkt))
}

// espPacket handles an inbound ESP packet: demultiplexed by SPI across
// every tunnel, checked against replay, decrypted and written to the
// tunnel's device unchanged.
func (d *Daemon) espPacket(pkt []byte, addr *net.UDPAddr) {
	in := d.espIn[u32(pkt)]
	if in == nil {
		d.dropped("unknown SPI")
		return
	}
	inner, err := in.esp.open(pkt)
	if err != nil {
		d.dropped(err.Error())
		return
	}
	in.sa.lastRecv = d.now()
	d.updatePeer(in.sa, sockNATT, addr)
	if inner == nil {
		return
	}
	t := in.t
	t.st.InPackets++
	t.st.InBytes += uint64(len(inner))
	if t.dev != nil {
		if _, err := t.dev.Write(inner); err != nil {
			d.dropped("device write: " + err.Error())
		}
	}
}

// updatePeer follows a NAT mapping change: an authenticated packet from a
// new address on the NAT-T port moves the SA and, for the tunnel's
// current SA, the ESP destination (RFC 7296 §2.23).
func (d *Daemon) updatePeer(sa *ikeSA, kind sockKind, addr *net.UDPAddr) {
	if kind != sockNATT || sa.state != stEstablished {
		return
	}
	if !sameAddr(sa.peer, addr) {
		sa.peer, sa.sock = addr, sockNATT
	}
	if d.rx != nil {
		sa.local = d.rx
	}
	if t := sa.t; t != nil && t.sa == sa && !sameAddr(t.peer, addr) {
		if t.peer != nil {
			d.logf("tunnel %s: peer moved from %s to %s", t.cfg.Name, t.peer, addr)
		}
		t.peer = addr
	}
}

func sameAddr(a, b *net.UDPAddr) bool {
	return a != nil && b != nil && a.IP.Equal(b.IP) && a.Port == b.Port
}

func (d *Daemon) newSPI() uint64 {
	for {
		v := binary.BigEndian.Uint64(randBytes(8))
		if v != 0 && d.sas[v] == nil {
			return v
		}
	}
}

// newESPSPI picks an unused inbound SPI; 1 to 255 are reserved (RFC 4303
// §2.1).
func (d *Daemon) newESPSPI() uint32 {
	var b [4]byte
	for {
		rand.Read(b[:])
		v := u32(b[:])
		if v > 255 && d.espIn[v] == nil {
			return v
		}
	}
}

// removeSA forgets an IKE SA and its CHILD SA.
func (d *Daemon) removeSA(sa *ikeSA) {
	if d.sas[sa.localSPI()] == sa {
		delete(d.sas, sa.localSPI())
	}
	if d.halfOpen[sa.halfOpen] == sa {
		delete(d.halfOpen, sa.halfOpen)
	}
	if sa.child != nil && d.espIn[sa.child.in.spi] != nil && d.espIn[sa.child.in.spi].sa == sa {
		delete(d.espIn, sa.child.in.spi)
	}
	sa.req = nil
	sa.state = stDead
	if t := sa.t; t != nil {
		if t.sa == sa {
			t.sa = nil
		}
		if t.next == sa {
			t.next = nil
		}
		for i, o := range t.old {
			if o == sa {
				t.old = append(t.old[:i:i], t.old[i+1:]...)
				break
			}
		}
	}
}

func (d *Daemon) sortedTunnels() []*tunnel {
	names := make([]string, 0, len(d.tunnels))
	for n := range d.tunnels {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]*tunnel, len(names))
	for i, n := range names {
		out[i] = d.tunnels[n]
	}
	return out
}

// tick runs the timers: initiation and retries, retransmissions, dead
// peer detection, NAT keepalives, lifetimes and expiry.
func (d *Daemon) tick() {
	now := d.now()
	for _, t := range d.sortedTunnels() {
		d.tickTunnel(t, now)
	}
	sas := make([]*ikeSA, 0, len(d.sas))
	for _, sa := range d.sas {
		sas = append(sas, sa)
	}
	for _, sa := range sas {
		d.tickSA(sa, now)
	}
}

func (d *Daemon) tickTunnel(t *tunnel, now time.Time) {
	if t.dev == nil && t.devErr != nil && !now.Before(t.devRetry) {
		d.openDevice(t, now)
	}
	if t.set.problem != "" || !t.cfg.Initiator {
		return
	}
	if t.sa == nil {
		if t.set.remote != nil && !now.Before(t.nextAttempt) {
			d.startIKE(t, now, 0, false)
		}
		return
	}
	sa := t.sa
	if sa.state != stEstablished {
		return
	}
	// Lifetimes. Rather than rekeying with CREATE_CHILD_SA, the initiator
	// reauthenticates (RFC 7296 §2.8.3): it makes a whole new IKE SA and
	// CHILD SA alongside the current ones and deletes the old IKE SA once
	// the new one is up. Both lifetimes are handled the same way, which
	// keeps one code path and never interrupts traffic.
	if t.next == nil && !now.Before(t.nextRekey) {
		ikeEnd := sa.created.Add(time.Duration(t.set.ikeLife) * d.tm.lifetimeUnit)
		expired := !now.Before(ikeEnd) || sa.child == nil ||
			!now.Before(sa.child.created.Add(time.Duration(t.set.childLif)*d.tm.lifetimeUnit))
		if expired {
			d.logf("tunnel %s: lifetime reached, reauthenticating", t.cfg.Name)
			d.startIKE(t, now, 0, true)
		}
	}
	if t.peer != nil && now.Sub(t.lastKeepalive) >= d.tm.keepalive {
		t.lastKeepalive = now
		var src net.IP
		if t.sa != nil {
			src = t.sa.local
		}
		d.sendRaw(src, t.peer, []byte{0xff})
	}
}

func (d *Daemon) tickSA(sa *ikeSA, now time.Time) {
	if !sa.expireAt.IsZero() && !now.Before(sa.expireAt) {
		d.removeSA(sa)
		return
	}
	if r := sa.req; r != nil && !now.Before(r.next) {
		if r.tries+1 >= d.tm.retransmits {
			d.giveUp(sa, now)
			return
		}
		r.tries++
		r.next = now.Add(d.tm.retransmitBase << r.tries)
		d.send(sa.sock, sa.local, sa.peer, r.msg)
		return
	}
	if sa.state == stEstablished && sa.req == nil && sa.t != nil && sa.t.sa == sa && now.Sub(sa.lastRecv) >= d.tm.dpd {
		// Liveness check (RFC 7296 §2.4): an empty INFORMATIONAL request.
		msg := d.encrypt(sa, exchInformational, sa.nextID, false, nil)
		d.sendRequest(sa, msg, reqDPD, now)
	}
}

// giveUp ends an SA whose request went unanswered through every
// retransmission.
func (d *Daemon) giveUp(sa *ikeSA, now time.Time) {
	t, kind := sa.t, sa.req.kind
	current, next := t != nil && t.sa == sa, t != nil && t.next == sa
	d.removeSA(sa)
	switch {
	case t == nil || kind == reqDelete:
	case current:
		detail := "no answer from the peer"
		if kind == reqDPD {
			detail = "the peer stopped answering (dead peer detection)"
		}
		t.peer = nil
		if t.next != nil {
			t.sa, t.next = t.next, nil
			t.sa.asNext = false
		}
		d.setStatus(t, StatusFirstHandshake, detail)
		if t.cfg.Initiator {
			t.nextAttempt = now
		}
	case next:
		d.logf("tunnel %s: reauthentication got no answer", t.cfg.Name)
		t.nextRekey = now.Add(d.tm.retry)
	}
}

func (d *Daemon) sendRequest(sa *ikeSA, msg []byte, kind reqKind, now time.Time) {
	sa.req = &request{id: sa.nextID, msg: msg, kind: kind, next: now.Add(d.tm.retransmitBase)}
	d.send(sa.sock, sa.local, sa.peer, msg)
}
