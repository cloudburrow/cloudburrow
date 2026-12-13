package redisadmin

import (
	"bufio"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	memorystorepb "cloud.google.com/go/memorystore/apiv1/memorystorepb"
	clusterpb "cloud.google.com/go/redis/cluster/apiv1/clusterpb"
)

// nameServer is a node's server that answers each line with its name.
func nameServer(t *testing.T, name string) (addr string, stop func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var conns []net.Conn
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			conns = append(conns, c)
			go func() {
				sc := bufio.NewScanner(c)
				for sc.Scan() {
					if _, err := c.Write([]byte(name + "\n")); err != nil {
						return
					}
				}
			}()
		}
	}()
	stopped := false
	stop = func() {
		if stopped {
			return
		}
		stopped = true
		_ = ln.Close()
		<-done
		for _, c := range conns {
			_ = c.Close()
		}
	}
	t.Cleanup(stop)
	return ln.Addr().String(), stop
}

// reconnecting is a client of an address that dials it again when its
// connection fails, as a cluster client does its seed address.
type reconnecting struct {
	addr string
	c    net.Conn
	r    *bufio.Reader
}

func (rc *reconnecting) ask() (string, error) {
	var last error
	for i := 0; i < 50; i++ {
		if rc.c == nil {
			c, err := net.DialTimeout("tcp", rc.addr, time.Second)
			if err != nil {
				last = err
				time.Sleep(20 * time.Millisecond)
				continue
			}
			rc.c, rc.r = c, bufio.NewReader(c)
		}
		_ = rc.c.SetDeadline(time.Now().Add(time.Second))
		if _, err := rc.c.Write([]byte("CLUSTER SLOTS\n")); err == nil {
			if line, err := rc.r.ReadString('\n'); err == nil {
				return strings.TrimSpace(line), nil
			} else {
				last = err
			}
		} else {
			last = err
		}
		_ = rc.c.Close()
		rc.c = nil
		time.Sleep(20 * time.Millisecond)
	}
	return "", last
}

// TestClusterDiscoveryEndpointFixed2746 (#2746): a Redis cluster's
// discovery endpoint is an address of its own, not a node's, that stays
// the same when every node is replaced (as a node type change, a
// maintenance event or a failover replaces them) and carries each new
// connection to a node that serves then; a client opened on it before the
// replacement reaches the new nodes through it after. The PSC connection
// and the discovery endpoint name the same address. Its port is kept with
// the cluster and bound again after a restart of CloudBurrow; a node that
// does not answer is passed over for the next.
func TestClusterDiscoveryEndpointFixed2746(t *testing.T) {
	oldAddr, stopOld := nameServer(t, "old")
	const name = "projects/p/locations/us-central1/clusters/c"
	r := &clusterRecord{Name: name, UID: "0123456789abcdef", ShardCount: 1, state: clusterpb.Cluster_ACTIVE, pendingReplicas: -1,
		PscConfigs: []string{"projects/p/global/networks/default"},
		Nodes:      []*clusterNode{{Server: "rc-0", Primary: true, addr: oldAddr}}}
	c := &clusters{byName: map[string]*clusterRecord{name: r}, busy: map[string]string{}}
	c.api = NewServer(Instance{Project: "p"}, nil)
	t.Cleanup(c.closeAllDiscovery)

	endpointOf := func() string {
		t.Helper()
		c.mu.Lock()
		out := c.render(r)
		c.mu.Unlock()
		eps := out.GetDiscoveryEndpoints()
		if len(eps) != 1 {
			t.Fatalf("discovery_endpoints = %v", eps)
		}
		addr := net.JoinHostPort(eps[0].GetAddress(), strconv.Itoa(int(eps[0].GetPort())))
		if pc := out.GetPscConnections(); len(pc) != 1 || pc[0].GetAddress() != eps[0].GetAddress() {
			t.Errorf("psc_connections = %v; want the discovery endpoint's address %s", pc, eps[0].GetAddress())
		}
		return addr
	}
	disc := endpointOf()
	if disc == oldAddr {
		t.Fatalf("the discovery endpoint is the node's own address %s", disc)
	}
	if _, ps, _ := net.SplitHostPort(disc); strconv.Itoa(r.DiscoveryPort) != ps {
		t.Errorf("DiscoveryPort = %d; the endpoint is %s", r.DiscoveryPort, disc)
	}
	client := &reconnecting{addr: disc}
	if got, err := client.ask(); err != nil || got != "old" {
		t.Fatalf("through the discovery endpoint before the replacement: %q, %v", got, err)
	}

	// Every node replaced: the new one joins, the old one goes.
	newAddr, _ := nameServer(t, "new")
	c.mu.Lock()
	r.Nodes = []*clusterNode{{Server: "rc-1", Primary: true, addr: newAddr}}
	c.mu.Unlock()
	stopOld()
	if got := endpointOf(); got != disc {
		t.Errorf("after the replacement the discovery endpoint is %s, was %s", got, disc)
	}
	if got, err := client.ask(); err != nil || got != "new" {
		t.Fatalf("the client opened before the replacement, after it: %q, %v; want the new node", got, err)
	}

	// A node that does not answer is passed over: a dead primary listed
	// first, the replica answers.
	deadAddr, stopDead := nameServer(t, "dead")
	stopDead()
	c.mu.Lock()
	r.Nodes = []*clusterNode{{Server: "rc-2", Primary: true, addr: deadAddr}, {Server: "rc-1", addr: newAddr}}
	c.mu.Unlock()
	for i := 0; i < 3; i++ {
		if got, err := (&reconnecting{addr: disc}).ask(); err != nil || got != "new" {
			t.Fatalf("with a primary that does not answer: %q, %v", got, err)
		}
	}

	// A restart of CloudBurrow: the endpoint is bound again at the port
	// the cluster kept.
	c.closeAllDiscovery()
	kept := r.DiscoveryPort
	r2 := &clusterRecord{Name: name, UID: r.UID, ShardCount: 1, state: clusterpb.Cluster_ACTIVE, pendingReplicas: -1,
		DiscoveryPort: kept, Nodes: []*clusterNode{{Server: "rc-1", Primary: true, addr: newAddr}}}
	c2 := &clusters{byName: map[string]*clusterRecord{name: r2}, busy: map[string]string{}, api: c.api}
	t.Cleanup(c2.closeAllDiscovery)
	c2.syncDiscovery()
	c2.mu.Lock()
	out := c2.render(r2)
	c2.mu.Unlock()
	if ep := out.GetDiscoveryEndpoints(); len(ep) != 1 || net.JoinHostPort(ep[0].GetAddress(), strconv.Itoa(int(ep[0].GetPort()))) != disc {
		t.Errorf("after a restart discovery_endpoints = %v, want %s", ep, disc)
	}
	if got, err := client.ask(); err != nil || got != "new" {
		t.Fatalf("the client, after a restart: %q, %v", got, err)
	}

	// Deleted: the endpoint closes.
	c2.mu.Lock()
	delete(c2.byName, name)
	c2.mu.Unlock()
	c2.syncDiscovery()
	if conn, err := net.DialTimeout("tcp", disc, time.Second); err == nil {
		_ = conn.Close()
		t.Errorf("the deleted cluster's discovery endpoint %s still accepts", disc)
	}
}

// TestValkeyDiscoveryEndpointFixed2746 (#2746): a CLUSTER mode Valkey
// instance's discovery endpoint and its discovery PSC auto connection are
// the instance's own address, the same when its nodes are replaced; a
// CLUSTER_DISABLED instance has none.
func TestValkeyDiscoveryEndpointFixed2746(t *testing.T) {
	oldAddr, stopOld := nameServer(t, "old")
	const name = "projects/p/locations/us-central1/instances/v"
	r := &clusterRecord{Name: name, UID: "0123456789abcdef", ShardCount: 1, state: clusterpb.Cluster_ACTIVE, pendingReplicas: -1,
		Valkey: &valkeyFields{Mode: "CLUSTER", Networks: []valkeyNetwork{{Network: "projects/p/global/networks/default", Project: "p"}}},
		Nodes:  []*clusterNode{{Server: "vk-0", Primary: true, addr: oldAddr}}}
	c := &clusters{valkey: true, byName: map[string]*clusterRecord{name: r}, busy: map[string]string{}}
	c.api = NewServer(Instance{Project: "p"}, nil)
	t.Cleanup(c.closeAllDiscovery)
	addrs := func() (string, string) {
		t.Helper()
		c.mu.Lock()
		out := c.renderValkey(r)
		c.mu.Unlock()
		eps := out.GetDiscoveryEndpoints()
		if len(eps) != 1 {
			t.Fatalf("discovery_endpoints = %v", eps)
		}
		pac := ""
		for _, p := range out.GetPscAutoConnections() {
			if p.GetConnectionType() == memorystorepb.ConnectionType_CONNECTION_TYPE_DISCOVERY {
				pac = net.JoinHostPort(p.GetIpAddress(), strconv.Itoa(int(p.GetPort())))
			}
		}
		return net.JoinHostPort(eps[0].GetAddress(), strconv.Itoa(int(eps[0].GetPort()))), pac
	}
	disc, pac := addrs()
	if disc == oldAddr || pac != disc {
		t.Fatalf("discovery endpoint %s, PSC auto connection %s; want one address that is not the node's %s", disc, pac, oldAddr)
	}
	client := &reconnecting{addr: disc}
	if got, err := client.ask(); err != nil || got != "old" {
		t.Fatalf("before the replacement: %q, %v", got, err)
	}
	newAddr, _ := nameServer(t, "new")
	c.mu.Lock()
	r.Nodes = []*clusterNode{{Server: "vk-1", Primary: true, addr: newAddr}}
	c.mu.Unlock()
	stopOld()
	if d, p := addrs(); d != disc || p != disc {
		t.Errorf("after the replacement: discovery endpoint %s, PSC auto connection %s; want %s", d, p, disc)
	}
	if got, err := client.ask(); err != nil || got != "new" {
		t.Fatalf("the client opened before the replacement, after it: %q, %v", got, err)
	}

	r.Valkey.Mode = "CLUSTER_DISABLED"
	c.mu.Lock()
	if a := c.discoveryAddr(r); a != "" {
		t.Errorf("a CLUSTER_DISABLED instance's discovery endpoint = %q, want none", a)
	}
	c.mu.Unlock()
}
