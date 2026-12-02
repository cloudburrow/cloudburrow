package ipsec

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	initIP = "10.0.0.1"
	respIP = "10.0.0.2"
)

// pair is a matching initiator and responder config for one tunnel.
func pair(psk string) (TunnelConfig, TunnelConfig) {
	i := TunnelConfig{Name: "t1", Initiator: true, LocalID: initIP, RemoteID: respIP, Remote: respIP, PSK: psk, Device: "vpn0"}
	r := TunnelConfig{Name: "t1", LocalID: respIP, RemoteID: initIP, PSK: psk, Device: "vpn0"}
	return i, r
}

func start(t *testing.T, n *fakeNet, ic, rc TunnelConfig) (*host, *host) {
	t.Helper()
	resp := startHost(t, n, respIP, Config{Tunnels: []TunnelConfig{rc}}, nil)
	init := startHost(t, n, initIP, Config{Tunnels: []TunnelConfig{ic}}, nil)
	return init, resp
}

func TestEstablishAndCarry(t *testing.T) {
	n := newFakeNet()
	marker := []byte("plaintext-marker-that-must-not-appear-on-the-wire")
	var mu sync.Mutex
	var esp [][]byte
	n.setTap(func(from, to string, p []byte) {
		if strings.HasSuffix(to, ":4500") && len(p) > 8 && !bytes.Equal(p[:4], []byte{0, 0, 0, 0}) {
			mu.Lock()
			esp = append(esp, p)
			mu.Unlock()
		}
	})
	ic, rc := pair("s3cret")
	init, resp := start(t, n, ic, rc)
	is := waitStatus(t, init, "t1", StatusEstablished)
	rs := waitStatus(t, resp, "t1", StatusEstablished)
	if is.IKE != DefaultIKE[0] || is.ESP != DefaultESP[0] || rs.IKE != DefaultIKE[0] || rs.ESP != DefaultESP[0] {
		t.Errorf("proposals: initiator %s/%s, responder %s/%s", is.IKE, is.ESP, rs.IKE, rs.ESP)
	}
	if is.Remote != respIP+":4500" || rs.Remote != initIP+":4500" {
		t.Errorf("remotes: initiator %q, responder %q", is.Remote, rs.Remote)
	}

	out := ipv4Packet("192.168.1.1", "172.16.0.1", marker)
	carry(t, init, "vpn0", resp, "vpn0", out)
	back := ipv4Packet("172.16.0.1", "192.168.1.1", []byte("the answer"))
	carry(t, resp, "vpn0", init, "vpn0", back)

	// The wire carries ESP: an SPI the receiver owns, never the plaintext.
	mu.Lock()
	defer mu.Unlock()
	if len(esp) == 0 {
		t.Fatal("no ESP packets seen on the wire")
	}
	spis := map[uint32]bool{}
	for _, h := range []*host{init, resp} {
		h.d.mu.Lock()
		for spi := range h.d.espIn {
			spis[spi] = true
		}
		h.d.mu.Unlock()
	}
	for _, p := range esp {
		if !spis[u32(p)] {
			t.Errorf("ESP packet with an unknown SPI %08x", u32(p))
		}
		if bytes.Contains(p, marker) {
			t.Errorf("plaintext visible on the wire: %x", p)
		}
	}
	st := init.d.State().Tunnels["t1"]
	if st.OutPackets == 0 || st.InPackets == 0 || st.OutBytes < uint64(len(out)) || st.InBytes < uint64(len(back)) {
		t.Errorf("initiator counters: %+v", st)
	}
}

func TestThroughNAT(t *testing.T) {
	n := newFakeNet()
	n.addNAT(initIP+":500", "192.0.2.1:30500")
	n.addNAT(initIP+":4500", "192.0.2.1:34500")
	ic, rc := pair("s3cret")
	init, resp := start(t, n, ic, rc)
	waitStatus(t, init, "t1", StatusEstablished)
	rs := waitStatus(t, resp, "t1", StatusEstablished)
	if rs.Remote != "192.0.2.1:34500" {
		t.Errorf("responder's peer is %q, want the NAT's mapping 192.0.2.1:34500", rs.Remote)
	}
	carry(t, init, "vpn0", resp, "vpn0", ipv4Packet("192.168.1.1", "172.16.0.1", []byte("out")))
	carry(t, resp, "vpn0", init, "vpn0", ipv4Packet("172.16.0.1", "192.168.1.1", []byte("in")))

	// The NAT's mapping changes: the responder follows the next
	// authenticated packet.
	n.addNAT(initIP+":4500", "192.0.2.1:44500")
	carry(t, init, "vpn0", resp, "vpn0", ipv4Packet("192.168.1.1", "172.16.0.1", []byte("moved")))
	if got := resp.d.State().Tunnels["t1"].Remote; got != "192.0.2.1:44500" {
		t.Errorf("after the mapping change the responder's peer is %q", got)
	}
	carry(t, resp, "vpn0", init, "vpn0", ipv4Packet("172.16.0.1", "192.168.1.1", []byte("still there")))
}

func TestPSKMismatch(t *testing.T) {
	n := newFakeNet()
	ic, rc := pair("one")
	rc.PSK = "two"
	init, resp := start(t, n, ic, rc)
	waitStatus(t, init, "t1", StatusAuthorizationError)
	waitStatus(t, resp, "t1", StatusAuthorizationError)
}

func TestNegotiationFailures(t *testing.T) {
	cases := []struct {
		name     string
		edit     func(i, r *TunnelConfig)
		bothEnds bool
	}{
		{"ike", func(i, r *TunnelConfig) {
			i.IKE = []string{"aes128-sha256-modp2048"}
			r.IKE = []string{"aes256gcm16-prfsha256-ecp256"}
		}, false},
		{"esp", func(i, r *TunnelConfig) {
			i.ESP = []string{"aes128gcm16"}
			r.ESP = []string{"aes256-sha256"}
		}, true},
		{"ts", func(i, r *TunnelConfig) {
			i.LocalTS = []string{"10.1.0.0/16"}
			r.RemoteTS = []string{"10.2.0.0/16"}
		}, true},
		{"no valid proposal", func(i, r *TunnelConfig) {
			i.IKE = []string{"des-md5-modp768"}
		}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			n := newFakeNet()
			ic, rc := pair("s3cret")
			c.edit(&ic, &rc)
			init, resp := start(t, n, ic, rc)
			st := waitStatus(t, init, "t1", StatusNegotiationFailure)
			if st.Detail == "" {
				t.Error("no detail")
			}
			if c.bothEnds {
				waitStatus(t, resp, "t1", StatusNegotiationFailure)
			}
		})
	}
}

func TestInvalidKEPayload(t *testing.T) {
	n := newFakeNet()
	ic, rc := pair("s3cret")
	ic.IKE = []string{"aes256gcm16-prfsha256-ecp256", "aes256gcm16-prfsha256-modp2048"}
	rc.IKE = []string{"aes256gcm16-prfsha256-modp2048"}
	var mu sync.Mutex
	inits := 0
	n.setTap(func(from, to string, p []byte) {
		if to == respIP+":500" && len(p) >= headerLen && p[18] == exchIKESAInit {
			mu.Lock()
			inits++
			mu.Unlock()
		}
	})
	init, resp := start(t, n, ic, rc)
	st := waitStatus(t, init, "t1", StatusEstablished)
	waitStatus(t, resp, "t1", StatusEstablished)
	if st.IKE != "aes256gcm16-prfsha256-modp2048" {
		t.Errorf("IKE %q", st.IKE)
	}
	mu.Lock()
	defer mu.Unlock()
	if inits < 2 {
		t.Errorf("%d IKE_SA_INIT requests; want a retry after INVALID_KE_PAYLOAD", inits)
	}
	carry(t, init, "vpn0", resp, "vpn0", ipv4Packet("192.168.1.1", "172.16.0.1", []byte("x")))
}

func TestProposalMatrix(t *testing.T) {
	var cases [][2]string
	esp := []string{"aes128gcm16", "aes256gcm16", "aes128-sha256", "aes256-sha256"}
	i := 0
	for _, enc := range []string{"aes128gcm16-prfsha256", "aes256gcm16-prfsha384", "aes128-sha256", "aes256-sha256"} {
		for _, dh := range []string{"modp2048", "ecp256", "ecp384", "x25519"} {
			cases = append(cases, [2]string{enc + "-" + dh, esp[i%len(esp)]})
			i++
		}
	}
	for _, e := range esp {
		cases = append(cases, [2]string{"aes256gcm16-prfsha256-x25519", e})
	}
	for _, c := range cases {
		t.Run(c[0]+"/"+c[1], func(t *testing.T) {
			n := newFakeNet()
			ic, rc := pair("s3cret")
			ic.IKE, rc.IKE = []string{c[0]}, []string{c[0]}
			ic.ESP, rc.ESP = []string{c[1]}, []string{c[1]}
			init, resp := start(t, n, ic, rc)
			st := waitStatus(t, init, "t1", StatusEstablished)
			waitStatus(t, resp, "t1", StatusEstablished)
			if st.IKE != c[0] || st.ESP != c[1] {
				t.Errorf("negotiated %s/%s", st.IKE, st.ESP)
			}
			carry(t, init, "vpn0", resp, "vpn0", ipv4Packet("192.168.1.1", "172.16.0.1", []byte("there, with an odd length")))
			carry(t, resp, "vpn0", init, "vpn0", ipv4Packet("172.16.0.1", "192.168.1.1", []byte("back")))
		})
	}
}

func TestTwoTunnelsOneResponder(t *testing.T) {
	n := newFakeNet()
	ra := TunnelConfig{Name: "a", LocalID: respIP, RemoteID: "10.0.0.1", PSK: "pa", Device: "vpna"}
	rb := TunnelConfig{Name: "b", LocalID: "10.0.0.22", RemoteID: "10.0.0.3", PSK: "pb", Device: "vpnb"}
	resp := startHost(t, n, respIP, Config{Tunnels: []TunnelConfig{ra, rb}}, nil)
	ia := TunnelConfig{Name: "x", Initiator: true, LocalID: "10.0.0.1", RemoteID: respIP, Remote: respIP, PSK: "pa", Device: "vpn0"}
	ib := TunnelConfig{Name: "y", Initiator: true, LocalID: "10.0.0.3", RemoteID: "10.0.0.22", Remote: respIP, PSK: "pb", Device: "vpn0"}
	a := startHost(t, n, "10.0.0.1", Config{Tunnels: []TunnelConfig{ia}}, nil)
	b := startHost(t, n, "10.0.0.3", Config{Tunnels: []TunnelConfig{ib}}, nil)
	waitStatus(t, a, "x", StatusEstablished)
	waitStatus(t, b, "y", StatusEstablished)
	waitStatus(t, resp, "a", StatusEstablished)
	waitStatus(t, resp, "b", StatusEstablished)

	carry(t, a, "vpn0", resp, "vpna", ipv4Packet("192.168.1.1", "172.16.0.1", []byte("from a")))
	carry(t, b, "vpn0", resp, "vpnb", ipv4Packet("192.168.2.1", "172.16.0.1", []byte("from b")))
	carry(t, resp, "vpna", a, "vpn0", ipv4Packet("172.16.0.1", "192.168.1.1", []byte("to a")))
	carry(t, resp, "vpnb", b, "vpn0", ipv4Packet("172.16.0.1", "192.168.2.1", []byte("to b")))
	time.Sleep(50 * time.Millisecond)
	for _, c := range []struct {
		h   *host
		dev string
	}{{resp, "vpna"}, {resp, "vpnb"}, {a, "vpn0"}, {b, "vpn0"}} {
		f := c.h.devs.get(t, c.dev)
		for len(f.out) > 0 {
			p := <-f.out
			want := map[string]string{"vpna": "from a", "vpnb": "from b"}[c.dev]
			if c.h != resp {
				want = map[*host]string{a: "to a", b: "to b"}[c.h]
			}
			if !bytes.HasSuffix(p, []byte(want)) {
				t.Errorf("%s received a packet of another tunnel: %q", c.dev, p[20:])
			}
		}
	}
	if resp.d.State().Tunnels["a"].InPackets == 0 || resp.d.State().Tunnels["b"].InPackets == 0 {
		t.Error("counters not kept per tunnel")
	}
}

func TestPeerRestart(t *testing.T) {
	n := newFakeNet()
	ic, rc := pair("s3cret")
	init, resp := start(t, n, ic, rc)
	waitStatus(t, init, "t1", StatusEstablished)
	waitStatus(t, resp, "t1", StatusEstablished)
	spi := func() uint64 {
		resp.d.mu.Lock()
		defer resp.d.mu.Unlock()
		if sa := resp.d.tunnels["t1"].sa; sa != nil {
			return sa.spiI
		}
		return 0
	}
	before := spi()
	init.kill()

	init2 := startHost(t, n, initIP, Config{Tunnels: []TunnelConfig{ic}}, nil)
	waitStatus(t, init2, "t1", StatusEstablished)
	deadline := time.Now().Add(3 * time.Second)
	for spi() == before && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if spi() == before {
		t.Fatal("the responder kept the old IKE SA")
	}
	waitStatus(t, resp, "t1", StatusEstablished)
	carry(t, init2, "vpn0", resp, "vpn0", ipv4Packet("192.168.1.1", "172.16.0.1", []byte("after restart")))
	carry(t, resp, "vpn0", init2, "vpn0", ipv4Packet("172.16.0.1", "192.168.1.1", []byte("welcome back")))
}

func TestDeadPeerDetection(t *testing.T) {
	n := newFakeNet()
	ic, rc := pair("s3cret")
	init, resp := start(t, n, ic, rc)
	waitStatus(t, init, "t1", StatusEstablished)
	waitStatus(t, resp, "t1", StatusEstablished)
	init.kill()
	st := waitStatus(t, resp, "t1", StatusFirstHandshake)
	if !strings.Contains(st.Detail, "dead peer") {
		t.Errorf("detail %q", st.Detail)
	}
}

func TestReauthentication(t *testing.T) {
	n := newFakeNet()
	ic, rc := pair("s3cret")
	ic.IKELifetimeSeconds = 6 // 300 ms with the unit below
	short := func(tm *timing) { tm.lifetimeUnit = 50 * time.Millisecond }
	resp := startHost(t, n, respIP, Config{Tunnels: []TunnelConfig{rc}}, nil)
	init := startHost(t, n, initIP, Config{Tunnels: []TunnelConfig{ic}}, short)
	waitStatus(t, init, "t1", StatusEstablished)
	spi := func() uint64 {
		init.d.mu.Lock()
		defer init.d.mu.Unlock()
		if sa := init.d.tunnels["t1"].sa; sa != nil && sa.state == stEstablished {
			return sa.spiI
		}
		return 0
	}
	first := spi()
	deadline := time.Now().Add(3 * time.Second)
	for (spi() == first || spi() == 0) && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if spi() == first {
		t.Fatal("no reauthentication")
	}
	waitStatus(t, init, "t1", StatusEstablished)
	waitStatus(t, resp, "t1", StatusEstablished)
	carry(t, init, "vpn0", resp, "vpn0", ipv4Packet("192.168.1.1", "172.16.0.1", []byte("new keys")))
	carry(t, resp, "vpn0", init, "vpn0", ipv4Packet("172.16.0.1", "192.168.1.1", []byte("new keys back")))
	// The old IKE SA is deleted on both ends.
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		resp.d.mu.Lock()
		left := len(resp.d.tunnels["t1"].old)
		resp.d.mu.Unlock()
		if left == 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Error("the responder kept the replaced IKE SA")
}

func TestApplyChanges(t *testing.T) {
	n := newFakeNet()
	ic, rc := pair("s3cret")
	init, resp := start(t, n, ic, rc)
	waitStatus(t, init, "t1", StatusEstablished)
	waitStatus(t, resp, "t1", StatusEstablished)
	sa := func(h *host) *ikeSA {
		h.d.mu.Lock()
		defer h.d.mu.Unlock()
		return h.d.tunnels["t1"].sa
	}
	before := sa(init)
	// The same config, defaults spelled out: nothing changes.
	same := ic
	same.MTU, same.ESP = DefaultMTU, DefaultESP
	init.d.Apply(Config{Tunnels: []TunnelConfig{same}})
	if sa(init) != before {
		t.Fatal("an unchanged tunnel lost its SA")
	}
	// A new key on both ends: torn down, re-established.
	ic.PSK, rc.PSK = "other", "other"
	resp.d.Apply(Config{Tunnels: []TunnelConfig{rc}})
	init.d.Apply(Config{Tunnels: []TunnelConfig{ic}})
	waitStatus(t, init, "t1", StatusEstablished)
	if sa(init) == before {
		t.Fatal("a changed tunnel kept its SA")
	}
	carry(t, init, "vpn0", resp, "vpn0", ipv4Packet("192.168.1.1", "172.16.0.1", []byte("rekeyed")))
	// Removal.
	init.d.Apply(Config{})
	if _, ok := init.d.State().Tunnels["t1"]; ok {
		t.Fatal("removed tunnel still reported")
	}
}

func TestWaitingForRemote(t *testing.T) {
	n := newFakeNet()
	ic, _ := pair("s3cret")
	ic.Remote = ""
	h := startHost(t, n, initIP, Config{Tunnels: []TunnelConfig{ic}}, nil)
	st := waitStatus(t, h, "t1", StatusFirstHandshake)
	if st.Since.IsZero() {
		t.Error("no Since")
	}
}

func TestNoAnswer(t *testing.T) {
	n := newFakeNet()
	ic, _ := pair("s3cret")
	h := startHost(t, n, initIP, Config{Tunnels: []TunnelConfig{ic}}, nil)
	var mu sync.Mutex
	sends := 0
	n.setTap(func(from, to string, p []byte) {
		mu.Lock()
		sends++
		mu.Unlock()
	})
	time.Sleep(400 * time.Millisecond)
	if st := h.d.State().Tunnels["t1"]; st.Status != StatusFirstHandshake {
		t.Errorf("status %s", st.Status)
	}
	mu.Lock()
	defer mu.Unlock()
	if sends < 3 {
		t.Errorf("%d sends; want retransmissions", sends)
	}
}

// TestPRFPlus checks prf+ against HMAC-SHA-256 applied by hand (RFC 7296
// §2.13).
func TestPRFPlus(t *testing.T) {
	key, seed := []byte("key"), []byte("seed")
	mac := func(parts ...[]byte) []byte {
		m := hmac.New(sha256.New, key)
		for _, p := range parts {
			m.Write(p)
		}
		return m.Sum(nil)
	}
	t1 := mac(seed, []byte{1})
	t2 := mac(t1, seed, []byte{2})
	t3 := mac(t2, seed, []byte{3})
	want := append(append(append([]byte(nil), t1...), t2...), t3...)[:80]
	f, _ := prfFor(prfHMACSHA256)
	if got := f.plus(key, seed, 80); !bytes.Equal(got, want) {
		t.Fatalf("prf+:\n got %x\nwant %x", got, want)
	}
	// RFC 4231 test case 2 pins the HMAC itself.
	got := fmt.Sprintf("%x", f.sum([]byte("Jefe"), []byte("what do ya want for nothing?")))
	if got != "5bdcc146bf60754e6a042426089575c75a003f089d2739839dec58b964ec3843" {
		t.Fatalf("HMAC-SHA-256: %s", got)
	}
}

func TestESPRoundTripAndReplay(t *testing.T) {
	for _, name := range []string{"aes128gcm16", "aes256gcm16", "aes128-sha256", "aes256-sha256"} {
		t.Run(name, func(t *testing.T) {
			p, err := parseESP(name)
			if err != nil {
				t.Fatal(err)
			}
			enc, integ := randBytes(encrKeyLen(p.encr, p.keyLen)), randBytes(integKeyLen(p.integ))
			out, _ := newESPSA(0x1234, p, enc, integ)
			in, _ := newESPSA(0x1234, p, enc, integ)
			for n := 20; n < 60; n++ {
				inner := ipv4Packet("1.1.1.1", "2.2.2.2", bytes.Repeat([]byte{byte(n)}, n-20))
				pkt, ok := out.seal(inner)
				if !ok {
					t.Fatal("seal")
				}
				if u32(pkt) != 0x1234 || bytes.Contains(pkt, inner[20:]) && n > 24 {
					t.Fatalf("bad ESP packet %x", pkt)
				}
				got, err := in.open(pkt)
				if err != nil || !bytes.Equal(got, inner) {
					t.Fatalf("open: %v %x", err, got)
				}
				if _, err := in.open(pkt); err != errReplay {
					t.Fatalf("duplicate accepted: %v", err)
				}
				bad := append([]byte(nil), pkt...)
				bad[len(bad)-1] ^= 1
				bad[4], bad[5], bad[6], bad[7] = 0, 0, 0xff, 0xff // a fresh sequence number
				if _, err := in.open(bad); err == nil {
					t.Fatal("tampered packet accepted")
				}
			}
		})
	}
}

func TestReplayWindow(t *testing.T) {
	s := &espSA{}
	for _, seq := range []uint32{1, 3, 2, 100} {
		if !s.replayOK(seq) {
			t.Fatalf("%d rejected", seq)
		}
		s.replayMark(seq)
	}
	for _, seq := range []uint32{0, 1, 3, 100, 36} {
		if s.replayOK(seq) {
			t.Errorf("%d accepted", seq)
		}
	}
	for _, seq := range []uint32{37, 99, 101} {
		if !s.replayOK(seq) {
			t.Errorf("%d rejected", seq)
		}
	}
}

func TestProposalParsing(t *testing.T) {
	for _, s := range []string{"aes256gcm16-prfsha256-ecp256", "AES128-SHA256-modp2048", "aes128gcm16-prfsha384-x25519"} {
		if _, err := parseIKE(s); err != nil {
			t.Errorf("%s: %v", s, err)
		}
	}
	for _, s := range []string{"aes256-prfsha256-ecp256", "aes256gcm16-sha256-ecp256", "3des-sha1-modp1024", "aes256"} {
		if _, err := parseIKE(s); err == nil {
			t.Errorf("%s accepted", s)
		}
	}
	for _, s := range []string{"aes256gcm16-sha256", "aes128", "chacha20poly1305"} {
		if _, err := parseESP(s); err == nil {
			t.Errorf("ESP %s accepted", s)
		}
	}
	p, _ := parseIKE("aes256-sha256-modp2048")
	props, err := parseSA(encodeSA([]saProposal{{num: 1, proto: protoIKE, transforms: ikeTransforms(p)}}))
	if err != nil || len(props) != 1 || !props[0].accepts(ikeTransforms(p)) {
		t.Fatalf("SA round trip: %v %+v", err, props)
	}
	if ts, err := parseTS([]string{"10.0.0.0/8", "192.168.1.7/32"}); err != nil || len(ts) != 2 || ts[0].String() != "10.0.0.0-10.255.255.255" {
		t.Fatalf("TS: %v %v", ts, err)
	}
}
