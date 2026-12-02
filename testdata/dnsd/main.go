// Command dnsd is a DNS server for the Cloud DNS tests (#2350): run on a
// VM, it is a forwarding zone's target and a server policy's alternative
// name server. It answers every A query with -ip, TTL 5, over UDP and TCP
// on port 53 of each non-loopback IPv4 address of the VM (not the
// wildcard, which a local stub resolver on 127.0.0.53 may hold), and
// prints the source address of each query it is sent to standard error.
//
// With -dig NAME it is instead a small dig (round 3): it sends one query
// of -type for NAME (an address for PTR) to -server, by default the first
// nameserver of /etc/resolv.conf, prints the answer's records one a line
// in presentation format and exits; NXDOMAIN prints "NXDOMAIN".
package main

import (
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"strings"

	mdns "github.com/miekg/dns"
)

func main() {
	ip := flag.String("ip", "10.99.0.1", "the address every A query is answered with")
	dig := flag.String("dig", "", "a name to query, then exit")
	qtype := flag.String("type", "A", "the query's type with -dig")
	server := flag.String("server", "", "the server -dig asks; the first nameserver of /etc/resolv.conf when empty")
	tcp := flag.Bool("tcp", false, "-dig asks over TCP")
	flag.Parse()
	if *dig != "" {
		os.Exit(query(*dig, *qtype, *server, *tcp))
	}
	answer := net.ParseIP(*ip).To4()
	h := mdns.HandlerFunc(func(w mdns.ResponseWriter, r *mdns.Msg) {
		log.Printf("query from %s", w.RemoteAddr())
		m := new(mdns.Msg)
		m.SetReply(r)
		m.Authoritative = true
		for _, q := range r.Question {
			if q.Qtype == mdns.TypeA {
				m.Answer = append(m.Answer, &mdns.A{Hdr: mdns.RR_Header{Name: q.Name, Rrtype: mdns.TypeA, Class: mdns.ClassINET, Ttl: 5}, A: answer})
			}
		}
		_ = w.WriteMsg(m)
	})
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		log.Fatal(err)
	}
	done := make(chan error)
	n := 0
	for _, a := range addrs {
		ipn, ok := a.(*net.IPNet)
		if !ok || ipn.IP.IsLoopback() || ipn.IP.To4() == nil {
			continue
		}
		for _, proto := range []string{"udp", "tcp"} {
			s := &mdns.Server{Addr: net.JoinHostPort(ipn.IP.String(), "53"), Net: proto, Handler: h}
			n++
			go func() { done <- s.ListenAndServe() }()
		}
	}
	if n == 0 {
		log.Fatal("no address to listen on")
	}
	log.Fatal(<-done)
}

func query(name, typ, server string, tcp bool) int {
	t, ok := mdns.StringToType[strings.ToUpper(typ)]
	if !ok {
		fmt.Fprintln(os.Stderr, "unknown type", typ)
		return 2
	}
	if t == mdns.TypePTR && net.ParseIP(name) != nil {
		name, _ = mdns.ReverseAddr(name)
	}
	if server == "" {
		conf, err := mdns.ClientConfigFromFile("/etc/resolv.conf")
		if err != nil || len(conf.Servers) == 0 {
			fmt.Fprintln(os.Stderr, "no nameserver:", err)
			return 2
		}
		server = conf.Servers[0]
	}
	if _, _, err := net.SplitHostPort(server); err != nil {
		server = net.JoinHostPort(server, "53")
	}
	m := new(mdns.Msg)
	m.SetQuestion(mdns.Fqdn(name), t)
	c := new(mdns.Client)
	if tcp {
		c.Net = "tcp"
	}
	r, _, err := c.Exchange(m, server)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if r.Rcode != mdns.RcodeSuccess {
		fmt.Println(mdns.RcodeToString[r.Rcode])
		return 0
	}
	for _, a := range r.Answer {
		fmt.Println(strings.ReplaceAll(a.String(), "\t", " "))
	}
	return 0
}
