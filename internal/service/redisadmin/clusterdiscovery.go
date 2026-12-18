package redisadmin

import (
	"log"
	"net"
	"sort"
	"strconv"

	"cloud.google.com/go/redis/cluster/apiv1/clusterpb"
)

// A cluster's discovery endpoint (#2746), a Redis cluster's and a
// CLUSTER mode Valkey instance's: an address of its own, fixed for the
// cluster's life, as Google's is. "Your cluster's discovery endpoint
// remains unchanged throughout the lifecycle of the cluster instance, even
// during maintenance, or by any other action you take such as scaling in
// or out or changing replica counts"
// (https://docs.cloud.google.com/memorystore/docs/cluster/cluster-node-specification,
// "Discovery endpoint"; Valkey's "Your instance's discovery endpoint
// remains unchanged throughout the lifecycle of the instance",
// https://docs.cloud.google.com/memorystore/docs/valkey/instance-node-specification;
// both re-read 2026-12-12). It is one of the two addresses each network's
// Private Service Connect endpoints reserve, "the primary network address
// that your application uses to connect to your cluster"
// (https://docs.cloud.google.com/memorystore/docs/cluster/networking).
//
// It was the first primary's own address, which moved whenever the nodes
// were replaced (a maintenance event, a maintenance version or node type
// change, a failover that replaces a node): a cluster client seeded with
// it lost the cluster once no node it knew answered. Now it is a listener
// of its own on the nodes' host, which carries each connection to a node
// that serves at that moment, read from the cluster's nodes as the
// connection comes in: the first shard's primary, as before, passing over
// one that does not answer for the other primaries, then the replicas. Any node answers CLUSTER SLOTS,
// CLUSTER SHARDS and CLUSTER NODES with the nodes as they are, so a client
// bootstraps from it, and finds the cluster again through it, as it does
// on Google. Its port is kept with the cluster (DiscoveryPort) and bound
// again after a restart of CloudBurrow (portrange.ListenKept), so the
// address outlives the nodes and the process.

// discoveryAddr is r's discovery endpoint's host address, opening the
// endpoint first if it is not open: "" while r has none (a CLUSTER_DISABLED
// instance; while its nodes form; while none serves). Call with mu held.
func (c *clusters) discoveryAddr(r *clusterRecord) string {
	if r.standalone() || r.state == clusterpb.Cluster_CREATING {
		return ""
	}
	if e := c.disc[r.Name]; e != nil {
		return e.Addr()
	}
	first := r.firstPrimary()
	if first == nil || first.addr == "" {
		return ""
	}
	host, _, err := net.SplitHostPort(first.addr)
	if err != nil {
		return ""
	}
	name := r.Name
	e, err := listenKept(host, r.DiscoveryPort, func() []string { return c.discoveryUps(name) })
	if err != nil {
		// The first primary's own address, as before #2746, until the
		// endpoint opens (tried again at each read and health check).
		if c.discFailed == nil {
			c.discFailed = map[string]bool{}
		}
		if !c.discFailed[name] {
			c.discFailed[name] = true
			log.Printf("memorystore: %s: open the discovery endpoint on %s: %v; the first primary's address serves meanwhile", name, host, err)
		}
		return first.addr
	}
	delete(c.discFailed, name)
	if c.disc == nil {
		c.disc = map[string]*endpoint{}
	}
	c.disc[name] = e
	if _, ps, err := net.SplitHostPort(e.Addr()); err == nil {
		if p, _ := strconv.Atoi(ps); p != r.DiscoveryPort {
			if r.DiscoveryPort != 0 {
				log.Printf("memorystore: %s: the discovery endpoint's port %d was taken; it is %d now", name, r.DiscoveryPort, p)
			}
			r.DiscoveryPort = p
			if err := c.save(r); err != nil {
				log.Printf("memorystore: %s: keep the discovery endpoint's port: %v", name, err)
			}
		}
	}
	return e.Addr()
}

// discoveryUps are the nodes of the cluster name that a connection to its
// discovery endpoint may go to: the primaries, by shard, then the
// replicas, each that has an address (none while the cluster is suspended,
// clustercmek.go); those the last health check found serving first, then
// the others in the same order (#3193).
//
// A node's address is its host tunnel, which keeps listening while the
// node's pod is gone and closes each connection it accepts then (netfwd's
// ResetWhileDown): the dial that carry makes succeeds, so it cannot pass
// over such a node by itself, and a new client given only the discovery
// endpoint got EOF while the first shard's primary was down, although the
// other shards served. GCP's discovery endpoint keeps giving the cluster's
// topology while a shard is down: "each shard is designed to fail
// independently" (ha-and-replicas). The health check (watchClusters) asks
// every node each healthEvery, so a node that stops answering is tried
// last from the next check on, and first again once it answers as itself.
func (c *clusters) discoveryUps(name string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	r := c.byName[name]
	if r == nil {
		return nil
	}
	down := c.unserving[name]
	nodes := append([]*clusterNode(nil), r.Nodes...)
	sort.SliceStable(nodes, func(i, j int) bool {
		if di, dj := down[nodes[i].Server], down[nodes[j].Server]; di != dj {
			return dj
		}
		if nodes[i].Primary != nodes[j].Primary {
			return nodes[i].Primary
		}
		return nodes[i].Shard < nodes[j].Shard
	})
	var ups []string
	for _, n := range nodes {
		if n.addr != "" {
			ups = append(ups, n.addr)
		}
	}
	return ups
}

// noteServing keeps what a health check of the cluster name found of its
// nodes: servers that do not serve (#3193).
func (c *clusters) noteServing(name string, unserving map[string]bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.byName[name]; !ok {
		return
	}
	if c.unserving == nil {
		c.unserving = map[string]map[string]bool{}
	}
	c.unserving[name] = unserving
}

// closeDiscovery closes the discovery endpoint of the cluster name, which
// is gone. Call with mu held.
func (c *clusters) closeDiscovery(name string) {
	delete(c.discFailed, name)
	delete(c.unserving, name)
	if e := c.disc[name]; e != nil {
		e.close()
		delete(c.disc, name)
	}
}

// syncDiscovery opens the discovery endpoint of every cluster-mode cluster
// whose nodes serve (one formed again after a restart of CloudBurrow
// before anything reads it), and closes those of clusters that are gone.
func (c *clusters) syncDiscovery() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for name := range c.disc {
		if _, ok := c.byName[name]; !ok {
			c.closeDiscovery(name)
		}
	}
	for _, r := range c.byName {
		c.discoveryAddr(r)
	}
}

// closeAllDiscovery closes every discovery endpoint, as CloudBurrow stops.
func (c *clusters) closeAllDiscovery() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for name := range c.disc {
		c.closeDiscovery(name)
	}
}

// discoveryNode is the node a migration source at addr is, when addr is
// one of c's discovery endpoints: its cluster's first primary. Call with
// mu held.
func (c *clusters) discoveryNode(addr string) *clusterNode {
	for name, e := range c.disc {
		if e.Addr() == addr {
			if r := c.byName[name]; r != nil {
				return r.firstPrimary()
			}
		}
	}
	return nil
}
