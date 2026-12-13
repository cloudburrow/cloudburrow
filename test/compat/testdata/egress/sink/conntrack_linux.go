package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"sync/atomic"
	"syscall"
	"time"
)

// A datagram the nat table redirected here (-log-from, across a kind node,
// #2726) arrives with its destination rewritten to the sink's: the address
// it was sent to is in the node's conntrack table, not the socket.
// IP_RECVORIGDSTADDR does not help: it reads the packet's header as
// delivered, which a DNAT has already rewritten (only TPROXY leaves it
// alone). So the sink asks conntrack, over ctnetlink, for the flow whose
// reply tuple is the datagram's, reversed (from the sink's address and
// port, to the sender's), and reads the original tuple's destination.

// ctnetlink, as linux/netfilter/nfnetlink_conntrack.h has it.
const (
	nfnlSubsysCTNetlink = 1
	ipctnlMsgCTNew      = 0
	ipctnlMsgCTGet      = 1
	ctaTupleOrig        = 1
	ctaTupleReply       = 2
	ctaTupleIP          = 1
	ctaTupleProto       = 2
	ctaIPv4Src          = 1
	ctaIPv4Dst          = 2
	ctaIPv6Src          = 3
	ctaIPv6Dst          = 4
	ctaProtoNum         = 1
	ctaProtoSrcPort     = 2
	ctaProtoDstPort     = 3
	nlaFNested          = 0x8000
	nlaTypeMask         = 0x3fff
)

// origDstUDP is the original destination of the UDP flow from remote to
// local (a socket of the sink's), by the node's conntrack table; a
// variable so that a test can stand in for the table.
var origDstUDP = conntrackOrigDst

// ctGetRequest is the ctnetlink request for the flow of protocol proto
// whose reply tuple goes from local to remote.
func ctGetRequest(seq uint32, proto byte, local, remote netip.AddrPort) ([]byte, error) {
	l, r := local.Addr().Unmap(), remote.Addr().Unmap()
	if !l.IsValid() || !r.IsValid() || l.Is4() != r.Is4() {
		return nil, fmt.Errorf("conntrack: addresses %v and %v", local, remote)
	}
	family, src, dst := byte(syscall.AF_INET), uint16(ctaIPv4Src), uint16(ctaIPv4Dst)
	if !l.Is4() {
		family, src, dst = syscall.AF_INET6, ctaIPv6Src, ctaIPv6Dst
	}
	ip := append(attr(src, l.AsSlice()), attr(dst, r.AsSlice())...)
	ports := attr(ctaProtoNum, []byte{proto})
	ports = append(ports, attr(ctaProtoSrcPort, binary.BigEndian.AppendUint16(nil, local.Port()))...)
	ports = append(ports, attr(ctaProtoDstPort, binary.BigEndian.AppendUint16(nil, remote.Port()))...)
	tuple := append(attr(ctaTupleIP|nlaFNested, ip), attr(ctaTupleProto|nlaFNested, ports)...)
	body := append([]byte{family, 0, 0, 0}, attr(ctaTupleReply|nlaFNested, tuple)...)
	msg := make([]byte, 16, 16+len(body))
	binary.NativeEndian.PutUint32(msg[0:], uint32(16+len(body)))
	binary.NativeEndian.PutUint16(msg[4:], nfnlSubsysCTNetlink<<8|ipctnlMsgCTGet)
	binary.NativeEndian.PutUint16(msg[6:], syscall.NLM_F_REQUEST)
	binary.NativeEndian.PutUint32(msg[8:], seq)
	return append(msg, body...), nil
}

// attrs splits netlink attributes into type (without its flags) and data.
func attrs(b []byte) map[uint16][]byte {
	out := map[uint16][]byte{}
	for len(b) >= 4 {
		l := int(binary.NativeEndian.Uint16(b[0:]))
		if l < 4 || l > len(b) {
			break
		}
		out[binary.NativeEndian.Uint16(b[2:])&nlaTypeMask] = b[4:l]
		l = (l + 3) &^ 3
		if l > len(b) {
			break
		}
		b = b[l:]
	}
	return out
}

// ctOrigDst reads the original tuple's destination from ctnetlink's
// answer to ctGetRequest with sequence seq: a conntrack message, or an
// error (ENOENT when the table has no such flow).
func ctOrigDst(seq uint32, b []byte) (netip.AddrPort, bool, error) {
	for len(b) >= 16 {
		l := int(binary.NativeEndian.Uint32(b[0:]))
		if l < 16 || l > len(b) {
			break
		}
		typ := binary.NativeEndian.Uint16(b[4:])
		if binary.NativeEndian.Uint32(b[8:]) == seq {
			switch {
			case typ == syscall.NLMSG_ERROR && l >= 20:
				if e := int32(binary.NativeEndian.Uint32(b[16:])); e != 0 {
					return netip.AddrPort{}, true, syscall.Errno(-e)
				}
			case typ == nfnlSubsysCTNetlink<<8|ipctnlMsgCTNew && l >= 20:
				orig, ok := attrs(b[20:l])[ctaTupleOrig]
				if !ok {
					return netip.AddrPort{}, true, errors.New("conntrack: no original tuple")
				}
				t := attrs(orig)
				ip, proto := attrs(t[ctaTupleIP]), attrs(t[ctaTupleProto])
				d, ok := ip[ctaIPv4Dst]
				if !ok {
					d = ip[ctaIPv6Dst]
				}
				a, ok := netip.AddrFromSlice(d)
				port := proto[ctaProtoDstPort]
				if !ok || len(port) != 2 {
					return netip.AddrPort{}, true, errors.New("conntrack: no original destination")
				}
				return netip.AddrPortFrom(a.Unmap(), binary.BigEndian.Uint16(port)), true, nil
			}
		}
		l = (l + 3) &^ 3
		if l > len(b) {
			break
		}
		b = b[l:]
	}
	return netip.AddrPort{}, false, nil
}

// ctSeq numbers the requests.
var ctSeq atomic.Uint32

// conntrackOrigDst asks the node's conntrack table (ctnetlink, which
// needs CAP_NET_ADMIN in the sink's network namespace) for the original
// destination of the UDP flow from remote to local.
func conntrackOrigDst(local, remote netip.AddrPort) (netip.AddrPort, error) {
	fd, err := syscall.Socket(syscall.AF_NETLINK, syscall.SOCK_RAW|syscall.SOCK_CLOEXEC, netlinkNetfilter)
	if err != nil {
		return netip.AddrPort{}, fmt.Errorf("conntrack: socket: %v", err)
	}
	defer syscall.Close(fd)
	tv := syscall.NsecToTimeval(int64(time.Second))
	_ = syscall.SetsockoptTimeval(fd, syscall.SOL_SOCKET, syscall.SO_RCVTIMEO, &tv)
	if err := syscall.Bind(fd, &syscall.SockaddrNetlink{Family: syscall.AF_NETLINK}); err != nil {
		return netip.AddrPort{}, fmt.Errorf("conntrack: bind: %v", err)
	}
	seq := ctSeq.Add(1)
	req, err := ctGetRequest(seq, syscall.IPPROTO_UDP, local, remote)
	if err != nil {
		return netip.AddrPort{}, err
	}
	if err := syscall.Sendto(fd, req, 0, &syscall.SockaddrNetlink{Family: syscall.AF_NETLINK}); err != nil {
		return netip.AddrPort{}, fmt.Errorf("conntrack: send: %v", err)
	}
	buf := make([]byte, 8192)
	for {
		n, _, err := syscall.Recvfrom(fd, buf, 0)
		if err == syscall.EINTR {
			continue
		}
		if err != nil {
			return netip.AddrPort{}, fmt.Errorf("conntrack: %v", err)
		}
		if d, done, err := ctOrigDst(seq, buf[:n]); done {
			return d, err
		}
	}
}
