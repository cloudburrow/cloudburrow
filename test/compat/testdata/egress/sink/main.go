// Command sink counts the connection attempts a client makes off the
// machine, inside the no-egress container of TestServedClientsSendNothing
// OffTheMachine (test/compat/egresscontainer_test.go).
//
// The container is on an internal Docker network, which has no route out.
// Its entrypoint adds a default route onto that network only so that the
// kernel gets as far as the nat table, which redirects every TCP connection
// and every UDP datagram to a non-loopback address here. So:
//
//   - a DNS query, to any server, reaches the resolver on :53, which logs the
//     name and answers every A query with 198.18.0.1 (a benchmarking
//     address, routed nowhere), but localhost's and its subdomains',
//     which are 127.0.0.1 and not logged;
//   - a TCP connection to any non-loopback address reaches :9999, which logs
//     its original destination and closes it, before a byte is read;
//   - a UDP datagram to any non-loopback address reaches :9998 and is logged.
//
// Each attempt is one "EGRESS ..." line on stdout. The relay address is the
// one exception, and only the forwarders below dial it: -forward
// 127.0.0.1:P=relay:P serves the instance's port P on the container's
// loopback, where the ADC fixture and the clients expect it.
//
// In the tools container (test/compat/toolscontainer_test.go, #2174) it
// also carries the tools' loopback connections to the host: -loopback
// 127.0.0.1:L=relay:R serves on L every TCP connection the nat table
// redirects there from a loopback address, and dials R, the relay, with a
// one-line header naming the original port and the token in the variable
// -token-env names, which the test's host end checks. -log appends the
// EGRESS lines to a file as well, and -ready names a file it creates once
// every listener is up.
//
// Around the console terminal's pod (test/compat/podblock_test.go, #2284),
// which runs in the instance's cluster rather than on an internal network,
// it runs in the pod's network namespace, and the cluster's own names are
// served: -dns-forward cluster.local=IP:53 relays a query for a name under
// cluster.local to the cluster's DNS, unlogged, on a socket marked with
// -mark, the mark the pod's nat and filter rules let through. A name that
// is a cluster name with one of the pod's further search domains after it
// (cluster.local.<domain>) is answered NXDOMAIN, unlogged: it is the
// resolver walking its search list, and the cluster's DNS would have sent
// it off the machine. Every other name is logged and answered as above.
// There the resolver listens on -dns-listen 127.0.0.1:53, the address the
// nat table redirects a query to: a client in the pod asks from the pod's
// own address, and an answer from a wildcard socket would leave from that
// address too, match no redirected flow, and be caught as a new datagram.
//
// Across a whole kind node (test/tools/kindblock, #2390), it runs in the
// node's network namespace, where the node's nat table sends it what the
// node's pods and its own processes (containerd, the kubelet) try to send
// off the machine: -tcp-listen, -udp-listen and -dns-listen move its
// listeners to the node's address, -dns-tcp answers a query over TCP as
// over UDP (CoreDNS asks the node's resolver over TCP once a Cloud DNS
// forward sets force_tcp) rather than logging the connection, and
// -log-from ends each line with " from IP", the pod or process that tried
// (CoreDNS's, for a name a pod looked up through the cluster's DNS), and
// -dns-upstream relays the names that never leave the machine to the
// node's own resolver (Docker's), unlogged, on a socket with -mark: a
// single-label name (a container's on the kind network, which Docker's
// resolver does not send out under the node's ndots:0) and a name under
// one of -dns-upstream-suffixes (docker.internal: the host's gateway).
// -dns-nxdomain-under names the node's own search domains (the runner's
// cloud's, such as Azure's <id>.cx.internal.cloudapp.net): a name under
// one of them is the resolver walking its search list (a pod's
// storage.cloudburrow.svc.cluster.local, five labels under ndots:5, is
// asked as storage.cloudburrow.svc.cluster.local.<domain> before as
// itself), and is answered NXDOMAIN, unlogged, so the resolver goes on to
// the name itself. Answering it 198.18.0.1, as any other name, ended the
// walk there: the pod dialled the sink rather than the instance's Service
// (main run 47127606197). The name itself is then answered by the
// cluster's DNS, relayed, or logged as any other.
// -dns-nxdomain-names-file names a file of the cluster's own Service names,
// <service>.<namespace> a line, which the watch keeps current: such a name
// asked as itself is the end of a search walk whose cluster suffix gave no
// record of the type asked (an AAAA for an IPv4-only Service: CoreDNS
// answers net-kourier-controller.knative-serving.svc.cluster.local's A but
// has no AAAA, and the client walks on to the bare name, which CoreDNS
// sends upstream; PR #2456's run 47148810910 logged 107 a part). It is
// answered NXDOMAIN, unlogged, as a search domain's name is. Only a name
// two labels long that is an existing Service's is: a public name is not
// one.
// -dns-cluster-from names the kubelet's configuration file, whose
// clusterDNS is the cluster's DNS: a name asked as itself that the
// cluster's DNS knows under svc.cluster.local or cluster.local (a
// Service's <service>.<namespace>, <service>.<namespace>.svc, a port's SRV
// name, a headless Service's endpoint) is the end of such a search walk,
// and is answered NXDOMAIN, unlogged, as the file's names are. The cluster
// is asked when the name is: a Service created a moment before a pod asks
// for it is one, whatever the file holds yet (#2726: Knative's
// net-kourier-controller.knative-serving, asked within the watch's
// refresh of the file, was a BLOCKED line in every check). A name the
// cluster's DNS does not know is logged as any other. The file is read
// when a name is asked, until it names the cluster's DNS: a node's
// kubelet is configured after its block is in place.
// -dns-nxdomain-tlds names top-level domains the root zone never delegates
// (RFC 2606's example): a name under one is answered NXDOMAIN, unlogged,
// as public DNS answers it, so a workload that asks for a name no zone of
// the instance serves meets public DNS's answer rather than the sink's
// 198.18.0.1. Cloud DNS sends such a name on to public DNS (a producer's
// pod asking a consumer's name before its peered DNS domain exists,
// #2487, #2507, #2514): answered 198.18.0.1 it "resolved", which no
// resolver off the machine would do (main run 47593152474). Nothing is
// relayed: the answer is the sink's own.
//
// Around compat.test itself (test/tools/gocage, #2389), on the host rather
// than in a container, it listens on the host's loopback only, on ports
// the cage picks: -dns-listen, -tcp-listen and -udp-listen. There
// -dns-self names the host's own name, as it is asked (the bare host name
// and the host name under each of the host's search domains), and its
// address: such a name is answered with that address, unlogged, as glibc's
// nss-myhostname answers it on a host whose /etc/hosts lacks it. It is the
// machine itself, not a name off it: a runner whose name is only in its
// cloud's DNS (main run 47239808392, storage 13/13: a lookup of
// ip-10-0-138-214.ec2.internal, the runner's own name, failed the part).
//
// Standard library only: it is built for linux by the test.
package main

import (
	"encoding/binary"
	"flag"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

type forwards []string

func (f *forwards) String() string     { return strings.Join(*f, ",") }
func (f *forwards) Set(v string) error { *f = append(*f, v); return nil }

var (
	mu      sync.Mutex
	logFile *os.File

	// -dns-forward and -mark.
	fwdSuffix, fwdServer string
	fwdMark              int

	// -dns-upstream and -dns-upstream-suffixes.
	upServer   string
	upSuffixes []string

	// -dns-nxdomain-under.
	nxUnder []string

	// -dns-nxdomain-tlds.
	nxTLDs map[string]bool

	// -dns-nxdomain-names-file: the file, and its names as last read.
	nxNamesFile string
	nxNamesMu   sync.Mutex
	nxNamesMod  time.Time
	nxNames     map[string]bool

	// -dns-cluster-from: the kubelet's configuration file, the cluster's
	// DNS it names once read, and the names it knew lately.
	clusterFrom   string
	clusterMu     sync.Mutex
	clusterServer string
	clusterKnown  map[string]time.Time

	// -log-from: each line names the address the attempt came from.
	logFrom bool

	// -dns-self: the host's own names, and its IPv4 address.
	selfNames map[string]bool
	selfAddr  net.IP
)

// parseSelf reads -dns-self's value, name,name,...=IPv4.
func parseSelf(v string) (map[string]bool, net.IP, error) {
	names, addr, ok := strings.Cut(v, "=")
	ip := net.ParseIP(addr).To4()
	if !ok || ip == nil {
		return nil, nil, fmt.Errorf("bad -dns-self %q: want name,name,...=IPv4", v)
	}
	out := map[string]bool{}
	for _, n := range strings.Split(names, ",") {
		if n = strings.ToLower(strings.Trim(strings.TrimSpace(n), ".")); n != "" {
			out[n] = true
		}
	}
	if len(out) == 0 {
		return nil, nil, fmt.Errorf("bad -dns-self %q: no name", v)
	}
	return out, ip, nil
}

// fromSuffix is " from IP" under -log-from, for a line about an attempt
// from addr.
func fromSuffix(addr net.Addr) string {
	if !logFrom || addr == nil {
		return ""
	}
	host, _, err := net.SplitHostPort(addr.String())
	if err != nil {
		return ""
	}
	return " from " + host
}

func egress(format string, args ...any) {
	mu.Lock()
	defer mu.Unlock()
	line := fmt.Sprintf("EGRESS "+format+"\n", args...)
	fmt.Print(line)
	if logFile != nil {
		_, _ = logFile.WriteString(line)
	}
}

func main() {
	var fw forwards
	flag.Var(&fw, "forward", "listen=target, repeated")
	loopback := flag.String("loopback", "", "listen=relay: carry redirected loopback connections to the relay")
	tokenEnv := flag.String("token-env", "", "the variable holding the relay's token")
	logPath := flag.String("log", "", "a file to append the EGRESS lines to")
	ready := flag.String("ready", "", "a file to create once every listener is up")
	dnsForward := flag.String("dns-forward", "", "suffix=server: relay queries for names under suffix to server, unlogged")
	mark := flag.Int("mark", 0, "the SO_MARK of the sockets -dns-forward relays on")
	dnsListen := flag.String("dns-listen", ":53", "the resolver's address, UDP and TCP")
	dnsTCP := flag.Bool("dns-tcp", false, "answer queries over TCP too, rather than log the connection")
	dnsUpstream := flag.String("dns-upstream", "", "a resolver to relay single-label names and -dns-upstream-suffixes' to, unlogged")
	dnsUpstreamSuffixes := flag.String("dns-upstream-suffixes", "", "comma-separated suffixes -dns-upstream also relays")
	dnsNXUnder := flag.String("dns-nxdomain-under", "", "comma-separated search domains: a name under one is answered NXDOMAIN, unlogged")
	dnsNXTLDs := flag.String("dns-nxdomain-tlds", "", "comma-separated top-level domains the root never delegates (example): a name under one is answered NXDOMAIN, unlogged, as public DNS does")
	flag.StringVar(&clusterFrom, "dns-cluster-from", "", "the kubelet's configuration file: a name its clusterDNS knows under svc.cluster.local or cluster.local is answered NXDOMAIN, unlogged")
	flag.StringVar(&nxNamesFile, "dns-nxdomain-names-file", "", "a file of names, one a line, answered NXDOMAIN, unlogged (the cluster's <service>.<namespace>); re-read when it changes")
	tcpListen := flag.String("tcp-listen", ":9999", "where redirected TCP connections arrive")
	udpListen := flag.String("udp-listen", ":9998", "where redirected UDP datagrams arrive")
	flag.BoolVar(&logFrom, "log-from", false, "end each line with the address the attempt came from")
	dnsSelf := flag.String("dns-self", "", "name,name,...=IPv4: the host's own names, answered with its address, unlogged")
	nflogGroup := flag.Int("nflog-group", 0, "an NFLOG group whose packets (the filter table's refusals) are logged as refused-<protocol> lines (refused.go)")
	flag.Parse()
	if *dnsSelf != "" {
		var err error
		if selfNames, selfAddr, err = parseSelf(*dnsSelf); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
	}
	upServer = *dnsUpstream
	for _, s := range strings.Split(*dnsUpstreamSuffixes, ",") {
		if s = strings.ToLower(strings.Trim(strings.TrimSpace(s), ".")); s != "" {
			upSuffixes = append(upSuffixes, s)
		}
	}
	for _, s := range strings.Split(*dnsNXUnder, ",") {
		if s = strings.ToLower(strings.Trim(strings.TrimSpace(s), ".")); s != "" {
			nxUnder = append(nxUnder, s)
		}
	}
	nxTLDs = parseTLDs(*dnsNXTLDs)
	fwdMark = *mark
	if *dnsForward != "" {
		suffix, server, ok := strings.Cut(*dnsForward, "=")
		if !ok || suffix == "" || server == "" {
			fmt.Fprintln(os.Stderr, "bad -dns-forward", *dnsForward)
			os.Exit(2)
		}
		fwdSuffix, fwdServer = strings.ToLower(strings.Trim(suffix, ".")), server
	}

	if *logPath != "" {
		f, err := os.OpenFile(*logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		logFile = f
	}
	if *loopback != "" {
		listen, target, ok := strings.Cut(*loopback, "=")
		if !ok {
			fmt.Fprintln(os.Stderr, "bad -loopback", *loopback)
			os.Exit(2)
		}
		ln, err := net.Listen("tcp", listen)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		go carryLoopback(ln, target, os.Getenv(*tokenEnv))
	}

	for _, f := range fw {
		listen, target, ok := strings.Cut(f, "=")
		if !ok {
			fmt.Fprintln(os.Stderr, "bad -forward", f)
			os.Exit(2)
		}
		ln, err := net.Listen("tcp", listen)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		go relay(ln, target)
	}

	dns, err := net.ListenPacket("udp", *dnsListen)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	go serveDNS(dns)
	dnsTCPLn, err := net.Listen("tcp", *dnsListen)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if *dnsTCP {
		go serveDNSTCP(dnsTCPLn)
	} else {
		go catchTCP(dnsTCPLn, "dns-tcp")
	}
	tcp, err := net.Listen("tcp", *tcpListen)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	go catchTCP(tcp, "tcp")
	udp, err := net.ListenPacket("udp", *udpListen)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if logFrom {
		go catchUDPOrig(udp.(*net.UDPConn))
	} else {
		go catchUDP(udp)
	}

	if *nflogGroup != 0 {
		if err := listenNFLOG(*nflogGroup); err != nil {
			// The refusals stand; only their lines are lost. The watch
			// reports what its counters saw that no line named.
			fmt.Fprintln(os.Stderr, err)
			egress("refused-lost all packets: %v", err)
		} else {
			go flushRefusedEvery(time.Second)
		}
	}

	if *ready != "" {
		if err := os.WriteFile(*ready, []byte("ready\n"), 0o644); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
	fmt.Fprintln(os.Stderr, "sink ready")
	select {}
}

// carryLoopback takes each connection the nat table redirected from a
// loopback address, and carries it to the relay, prefixed with the header
// the test's host end reads: "CBTOOLS <token> <original port>".
func carryLoopback(ln net.Listener, target, token string) {
	for {
		c, err := ln.Accept()
		if err != nil {
			continue
		}
		go func() {
			defer c.Close()
			_, port, err := net.SplitHostPort(originalDst(c))
			if err != nil {
				return
			}
			u, err := net.Dial("tcp", target)
			if err != nil {
				return
			}
			defer u.Close()
			if _, err := fmt.Fprintf(u, "CBTOOLS %s %s\n", token, port); err != nil {
				return
			}
			done := make(chan struct{}, 2)
			pipe := func(dst, src net.Conn) {
				_, _ = io.Copy(dst, src)
				if tc, ok := dst.(*net.TCPConn); ok {
					_ = tc.CloseWrite()
				}
				done <- struct{}{}
			}
			go pipe(u, c)
			go pipe(c, u)
			<-done
			<-done
		}()
	}
}

func relay(ln net.Listener, target string) {
	for {
		c, err := ln.Accept()
		if err != nil {
			continue
		}
		go func() {
			defer c.Close()
			u, err := net.Dial("tcp", target)
			if err != nil {
				return
			}
			defer u.Close()
			// The client's end is passed on (CloseWrite) when it ends, so a
			// client that gives up (gcloud's HTTP timeout) is seen by the
			// instance as gone, as it would be without the relay, and a
			// call's server context is cancelled (#2254). The relay ends,
			// as before, when the target's end does.
			go func() {
				_, _ = io.Copy(u, c)
				if tc, ok := u.(*net.TCPConn); ok {
					_ = tc.CloseWrite()
				}
			}()
			_, _ = io.Copy(c, u)
		}()
	}
}

// catchTCP logs each connection's original destination and closes it.
func catchTCP(ln net.Listener, kind string) {
	for {
		c, err := ln.Accept()
		if err != nil {
			continue
		}
		egress("%s %s%s", kind, originalDst(c), fromSuffix(c.RemoteAddr()))
		c.Close()
	}
}

func catchUDP(pc net.PacketConn) {
	buf := make([]byte, 65536)
	for {
		n, from, err := pc.ReadFrom(buf)
		if err != nil {
			continue
		}
		egress("udp %d bytes from %s", n, from)
	}
}

// catchUDPOrig is catchUDP under -log-from: each datagram's line names its
// original destination, as catchTCP's does a connection's ("udp
// 142.250.0.1:443 from 10.244.0.5"), from the node's conntrack table
// (conntrack_linux.go, #2726), or "?" when the table has none.
func catchUDPOrig(c *net.UDPConn) {
	buf := make([]byte, 65536)
	for {
		_, from, err := c.ReadFromUDPAddrPort(buf)
		if err != nil {
			continue
		}
		egress("udp %s%s", udpOrigDst(c.LocalAddr(), from), fromSuffix(net.UDPAddrFromAddrPort(from)))
	}
}

// udpOrigDst is the original destination, ADDR:PORT, of a datagram from
// from that the nat table redirected to the socket at local, or "?".
func udpOrigDst(local net.Addr, from netip.AddrPort) string {
	d, ok := udpOrigDstAddr(local, from)
	if !ok {
		return "?"
	}
	return d.String()
}

// udpOrigDstAddr is udpOrigDst's address, and false when conntrack has none.
func udpOrigDstAddr(local net.Addr, from netip.AddrPort) (netip.AddrPort, bool) {
	l, ok := local.(*net.UDPAddr)
	if !ok {
		return netip.AddrPort{}, false
	}
	la := l.AddrPort()
	la = netip.AddrPortFrom(la.Addr().Unmap(), la.Port())
	if !la.Addr().IsValid() || la.Addr().IsUnspecified() {
		return netip.AddrPort{}, false // the reply tuple's source is the sink's own address
	}
	d, err := origDstUDP(la, netip.AddrPortFrom(from.Addr().Unmap(), from.Port()))
	if err != nil {
		return netip.AddrPort{}, false
	}
	return d, true
}

// sentElsewhere reports whether a query the sink would relay to the node's
// resolver (-dns-upstream) was sent to another DNS server (to, its
// original destination; invalid when unknown) than that resolver or the
// sink itself (local). Docker's embedded resolver forwards a name it does
// not know to the host's upstream server (168.63.129.16, Azure's, on a
// GitHub runner) from inside the node's network namespace, where the nat
// table sends it here; relayed back to Docker's resolver, the same name
// was forwarded again, and again: a loop of up to 1,024 queries (Docker's
// limit of concurrent forwards), each answered after its 4 s timeout to a
// relay socket already closed, which the node refused as an ICMP port
// unreachable to 127.0.0.11 (#2756: main run 49123174743, about 1,024
// every 4 s from `up` to the end of the suite). Such a query is the name
// leaving the machine: logged, and answered NXDOMAIN, as the internet's
// DNS answers a name of one label.
func sentElsewhere(to netip.AddrPort, local net.Addr) bool {
	if !to.IsValid() || upServer == "" {
		return false
	}
	a := to.Addr().Unmap()
	if up, err := netip.ParseAddrPort(upServer); err == nil && a == up.Addr().Unmap() {
		return false
	}
	switch l := local.(type) {
	case *net.UDPAddr:
		if la := l.AddrPort().Addr().Unmap(); la == a {
			return false
		}
	case *net.TCPAddr:
		if la := l.AddrPort().Addr().Unmap(); la == a {
			return false
		}
	}
	return true
}

// elsewhere is the answer to a query sentElsewhere: its line ("dns NAME
// type T to ADDR:PORT from IP"), and NXDOMAIN.
func elsewhere(q []byte, from net.Addr, to netip.AddrPort) []byte {
	name, end, ok := questionName(q, 12)
	if !ok || end+4 > len(q) {
		return nil
	}
	egress("dns %s type %d to %s%s", name, binary.BigEndian.Uint16(q[end:]), to, fromSuffix(from))
	return nxdomain(q, end)
}

// originalDst reads SO_ORIGINAL_DST, the address a redirected connection
// was made to.
func originalDst(c net.Conn) string {
	tc, ok := c.(*net.TCPConn)
	if !ok {
		return "?"
	}
	raw, err := tc.SyscallConn()
	if err != nil {
		return "?"
	}
	var addr syscall.RawSockaddrInet4
	var gerr error
	_ = raw.Control(func(fd uintptr) {
		size := uint32(unsafe.Sizeof(addr))
		const soOriginalDst = 80
		_, _, e := syscall.Syscall6(syscall.SYS_GETSOCKOPT, fd, syscall.IPPROTO_IP, soOriginalDst,
			uintptr(unsafe.Pointer(&addr)), uintptr(unsafe.Pointer(&size)), 0)
		if e != 0 {
			gerr = e
		}
	})
	if gerr != nil {
		return "?"
	}
	port := binary.BigEndian.Uint16((*[2]byte)(unsafe.Pointer(&addr.Port))[:])
	return fmt.Sprintf("%d.%d.%d.%d:%d", addr.Addr[0], addr.Addr[1], addr.Addr[2], addr.Addr[3], port)
}

// serveDNS logs every question and answers A with 198.18.0.1, anything
// else with no records; a localhost name is answered 127.0.0.1, unlogged.
// A name -dns-forward or -dns-upstream relays is relayed instead. Each
// datagram is answered on its own goroutine: -dns-cluster-from asks the
// cluster's DNS first. Under -log-from a datagram that is not a query
// (QUIC, or any other protocol, to 8.8.8.8:53) is logged as a dns-udp
// line by its original destination, as serveDNSTCP logs a connection
// that carried none (#2726).
func serveDNS(pc net.PacketConn) {
	for {
		buf := make([]byte, 1500)
		n, from, err := pc.ReadFrom(buf)
		if err != nil {
			continue
		}
		q := buf[:n]
		go func() {
			resp, server := answerDNS(q, from)
			if server != "" && server == upServer {
				if u, ok := from.(*net.UDPAddr); ok {
					if to, ok := udpOrigDstAddr(pc.LocalAddr(), u.AddrPort()); ok && sentElsewhere(to, pc.LocalAddr()) {
						resp, server = elsewhere(q, from, to), ""
					}
				}
			}
			switch {
			case server != "":
				if a := relayDNS("udp", server, q); a != nil {
					noteRelayed(a)
					_, _ = pc.WriteTo(a, from)
				}
			case resp != nil:
				_, _ = pc.WriteTo(resp, from)
			case logFrom:
				if u, ok := from.(*net.UDPAddr); ok {
					egress("dns-udp %s%s", udpOrigDst(pc.LocalAddr(), u.AddrPort()), fromSuffix(from))
				}
			}
		}()
	}
}

// serveDNSTCP is serveDNS over TCP (-dns-tcp): each message is preceded by
// its two-byte length (RFC 1035 4.2.2), and a connection may carry several.
// A connection that ends before it carried a query (any other protocol to
// port 53, such as HTTP to 8.8.8.8:53, or none at all) is logged as
// catchTCP logs one, by its original destination: answerDNS logs only the
// queries it reads, so such a connection was refused unlogged (#2390).
func serveDNSTCP(ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			continue
		}
		go func() {
			defer c.Close()
			queried := false
			defer func() {
				if !queried {
					egress("dns-tcp %s%s", originalDst(c), fromSuffix(c.RemoteAddr()))
				}
			}()
			for {
				_ = c.SetDeadline(time.Now().Add(10 * time.Second))
				var l [2]byte
				if _, err := io.ReadFull(c, l[:]); err != nil {
					return
				}
				q := make([]byte, binary.BigEndian.Uint16(l[:]))
				if _, err := io.ReadFull(c, q); err != nil {
					return
				}
				resp, server := answerDNS(q, c.RemoteAddr())
				if server != "" && server == upServer {
					if to, err := netip.ParseAddrPort(originalDst(c)); err == nil && sentElsewhere(to, c.LocalAddr()) {
						resp, server = elsewhere(q, c.RemoteAddr(), to), ""
					}
				}
				queried = queried || resp != nil || server != ""
				if server != "" {
					resp = relayDNS("tcp", server, q)
					noteRelayed(resp)
				}
				if resp == nil {
					return
				}
				out := binary.BigEndian.AppendUint16(nil, uint16(len(resp)))
				if _, err := c.Write(append(out, resp...)); err != nil {
					return
				}
			}
		}()
	}
}

// answerDNS is the answer to the query q from from, or the server to relay it to
// (unlogged), or neither for a message that is not a query.
func answerDNS(q []byte, from net.Addr) (resp []byte, relay string) {
	n := len(q)
	if n < 12 {
		return nil, ""
	}
	name, end, ok := questionName(q, 12)
	if !ok || end+4 > n {
		return nil, ""
	}
	qtype := binary.BigEndian.Uint16(q[end:])
	// localhost and every name under it are the loopback (RFC 6761
	// 6.3), as on the host, where a tool reaches the instance by
	// <service>.localhost: no query that leaves the machine.
	lower := strings.ToLower(strings.TrimSuffix(name, "."))
	local := lower == "localhost" || strings.HasSuffix(lower, ".localhost")
	// The host's own name (-dns-self) is the host: answered with its
	// address, unlogged.
	self := selfNames[lower]
	local = local || self
	if fwdSuffix != "" && !local {
		switch {
		case lower == fwdSuffix || strings.HasSuffix(lower, "."+fwdSuffix):
			return nil, fwdServer
		case strings.Contains(lower, "."+fwdSuffix+"."):
			return nxdomain(q, end), ""
		}
	}
	if upServer != "" && !local && lower != "" {
		if !strings.Contains(lower, ".") {
			return nil, upServer
		}
		for _, s := range upSuffixes {
			if lower == s || strings.HasSuffix(lower, "."+s) {
				return nil, upServer
			}
		}
	}
	if !local {
		for _, s := range nxUnder {
			if strings.HasSuffix(lower, "."+s) {
				return nxdomain(q, end), ""
			}
		}
		if clusterName(lower) || reservedTLD(lower) || clusterKnows(lower) {
			return nxdomain(q, end), ""
		}
		egress("dns %s type %d%s", name, qtype, fromSuffix(from))
	}
	answer := []byte{198, 18, 0, 1}
	switch {
	case self:
		answer = selfAddr
	case local:
		answer = []byte{127, 0, 0, 1}
	}

	resp = make([]byte, 0, end+4+16)
	resp = append(resp, q[0], q[1])
	resp = append(resp, 0x81, 0x80) // response, recursion desired and available, NOERROR
	resp = append(resp, 0, 1)       // one question
	if qtype == 1 {
		resp = append(resp, 0, 1)
	} else {
		resp = append(resp, 0, 0)
	}
	resp = append(resp, 0, 0, 0, 0)
	resp = append(resp, q[12:end+4]...)
	if qtype == 1 {
		resp = append(resp, 0xc0, 12, 0, 1, 0, 1, 0, 0, 0, 5, 0, 4)
		resp = append(resp, answer...)
	}
	return resp, ""
}

// parseTLDs is -dns-nxdomain-tlds' set, lower case, without dots.
func parseTLDs(v string) map[string]bool {
	out := map[string]bool{}
	for _, s := range strings.Split(v, ",") {
		if s = strings.ToLower(strings.Trim(strings.TrimSpace(s), ".")); s != "" {
			out[s] = true
		}
	}
	return out
}

// reservedTLD reports whether name (lower case, no trailing dot) is under
// one of -dns-nxdomain-tlds' top-level domains.
func reservedTLD(name string) bool {
	if len(nxTLDs) == 0 || name == "" {
		return false
	}
	return nxTLDs[name[strings.LastIndex(name, ".")+1:]]
}

// clusterName reports whether name is one of -dns-nxdomain-names-file's,
// re-reading the file when its modification time has changed.
func clusterName(name string) bool {
	if nxNamesFile == "" || name == "" {
		return false
	}
	nxNamesMu.Lock()
	defer nxNamesMu.Unlock()
	if fi, err := os.Stat(nxNamesFile); err == nil && !fi.ModTime().Equal(nxNamesMod) {
		if b, err := os.ReadFile(nxNamesFile); err == nil {
			names := map[string]bool{}
			for _, l := range strings.Split(string(b), "\n") {
				if l = strings.ToLower(strings.Trim(strings.TrimSpace(l), ".")); strings.Count(l, ".") == 1 {
					names[l] = true
				}
			}
			nxNames, nxNamesMod = names, fi.ModTime()
		}
	}
	return nxNames[name]
}

// clusterKnows reports whether the cluster's DNS (-dns-cluster-from)
// knows name, a name of two labels or more asked as itself, under
// svc.cluster.local or cluster.local: the end of a search walk through
// the cluster's own domains, which public DNS would not answer either
// (<service>.<namespace> is no public name: the walk asked the cluster
// for it first). It asks for the name's A record there, and takes any
// answer but NXDOMAIN (an IPv4-only Service has no AAAA, but is known).
// A name it knew is remembered for a minute. The cluster's DNS answers
// in a moment; one that does not answer within clusterWait (no CoreDNS
// yet, early in a node's start) knows nothing.
func clusterKnows(name string) bool {
	if clusterFrom == "" || !strings.Contains(name, ".") || len(name) > 200 {
		return false
	}
	// A name already under the cluster's domain is not asked again with
	// the domain appended (#2839): on a node whose cluster DNS sent what
	// it did not answer to the node's resolver, each such question came
	// back here and was asked again, a suffix longer each time, a
	// thousand lines a second (main run 49123174743, gke 19: CoreDNS's
	// loop check name walked through svc.cluster.local and cluster.local
	// ten times over). It is logged as asked.
	if name == "cluster.local" || strings.HasSuffix(name, ".cluster.local") {
		return false
	}
	for _, l := range strings.Split(name, ".") {
		if l == "" || len(l) > 63 {
			return false
		}
	}
	server := clusterDNS()
	if server == "" {
		return false
	}
	clusterMu.Lock()
	at, ok := clusterKnown[name]
	clusterMu.Unlock()
	if ok && time.Since(at) < time.Minute {
		return true
	}
	suffixes := []string{"svc.cluster.local", "cluster.local"}
	known := make(chan bool, len(suffixes))
	for _, suffix := range suffixes {
		go func() {
			a := relayDNSWithin("udp", server, aQuery(name+"."+suffix), clusterWait)
			known <- len(a) >= 4 && a[2]&0x80 != 0 && a[3]&0x0f == 0
		}()
	}
	for range suffixes {
		if <-known {
			clusterMu.Lock()
			if clusterKnown == nil {
				clusterKnown = map[string]time.Time{}
			}
			clusterKnown[name] = time.Now()
			clusterMu.Unlock()
			return true
		}
	}
	return false
}

// clusterWait is how long clusterKnows waits for the cluster's DNS.
const clusterWait = 750 * time.Millisecond

// clusterDNS is the address of the cluster's DNS, IP:53, the first
// clusterDNS address -dns-cluster-from names, or "" until it names one.
func clusterDNS() string {
	clusterMu.Lock()
	defer clusterMu.Unlock()
	if clusterServer == "" {
		if b, err := os.ReadFile(clusterFrom); err == nil {
			if ip := kubeletClusterDNS(string(b)); ip.IsValid() {
				clusterServer = net.JoinHostPort(ip.String(), "53")
			}
		}
	}
	return clusterServer
}

// kubeletClusterDNS is the first address of a kubelet configuration's
// clusterDNS list ("clusterDNS:" and "- IP" lines, as kubeadm writes it,
// or "clusterDNS: [IP]").
func kubeletClusterDNS(config string) netip.Addr {
	in := false
	for _, l := range strings.Split(config, "\n") {
		t := strings.TrimSpace(l)
		if v, ok := strings.CutPrefix(t, "clusterDNS:"); ok {
			v = strings.Trim(strings.TrimSpace(v), "[]")
			if a, err := netip.ParseAddr(strings.Trim(strings.TrimSpace(strings.Split(v, ",")[0]), `"'`)); err == nil {
				return a
			}
			in = true
			continue
		}
		if !in {
			continue
		}
		v, ok := strings.CutPrefix(t, "- ")
		if !ok {
			return netip.Addr{}
		}
		if a, err := netip.ParseAddr(strings.Trim(strings.TrimSpace(v), `"'`)); err == nil {
			return a
		}
	}
	return netip.Addr{}
}

// aQuery is a recursive query for name's A record.
func aQuery(name string) []byte {
	q := []byte{0xcb, 0x27, 0x01, 0x00, 0, 1, 0, 0, 0, 0, 0, 0}
	for _, l := range strings.Split(strings.Trim(name, "."), ".") {
		q = append(q, byte(len(l)))
		q = append(q, l...)
	}
	return append(q, 0, 0, 1, 0, 1)
}

// relayDNS relays one query to server over network (udp or tcp), on a
// socket with -mark, and returns its answer, or nil.
func relayDNS(network, server string, q []byte) []byte {
	return relayDNSWithin(network, server, q, 3*time.Second)
}

// relayDNSWithin is relayDNS, waiting at most wait.
func relayDNSWithin(network, server string, q []byte, wait time.Duration) []byte {
	d := net.Dialer{Timeout: wait, Control: func(_, _ string, c syscall.RawConn) error {
		var serr error
		if err := c.Control(func(fd uintptr) {
			if fwdMark != 0 {
				serr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_MARK, fwdMark)
			}
		}); err != nil {
			return err
		}
		return serr
	}}
	u, err := d.Dial(network, server)
	if err != nil {
		fmt.Fprintln(os.Stderr, "dns relay:", err)
		return nil
	}
	defer u.Close()
	_ = u.SetDeadline(time.Now().Add(wait))
	if network == "tcp" {
		msg := binary.BigEndian.AppendUint16(nil, uint16(len(q)))
		if _, err := u.Write(append(msg, q...)); err != nil {
			return nil
		}
		var l [2]byte
		if _, err := io.ReadFull(u, l[:]); err != nil {
			return nil
		}
		a := make([]byte, binary.BigEndian.Uint16(l[:]))
		if _, err := io.ReadFull(u, a); err != nil {
			return nil
		}
		return a
	}
	if _, err := u.Write(q); err != nil {
		return nil
	}
	buf := make([]byte, 65535)
	n, err := u.Read(buf)
	if err != nil {
		return nil
	}
	return buf[:n]
}

// nxdomain is the NXDOMAIN answer to the query q, whose question ends at
// end.
func nxdomain(q []byte, end int) []byte {
	resp := make([]byte, 0, end+4)
	resp = append(resp, q[0], q[1])
	resp = append(resp, 0x81, 0x83) // response, recursion desired and available, NXDOMAIN
	resp = append(resp, 0, 1, 0, 0, 0, 0, 0, 0)
	return append(resp, q[12:end+4]...)
}

func questionName(q []byte, off int) (string, int, bool) {
	var labels []string
	for off < len(q) {
		l := int(q[off])
		if l == 0 {
			return strings.Join(labels, "."), off + 1, true
		}
		if l&0xc0 != 0 || off+1+l > len(q) {
			return "", 0, false
		}
		labels = append(labels, string(q[off+1:off+1+l]))
		off += 1 + l
	}
	return "", 0, false
}
