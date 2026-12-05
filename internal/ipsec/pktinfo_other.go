//go:build !linux

package ipsec

import "net"

// withPktinfo is c: only Linux reports a datagram's destination address
// here (pktinfo_linux.go), and the daemon runs on Linux.
func withPktinfo(c *net.UDPConn) PacketConn { return c }
