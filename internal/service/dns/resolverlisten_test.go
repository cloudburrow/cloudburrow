package dns

import (
	"net"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/portrange"
)

// TestListenUDPAndTCPRetriesATakenTCPPort: an OS-assigned UDP port whose
// TCP side another socket holds is given up for another, so the resolver
// starts on a port free for both (main CI 46831933133: "bind: address
// already in use"); a port the caller named is not changed.
func TestListenUDPAndTCPRetriesATakenTCPPort(t *testing.T) {
	// The first UDP port handed out has its TCP side taken.
	first, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	held, err := net.Listen("tcp", first.LocalAddr().String())
	if err != nil {
		_ = first.Close()
		t.Skipf("the TCP side of %s is in use already: %v", first.LocalAddr(), err)
	}
	defer held.Close()
	calls := 0
	listenPacket = func(network, addr string) (net.PacketConn, error) {
		calls++
		if calls == 1 {
			return first, nil
		}
		return net.ListenPacket(network, addr)
	}
	defer func() { listenPacket = portrange.ListenPacket }()

	pc, ln, err := listenUDPAndTCP("127.0.0.1:0")
	if err != nil {
		t.Fatalf("an OS-assigned port: %v", err)
	}
	defer pc.Close()
	defer ln.Close()
	// At least one retry: the held port is given up. Another process on a
	// busy machine may hold the TCP side of the next OS-assigned port too,
	// so more tries are allowed, up to osAssignedTries (#3231).
	if calls < 2 || calls > osAssignedTries || pc.LocalAddr().String() == held.Addr().String() || pc.LocalAddr().String() != ln.Addr().String() {
		t.Errorf("after %d tries: UDP %s, TCP %s; want one fresh port for both, not %s, in 2 to %d tries", calls, pc.LocalAddr(), ln.Addr(), held.Addr(), osAssignedTries)
	}

	// A named port is the caller's: no other is tried.
	listenPacket = portrange.ListenPacket
	if _, _, err := listenUDPAndTCP(held.Addr().String()); err == nil || !strings.Contains(err.Error(), "address already in use") {
		t.Errorf("a named port taken over TCP: %v, want address already in use", err)
	}
}
