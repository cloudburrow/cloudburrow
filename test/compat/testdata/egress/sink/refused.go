package main

import (
	"encoding/binary"
	"fmt"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"time"
)

// Across a kind node (-nflog-group, #2756), the filter table refuses what
// the nat table did not send here (ICMP, other protocols, and what
// kube-proxy sent off the machine after the nat table let it by), and an
// NFLOG rule before each of its REJECTs copies the refused packet's
// headers to this group. The sink reads them (nflog_linux.go) and logs one
// line per destination, protocol and source each flush, with the number
// of packets:
//
//	EGRESS refused-tcp 142.250.80.10:443 packets 3 from 10.244.0.5
//	EGRESS refused-udp 1.1.1.1:123 packets 1 from 172.18.0.2
//	EGRESS refused-icmp 8.8.8.8 type 8 packets 4 from 10.244.0.7
//	EGRESS refused-proto-47 203.0.113.9 packets 1 from 10.244.0.3
//	EGRESS refused-udp 168.63.129.16:53 packets 2 process outside the node from 172.18.0.2
//	EGRESS refused-icmp 127.0.0.11 type 3 code 3 answering udp 127.0.0.11:46322 packets 1007 the kernel from 172.18.0.2
//
// A packet from the node's own address names the process that sent it
// (ownerOf, owner_linux.go); an ICMP error names the packet it answers,
// as its payload quotes it, and is the kernel's (#2756).
//
// " dns NAME" is added before " from" when the destination is an address
// the sink's relay answered for NAME (relayedNames): the only way a client
// learns an address off the machine from the block's DNS. The watch
// (test/tools/kindblock) adds the pod the source address is.

// refusal is one refused flow, as a line's key.
type refusal struct {
	proto string // tcp, udp, icmp, icmpv6, or proto-N
	dst   string // ip:port for tcp and udp, ip otherwise
	extra string // " type N" for ICMP, " code C answering PROTO ADDR:PORT" for an ICMP error
	src   string
	by    string // the node's process that sent it (ownerOf), "the kernel" for an ICMP error, or "" for a pod's
}

var (
	refusedMu sync.Mutex
	refused   = map[refusal]int{}

	relayedMu    sync.Mutex
	relayedNames = map[netip.Addr]string{} // the addresses the relay answered, and the name asked
)

// parseRefused reads an IPv4 or IPv6 packet's headers (NFLOG's payload) as
// a refusal, and its TCP or UDP source port (0 for any other protocol). ok
// is false for a packet too short to name its destination.
func parseRefused(p []byte) (r refusal, sport uint16, ok bool) {
	if len(p) < 1 {
		return r, 0, false
	}
	var src, dst netip.Addr
	var proto byte
	var l4 []byte
	switch p[0] >> 4 {
	case 4:
		ihl := int(p[0]&0x0f) * 4
		if len(p) < 20 || ihl < 20 {
			return r, 0, false
		}
		src, _ = netip.AddrFromSlice(p[12:16])
		dst, _ = netip.AddrFromSlice(p[16:20])
		proto = p[9]
		if binary.BigEndian.Uint16(p[6:8])&0x1fff == 0 && len(p) >= ihl {
			l4 = p[ihl:]
		}
	case 6:
		if len(p) < 40 {
			return r, 0, false
		}
		src, _ = netip.AddrFromSlice(p[8:24])
		dst, _ = netip.AddrFromSlice(p[24:40])
		proto, l4 = p[6], p[40:]
		// Skip the extension headers a refusal may carry (hop-by-hop,
		// routing, destination options).
		for (proto == 0 || proto == 43 || proto == 60) && len(l4) >= 8 {
			n := (int(l4[1]) + 1) * 8
			if n > len(l4) {
				l4 = nil
				break
			}
			proto, l4 = l4[0], l4[n:]
		}
	default:
		return r, 0, false
	}
	r.src = src.String()
	switch proto {
	case 6, 17:
		r.proto = map[byte]string{6: "tcp", 17: "udp"}[proto]
		r.dst = dst.String()
		if len(l4) >= 4 {
			r.dst = netip.AddrPortFrom(dst, binary.BigEndian.Uint16(l4[2:4])).String()
			sport = binary.BigEndian.Uint16(l4[0:2])
		}
	case 1, 58:
		r.proto = map[byte]string{1: "icmp", 58: "icmpv6"}[proto]
		r.dst = dst.String()
		if len(l4) >= 1 {
			r.extra = fmt.Sprintf(" type %d", l4[0])
		}
		if icmpError(proto, l4) {
			// The kernel's answer to a packet it could not deliver (a
			// late DNS answer to a socket already closed): the quoted
			// packet, after the ICMP header, says which.
			r.extra += fmt.Sprintf(" code %d", l4[1])
			if q, qs, ok := parseRefused(l4[8:]); ok {
				// The quoted packet came here: its source is the
				// other end, its destination this node's port.
				from := q.src
				if qs != 0 {
					from = netip.AddrPortFrom(netip.MustParseAddr(q.src), qs).String()
				}
				r.extra += " answering " + q.proto + " " + from
			}
			r.by = "the kernel"
		}
	default:
		r.proto = fmt.Sprintf("proto-%d", proto)
		r.dst = dst.String()
	}
	return r, sport, true
}

// icmpError reports whether an ICMP (proto 1) or ICMPv6 (58) message is an
// error, which quotes the packet it answers after its 8-byte header:
// destination unreachable, time exceeded, parameter problem (and ICMPv6's
// packet too big).
func icmpError(proto byte, l4 []byte) bool {
	if len(l4) < 8 {
		return false
	}
	if proto == 1 {
		return l4[0] == 3 || l4[0] == 11 || l4[0] == 12
	}
	return l4[0] >= 1 && l4[0] <= 4
}

// noteRefused counts one refused packet, for the next flush.
func noteRefused(r refusal) {
	refusedMu.Lock()
	refused[r]++
	refusedMu.Unlock()
}

// flushRefused logs a line for each refusal counted since the last flush.
func flushRefused() {
	refusedMu.Lock()
	batch := refused
	refused = map[refusal]int{}
	refusedMu.Unlock()
	keys := make([]refusal, 0, len(batch))
	for k := range batch {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		return fmt.Sprint(keys[i]) < fmt.Sprint(keys[j])
	})
	for _, k := range keys {
		egress("%s", refusedLine(k, batch[k]))
	}
}

// refusedLine is a refusal's line, without "EGRESS ".
func refusedLine(k refusal, packets int) string {
	dns := ""
	host := k.dst
	if ap, err := netip.ParseAddrPort(k.dst); err == nil {
		host = ap.Addr().String()
	}
	if a, err := netip.ParseAddr(host); err == nil {
		relayedMu.Lock()
		if n := relayedNames[a.Unmap()]; n != "" {
			dns = " dns " + n
		}
		relayedMu.Unlock()
	}
	by := ""
	if k.by != "" {
		by = " " + k.by
	}
	from := ""
	if k.src != "" {
		from = " from " + k.src
	}
	return fmt.Sprintf("refused-%s %s%s packets %d%s%s%s", k.proto, k.dst, k.extra, packets, dns, by, from)
}

// flushRefusedEvery flushes every d, for as long as the sink runs.
func flushRefusedEvery(d time.Duration) {
	for range time.Tick(d) {
		flushRefused()
	}
}

// noteRelayed records the A and AAAA records of a relayed answer, by the
// name asked, so a refusal of one of those addresses names it.
func noteRelayed(resp []byte) {
	if len(resp) < 12 {
		return
	}
	qd, an := int(binary.BigEndian.Uint16(resp[4:6])), int(binary.BigEndian.Uint16(resp[6:8]))
	off := 12
	name := ""
	for i := 0; i < qd; i++ {
		n, end, ok := questionName(resp, off)
		if !ok || end+4 > len(resp) {
			return
		}
		if i == 0 {
			name = strings.ToLower(strings.TrimSuffix(n, "."))
		}
		off = end + 4
	}
	if name == "" {
		return
	}
	for i := 0; i < an; i++ {
		end, ok := skipName(resp, off)
		if !ok || end+10 > len(resp) {
			return
		}
		typ := binary.BigEndian.Uint16(resp[end:])
		rdlen := int(binary.BigEndian.Uint16(resp[end+8:]))
		rd := end + 10
		if rd+rdlen > len(resp) {
			return
		}
		if (typ == 1 && rdlen == 4) || (typ == 28 && rdlen == 16) {
			a, _ := netip.AddrFromSlice(resp[rd : rd+rdlen])
			relayedMu.Lock()
			relayedNames[a.Unmap()] = name
			relayedMu.Unlock()
		}
		off = rd + rdlen
	}
}

// skipName is the offset after a (possibly compressed) name at off.
func skipName(m []byte, off int) (int, bool) {
	for off < len(m) {
		l := int(m[off])
		switch {
		case l == 0:
			return off + 1, true
		case l&0xc0 == 0xc0:
			return off + 2, off+2 <= len(m)
		case l&0xc0 != 0:
			return 0, false
		}
		off += 1 + l
	}
	return 0, false
}
