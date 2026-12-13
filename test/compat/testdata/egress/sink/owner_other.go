//go:build !linux

package main

import "net/netip"

// ownerOf needs Linux's /proc: the sink is built for linux.
func ownerOf(string, netip.Addr, uint16) string { return "" }
