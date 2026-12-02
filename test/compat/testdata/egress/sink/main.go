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
// Around compat.test itself (test/tools/gocage, #2389), on the host rather
// than in a container, it listens on the host's loopback only, on ports
// the cage picks: -dns-listen, -tcp-listen and -udp-listen.
//
// Standard library only: it is built for linux by the test.
package main

import (
	"encoding/binary"
	"flag"
	"fmt"
	"io"
	"net"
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
)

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
	tcpListen := flag.String("tcp-listen", ":9999", "where redirected TCP connections are caught")
	udpListen := flag.String("udp-listen", ":9998", "where redirected UDP datagrams are caught")
	flag.Parse()
	if *dnsForward != "" {
		suffix, server, ok := strings.Cut(*dnsForward, "=")
		if !ok || suffix == "" || server == "" {
			fmt.Fprintln(os.Stderr, "bad -dns-forward", *dnsForward)
			os.Exit(2)
		}
		fwdSuffix, fwdServer, fwdMark = strings.ToLower(strings.Trim(suffix, ".")), server, *mark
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
	dnsTCP, err := net.Listen("tcp", *dnsListen)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	go catchTCP(dnsTCP, "dns-tcp")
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
	go catchUDP(udp)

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
		egress("%s %s", kind, originalDst(c))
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
func serveDNS(pc net.PacketConn) {
	buf := make([]byte, 1500)
	for {
		n, from, err := pc.ReadFrom(buf)
		if err != nil || n < 12 {
			continue
		}
		q := buf[:n]
		name, end, ok := questionName(q, 12)
		if !ok || end+4 > n {
			continue
		}
		qtype := binary.BigEndian.Uint16(q[end:])
		// localhost and every name under it are the loopback (RFC 6761
		// 6.3), as on the host, where a tool reaches the instance by
		// <service>.localhost: no query that leaves the machine.
		lower := strings.ToLower(strings.TrimSuffix(name, "."))
		local := lower == "localhost" || strings.HasSuffix(lower, ".localhost")
		if fwdSuffix != "" && !local {
			switch {
			case lower == fwdSuffix || strings.HasSuffix(lower, "."+fwdSuffix):
				go forwardDNS(pc, from, append([]byte(nil), q...))
				continue
			case strings.Contains(lower, "."+fwdSuffix+"."):
				_, _ = pc.WriteTo(nxdomain(q, end), from)
				continue
			}
		}
		if !local {
			egress("dns %s type %d", name, qtype)
		}
		answer := []byte{198, 18, 0, 1}
		if local {
			answer = []byte{127, 0, 0, 1}
		}

		resp := make([]byte, 0, end+4+16)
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
		_, _ = pc.WriteTo(resp, from)
	}
}

// forwardDNS relays one query to -dns-forward's server, on a socket with
// -mark, and its answer back.
func forwardDNS(pc net.PacketConn, from net.Addr, q []byte) {
	d := net.Dialer{Timeout: 3 * time.Second, Control: func(_, _ string, c syscall.RawConn) error {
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
	u, err := d.Dial("udp", fwdServer)
	if err != nil {
		fmt.Fprintln(os.Stderr, "dns-forward:", err)
		return
	}
	defer u.Close()
	_ = u.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := u.Write(q); err != nil {
		return
	}
	buf := make([]byte, 65535)
	n, err := u.Read(buf)
	if err != nil {
		return
	}
	_, _ = pc.WriteTo(buf[:n], from)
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
