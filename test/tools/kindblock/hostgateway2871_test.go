package main

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// kindblock learns the host's gateway from the resolver kind's entrypoint
// wrote into the node's resolv.conf, and never asks the node for
// host.docker.internal: on Docker Engine on Linux the name is not defined,
// and the lookup went through Docker's embedded resolver to the runner's
// upstream DNS server before the block was installed, so it was never
// logged (#2871; #2870 fixed the same lookup in `up`). The fake node would
// answer the lookup with a different address, so a lookup that was made
// and used would show in hosts.
func TestLearnNeverLooksUpHostDockerInternal2871(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		engine, resolver string
	}{
		// Docker Engine: the entrypoint's lookup had no answer, so it
		// used the default route's gateway.
		{"Docker Engine", "172.18.0.1"},
		// Docker Desktop: the entrypoint used host.docker.internal's
		// address, which the resolver therefore already is.
		{"Docker Desktop", "192.168.65.254"},
	} {
		var scripts []string
		n := &node_{name: "cloudburrow-ci-control-plane", run: func(_ context.Context, script string, _ ...string) (string, error) {
			scripts = append(scripts, script)
			switch {
			case strings.Contains(script, "nameserver"):
				return c.resolver, nil
			case strings.Contains(script, "ip -4 -o addr"):
				return "172.18.0.2/16", nil
			case strings.Contains(script, "ip -6 -o addr"):
				return "", nil
			case strings.Contains(script, `$1=="search"`):
				return "abc.cx.internal.cloudapp.net", nil
			case strings.Contains(script, "host.docker.internal"):
				return "10.99.0.1", nil
			}
			return "", fmt.Errorf("unexpected script %q", script)
		}}
		if err := n.learn(context.Background()); err != nil {
			t.Fatalf("%s: learn: %v", c.engine, err)
		}
		for _, s := range scripts {
			if strings.Contains(s, "host.docker.internal") || strings.Contains(s, "getent") {
				t.Errorf("%s: the node was asked to look a name up: %q", c.engine, s)
			}
		}
		if want := []string{c.resolver}; !slices.Equal(n.hosts, want) {
			t.Errorf("%s: hosts = %q, want the resolver kind's entrypoint chose, %q", c.engine, n.hosts, want)
		}
		if n.resolver != c.resolver || n.addr.String() != "172.18.0.2/16" || !slices.Equal(n.search, []string{"abc.cx.internal.cloudapp.net"}) {
			t.Errorf("%s: learned resolver %q, address %s, search %q", c.engine, n.resolver, n.addr, n.search)
		}
	}
}
