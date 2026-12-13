//go:build linux

package main

import (
	"encoding/binary"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// #2756: an ICMP error the node sends (the kernel's port unreachable,
// answering a late DNS answer from Docker's resolver to a socket already
// closed) names the packet it answers and the kernel, so that the flood of
// main run 49123174743 (1,024 refusals every 4 s to 127.0.0.11) says what
// it is; an echo request is still only its type.
func TestICMPErrorsNameThePacketTheyAnswerAndTheKernel2756(t *testing.T) {
	v4 := func(proto byte, src, dst string, l4 []byte) []byte {
		p := make([]byte, 20)
		p[0] = 0x45
		p[9] = proto
		binary.BigEndian.PutUint16(p[2:], uint16(20+len(l4)))
		copy(p[12:16], netip.MustParseAddr(src).AsSlice())
		copy(p[16:20], netip.MustParseAddr(dst).AsSlice())
		return append(p, l4...)
	}
	udp := func(sport, dport uint16) []byte {
		b := binary.BigEndian.AppendUint16(nil, sport)
		b = binary.BigEndian.AppendUint16(b, dport)
		return append(b, 0, 8, 0, 0)
	}
	// The late answer: from Docker's resolver (its port after the node's
	// DOCKER_OUTPUT DNAT) to the relay's closed port.
	quoted := v4(17, "127.0.0.11", "172.18.0.2", udp(46322, 41000))
	unreachable := v4(1, "172.18.0.2", "127.0.0.11", append([]byte{3, 3, 0, 0, 0, 0, 0, 0}, quoted...))
	r, _, ok := parseRefused(unreachable)
	if !ok {
		t.Fatal("the port unreachable was not parsed")
	}
	if got, want := refusedLine(r, 1007), "refused-icmp 127.0.0.11 type 3 code 3 answering udp 127.0.0.11:46322 packets 1007 the kernel from 172.18.0.2"; got != want {
		t.Errorf("%q, want %q", got, want)
	}
	// One line for every closed port: the relay's ports vary, the line
	// does not.
	other, _, _ := parseRefused(v4(1, "172.18.0.2", "127.0.0.11", append([]byte{3, 3, 0, 0, 0, 0, 0, 0}, v4(17, "127.0.0.11", "172.18.0.2", udp(46322, 52001))...)))
	if other != r {
		t.Errorf("two closed ports' refusals are two lines: %+v and %+v", r, other)
	}
	echo, _, _ := parseRefused(v4(1, "10.244.0.7", "8.8.8.8", []byte{8, 0, 0, 0, 0, 1, 0, 1}))
	if got, want := refusedLine(echo, 2), "refused-icmp 8.8.8.8 type 8 packets 2 from 10.244.0.7"; got != want {
		t.Errorf("%q, want %q", got, want)
	}
	// A UDP packet's source port is returned for ownerOf.
	if _, sport, _ := parseRefused(v4(17, "172.18.0.2", "168.63.129.16", udp(40123, 53))); sport != 40123 {
		t.Errorf("source port %d, want 40123", sport)
	}
}

// #2756: a refusal from the node's own address names the process holding
// its source port, from the namespace's socket table and the processes'
// open files; a socket no process of the node holds is one outside it
// (Docker's resolver); none at all is a socket already closed.
func TestSocketOwnerNamesTheNodesProcess2756(t *testing.T) {
	root := t.TempDir()
	write := func(p, s string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, p)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, p), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	head := "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n"
	// 0x9CBB = 40123, 0x1F90 = 8080, 0x0035 = 53.
	write("net/udp", head+
		"  1: 020012AC:9CBB 10813FA8:0035 01 00000000:00000000 00:00000000 00000000     0        0 4242 2 0000000000000000 0\n"+
		"  2: 020012AC:0035 00000000:0000 07 00000000:00000000 00:00000000 00000000     0        0 5151 2 0000000000000000 0\n")
	write("net/udp6", head)
	write("net/tcp", head+
		"  1: 020012AC:1F90 030012AC:192B 02 00000000:00000000 00:00000000 00000000     0        0 7777 1 0000000000000000 0\n")
	write("net/tcp6", head)
	write("812/comm", "kubelet\n")
	write("1/comm", "systemd\n")
	if err := os.MkdirAll(filepath.Join(root, "812", "fd"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "1", "fd"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("socket:[7777]", filepath.Join(root, "812", "fd", "9")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/dev/null", filepath.Join(root, "1", "fd", "0")); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		proto string
		port  uint16
		want  string
	}{
		{"tcp", 8080, "process kubelet[812]"},
		{"udp", 40123, "process outside the node"},
		{"udp", 40124, "process ? (socket closed)"},
	} {
		if got := socketOwner(root, c.proto, c.port); got != c.want {
			t.Errorf("%s port %d: %q, want %q", c.proto, c.port, got, c.want)
		}
	}
	if got := ownerOf("udp", netip.MustParseAddr("10.244.0.5"), 40123); got != "" {
		t.Errorf("a pod's address was looked up: %q", got)
	}
	r := refusal{proto: "udp", dst: "168.63.129.16:53", src: "172.18.0.2", by: "process outside the node"}
	if got, want := refusedLine(r, 2), "refused-udp 168.63.129.16:53 packets 2 process outside the node from 172.18.0.2"; got != want {
		t.Errorf("%q, want %q", got, want)
	}
}

// #2756: the loop behind the flood. Docker's resolver forwards a name it
// does not know (a single label: what the sink relays to it) to the
// host's upstream server from inside the node, where the nat table sends
// it to the sink. That query is not relayed to Docker's resolver again:
// it is the name leaving the machine, logged with the server it was sent
// to, and answered NXDOMAIN. The same name asked of the node's resolver
// itself is still relayed, unlogged.
func TestAQuerySentToAnotherServerIsNotRelayedBack2756(t *testing.T) {
	readLog := startLog(t)
	// Docker's resolver, which counts what the sink relays to it.
	resolver, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer resolver.Close()
	var relayed atomic.Int32
	go func() {
		buf := make([]byte, 1500)
		for {
			n, from, err := resolver.ReadFrom(buf)
			if err != nil {
				return
			}
			relayed.Add(1)
			_, _ = resolver.WriteTo(nxdomainOf(buf[:n]), from)
		}
	}()
	oldUp := upServer
	upServer = resolver.LocalAddr().String()
	t.Cleanup(func() { upServer = oldUp })
	upAddr := netip.MustParseAddrPort(upServer)

	var to atomic.Value
	old := origDstUDP
	origDstUDP = func(netip.AddrPort, netip.AddrPort) (netip.AddrPort, error) {
		return to.Load().(netip.AddrPort), nil
	}
	t.Cleanup(func() { origDstUDP = old })

	dns, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer dns.Close()
	go serveDNS(dns)
	ask := func(name string) []byte {
		t.Helper()
		c, err := net.DialUDP("udp", nil, dns.LocalAddr().(*net.UDPAddr))
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		if _, err := c.Write(aQuery(name)); err != nil {
			t.Fatal(err)
		}
		_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
		buf := make([]byte, 512)
		n, err := c.Read(buf)
		if err != nil {
			t.Fatalf("%s: no answer: %v", name, err)
		}
		return buf[:n]
	}

	// Docker's forward to the host's upstream.
	to.Store(netip.MustParseAddrPort("168.63.129.16:53"))
	a := ask("nosuchhost")
	if a[3]&0x0f != 3 {
		t.Errorf("the forwarded query's answer has rcode %d, want NXDOMAIN", a[3]&0x0f)
	}
	if n := relayed.Load(); n != 0 {
		t.Errorf("the forwarded query was relayed to the resolver again (%d)", n)
	}
	if log, want := readLog(), "EGRESS dns nosuchhost type 1 to 168.63.129.16:53 from 127.0.0.1\n"; log != want {
		t.Errorf("log %q, want %q", log, want)
	}

	// A pod's query, through CoreDNS, to the node's resolver.
	to.Store(netip.AddrPortFrom(upAddr.Addr(), 53))
	ask("cloudburrow-ci-control-plane")
	if n := relayed.Load(); n != 1 {
		t.Errorf("the query to the node's resolver was relayed %d times, want 1", n)
	}
	if log := readLog(); strings.Count(log, "EGRESS ") != 1 {
		t.Errorf("the relayed query was logged:\n%s", log)
	}
}

// nxdomainOf is a resolver's NXDOMAIN to the query q.
func nxdomainOf(q []byte) []byte {
	_, end, _ := questionName(q, 12)
	return nxdomain(q, end)
}
