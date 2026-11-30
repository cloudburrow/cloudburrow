package filestoreserver

import (
	"context"
	"io"
	"strings"
	"testing"
)

// routesRunner is one kind node with a VM, and the server containers
// `docker ps` lists by ID; it records the containers given routes.
type routesRunner struct {
	servers string
	routed  []string
}

func (r *routesRunner) Run(_ context.Context, _ io.Reader, stdout io.Writer, name string, args ...string) error {
	line := name + " " + strings.Join(args, " ")
	out := ""
	switch {
	case strings.Contains(line, "label=io.x-k8s.kind.cluster"):
		out = "cb-control-plane cb\n"
	case strings.HasPrefix(line, "docker container inspect"):
		out = "172.18.0.2\n"
	case strings.HasPrefix(line, "docker exec -i cb-control-plane "):
		out = "route 10.128.0.2\n"
	case strings.HasPrefix(line, "docker ps --no-trunc"):
		out = r.servers
	case strings.HasPrefix(line, "docker exec -i ") && strings.Contains(line, "proto 199"):
		r.routed = append(r.routed, args[2])
	}
	if stdout != nil {
		_, _ = io.WriteString(stdout, out)
	}
	return nil
}

// A server made again under the same name, as Ensure does when its
// configuration changes, is a new container with none of the old one's
// routes back to the clients: it gets them, though they did not change.
func TestARecreatedServerGetsTheRoutesBack(t *testing.T) {
	r := &routesRunner{servers: "aaaa\n"}
	d := &Docker{Cluster: "cb", Runner: r, addrs: map[string]string{"10.0.0.2": "172.18.0.200"}}
	src, routes := map[string]string{}, map[string]routesState{}
	ctx := context.Background()
	d.syncSources(ctx, src, routes)
	d.syncSources(ctx, src, routes)
	if strings.Join(r.routed, " ") != "aaaa" {
		t.Fatalf("routes loaded into %v; want aaaa once", r.routed)
	}
	r.servers = "bbbb\n"
	d.syncSources(ctx, src, routes)
	if strings.Join(r.routed, " ") != "aaaa bbbb" {
		t.Errorf("routes loaded into %v; want the new container bbbb too", r.routed)
	}
	if _, ok := routes["aaaa"]; ok {
		t.Errorf("the removed container is still remembered: %v", routes)
	}
}
