package dns

import (
	"errors"
	"net"
	"syscall"
	"testing"
)

func TestListenPairSamePort(t *testing.T) {
	for i := 0; i < 20; i++ {
		pc, ln, err := listenPair("127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		if pc.LocalAddr().String() != ln.Addr().String() {
			t.Errorf("UDP %s and TCP %s differ", pc.LocalAddr(), ln.Addr())
		}
		_ = pc.Close()
		_ = ln.Close()
	}
}

// A fixed port whose TCP side is taken is reported, not retried elsewhere.
func TestListenPairFixedPortConflict(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	pc, ln, err := listenPair(busy.Addr().String())
	if err == nil {
		_ = pc.Close()
		_ = ln.Close()
		t.Fatal("listenPair on a port whose TCP side is taken succeeded")
	}
	if !errors.Is(err, syscall.EADDRINUSE) {
		t.Errorf("err = %v, want EADDRINUSE", err)
	}
}
