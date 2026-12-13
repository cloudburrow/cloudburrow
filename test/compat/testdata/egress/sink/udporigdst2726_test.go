//go:build linux

package main

import (
	"encoding/binary"
	"errors"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// #2726: the ctnetlink request asks for the flow by its reply tuple (from
// the sink's address and port to the sender's), and the answer's original
// tuple names where the datagram was going.
func TestConntrackRequestAndOriginalDestination2726(t *testing.T) {
	local, remote := netip.MustParseAddrPort("172.18.0.2:25998"), netip.MustParseAddrPort("10.244.0.5:41234")
	req, err := ctGetRequest(7, syscall.IPPROTO_UDP, local, remote)
	if err != nil {
		t.Fatal(err)
	}
	if got := binary.NativeEndian.Uint16(req[4:]); got != nfnlSubsysCTNetlink<<8|ipctnlMsgCTGet {
		t.Fatalf("message type %#x, want ctnetlink's GET", got)
	}
	if int(binary.NativeEndian.Uint32(req[0:])) != len(req) || binary.NativeEndian.Uint32(req[8:]) != 7 || req[16] != syscall.AF_INET {
		t.Fatalf("header %x", req[:20])
	}
	reply, ok := attrs(req[20:])[ctaTupleReply]
	if !ok {
		t.Fatalf("no reply tuple in %x", req[20:])
	}
	tuple := attrs(reply)
	ip, proto := attrs(tuple[ctaTupleIP]), attrs(tuple[ctaTupleProto])
	if netip.AddrFrom4([4]byte(ip[ctaIPv4Src])) != local.Addr() || netip.AddrFrom4([4]byte(ip[ctaIPv4Dst])) != remote.Addr() {
		t.Errorf("reply tuple addresses %v -> %v, want the sink's -> the sender's", ip[ctaIPv4Src], ip[ctaIPv4Dst])
	}
	if proto[ctaProtoNum][0] != 17 || binary.BigEndian.Uint16(proto[ctaProtoSrcPort]) != 25998 || binary.BigEndian.Uint16(proto[ctaProtoDstPort]) != 41234 {
		t.Errorf("reply tuple protocol and ports %v", proto)
	}
	if _, err := ctGetRequest(1, 17, local, netip.MustParseAddrPort("[fd00::5]:1")); err == nil {
		t.Error("a request mixing IPv4 and IPv6 was built")
	}

	// The kernel's answer: a conntrack message with the original tuple.
	nl := func(typ uint16, seq uint32, body []byte) []byte {
		m := make([]byte, 16)
		binary.NativeEndian.PutUint32(m[0:], uint32(16+len(body)))
		binary.NativeEndian.PutUint16(m[4:], typ)
		binary.NativeEndian.PutUint32(m[8:], seq)
		return append(m, body...)
	}
	orig := func(dst netip.AddrPort) []byte {
		src, d := uint16(ctaIPv4Src), uint16(ctaIPv4Dst)
		if dst.Addr().Is6() {
			src, d = ctaIPv6Src, ctaIPv6Dst
		}
		ipa := append(attr(src, remote.Addr().AsSlice()), attr(d, dst.Addr().AsSlice())...)
		if dst.Addr().Is6() {
			ipa = append(attr(src, netip.MustParseAddr("fd00::5").AsSlice()), attr(d, dst.Addr().AsSlice())...)
		}
		pr := append(attr(ctaProtoNum, []byte{17}), attr(ctaProtoSrcPort, binary.BigEndian.AppendUint16(nil, 41234))...)
		pr = append(pr, attr(ctaProtoDstPort, binary.BigEndian.AppendUint16(nil, dst.Port()))...)
		tup := append(attr(ctaTupleIP|nlaFNested, ipa), attr(ctaTupleProto|nlaFNested, pr)...)
		return append([]byte{syscall.AF_INET, 0, 0, 0}, attr(ctaTupleOrig|nlaFNested, tup)...)
	}
	for _, want := range []string{"142.250.0.1:443", "8.8.8.8:53", "[2607:f8b0::1]:443"} {
		msg := nl(nfnlSubsysCTNetlink<<8|ipctnlMsgCTNew, 7, orig(netip.MustParseAddrPort(want)))
		// Another request's answer first, which is skipped.
		other := nl(nfnlSubsysCTNetlink<<8|ipctnlMsgCTNew, 6, orig(netip.MustParseAddrPort("1.1.1.1:1")))
		d, done, err := ctOrigDst(7, append(other, msg...))
		if !done || err != nil || d.String() != want {
			t.Errorf("ctOrigDst = %v, %v, %v; want %s", d, done, err, want)
		}
	}
	// No such flow: ENOENT.
	e := make([]byte, 4)
	binary.NativeEndian.PutUint32(e, uint32(0x100000000-int64(syscall.ENOENT)))
	if _, done, err := ctOrigDst(7, nl(syscall.NLMSG_ERROR, 7, append(e, make([]byte, 16)...))); !done || !errors.Is(err, syscall.ENOENT) {
		t.Errorf("ctOrigDst of ENOENT: %v, %v", done, err)
	}
}

// startLog points the sink's lines at a file of the test's, under
// -log-from, and returns a reader of it.
func startLog(t *testing.T) func() string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "egress.log")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	logFile = f
	mu.Unlock()
	logFrom = true
	t.Cleanup(func() {
		mu.Lock()
		logFile = nil
		mu.Unlock()
		logFrom = false
		f.Close()
	})
	return func() string {
		time.Sleep(200 * time.Millisecond)
		b, _ := os.ReadFile(p)
		return string(b)
	}
}

// #2726: under -log-from a redirected datagram's line names its original
// destination, as a connection's does; a datagram to port 53 that is no
// query is a dns-udp line by its original destination, and a query is
// still logged by its name alone.
func TestUDPLinesNameTheOriginalDestination2726(t *testing.T) {
	readLog := startLog(t)
	var asked []string
	old := origDstUDP
	origDstUDP = func(local, remote netip.AddrPort) (netip.AddrPort, error) {
		asked = append(asked, local.String()+" "+remote.String())
		if local.Port() == 0 {
			return netip.AddrPort{}, errors.New("no")
		}
		if strings.HasSuffix(local.String(), ":53") || len(asked) > 1 {
			return netip.MustParseAddrPort("8.8.8.8:53"), nil
		}
		return netip.MustParseAddrPort("142.250.0.1:443"), nil
	}
	t.Cleanup(func() { origDstUDP = old })

	udp, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer udp.Close()
	go catchUDPOrig(udp)
	c, err := net.DialUDP("udp", nil, udp.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Write([]byte{0xc0, 0, 0, 0, 1}); err != nil { // a QUIC Initial's first bytes
		t.Fatal(err)
	}
	log := readLog()
	if want := "EGRESS udp 142.250.0.1:443 from 127.0.0.1\n"; log != want {
		t.Fatalf("the datagram's line is %q, want %q", log, want)
	}
	if len(asked) != 1 || asked[0] != udp.LocalAddr().String()+" "+c.LocalAddr().String() {
		t.Fatalf("conntrack was asked %q, want the socket's address and the sender's", asked)
	}

	dns, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer dns.Close()
	go serveDNS(dns)
	d, err := net.DialUDP("udp", nil, dns.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	_, _ = d.Write([]byte("GET / HTTP/1.1\r\n")) // no query
	q := aQuery("oauth2.googleapis.com")
	_, _ = d.Write(q)
	_ = d.SetReadDeadline(time.Now().Add(3 * time.Second))
	buf := make([]byte, 512)
	if _, err := d.Read(buf); err != nil {
		t.Fatalf("no answer to the query: %v", err)
	}
	log = readLog()
	for _, want := range []string{
		"EGRESS dns-udp 8.8.8.8:53 from 127.0.0.1\n",
		"EGRESS dns oauth2.googleapis.com type 1 from 127.0.0.1\n",
	} {
		if strings.Count(log, want) != 1 {
			t.Errorf("no single %q in:\n%s", want, log)
		}
	}
	if strings.Count(log, "EGRESS ") != 3 {
		t.Errorf("want three lines:\n%s", log)
	}
}

// #2726: a name asked as itself that the cluster's DNS knows under
// svc.cluster.local or cluster.local (an IPv4-only Service's bare
// <service>.<namespace>, asked for its AAAA) is answered NXDOMAIN,
// unlogged, though no list of the cluster's names holds it yet; a name
// the cluster does not know is logged and answered as before.
func TestClusterNamesTheClusterKnowsAreAnsweredUnlogged2726(t *testing.T) {
	readLog := startLog(t)
	// The cluster's DNS: it knows one Service, and its port's SRV name.
	known := map[string]bool{
		"net-kourier-controller.knative-serving.svc.cluster.local": true,
		"_grpc._tcp.store.shop.svc.cluster.local":                  true,
	}
	srv, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	asked := make(chan string, 64)
	go func() {
		buf := make([]byte, 512)
		for {
			n, from, err := srv.ReadFromUDP(buf)
			if err != nil {
				return
			}
			name, end, _ := questionName(buf[:n], 12)
			asked <- name
			if known[name] {
				r := append([]byte{buf[0], buf[1], 0x85, 0x80, 0, 1, 0, 0, 0, 0, 0, 0}, buf[12:end+4]...)
				_, _ = srv.WriteToUDP(r, from)
			} else {
				_, _ = srv.WriteToUDP(nxdomain(buf[:n], end), from)
			}
		}
	}()
	cfg := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfg, []byte("kind: KubeletConfiguration\nclusterDNS:\n- 127.0.0.1\nclusterDomain: cluster.local\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	clusterFrom, clusterServer, clusterKnown = cfg, "", nil
	if got := clusterDNS(); got != "127.0.0.1:53" {
		t.Fatalf("clusterDNS() = %q, want the kubelet's clusterDNS on port 53", got)
	}
	clusterServer = srv.LocalAddr().String() // the test's stand-in, on its own port
	t.Cleanup(func() { clusterFrom, clusterServer, clusterKnown = "", "", nil })

	query := func(name string, qtype uint16) []byte {
		q := aQuery(name)
		binary.BigEndian.PutUint16(q[len(q)-4:], qtype)
		return q
	}
	from := &net.UDPAddr{IP: net.IPv4(10, 244, 0, 3), Port: 53000}
	for _, c := range []struct {
		name  string
		qtype uint16
		nx    bool
	}{
		{"net-kourier-controller.knative-serving", 28, true}, // the AAAA a search walk ends at
		{"net-kourier-controller.knative-serving", 28, true}, // again: remembered
		{"_grpc._tcp.store.shop", 33, true},
		{"storage.googleapis.com", 1, false},
		{"gone.knative-serving", 28, false},
	} {
		resp, relay := answerDNS(query(c.name, c.qtype), from)
		if relay != "" || len(resp) < 4 {
			t.Fatalf("%s: answer %x, relay %q", c.name, resp, relay)
		}
		if nx := resp[3]&0x0f == 3; nx != c.nx {
			t.Errorf("%s: NXDOMAIN %v, want %v", c.name, nx, c.nx)
		}
	}
	log := readLog()
	if strings.Contains(log, "net-kourier-controller") || strings.Contains(log, "_grpc._tcp.store.shop") {
		t.Errorf("the cluster's own names were logged:\n%s", log)
	}
	for _, want := range []string{"EGRESS dns storage.googleapis.com type 1 from 10.244.0.3", "EGRESS dns gone.knative-serving type 28 from 10.244.0.3"} {
		if !strings.Contains(log, want) {
			t.Errorf("no %q in:\n%s", want, log)
		}
	}
	kourier := 0
	for len(asked) > 0 {
		if n := <-asked; strings.HasPrefix(n, "net-kourier-controller.") {
			kourier++
		}
	}
	if kourier > 2 {
		t.Errorf("the cluster's DNS was asked %d times for the Service it knew; a known name is remembered", kourier)
	}

	for cfg, want := range map[string]string{
		"clusterDNS:\n- 10.96.0.10\n":              "10.96.0.10",
		"clusterDNS:\n  - \"10.96.0.10\"\n":        "10.96.0.10",
		"clusterDNS: [10.96.0.10, 10.96.0.11]\n":   "10.96.0.10",
		"clusterDomain: cluster.local\n":           "invalid IP",
		"clusterDNS:\nclusterDomain: x\n- 1.2.3.4": "invalid IP",
	} {
		if got := kubeletClusterDNS(cfg).String(); got != want {
			t.Errorf("kubeletClusterDNS(%q) = %s, want %s", cfg, got, want)
		}
	}
}
