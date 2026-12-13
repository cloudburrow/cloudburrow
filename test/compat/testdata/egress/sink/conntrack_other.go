//go:build !linux

package main

import (
	"errors"
	"net/netip"
)

// origDstUDP needs Linux's conntrack table: the sink is built for linux.
var origDstUDP = func(netip.AddrPort, netip.AddrPort) (netip.AddrPort, error) {
	return netip.AddrPort{}, errors.New("conntrack: Linux only")
}
