package main

import (
	"io"
	"math/rand/v2"
	"net"
	"strconv"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/portrange"
)

// TestClusterHostProbesInTheRange (#2376): the cluster host's check that
// the kind gateway can be bound listened on port 0 with net.Listen, a port
// of the OS's ephemeral range, however briefly. It binds through the
// instance's allocator now, so even that probe is in the range.
func TestClusterHostProbesInTheRange(t *testing.T) {
	t.Cleanup(portrange.Reset)
	lo := 0
	for range 200 {
		b := 20000 + rand.IntN(110)*100
		if blockFreeN(b, 8) {
			lo = b
			break
		}
	}
	if lo == 0 {
		t.Fatal("no free block of ports")
	}
	r := portrange.Range{Lo: lo, Hi: lo + 7}
	portrange.Configure(r, nil)
	h := newClusterHost(config.Default(), io.Discard, nil)
	ln, err := h.listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if p := ln.Addr().(*net.TCPAddr).Port; !r.Contains(p) {
		t.Fatalf("the probe listened on %s, outside %s", strconv.Itoa(p), r)
	}
}
