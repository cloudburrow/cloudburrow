package redisadmin

import (
	"context"
	"log"
	"strconv"
	"time"

	redispb "cloud.google.com/go/redis/apiv1/redispb"
)

// Automatic failover (#1412). Memorystore fails a Standard tier instance
// over on its own when its primary fails: "If the primary instance fails,
// then the instance fails over automatically to a replica ... a healthy
// replica with the least replication lag", dropping the connections to
// the primary endpoint, which then reaches the new primary. Acknowledged
// writes the replicas had not received are lost, as replication is
// asynchronous: there is no data protection mode to choose, so it is
// FailoverInstance's FORCE_DATA_LOSS, the primary being unable to answer.
//
// The health check is a call to the primary's server, every
// healthEvery: INFO replication through its tunnel. The primary has
// failed once it has not answered as a primary (role:master) for
// failAfter checks in a row: its pod is gone or not Ready, or it was
// started again and came back a replica (haNodeSpec). Google documents
// no detection window; the instance is REPAIRING while it fails over, as
// Memorystore reports an automated repair, and READY after.

// healthEvery is how often the primaries are checked; failAfter is how
// many failed checks in a row fail one over.
var (
	healthEvery = time.Second
	failAfter   = 3
)

// autoFailover is busy's marker of an automatic failover: an operation
// no caller started, which holds off the caller's own.
const autoFailover = "automatic failover"

// watch checks every Standard tier instance's primary until ctx ends.
func (c *instances) watch(ctx context.Context, every time.Duration) {
	failed := map[string]int{}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		c.rotateDue()
		c.maintenanceDue()
		for _, name := range c.checkPrimaries(ctx, failed, every) {
			delete(failed, name)
			c.autoFailover(ctx, name)
		}
		c.followPrimaries(ctx, every)
	}
}

// checkPrimaries counts the failed checks of each READY Standard tier
// instance's primary in failed, and returns the instances whose primary
// failed failAfter in a row.
func (c *instances) checkPrimaries(ctx context.Context, failed map[string]int, every time.Duration) []string {
	type target struct{ name, addr, auth, ca string }
	var ts []target
	c.mu.Lock()
	for name, r := range c.byID {
		if _, pending := c.busy[name]; !r.ha() || pending || r.state != redispb.Instance_READY || r.nodeAddrs[r.Primary] == "" {
			delete(failed, name)
			continue
		}
		ts = append(ts, target{name, r.nodeAddrs[r.Primary], r.AuthString, r.caPEM()})
	}
	c.mu.Unlock()
	var out []string
	for _, tg := range ts {
		healthy := false
		if rp, err := c.replicator(tg.addr, tg.auth, tg.ca); err == nil {
			cctx, cancel := context.WithTimeout(ctx, every)
			st, err := rp.Replication(cctx)
			cancel()
			healthy = err == nil && st.Primary
		}
		if healthy {
			delete(failed, tg.name)
			continue
		}
		if failed[tg.name]++; failed[tg.name] >= failAfter {
			out = append(out, tg.name)
		}
	}
	return out
}

// autoFailover promotes the replica of name with the most of its failed
// primary's data, as FailoverInstance with FORCE_DATA_LOSS does.
func (c *instances) autoFailover(ctx context.Context, name string) {
	rs, err := c.replicaSet()
	if err != nil {
		return
	}
	c.mu.Lock()
	r, ok := c.byID[name]
	if _, pending := c.busy[name]; !ok || pending || r.state != redispb.Instance_READY {
		c.mu.Unlock()
		return
	}
	c.busy[name] = autoFailover
	r.state, r.message = redispb.Instance_REPAIRING, "automatic failover: the primary node-"+strconv.Itoa(r.Primary)+" failed its health checks"
	from := *r
	from.Nodes = append([]int(nil), r.Nodes...)
	addrs := map[int]string{}
	for k, v := range r.nodeAddrs {
		addrs[k] = v
	}
	c.mu.Unlock()
	log.Printf("memorystore: %s: the primary node-%d failed %d health checks; failing over", name, from.Primary, failAfter)
	fctx, cancel := context.WithTimeout(ctx, haWait)
	err = c.failover(fctx, rs, &from, addrs, redispb.FailoverInstanceRequest_FORCE_DATA_LOSS)
	cancel()
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.busy, name)
	r, ok = c.byID[name]
	if !ok {
		return
	}
	r.state, r.message = redispb.Instance_READY, ""
	if err != nil {
		// No replica answers either: the next checks try again.
		log.Printf("memorystore: %s: automatic failover: %v", name, err)
		return
	}
	log.Printf("memorystore: %s: automatic failover promoted node-%d", name, r.Primary)
}

// follow has followPrimaries see the replicas of r through to its new
// primary for followFor, by the wall clock: the pods' grace period and
// the servers' timeouts are, not the Memorystore clock (clock:advance).
// Call with mu held, after a failover.
func (c *instances) follow(r *record) {
	if c.behind == nil {
		c.behind = map[string]time.Time{}
	}
	c.behind[r.Name] = time.Now().Add(followFor)
}

// followFor is how long followPrimaries sees an instance's replicas
// through to its new primary after a failover: past the old primary's
// pod's grace period (30 seconds), by which its pod is gone and the
// node's tunnel reaches the pod that started again.
var followFor = 3 * time.Minute

// followPrimaries makes each replica of an instance that failed over in
// the last followFor a replica of its new primary whenever its link to
// it is down.
//
// Failover points every replica at the new primary (wire), but the failed
// old primary's node may not hear it. Deleting its pod has its ReplicaSet
// start the next one at once, beside the old one still stopping, as a
// replica of the instance's Service (haNodeSpec), which still selects the
// old pod. A stopping Valkey or Redis primary waits up to 10 seconds for
// its replicas first, so the new server asks the stopping one for a full
// resynchronization, which never comes, and waits repl-timeout, 60
// seconds, before it tries again (main run 47394547755: "the old
// primary's node replicates the new primary: not within a minute");
// meanwhile the node's tunnel still reaches the stopping pod, or none, so
// wire's REPLICAOF misses the new one. Memorystore's failed node rejoins
// as a replica of the new primary. REPLICAOF with the new primary's
// address ends that wait at once. Every replica is checked for the whole
// window, not until it first answers as a replica of the new primary: the
// stopping pod answers through the tunnel before the new one does. A
// replica given that address already is left alone, as REPLICAOF would be
// a no-op to it, mid-sync or not.
func (c *instances) followPrimaries(ctx context.Context, every time.Duration) {
	type job struct {
		addr, auth, ca, host string
		port                 int
	}
	c.mu.Lock()
	if len(c.behind) == 0 {
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()
	rs, err := c.replicaSet()
	if err != nil {
		return
	}
	now := time.Now()
	var jobs []job
	c.mu.Lock()
	for name, until := range c.behind {
		r, ok := c.byID[name]
		if !ok || !r.ha() || now.After(until) {
			delete(c.behind, name)
			continue
		}
		if _, pending := c.busy[name]; pending || r.state != redispb.Instance_READY {
			continue
		}
		host, port := r.clusterAddr(rs, nodeServer(r.Server, r.Primary))
		for _, n := range r.replicas() {
			if a := r.nodeAddrs[n]; a != "" {
				jobs = append(jobs, job{a, r.AuthString, r.caPEM(), host, port})
			}
		}
	}
	c.mu.Unlock()
	for _, j := range jobs {
		c.followPrimary(ctx, j.addr, j.auth, j.ca, j.host, j.port, every)
	}
}

// followPrimary has the node at addr replicate host:port unless it does
// already. One that replicates another address, the instance's Service,
// may be waiting on the stopping old primary, or linked to it, which it
// would not leave before repl-timeout either. A node that does not answer
// is left for the next check.
func (c *instances) followPrimary(ctx context.Context, addr, auth, ca, host string, port int, every time.Duration) {
	rp, err := c.replicator(addr, auth, ca)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, every)
	defer cancel()
	st, err := rp.Replication(ctx)
	if err != nil || (!st.Primary && st.PrimaryHost == host && st.PrimaryPort == port) {
		return
	}
	_ = rp.ReplicaOf(ctx, host, port)
}
