package compute

import (
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/vmrelay"
)

// TestVMRelayReachesDNSEntryPoints (#2350, round 5): a guest relays UDP
// and TCP port 53 of its own network's DNS_RESOLVER addresses, not
// another network's; a query reaches the network's inbound listener when
// the interface has an external IP or its subnet Private Google Access,
// and is refused otherwise.
func TestVMRelayReachesDNSEntryPoints(t *testing.T) {
	now := time.Unix(1e9, 0)
	nw, other := "projects/p/global/networks/n", "projects/p/global/networks/other"
	s := &Server{opts: Options{Now: func() time.Time { return now }}, res: map[string]obj{}, lb: newLBPlane()}
	s.res[nw] = obj{"id": "123"}
	s.res[other] = obj{"id": "456"}
	sub := "projects/p/regions/r/subnetworks/s"
	s.res[sub] = obj{"network": nw, "ipCidrRange": "10.0.0.0/24"}
	s.res["projects/p/regions/r/addresses/dns-forwarding-10-0-0-3"] = obj{"purpose": "DNS_RESOLVER", "address": "10.0.0.3", "network": nw, "subnetwork": sub}
	s.res["projects/p/regions/r/addresses/dns-forwarding-10-9-0-3"] = obj{"purpose": "DNS_RESOLVER", "address": "10.9.0.3", "network": other}
	rel := "projects/p/zones/us-central1-a/instances/a"
	inst := obj{"name": "a", "selfLink": rel, "zone": "projects/p/zones/us-central1-a", "status": "RUNNING", "_guestToken": "tok-a",
		"networkInterfaces": []any{map[string]any{"network": nw, "subnetwork": sub, "networkIP": "10.0.0.2"}}}
	s.res[rel] = inst

	// The network's inbound listener: it echoes what it gets, over UDP
	// and TCP on one port.
	pc, ln := udpTCPPair(t)
	defer pc.Close()
	defer ln.Close()
	go func() {
		b := make([]byte, 512)
		for {
			n, from, err := pc.ReadFrom(b)
			if err != nil {
				return
			}
			_, _ = pc.WriteTo(append([]byte("udp:"), b[:n]...), from)
		}
	}()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				b := make([]byte, 512)
				n, _ := c.Read(b)
				_, _ = c.Write(append([]byte("tcp:"), b[:n]...))
			}()
		}
	}()
	s.UseDNSEntryPoints(func(network string) string {
		if network == nw {
			return ln.Addr().String()
		}
		return ""
	})
	r, err := vmrelay.Listen("127.0.0.1:0", s.relayResolve)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	s.relay = r

	out, _ := s.vpcConfigLocked(inst, "10.244.0.7")
	for _, want := range []string{"ip daddr 10.0.0.3 tcp dport 53 redirect", "ip daddr 10.0.0.3 udp dport 53 redirect"} {
		if !strings.Contains(out, want) {
			t.Errorf("%q missing:\n%s", want, out)
		}
	}
	if strings.Contains(out, "10.9.0.3") {
		t.Errorf("another network's entry point is relayed:\n%s", out)
	}
	send := func(udp bool, dst string) string {
		c, err := net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(r.Port()))
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(3 * time.Second))
		_, _ = c.Write(vmrelay.Encode(vmrelay.Header{Src: netip.MustParseAddrPort("10.0.0.2:0"), Dst: netip.MustParseAddrPort(dst), Token: "tok-a", UDP: udp}))
		if udp {
			_ = vmrelay.WriteFrame(c, []byte("q"))
			b, _ := vmrelay.ReadFrame(c)
			return string(b)
		}
		_, _ = io.WriteString(c, "q")
		b := make([]byte, 64)
		n, _ := c.Read(b)
		return string(b[:n])
	}
	// No external IP and no Private Google Access: refused.
	if got := send(false, "10.0.0.3:53"); got != "" {
		t.Errorf("without an external IP or Private Google Access: %q", got)
	}
	s.mu.Lock()
	s.res[sub]["privateIpGoogleAccess"] = true
	s.mu.Unlock()
	if got := send(false, "10.0.0.3:53"); got != "tcp:q" {
		t.Errorf("TCP to the entry point: %q", got)
	}
	if got := send(true, "10.0.0.3:53"); got != "udp:q" {
		t.Errorf("UDP to the entry point: %q", got)
	}
	if got := send(false, "10.9.0.3:53"); got != "" {
		t.Errorf("another network's entry point: %q", got)
	}
	if got := send(false, "10.0.0.3:54"); got != "" {
		t.Errorf("another port: %q", got)
	}
}

// udpTCPPair listens on one loopback port over both UDP and TCP. The UDP
// port is the kernel's pick; another test's listener can take the same
// number over TCP before this one binds it, so a taken TCP port is a new
// pick, not a failure.
func udpTCPPair(t *testing.T) (net.PacketConn, net.Listener) {
	t.Helper()
	var err error
	for range 20 {
		pc, perr := net.ListenPacket("udp", "127.0.0.1:0")
		if perr != nil {
			t.Fatal(perr)
		}
		ln, lerr := net.Listen("tcp", pc.LocalAddr().String())
		if lerr == nil {
			return pc, ln
		}
		pc.Close()
		err = lerr
	}
	t.Fatalf("no loopback port free over both UDP and TCP after 20 picks: %v", err)
	return nil, nil
}
