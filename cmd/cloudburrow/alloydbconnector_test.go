package main

import (
	"math/rand/v2"
	"net"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/portrange"
	"github.com/cloudburrow/cloudburrow/internal/service/alloydb"
)

// The AlloyDB connectors' listener (#2376): with a port range it takes a
// port of the range, recorded for `env`, and the same one again after a
// restart; --alloydb-connector names its address outright.
func TestAlloyDBConnectorListener(t *testing.T) {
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
	cfg := config.Default()
	cfg.Name, cfg.StateDir = "adbconn", t.TempDir()
	cfg.PortRange = strconv.Itoa(lo) + "-" + strconv.Itoa(lo+7)
	r, _ := cfg.ListenerRange()
	portrange.Configure(r, nil)
	newAPI := func() *alloydb.Server {
		dir := t.TempDir()
		api, err := alloydb.NewServer(filepath.Join(dir, "alloydb.json"), filepath.Join(dir, "ca.json"),
			alloydb.Options{ConnectorHost: "127.0.0.1", BackupsDir: filepath.Join(dir, "backups")})
		if err != nil {
			t.Fatal(err)
		}
		return api
	}
	s := &alloyDBService{cfg: cfg}
	c := s.serveConnector(newAPI(), "127.0.0.1")
	if c == nil {
		t.Fatal("no listener")
	}
	_, ps, _ := net.SplitHostPort(c.Addr())
	p, _ := strconv.Atoi(ps)
	if !r.Contains(p) {
		t.Fatalf("listening on %s, outside %s", c.Addr(), r)
	}
	recordAlloyDBConnector(cfg, c.Addr())
	if got := recordedAlloyDBConnector(cfg); got != c.Addr() {
		t.Errorf("recorded %q; want %q", got, c.Addr())
	}
	_ = c.Close()
	if u := portrange.Usage(); len(u.InUse) != 0 {
		t.Errorf("after Close, in use %v", u.InUse)
	}
	// A restart: a fresh allocator, whose own listeners have taken ports
	// already; the listener gets its recorded port back, so a redirect an
	// application was given still holds.
	portrange.Reset()
	portrange.Configure(r, nil)
	for range 3 {
		ln, err := portrange.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })
	}
	c2 := s.serveConnector(newAPI(), "127.0.0.1")
	if c2 == nil || c2.Addr() != c.Addr() {
		t.Fatalf("after a restart, listening on %v; want %s again", c2.Addr(), c.Addr())
	}
	_ = c2.Close()

	// --alloydb-connector: that address, whatever the range.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	want := l.Addr().String()
	_ = l.Close()
	s.cfg.AlloyDBConnector = want
	c3 := s.serveConnector(newAPI(), "127.0.0.1")
	if c3 == nil || c3.Addr() != want {
		t.Fatalf("with --alloydb-connector %s, listening on %v", want, c3.Addr())
	}
	_ = c3.Close()
}

func blockFreeN(base, n int) bool {
	for p := base; p < base+n; p++ {
		l, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(p))
		if err != nil {
			return false
		}
		_ = l.Close()
	}
	return true
}
