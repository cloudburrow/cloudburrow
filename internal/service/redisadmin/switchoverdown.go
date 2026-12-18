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
// the instance that switchover promotes. CLUSTER mode (crossclusterlink.go)
// is not covered here (#3175).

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
	if former == nil || !former.standalone() || snaps[former] == nil {
		return nil
	}
	why := c.unavailable(ctx, snaps[former])
	if why == "" {
		return nil
	}
	log.Printf("memorystore: %s: the former primary instance is unavailable (%s); the switchover goes ahead without writing to its nodes, and it rejoins as a secondary once it serves", former.Name, why)
	return former
}

// rejoinHeld starts a rejoin of each idle, ACTIVE former primary still to
// rejoin that no rejoin is probing.
func (c *clusters) rejoinHeld(ctx context.Context) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for name, r := range c.byName {
		if !r.rejoinPending() || c.rejoining[name] || r.state != clusterpb.Cluster_ACTIVE {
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
	// The probe runs unmarked: a down instance is probed every check.
	pctx, cancel := context.WithTimeout(ctx, rejoinProbe)
	err := c.ping(pctx, &snap, n)
	cancel()
	if err != nil {
		return
	}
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
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.busy[name] == rejoinOp {
		delete(c.busy, name)
	}
	if err != nil {
		log.Printf("memorystore: %s: rejoin as a secondary of %s: %v; trying again", name, pname, err)
		return
	}
	if r = c.byName[name]; r != nil && r.rejoinPending() && r.cir().Primary.Name == pname {
		r.cir().Rejoin = false
		_ = c.save(r)
		c.unfence(r)
		c.openEndpoints(r)
	}
	log.Printf("memorystore: %s: rejoined as a secondary of %s after %v", name, pname, time.Since(start).Round(time.Millisecond))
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
