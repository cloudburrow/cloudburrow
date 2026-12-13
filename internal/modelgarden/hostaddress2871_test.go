package modelgarden

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// hostDocker2871 answers hostAddress's docker commands: `docker info` with a
// recorded engine, the kind network's gateway, and the node's lookup of
// host.docker.internal (with desktopIP), and records every call.
type hostDocker2871 struct {
	info, gateway, desktopIP string
	calls                    []string
}

func (f *hostDocker2871) Run(_ context.Context, name string, args ...string) (string, error) {
	call := name + " " + strings.Join(args, " ")
	f.calls = append(f.calls, call)
	switch {
	case strings.HasPrefix(call, "docker info"):
		return f.info, nil
	case strings.HasPrefix(call, "docker network inspect kind"):
		return f.gateway + " ", nil
	case strings.Contains(call, "getent ahostsv4 host.docker.internal"):
		return f.desktopIP + "     STREAM host.docker.internal\n", nil
	}
	return "", fmt.Errorf("unexpected %q", call)
}

func dockerInfoFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "doctor", "testdata", "dockerinfo", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// On Docker Engine on this Linux host host.docker.internal is not defined
// in the kind node, and asking the node for it sent the lookup through
// Docker's embedded resolver to the host's upstream DNS server (#2871, as
// #2870 found for `up`). A host server's EndpointSlice then gets the kind
// network's gateway, and the node is never asked, though the fake would
// answer. Docker Desktop still asks and uses the answer.
func TestHostAddressOnDockerEngineNeverLooksUpHostDockerInternal2871(t *testing.T) {
	t.Parallel()
	f := &hostDocker2871{info: dockerInfoFixture(t, "docker-engine-linux.json"), gateway: "172.18.0.1", desktopIP: "192.168.65.254"}
	c := &KubeCluster{ClusterName: "cloudburrow-ci", Docker: f, GOOS: "linux"}
	got, err := c.hostAddress(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got != "172.18.0.1" {
		t.Errorf("hostAddress on Docker Engine = %q, want the kind gateway 172.18.0.1", got)
	}
	for _, call := range f.calls {
		if strings.Contains(call, "host.docker.internal") || strings.Contains(call, "getent") {
			t.Errorf("the node was asked for host.docker.internal on Docker Engine: %s", call)
		}
	}

	// Rootless Docker on Linux has no name either.
	f = &hostDocker2871{info: dockerInfoFixture(t, "rootless-docker-linux.json"), gateway: "172.18.0.1", desktopIP: "192.168.65.254"}
	c = &KubeCluster{ClusterName: "cloudburrow-ci", Docker: f, GOOS: "linux"}
	if got, err := c.hostAddress(context.Background()); err != nil || got != "172.18.0.1" {
		t.Errorf("hostAddress on rootless Docker = %q, %v; want the kind gateway", got, err)
	}

	for _, d := range []struct{ fixture, goos string }{
		{"docker-desktop-macos.json", "darwin"},
		{"orbstack-macos.json", "darwin"},
	} {
		f = &hostDocker2871{info: dockerInfoFixture(t, d.fixture), gateway: "172.18.0.1", desktopIP: "192.168.65.254"}
		c = &KubeCluster{ClusterName: "cloudburrow-ci", Docker: f, GOOS: d.goos}
		got, err = c.hostAddress(context.Background())
		if err != nil || got != "192.168.65.254" {
			t.Errorf("hostAddress on %s = %q, %v; want host.docker.internal's 192.168.65.254", d.fixture, got, err)
		}
		if want := "docker exec cloudburrow-ci-control-plane getent ahostsv4 host.docker.internal"; !strings.Contains(strings.Join(f.calls, "\n"), want) {
			t.Errorf("%s: the node was not asked (%q)", d.fixture, f.calls)
		}
	}
}
