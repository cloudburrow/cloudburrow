package dns

import (
	"errors"
	"net"
	"syscall"
)

// listenPairAttempts bounds the retries when the OS hands UDP a port whose
// TCP twin some other process already holds.
const listenPairAttempts = 50

// listenPair listens on UDP and on TCP at the same port. When addr's port
// is 0 the OS picks UDP's port, and TCP on that port number can already be
// taken by an unrelated process (main CI's unit tests failed with "bind:
// address already in use"); then both are closed and a fresh port is
// tried. A fixed port is tried once, so a real conflict is still reported.
func listenPair(addr string) (net.PacketConn, net.Listener, error) {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, nil, err
	}
	attempts := 1
	if port == "0" {
		attempts = listenPairAttempts
	}
	for i := 0; ; i++ {
		pc, err := net.ListenPacket("udp", addr)
		if err != nil {
			return nil, nil, err
		}
		ln, err := net.Listen("tcp", pc.LocalAddr().String())
		if err == nil {
			return pc, ln, nil
		}
		_ = pc.Close()
		if i+1 >= attempts || !errors.Is(err, syscall.EADDRINUSE) {
			return nil, nil, err
		}
	}
}
