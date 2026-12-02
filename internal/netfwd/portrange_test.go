package netfwd

import (
	"context"
	"math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/portrange"
)

// confine gives the process a free range of n ports below the ephemeral
// ranges, for one test.
func confine(t *testing.T, n int) portrange.Range {
	t.Helper()
	t.Cleanup(portrange.Reset)
	for range 200 {
		lo := 20000 + rand.IntN(11000)
		ok := true
		for p := lo; p < lo+n && ok; p++ {
			l, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(p))
			if err != nil {
				ok = false
				continue
			}
			_ = l.Close()
		}
		if ok {
			r := portrange.Range{Lo: lo, Hi: lo + n - 1}
			portrange.Configure(r, nil)
			return r
		}
	}
	t.Fatal("no free block of ports")
	return portrange.Range{}
}

func portOf(t *testing.T, addr string) int {
	t.Helper()
	_, p, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	n, _ := strconv.Atoi(p)
	return n
}

// A tunnel's host port and kubectl's port come from the instance's range
// (#2376), and the host port is bound once, by the gate, for the tunnel's
// whole life: kubectl's restarts never release it, so no other process
// can take it between them (PR #2370's footprint run: "listen tcp
// 127.0.0.1:41279: bind: address already in use").
func TestAnUnguardedTunnelKeepsItsHostPortInTheRange(t *testing.T) {
	r := confine(t, 10)
	dir := fakeWorld(t)
	podsJSON(t, dir, fakePod{"spanner-a", true})
	// Before Start: the supervisor reads it.
	old := podWatch
	podWatch = 200 * time.Millisecond
	t.Cleanup(func() { podWatch = old })
	f, _ := newFakeForwarder(t, dir)
	host := f.HostAddr()
	if err := f.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.HostAddr() != host {
		t.Fatalf("host address moved from %s to %s", host, f.HostAddr())
	}
	for _, a := range []string{f.HostAddr(), f.kubeAddr()} {
		if p := portOf(t, a); !r.Contains(p) {
			t.Errorf("%s is outside the range %s", a, r)
		}
	}
	if f.HostAddr() == f.kubeAddr() {
		t.Fatalf("kubectl listens on the host port %s", f.HostAddr())
	}
	held := func() bool {
		l, err := net.Listen("tcp", host)
		if err == nil {
			_ = l.Close()
		}
		return err != nil
	}
	if !held() {
		t.Fatalf("%s is free with the tunnel up", host)
	}
	// The pod goes and another comes: kubectl is relaunched, and the host
	// port stays bound throughout.
	if err := os.Remove(filepath.Join(dir, "pod-spanner-a")); err != nil {
		t.Fatal(err)
	}
	podsJSON(t, dir, fakePod{"spanner-b", true})
	deadline := time.Now().Add(20 * time.Second)
	for f.Restarts() == 0 && time.Now().Before(deadline) {
		if !held() {
			t.Fatalf("%s was free while the tunnel restarted", host)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if f.Restarts() == 0 {
		t.Fatal("the tunnel was not re-established")
	}
	// A connection through the host address reaches kubectl.
	c, err := net.DialTimeout("tcp", host, time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", host, err)
	}
	_ = c.Close()
	// Stopped, its ports go back to the range.
	kube := portOf(t, f.kubeAddr())
	if err := f.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	seen := map[int]bool{}
	for range r.Size() {
		p, err := portrange.Pick("127.0.0.1")
		if err != nil {
			break
		}
		seen[p] = true
	}
	if !seen[portOf(t, host)] || !seen[kube] {
		t.Errorf("after Stop the range handed out %v; want %s's and kubectl's %d among them", seen, host, kube)
	}
}

// Adopt passes a reserved host port from one Forwarder to another without
// releasing it: Memorystore's cluster nodes reserve a port, start the node
// on it, then tunnel to it.
func TestAdoptKeepsTheReservation(t *testing.T) {
	confine(t, 6)
	reserve := New(Target{Name: "node", Namespace: "cb"}, "/k/config", "127.0.0.1")
	defer reserve.Release()
	port := portOf(t, reserve.HostAddr())
	f := New(Target{Name: "node", Namespace: "cb", ServicePort: port, HostPort: port}, "/k/config", "127.0.0.1")
	f.Adopt(reserve)
	reserve.Release() // a no-op now: the listener is f's
	if l, err := net.Listen("tcp", reserve.HostAddr()); err == nil {
		_ = l.Close()
		t.Fatalf("%s was free after Adopt", reserve.HostAddr())
	}
	f.Release()
}
