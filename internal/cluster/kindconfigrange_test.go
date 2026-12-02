package cluster

import (
	"math/rand/v2"
	"net"
	"os"
	"regexp"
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
