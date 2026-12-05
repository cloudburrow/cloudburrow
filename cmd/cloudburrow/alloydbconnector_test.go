package main

import (
	"bytes"
	"math/rand/v2"
	"net"
	"path/filepath"
	"strconv"
	"strings"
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

// envAlloyDBConnector runs `env --offline --format plain` with args and
// returns the AlloyDB connector variable, never the rest: the output holds
// credentials.
func envAlloyDBConnector(t *testing.T, args ...string) (string, bool) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	if err := run(append([]string{"env", "--offline", "--format", "plain"}, args...), &stdout, &stderr); err != nil {
		t.Fatalf("env = %v\n%s", err, stderr.String())
	}
	for _, line := range strings.Split(stdout.String(), "\n") {
		if v, ok := strings.CutPrefix(line, "CLOUDBURROW_ALLOYDB_CONNECTOR_ENDPOINT="); ok {
			return v, true
		}
	}
	return "", false
}

// TestEnvReportsTheAlloyDBConnector (#2386): at the default layout the
// connectors' listener is at 5433 and `env` exports no variable; with
// --port-base it is at the base + 85, and with --alloydb-connector where
// the flag puts it, which `env` exports for the application's dialer;
// once `up` recorded a moved listener, `env` with only --name and
// --state-dir reports it, and a flag passed to `env` still wins.
func TestEnvReportsTheAlloyDBConnector(t *testing.T) {
	dir := t.TempDir()
	base := []string{"--name", "adb-conn", "--state-dir", dir, "--services", "alloydb"}
	if v, ok := envAlloyDBConnector(t, base...); ok {
		t.Errorf("at the default layout, env exported the connector at %q", v)
	}
	if v, _ := envAlloyDBConnector(t, append(base, "--port-base", "23100")...); v != "127.0.0.1:23185" {
		t.Errorf("env --port-base 23100: connector = %q, want 127.0.0.1:23185", v)
	}
	if v, _ := envAlloyDBConnector(t, append(base, "--alloydb-connector", "127.0.0.1:23433")...); v != "127.0.0.1:23433" {
		t.Errorf("env --alloydb-connector: connector = %q, want 127.0.0.1:23433", v)
	}
	if v, ok := envAlloyDBConnector(t, append(base, "--alloydb-connector", "127.0.0.2:5433")...); ok {
		t.Errorf("env --alloydb-connector at port 5433 exported %q: the connectors reach it unredirected", v)
	}

	cfg, err := config.Load(config.Options{Args: append(append([]string{}, base...), "--port-base", "23100"),
		Getenv: func(string) string { return "" }})
	if err != nil {
		t.Fatal(err)
	}
	recordAlloyDBConnector(cfg, cfg.AlloyDBConnectorAddr())
	if v, _ := envAlloyDBConnector(t, base...); v != "127.0.0.1:23185" {
		t.Errorf("env without the base: connector = %q, want the recorded 127.0.0.1:23185", v)
	}
	if v, _ := envAlloyDBConnector(t, append(base, "--alloydb-connector", "127.0.0.1:23434")...); v != "127.0.0.1:23434" {
		t.Errorf("env --alloydb-connector after a record: connector = %q, want 127.0.0.1:23434", v)
	}
	recordAlloyDBConnector(cfg, "127.0.0.1:5433")
	if v, ok := envAlloyDBConnector(t, base...); ok {
		t.Errorf("after an up at 5433, env still exported the connector at %q", v)
	}
}

// TestAlloyDBInstancePorts (#2386): CLOUDBURROW_ALLOYDB_INSTANCE_PORTS is
// a range low-high of ports; anything else is refused.
func TestAlloyDBInstancePorts(t *testing.T) {
	got, err := alloyDBInstancePorts(" 20100-20103 ")
	if err != nil || len(got) != 4 || got[0] != 20100 || got[3] != 20103 {
		t.Errorf("20100-20103 = %v, %v; want 20100 to 20103", got, err)
	}
	for _, bad := range []string{"20100", "20103-20100", "0-10", "20100-70000", "a-b", "20100,20101"} {
		if got, err := alloyDBInstancePorts(bad); err == nil {
			t.Errorf("%q = %v; want refused", bad, got)
		}
	}
}
