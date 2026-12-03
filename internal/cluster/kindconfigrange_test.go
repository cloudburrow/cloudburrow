package cluster

import (
	"context"
	"math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/portrange"
)

// With a port range (#2376) the kind node's API server and every mapping
// kind would leave to Docker get a host port from it; Docker chose them
// from the OS's ephemeral range. Without one the configuration is as it
// was.
func TestWriteConfigTakesHostPortsFromTheRange(t *testing.T) {
	t.Cleanup(portrange.Reset)
	portrange.Reset()
	path, err := WriteConfigPods(t.TempDir(), []PortMapping{{HostPort: 0, NodePort: 6444}}, "10.8.0.0/14")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	if strings.Contains(string(b), "apiServerPort") || !strings.Contains(string(b), "hostPort: 0\n") {
		t.Fatalf("without a range:\n%s", b)
	}

	var r portrange.Range
	for range 200 {
		lo := 20000 + rand.IntN(11000)
		free := true
		for p := lo; p < lo+4 && free; p++ {
			l, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(p))
			if err != nil {
				free = false
				continue
			}
			_ = l.Close()
		}
		if free {
			r = portrange.Range{Lo: lo, Hi: lo + 3}
			break
		}
	}
	if r == (portrange.Range{}) {
		t.Fatal("no free block of ports")
	}
	portrange.Configure(r, nil)
	path, err = WriteConfigPods(t.TempDir(), []PortMapping{{HostPort: 0, NodePort: 6444}, {HostPort: 9080, NodePort: 31080}}, "10.8.0.0/14")
	if err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(path)
	cfg := string(b)
	if !strings.Contains(cfg, "networking:\n  podSubnet: \"10.8.0.0/14\"\n  apiServerAddress: \"127.0.0.1\"\n  apiServerPort: ") {
		t.Fatalf("no API server port in the networking block:\n%s", cfg)
	}
	ports := regexp.MustCompile(`(?m)(?:apiServerPort|hostPort): (\d+)$`).FindAllStringSubmatch(cfg, -1)
	if len(ports) != 3 {
		t.Fatalf("ports %v in:\n%s", ports, cfg)
	}
	for _, m := range ports {
		p, _ := strconv.Atoi(m[1])
		if p != 9080 && !r.Contains(p) {
			t.Errorf("port %d is outside %s:\n%s", p, r, cfg)
		}
	}
}

// A Kubernetes Engine cluster's kind configuration takes two ports of the
// range (its API server's and the spare API port's); Delete gives them
// back, and a restarted instance claims those of the clusters it keeps,
// so nothing leaks over a create and delete (#2376).
func TestGKEDeleteGivesItsPortsBack(t *testing.T) {
	t.Cleanup(portrange.Reset)
	portrange.Reset()
	var r portrange.Range
	for range 200 {
		lo := 20000 + rand.IntN(11000)
		free := true
		for p := lo; p < lo+6 && free; p++ {
			l, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(p))
			if err != nil {
				free = false
				continue
			}
			_ = l.Close()
		}
		if free {
			r = portrange.Range{Lo: lo, Hi: lo + 5}
			break
		}
	}
	if r == (portrange.Range{}) {
		t.Fatal("no free block of ports")
	}
	portrange.Configure(r, nil)
	// LookPath: the runner is a fake, so the test must not need docker on
	// PATH (CI's macOS runners have none).
	g := &GKE{Dir: t.TempDir(), Runner: &funcRunner{fn: func(string) (string, error) { return "", nil }}, LookPath: dockerPresent}
	kind := OwnerPrefix + "-x-gke-c1"
	if _, err := WriteConfigPods(filepath.Join(g.Dir, kind), []PortMapping{{HostPort: 0, NodePort: spareAPIPort}}, ""); err != nil {
		t.Fatal(err)
	}
	ports := ConfigPorts(filepath.Join(g.Dir, kind))
	if u := portrange.Usage(); len(ports) != 2 || !slices.Equal(u.InUse, sorted(ports)) {
		t.Fatalf("config ports %v, in use %v", ports, u.InUse)
	}
	// A restart: a fresh allocator, then the kept cluster's ports claimed.
	portrange.Reset()
	portrange.Configure(r, nil)
	g.ClaimPorts()
	if u := portrange.Usage(); !slices.Equal(u.InUse, sorted(ports)) {
		t.Fatalf("after ClaimPorts, in use %v; want %v", u.InUse, ports)
	}
	if err := g.Delete(context.Background(), kind); err != nil {
		t.Fatal(err)
	}
	if u := portrange.Usage(); len(u.InUse) != 0 {
		t.Errorf("after Delete, in use %v; want none", u.InUse)
	}
	if _, err := os.Stat(filepath.Join(g.Dir, kind)); !os.IsNotExist(err) {
		t.Errorf("the cluster's directory: %v", err)
	}
}

func sorted(p []int) []int {
	out := slices.Clone(p)
	slices.Sort(out)
	return out
}
