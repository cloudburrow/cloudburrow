package redisadmin

import (
	"bufio"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	clusterpb "cloud.google.com/go/redis/cluster/apiv1/clusterpb"
)

// closer is a down node's host tunnel: it accepts each connection and
// closes it at once (netfwd's ResetWhileDown), so a dial to it succeeds.
func closer(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	return ln.Addr().String()
}

// TestClusterDiscoveryPassesOverDownNode3193 (#3193): a cluster-mode
// instance's discovery endpoint, while the first shard's primary is down
// (its tunnel accepts and closes each connection), carries a new
// connection to a node that serves: the health check found the primary
// not serving, so it is tried last. Once it serves again it is first
// again.
func TestClusterDiscoveryPassesOverDownNode3193(t *testing.T) {
	down := closer(t)
	s1, _ := nameServer(t, "shard1")
	r1, _ := nameServer(t, "replica1")
	const name = "projects/p/locations/us-central1/clusters/c3193"
	r := &clusterRecord{Name: name, UID: "0123456789abcdef", ShardCount: 2, state: clusterpb.Cluster_ACTIVE, pendingReplicas: -1,
		Nodes: []*clusterNode{
			{Server: "rc-0", Shard: 0, Primary: true, addr: down},
			{Server: "rc-1", Shard: 1, Primary: true, addr: s1},
			{Server: "rc-2", Shard: 1, addr: r1},
		}}
	c := &clusters{byName: map[string]*clusterRecord{name: r}, busy: map[string]string{}}
	c.api = NewServer(Instance{Project: "p"}, nil)
	t.Cleanup(c.closeAllDiscovery)
	c.mu.Lock()
	addr := c.discoveryAddr(r)
	c.mu.Unlock()
	if addr == "" {
		t.Fatal("no discovery endpoint")
	}
	ask := func() (string, error) {
		conn, err := net.DialTimeout("tcp", addr, time.Second)
		if err != nil {
			return "", err
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
		if _, err := conn.Write([]byte("CLUSTER SLOTS\n")); err != nil {
			return "", err
		}
		line, err := bufio.NewReader(conn).ReadString('\n')
		return strings.TrimSpace(line), err
	}
	// Before the check finds it down, the connection goes to it and ends.
	if got, err := ask(); err == nil {
		t.Fatalf("the down primary's tunnel answered %q", got)
	}
	c.noteServing(name, map[string]bool{"rc-0": true})
	if got := fmt.Sprint(c.discoveryUps(name)); got != fmt.Sprint([]string{s1, r1, down}) {
		t.Errorf("discoveryUps %s; want shard 1's primary, its replica, then the down primary", got)
	}
	for i := 0; i < 3; i++ {
		if got, err := ask(); err != nil || got != "shard1" {
			t.Fatalf("a new connection through the discovery endpoint with shard 0's primary down: %q, %v; want shard1", got, err)
		}
	}
	// Shard 1's primary down too: its replica.
	c.noteServing(name, map[string]bool{"rc-0": true, "rc-1": true})
	if got, err := ask(); err != nil || got != "replica1" {
		t.Errorf("with both primaries down: %q, %v; want replica1", got, err)
	}
	// Every node serves again: the first shard's primary first, as before.
	c.noteServing(name, map[string]bool{})
	if got := fmt.Sprint(c.discoveryUps(name)); got != fmt.Sprint([]string{down, s1, r1}) {
		t.Errorf("discoveryUps %s with every node serving; want the primaries by shard, then the replica", got)
	}
}

// TestClusterCheckNotesUnserving3193: the health check notes a node that
// does not answer, and one that answers with a new identity, as not
// serving, from its first such check (not failAfter checks: a connection
// is not sent to it meanwhile), and a node answering as itself again as
// serving; the discovery endpoint's order follows.
func TestClusterCheckNotesUnserving3193(t *testing.T) {
	d := newCCCluster(t, "", even)
	captureLog(t)
	d.check()
	order := func() []string {
		var out []string
		for _, a := range d.c.discoveryUps(d.name) {
			for _, s := range d.servers {
				if d.f.node(s).addr == a {
					out = append(out, s)
				}
			}
		}
		return out
	}
	primaries := fmt.Sprint([]string{d.servers[0], d.servers[2], d.servers[1], d.servers[3]})
	if got := fmt.Sprint(order()); got != primaries {
		t.Fatalf("healthy: %s; want %s", got, primaries)
	}
	d.f.setDown(true, d.servers[0])
	d.c.checkCluster(t.Context(), d.name, d.hs, 0)
	if got, want := fmt.Sprint(order()), fmt.Sprint([]string{d.servers[2], d.servers[1], d.servers[3], d.servers[0]}); got != want {
		t.Errorf("shard 0's primary down one check: %s; want %s", got, want)
	}
	d.f.setDown(false, d.servers[0])
	d.c.checkCluster(t.Context(), d.name, d.hs, 0)
	if got := fmt.Sprint(order()); got != primaries {
		t.Errorf("serving again: %s; want %s", got, primaries)
	}
	// A node started again with a new identity, not yet rejoined.
	d.f.restart(d.servers[2])
	d.c.checkCluster(t.Context(), d.name, d.hs, 0)
	if got, want := fmt.Sprint(order()), fmt.Sprint([]string{d.servers[0], d.servers[1], d.servers[3], d.servers[2]}); got != want {
		t.Errorf("shard 1's primary started again: %s; want %s", got, want)
	}
}

// TestClusterUnservingForgotten3193: a deleted cluster's notes go with
// its discovery endpoint.
func TestClusterUnservingForgotten3193(t *testing.T) {
	const name = "projects/p/locations/us-central1/clusters/gone"
	c := &clusters{byName: map[string]*clusterRecord{name: {Name: name}}, busy: map[string]string{}}
	c.noteServing(name, map[string]bool{"x": true})
	c.mu.Lock()
	delete(c.byName, name)
	c.closeDiscovery(name)
	_, kept := c.unserving[name]
	c.mu.Unlock()
	if kept {
		t.Error("a deleted cluster's notes were kept")
	}
	c.noteServing(name, map[string]bool{"x": true})
	if _, kept := c.unserving[name]; kept {
		t.Error("notes kept of a cluster that is gone")
	}
}
