//go:build integration

package cluster

import (
	"context"
	"net"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/portrange"
)

// kubeconfigPort is the port of the API server the kubeconfig at path
// names.
func kubeconfigPort(t *testing.T, path string) int {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^\s*server:\s*(\S+)`).FindSubmatch(b)
	if m == nil {
		t.Fatalf("no server in the kubeconfig:\n%s", b)
	}
	u, err := url.Parse(string(m[1]))
	if err != nil {
		t.Fatal(err)
	}
	p, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatalf("server %s: %v", m[1], err)
	}
	return p
}

// A stopped instance's cluster starts again while another listener holds
// the host port its API server had (#3270: main run 50653369764, where
// `docker start` failed with "address already in use"): the instance's
// configuration leaves the port to Docker at each start, and the
// kubeconfig is exported again with the new one.
func TestClusterRestartsWhenItsAPIPortWasTaken(t *testing.T) {
	t.Cleanup(portrange.Reset)
	portrange.Reset()
	c := uniqueCluster(t)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()

	cfg, err := WriteConfigOptions(t.TempDir(), ConfigOptions{APIPortEachStart: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Create(ctx, cfg); err != nil {
		t.Fatalf("Create() = %v", err)
	}
	if err := c.WaitReady(ctx, 5*time.Minute); err != nil {
		t.Fatalf("WaitReady() = %v", err)
	}
	old := kubeconfigPort(t, c.KubeconfigPath())
	if err := c.Stop(ctx); err != nil {
		t.Fatalf("Stop() = %v", err)
	}

	// Another process takes the port while the node is stopped.
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(old)))
	if err != nil {
		t.Fatalf("take the stopped node's port %d: %v", old, err)
	}
	defer ln.Close()

	if err := c.Create(ctx, cfg); err != nil {
		t.Fatalf("Create() after Stop, its port %d taken = %v", old, err)
	}
	if err := c.WaitReady(ctx, 5*time.Minute); err != nil {
		t.Fatalf("WaitReady() after restart = %v", err)
	}
	if got := kubeconfigPort(t, c.KubeconfigPath()); got == old {
		t.Errorf("the kubeconfig still names port %d, which another listener holds", old)
	}
}
