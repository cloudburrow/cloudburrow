// Command dnsd is a DNS server for the Cloud DNS tests (#2350): run on a
// VM, it is a forwarding zone's target and a server policy's alternative
// name server. It answers every A query with -ip, TTL 5, over UDP and TCP
// on port 53 of each non-loopback IPv4 address of the VM (not the
// wildcard, which a local stub resolver on 127.0.0.53 may hold).
package main

import (
	"flag"
	"log"
	"net"

	mdns "github.com/miekg/dns"
)

func main() {
	ip := flag.String("ip", "10.99.0.1", "the address every A query is answered with")
	flag.Parse()
	answer := net.ParseIP(*ip).To4()
	h := mdns.HandlerFunc(func(w mdns.ResponseWriter, r *mdns.Msg) {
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
