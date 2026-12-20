package cluster

import (
	"context"
	"errors"
	"math/rand/v2"
	"net"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/portrange"
)

// An instance with no port range leaves its API server's host port to
// Docker at each start of the node (kind's apiServerPort -1), so a port
// another listener took while the node was stopped does not stop it
// starting again (#3270). The configuration names no port of its own, so
// there is nothing for ConfigPorts to claim or give back.
func TestInstanceConfigLeavesTheAPIPortToDockerAtEachStart(t *testing.T) {
	t.Cleanup(portrange.Reset)
	portrange.Reset()
	dir := t.TempDir()
	path, err := WriteConfigOptions(dir, ConfigOptions{
		Mappings:         []PortMapping{{HostPort: 9080, NodePort: 31080}},
		APIPortEachStart: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	cfg := string(b)
	if !strings.Contains(cfg, "networking:\n  apiServerAddress: \"127.0.0.1\"\n  apiServerPort: -1\nnodes:\n") {
		t.Fatalf("the API server's port is not left to Docker:\n%s", cfg)
	}
	if got := ConfigPorts(dir); len(got) != 1 || got[0] != 9080 {
		t.Errorf("ConfigPorts = %v, want only the mapping's fixed 9080", got)
	}

	// Without the option (a Kubernetes Engine cluster's configuration),
	// the configuration is as it was: kind picks the port.
	path, err = WriteConfigOptions(t.TempDir(), ConfigOptions{})
	if err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(path)
	if strings.Contains(string(b), "apiServerPort") {
		t.Errorf("without APIPortEachStart:\n%s", b)
	}
}

// With a port range (#2376) the API server's port stays the range's,
// chosen at create: Docker's own choice would be outside it.
func TestInstanceConfigInARangeKeepsTheRangesAPIPort(t *testing.T) {
	t.Cleanup(portrange.Reset)
	portrange.Reset()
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
	path, err := WriteConfigOptions(t.TempDir(), ConfigOptions{APIPortEachStart: true})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	m := regexp.MustCompile(`(?m)^  apiServerPort: (-?\d+)$`).FindStringSubmatch(string(b))
	if m == nil {
		t.Fatalf("no API server port:\n%s", b)
	}
	if p, _ := strconv.Atoi(m[1]); !r.Contains(p) {
		t.Errorf("API server port %d is outside the range %s:\n%s", p, r, b)
	}
}

// A node whose fixed host port is held by another process fails to start
// with ErrHostPortTaken, which says how to recover, and Docker's own
// words; any other failure is passed on as it was.
func TestStartNamesAHostPortHeldElsewhere(t *testing.T) {
	t.Parallel()
	const taken = "Error response from daemon: failed to set up container networking: driver failed programming external connectivity on endpoint cloudburrow-ci-control-plane: failed to bind host port 127.0.0.1:41181/tcp: address already in use"
	r := newRunner().
		script("kind get nodes", "cloudburrow-ci-control-plane\n", nil).
		script("docker start", "", errors.New(taken))
	c := newTestCluster(t, r, "cloudburrow-ci")
	err := c.Start(context.Background())
	if !errors.Is(err, ErrHostPortTaken) {
		t.Fatalf("Start() = %v, want ErrHostPortTaken", err)
	}
	if !strings.Contains(err.Error(), "127.0.0.1:41181") || !strings.Contains(err.Error(), "cloudburrow delete") {
		t.Errorf("Start() = %v, want Docker's error and the way out", err)
	}

	r = newRunner().
		script("kind get nodes", "cloudburrow-ci-control-plane\n", nil).
		script("docker start", "", errors.New("Error response from daemon: No such container"))
	c = newTestCluster(t, r, "cloudburrow-ci")
	if err := c.Start(context.Background()); err == nil || errors.Is(err, ErrHostPortTaken) {
		t.Fatalf("Start() = %v, want the plain failure", err)
	}
}
