package managedkafka

import (
	"math/rand/v2"
	"net"
	"strconv"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/portrange"
)

// TestMTLSListenerTakesAPortOfTheRange (#2376): with --port-managedkafka-mtls
// 0 the mTLS listener bound a port of the OS's ephemeral range, outside
// the instance's --port-base or --port-range. It now takes one of the
// range. Not parallel: the range is the process's.
func TestMTLSListenerTakesAPortOfTheRange(t *testing.T) {
	t.Cleanup(portrange.Reset)
	lo := 0
	for range 200 {
		b := 20000 + rand.IntN(110)*100
		if freeBlock(b, 8) {
			lo = b
			break
		}
	}
	if lo == 0 {
		t.Fatal("no free block of ports")
	}
	r := portrange.Range{Lo: lo, Hi: lo + 7}
	portrange.Configure(r, nil)
	f := &Front{}
	if err := f.ListenMTLS("127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	defer f.mln.Close()
	_, ps, _ := net.SplitHostPort(f.MTLSAddr())
	if p, _ := strconv.Atoi(ps); !r.Contains(p) {
		t.Fatalf("the mTLS listener is on %s, outside the range %s", f.MTLSAddr(), r)
	}
}

func freeBlock(base, n int) bool {
	for p := base; p < base+n; p++ {
		l, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(p))
		if err != nil {
			return false
		}
		_ = l.Close()
	}
	return true
}
