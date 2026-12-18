package redisadmin

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	clusterpb "cloud.google.com/go/redis/cluster/apiv1/clusterpb"
)

// A switchover of cross-instance replication while the primary instance is
// unavailable (#3167). Google's About cross-region replication page
// (https://docs.cloud.google.com/memorystore/docs/valkey/about-cross-region-replication,
// read 2026-12-18) says: "You can perform a switchover to promote a
// secondary instance, even if the primary instance isn't available because
// of an outage. When the outage is resolved, the unavailable primary
// instance becomes a secondary instance." The switchover's request names
// the former primary among secondary_instances, and the page documents no
// other state for it, so the API reports it a SECONDARY of the promoted
// instance from the switchover on, as after any switchover.
//
// So a switchover of a CLUSTER_DISABLED instance first asks every node of
// the former primary instance for a PING (unavailable). When none answers,
// the instance is unavailable: the switchover writes nothing to its nodes
// (neither its peers' CAs nor the REPLICAOF of the new primary), logs that
// it skipped them, promotes the secondary and records the new membership,
// marking the former primary to rejoin (cirConfig.Rejoin). Its endpoints
// carry no connections while it is marked: a node that starts again serves
// as a primary, empty or from its files, and a write to it would be lost
// when it rejoins. The health check's loop (watchStandalone) probes each
// marked instance's primary node; once it answers, the rejoin gives its
// nodes the members' CAs, makes its replicas replicate its primary node and
// its primary node replicate the new primary, as a switchover does to a
// former primary that serves, and clears the mark. A former primary of
// which any node answers is waited for node by node, up to nodeBackWait, as
// before (#3165): it is not unavailable, only restarting.
//
// A former primary still marked that is detached while unavailable is
// detached without writes to its nodes: they were never linked to the new
// primary. One still marked and unavailable at a later switchover, among
// the other secondaries, is skipped as well and stays marked, to rejoin
// the instance that switchover promotes.
//
// CLUSTER mode (#3175), a Memorystore for Valkey instance's or a Redis
// cluster's (Google's Redis Cluster page has the same words of a "primary
// cluster"): the switchover refuses the writes of no node of the
// unavailable former primary (setWrites) and starts no replication link
// into it (relinkClusters), and marks it as above. The cluster-mode health
// check (watchClusters) leaves a marked instance alone, and probes it: once
// every node answers, its rejoin asks each node its ID. A node's cluster
// configuration is not kept across a start of its pod (cluster.go), so
// nodes that started again have new identities and no slots, and refuse
// every key (CLUSTERDOWN) until then: they are emptied, reset (CLUSTER
// RESET HARD) and formed again as at a create, their ACL users refusing
// writes as a secondary's. Then the secondary's own path links it
// (linkSecondary): its slots placed as its new primary's ("Primary and
// secondary instances have the same number of shards and slot
// assignments"), writes refused, and each shard fed from the new primary's
// shard of the same slots. A former primary whose nodes kept their
// identities (unreachable, never restarted) is linked without forming.

// rejoinOp marks an instance busy while it rejoins.
const rejoinOp = "rejoin as a secondary"

// rejoinProbe bounds each PING of a node of a former primary that may be
// unavailable.
var rejoinProbe = 3 * time.Second

// rejoinPending is whether r is a former primary still to rejoin its
// cross-instance replication as a secondary.
func (r *clusterRecord) rejoinPending() bool {
	x := r.cir()
	return x != nil && x.Rejoin && x.Primary != nil
}

// unavailable is why none of r's nodes answers a PING, or "" when one does
// (or r has none).
func (c *clusters) unavailable(ctx context.Context, r *clusterRecord) string {
	var why []string
	for _, n := range r.Nodes {
		pctx, cancel := context.WithTimeout(ctx, rejoinProbe)
		err := c.ping(pctx, r, n)
		cancel()
		if err == nil {
			return ""
		}
		why = append(why, fmt.Sprintf("node %s: %v", n.Server, err))
	}
	return strings.Join(why, "; ")
}

// heldFormer is former, a switchover's former primary instance, when none
// of its nodes answers, so the switchover goes ahead without it; else nil.
func (c *clusters) heldFormer(ctx context.Context, former *clusterRecord, snaps map[*clusterRecord]*clusterRecord) *clusterRecord {
	if former == nil || snaps[former] == nil {
		return nil
	}
	why := c.unavailable(ctx, snaps[former])
	if why == "" {
		return nil
	}
	log.Printf("memorystore: %s: the former primary instance is unavailable (%s); the switchover goes ahead without writing to its nodes, and it rejoins as a secondary once it serves", former.Name, why)
	return former
}

// skipUnavailable is which members a switchover or detach of r skips, and
// which of those it leaves to rejoin the primary afterwards (held): the
// switchover's former primary instance, former, when unavailable, and any
// former primary still to rejoin that is unavailable. One that is detached
// (r, or among unlink) has nothing to undo: it was never linked.
func (c *clusters) skipUnavailable(ctx context.Context, r, former *clusterRecord, snaps map[*clusterRecord]*clusterRecord, unlink, link []*clusterRecord) (map[*clusterRecord]bool, []*clusterRecord) {
	skip := map[*clusterRecord]bool{}
	var held []*clusterRecord
	if h := c.heldFormer(ctx, former, snaps); h != nil {
		skip[h], held = true, append(held, h)
	}
	for _, x := range append(append([]*clusterRecord(nil), unlink...), link...) {
		// A former primary still to rejoin, while it is unavailable:
		// never linked, it has nothing to undo when it is detached, and a
		// later switchover leaves it to rejoin the new primary.
		if !x.rejoinPending() || skip[x] {
			continue
		}
		if why := c.unavailable(ctx, snaps[x]); why != "" {
			log.Printf("memorystore: %s: %s, a former primary still to rejoin, is unavailable (%s): its nodes are not written to", r.Name, x.Name, why)
			skip[x] = true
			if x != r && !contains(unlink, x) {
				held = append(held, x)
			}
		}
	}
	return skip, held
}

// markHeld marks each of held, skipped by r's switchover or detach, to
// rejoin primary once it serves. Call with mu held, after setMembership.
func (c *clusters) markHeld(r, primary *clusterRecord, held []*clusterRecord) {
	for _, h := range held {
		// GCP: "When the outage is resolved, the unavailable primary
		// instance becomes a secondary instance"
		// (about-cross-region-replication).
		h.cir().Rejoin = true
		_ = c.save(h)
		if h.standalone() {
			c.openEndpoints(h)
		}
		log.Printf("memorystore: %s: switchover done without the unavailable former primary %s; it becomes a secondary of %s once it serves again", r.Name, h.Name, primary.Name)
	}
}

// rejoinHeld starts a rejoin of each idle, ACTIVE former primary still to
// rejoin that no rejoin is probing: the CLUSTER_DISABLED ones (standalone,
// watchStandalone's) or the cluster-mode ones (watchClusters').
func (c *clusters) rejoinHeld(ctx context.Context, standalone bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for name, r := range c.byName {
		if !r.rejoinPending() || r.standalone() != standalone || c.rejoining[name] || r.state != clusterpb.Cluster_ACTIVE {
			continue
		}
		if _, pending := c.busy[name]; pending {
			continue
		}
		if c.rejoining == nil {
			c.rejoining = map[string]bool{}
		}
		c.rejoining[name] = true
		go c.rejoinFormer(ctx, name)
	}
}

// rejoinFormer makes former primary name, once its primary node answers, a
// secondary of its primary instance, as a switchover makes a former
// primary that serves: its nodes trust the members' CAs, its replicas
// replicate its primary node, which replicates the primary instance's.
// The instance is busy while it relinks; a rejoin that fails is tried
// again by the next check.
func (c *clusters) rejoinFormer(ctx context.Context, name string) {
	defer func() {
		c.mu.Lock()
		delete(c.rejoining, name)
		c.mu.Unlock()
	}()
	c.mu.Lock()
	r := c.byName[name]
	if r == nil || !r.rejoinPending() {
		c.mu.Unlock()
		return
	}
	snap := *r
	snap.Nodes = append([]*clusterNode(nil), r.Nodes...)
	pname := r.cir().Primary.Name
	p := c.byName[pname]
	n := snap.firstPrimary()
	c.mu.Unlock()
	if p == nil || n == nil {
		return
	}
	// The probe runs unmarked: a down instance is probed every check. A
	// CLUSTER_DISABLED instance rejoins once its primary node answers; a
	// cluster-mode one once every node does, to be formed again.
	probe := []*clusterNode{n}
	if !snap.standalone() {
		probe = snap.Nodes
	}
	for _, x := range probe {
		pctx, cancel := context.WithTimeout(ctx, rejoinProbe)
		err := c.ping(pctx, &snap, x)
		cancel()
		if err != nil {
			return
		}
	}
	var err error
	c.mu.Lock()
	r = c.byName[name]
	_, pending := c.busy[name]
	if r == nil || !r.rejoinPending() || r.cir().Primary.Name != pname || pending || r.state != clusterpb.Cluster_ACTIVE {
		c.mu.Unlock()
		return
	}
	c.busy[name] = rejoinOp
	p = c.byName[pname]
	if p == nil {
		delete(c.busy, name)
		c.mu.Unlock()
		return
	}
	src := c.sourceOf(p)
	trust := r.peerCAs()
	c.mu.Unlock()
	log.Printf("memorystore: %s: the former primary serves again; rejoining as a secondary of %s", name, pname)
	start := time.Now()
	rctx, rcancel := context.WithTimeout(ctx, clusterWait)
	defer rcancel()
	if !snap.standalone() {
		err = c.rejoinCluster(rctx, &snap)
		c.endRejoin(name, pname, start, err)
		return
	}
	for _, x := range snap.Nodes {
		// Its replicas may start after its primary.
		if err == nil {
			err = c.serving(rctx, &snap, x)
		}
	}
	if err == nil {
		err = c.shareTrust(rctx, []*clusterRecord{&snap}, trust)
	}
	if err == nil && src.host == "" {
		err = fmt.Errorf("primary instance %s has no running primary", pname)
	}
	if err == nil {
		err = c.publish(rctx, src)
	}
	if err == nil {
		err = c.linkTo(rctx, &snap, src.host, src.port, src.password)
	}
	if err == nil {
		// A node whose pod started again serves as a primary.
		err = c.replicate(rctx, &snap, snap.Nodes, snap.Nodes)
	}
	c.endRejoin(name, pname, start, err)
}

// endRejoin ends former primary name's rejoin of pname, begun at start:
// its busy mark is cleared, and, when it succeeded, its rejoin mark.
func (c *clusters) endRejoin(name, pname string, start time.Time, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.busy[name] == rejoinOp {
		delete(c.busy, name)
	}
	if err != nil {
		log.Printf("memorystore: %s: rejoin as a secondary of %s: %v; trying again", name, pname, err)
		return
	}
	if r := c.byName[name]; r != nil && r.rejoinPending() && r.cir().Primary.Name == pname {
		r.cir().Rejoin = false
		_ = c.save(r)
		if r.standalone() {
			c.unfence(r)
			c.openEndpoints(r)
		}
	}
	log.Printf("memorystore: %s: rejoined as a secondary of %s after %v", name, pname, time.Since(start).Round(time.Millisecond))
}

// rejoinCluster makes snap, a cluster-mode former primary whose nodes all
// answer, a secondary of its primary instance: its nodes formed again when
// any started again with a new identity, then linked as any secondary is
// (linkSecondary).
func (c *clusters) rejoinCluster(ctx context.Context, snap *clusterRecord) error {
	var reborn []string
	for _, n := range snap.Nodes {
		cl := c.dial(n.addr, snap.password(), snap.TransitCA)
		id, err := cl.Do(ctx, "CLUSTER", "MYID")
		covered := clusterCovered(ctx, cl)
		cl.Close()
		if err != nil {
			return fmt.Errorf("CLUSTER MYID on node %s: %w", n.Server, err)
		}
		// A node with a new identity, or one a rejoin that failed left
		// out of a formed cluster (one that does not see every slot
		// served: with cluster-require-full-coverage no, #3188, a node
		// says ok without that).
		if fmt.Sprint(id) != n.id || !covered {
			reborn = append(reborn, n.Server)
		}
	}
	if len(reborn) > 0 {
		log.Printf("memorystore: %s: nodes %s started again with new identities or are not in a formed cluster; forming the cluster again", snap.Name, strings.Join(reborn, ", "))
		if err := c.reform(ctx, snap); err != nil {
			return fmt.Errorf("form the cluster again: %w", err)
		}
	}
	if c.rejoinLink != nil {
		return c.rejoinLink(ctx, snap.Name)
	}
	return c.linkSecondary(ctx, snap.Name)
}

// reform forms snap's nodes into a cluster again, as a create does, after
// emptying and resetting each: a former primary that is to replicate its
// new primary keeps none of its data, and a node that kept its identity
// forgets its slots and peers. startNodes sets each node's settings and
// ACL users again (a secondary's: writes refused) and its new ID.
func (c *clusters) reform(ctx context.Context, snap *clusterRecord) error {
	// FLUSHALL is a write: a node a failed rejoin already gave a
	// secondary's users refuses it. Writes are let through until
	// startNodes refuses them again, on nodes about to be emptied, or
	// started again without slots (CLUSTERDOWN), as alignSecondary does.
	open := *snap
	open.dropCIR()
	if err := c.setWrites(ctx, &open, open.Nodes, false); err != nil {
		return err
	}
	for _, n := range snap.Nodes {
		if err := c.do(ctx, snap, n, "FLUSHALL"); err != nil {
			return err
		}
		if err := c.do(ctx, snap, n, "CLUSTER", "RESET", "HARD"); err != nil {
			return err
		}
	}
	if err := c.startNodes(ctx, snap, snap.Nodes); err != nil {
		return err
	}
	return c.form(ctx, snap, snap.Nodes)
}

// contains is whether rs holds r.
func contains(rs []*clusterRecord, r *clusterRecord) bool {
	for _, x := range rs {
		if x == r {
			return true
		}
	}
	return false
}
