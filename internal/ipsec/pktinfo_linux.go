//go:build linux

package ipsec

import (
	"net"
	"syscall"
	"unsafe"
)

// pktinfoConn is a UDP socket with IP_PKTINFO: each datagram's
// destination address is read with it, and a reply leaves from a chosen
// local address (struct in_pktinfo's ipi_spec_dst), so a daemon on an
// unbound socket answers each peer from the address that peer reached
// (#2451). Standard library only, as the rest of the daemon.
type pktinfoConn struct{ *net.UDPConn }

// withPktinfo is c with IP_PKTINFO, or c unchanged when it cannot be set.
func withPktinfo(c *net.UDPConn) PacketConn {
	rc, err := c.SyscallConn()
	if err != nil {
		return c
	}
	var serr error
	if err := rc.Control(func(fd uintptr) {
		serr = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IP, syscall.IP_PKTINFO, 1)
	}); err != nil || serr != nil {
		return c
	}
	return pktinfoConn{c}
}

// ReadFromLocal reads a datagram and its destination address (nil when
// the kernel gave none).
func (c pktinfoConn) ReadFromLocal(p []byte) (int, net.Addr, net.IP, error) {
	oob := make([]byte, syscall.CmsgSpace(syscall.SizeofInet4Pktinfo))
	n, oobn, _, addr, err := c.ReadMsgUDP(p, oob)
	if err != nil {
		return n, nil, nil, err
	}
	return n, addr, pktinfoDst(oob[:oobn]), nil
}

// pktinfoDst is the header destination address (ipi_addr) of an
// IP_PKTINFO control message in oob.
func pktinfoDst(oob []byte) net.IP {
	msgs, err := syscall.ParseSocketControlMessage(oob)
	if err != nil {
		return nil
	}
	for _, m := range msgs {
		if m.Header.Level == syscall.IPPROTO_IP && m.Header.Type == syscall.IP_PKTINFO && len(m.Data) >= syscall.SizeofInet4Pktinfo {
			// struct in_pktinfo { int ipi_ifindex; struct in_addr
			// ipi_spec_dst; struct in_addr ipi_addr; }
			return net.IPv4(m.Data[8], m.Data[9], m.Data[10], m.Data[11])
		}
	}
	return nil
}

// WriteToFrom sends p to addr from src.
func (c pktinfoConn) WriteToFrom(p []byte, addr net.Addr, src net.IP) (int, error) {
	ua, ok := addr.(*net.UDPAddr)
	s4 := src.To4()
	if !ok || s4 == nil {
		return c.WriteTo(p, addr)
	}
	oob := make([]byte, syscall.CmsgSpace(syscall.SizeofInet4Pktinfo))
	h := (*syscall.Cmsghdr)(unsafe.Pointer(&oob[0]))
	h.Level, h.Type = syscall.IPPROTO_IP, syscall.IP_PKTINFO
	h.SetLen(syscall.CmsgLen(syscall.SizeofInet4Pktinfo))
	// ipi_ifindex 0 (the route's), ipi_spec_dst the source address.
	copy(oob[syscall.CmsgLen(0)+4:], s4)
	n, _, err := c.WriteMsgUDP(p, oob, ua)
	return n, err
}
