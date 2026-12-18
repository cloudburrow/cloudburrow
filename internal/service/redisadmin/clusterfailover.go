package redisadmin

import (
	"context"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"
	"time"

	clusterpb "cloud.google.com/go/redis/cluster/apiv1/clusterpb"
)

// Automatic failover in cluster mode (#1910): a Redis cluster's, and a
// Memorystore for Valkey instance's with cluster mode enabled. Google
// documents that when a shard's primary fails, "a replica is promoted to
// be the new primary" automatically, within seconds, and that the failed
// node is replaced, so the shard keeps its replica count
// (https://docs.cloud.google.com/memorystore/docs/cluster/ha-and-replicas,
// https://docs.cloud.google.com/memorystore/docs/valkey/ha-and-replicas).
//
// Valkey's own cluster failover cannot be relied on for this: a replica is
// promoted only with the votes of a majority of the primaries, so a
// cluster of one or two shards never fails over on its own. So each node
// is checked every healthEvery, CLUSTER MYID and ROLE through its tunnel,
// which follows its pod:
//
//   - a primary that has not answered failAfter checks in a row, or that
//     answers with an ID other than its own (its pod started again, empty,
//     with a new identity: a node's cluster configuration is not kept),
//     has failed. Unless one of its shard's replicas already answers as
//     the primary (Valkey failed it over itself), the replica with the
//     greatest replication offset is promoted with CLUSTER FAILOVER
//     TAKEOVER, which needs no votes; writes it had not received are lost,
//     as Google documents of asynchronous replication. The record's roles
//     follow, so discovery_endpoints (the first shard's primary) moves to
//     the promoted node.
//   - a node that answers with a new ID rejoins, once every node answers,
//     together with the others that did (rejoin): through a node that
//     kept its identity, it is made a replica of its shard's primary
//     (emptied and reset first: it syncs from the primary), or, in a shard
//     none of whose nodes kept its identity, the shard's primary again,
//     with the slots its old identity had and what it loaded from its
//     persistence (#3184).
//   - a shard none of whose nodes serves, while the shards still serving
//     are a minority of the primaries holding slots, has its slots
//     released on the nodes still serving, which then keep serving
//     (releaseDark, clusterminority.go, #3194).
//
// A node's own ID is the one it gave when CloudBurrow started it
// (startNodes asks CLUSTER MYID, and the checks begin only once every node
// has one), so a primary lost before the first check of its cluster, as
// a pod deleted the moment the cluster is ACTIVE, is found failed as any
// other: the checks do not wait for it to answer as itself first, which
// it never would again.
//
// Roles that changed without CloudBurrow (Valkey's own failover, a
// CLUSTER FAILOVER sent by a client) are taken into the record as found.

// nodeHealth is what the checks learned of one node.
type nodeHealth struct {
	// failed is how many checks in a row the node has not answered.
	failed int
	// reborn is the node's new ID, when it answered with one.
	reborn string
	// up is whether the node answered the last check (#3180).
	up bool
}

// watchClusters checks every cluster-mode cluster of c every every.
func (c *clusters) watchClusters(ctx context.Context, every time.Duration) {
	hs := map[string]map[string]*nodeHealth{}
	// running are the clusters being checked or repaired: each in a
	// goroutine of its own, so a cluster whose nodes time out never
	// delays another's checks.
	running := map[string]bool{}
	done := make(chan string, 16)
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			c.closeAllDiscovery()
			return
		case name := <-done:
			// What the checks learned is kept: a repair that did not finish
			// is tried again at the next check.
			delete(running, name)
			continue
		case <-t.C:
		}
		c.syncDiscovery()
		// Former primaries a switchover found unavailable rejoin once
		// they serve (switchoverdown.go, #3175).
		c.rejoinHeld(ctx, false)
		for _, name := range c.clusterModeNames() {
			if running[name] {
				continue
			}
			if hs[name] == nil {
				hs[name] = map[string]*nodeHealth{}
			}
			running[name] = true
			go func(name string, h map[string]*nodeHealth) {
				defer func() { done <- name }()
				if c.checkCluster(ctx, name, h, every) {
					c.repairCluster(ctx, name, h)
				}
			}(name, hs[name])
		}
		for name := range hs {
			if _, ok := c.lookup(name); !ok && !running[name] {
				delete(hs, name)
				c.setReforming(name, false)
				c.mu.Lock()
				delete(c.unserving, name)
				c.mu.Unlock()
			}
		}
	}
}

func (c *clusters) lookup(name string) (*clusterRecord, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	r, ok := c.byName[name]
	return r, ok
}

// clusterModeNames are the clusters to check: ACTIVE, in cluster mode,
// with no operation in progress. A former primary still to rejoin its
// cross-instance replication (switchoverdown.go, #3175) is not: its nodes
// are down, or started again with new identities, and its rejoin forms
// them again.
func (c *clusters) clusterModeNames() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for name, r := range c.byName {
		if r.standalone() || r.suspended || c.busy[name] != "" || r.state != clusterpb.Cluster_ACTIVE || r.rejoinPending() {
			continue
		}
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// snapshot copies r and its nodes (c.mu held).
func snapshotNodes(r *clusterRecord) (clusterRecord, []clusterNode) {
	snap := *r
	nodes := make([]clusterNode, len(r.Nodes))
	for i, n := range r.Nodes {
		nodes[i] = *n
	}
	return snap, nodes
}

// probe asks a node its ID and role.
func (c *clusters) probe(ctx context.Context, r *clusterRecord, n clusterNode, timeout time.Duration) (id string, primary bool, offset int64, err error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cl := c.dial(n.addr, r.password(), r.TransitCA)
	defer cl.Close()
	out, err := cl.Pipe(ctx, [][]any{{"CLUSTER", "MYID"}, {"ROLE"}})
	if err != nil {
		return "", false, 0, err
	}
	role, _ := out[1].([]any)
	if len(role) == 0 {
		return "", false, 0, fmt.Errorf("ROLE: %v", out[1])
	}
	switch fmt.Sprint(role[0]) {
	case "master":
		if len(role) > 1 {
			offset, _ = strconv.ParseInt(fmt.Sprint(role[1]), 10, 64)
		}
		return fmt.Sprint(out[0]), true, offset, nil
	default:
		if len(role) > 4 {
			offset, _ = strconv.ParseInt(fmt.Sprint(role[4]), 10, 64)
		}
		return fmt.Sprint(out[0]), false, offset, nil
	}
}

// checkCluster checks name's nodes once, takes roles that changed into the
// record, and reports whether a repair is due: a failed primary or a node
// that started again.
func (c *clusters) checkCluster(ctx context.Context, name string, hs map[string]*nodeHealth, every time.Duration) bool {
	c.mu.Lock()
	r, ok := c.byName[name]
	if !ok {
		c.mu.Unlock()
		return false
	}
	snap, nodes := snapshotNodes(r)
	c.mu.Unlock()
	roles := map[string]bool{}
	due := false
	timeout := 2 * every
	if timeout < 2*time.Second {
		timeout = 2 * time.Second
	}
	for _, n := range nodes {
		if n.id == "" || n.addr == "" {
			return false // not formed yet
		}
		h := hs[n.Server]
		if h == nil {
			h = &nodeHealth{}
			hs[n.Server] = h
		}
		id, primary, _, err := c.probe(ctx, &snap, n, timeout)
		h.up = err == nil
		if (err != nil || id != n.id) && h.failed == 0 && h.reborn == "" {
			log.Printf("memorystore: %s: node %s: check: id %q (kept %q), %v", name, n.Server, id, n.id, err)
		}
		switch {
		case err != nil:
			h.failed++
		case id != n.id:
			h.failed, h.reborn = failAfter, id
		default:
			h.failed, h.reborn = 0, ""
			roles[n.Server] = primary
		}
		if h.reborn != "" || (n.Primary && h.failed >= failAfter) {
			due = true
		}
	}
	// The discovery endpoint tries the nodes that did not answer as
	// themselves last (clusterdiscovery.go, #3193).
	unserving := map[string]bool{}
	for _, n := range nodes {
		if h := hs[n.Server]; !h.up || h.reborn != "" {
			unserving[n.Server] = true
		}
	}
	c.noteServing(name, unserving)
	// Every node answered as itself: the slot layout is recorded, to form
	// the cluster again with it should every node start again (#3180,
	// clusterrestart.go). A reform still to be tried again is due.
	reforming := c.isReforming(name)
	if len(roles) == len(nodes) && !reforming {
		c.recordLayout(ctx, &snap, nodes)
	}
	if reforming {
		due = true
	}
	// Roles changed elsewhere: a healthy node's own word wins; not a
	// node's of a cluster half formed again, whose roles are the record's.
	changed := false
	c.mu.Lock()
	if r, ok := c.byName[name]; ok && c.busy[name] == "" && !reforming {
		for _, n := range r.Nodes {
			if p, ok := roles[n.Server]; ok && p != n.Primary {
				n.Primary, changed = p, true
			}
		}
		if changed {
			_ = c.save(r)
		}
	}
	c.mu.Unlock()
	if changed {
		log.Printf("memorystore: %s: node roles changed in the cluster; the record follows", name)
	}
	return due
}

// repairCluster fails over the shards whose primary failed and makes the
// nodes that started again rejoin (mu not held).
func (c *clusters) repairCluster(ctx context.Context, name string, hs map[string]*nodeHealth) {
	ctx, cancel := context.WithTimeout(ctx, clusterWait)
	defer cancel()
	c.mu.Lock()
	r, ok := c.byName[name]
	if !ok || c.busy[name] != "" {
		c.mu.Unlock()
		return
	}
	c.busy[name] = "repair"
	snap := *r
	snap.Nodes = append([]*clusterNode(nil), r.Nodes...)
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		if c.busy[name] == "repair" {
			delete(c.busy, name)
		}
		c.mu.Unlock()
	}()
	// No node answers as itself: there is none to rejoin through, so the
	// cluster is formed again once every node answers (clusterrestart.go,
	// #3180).
	if c.repairRestarted(ctx, name, &snap, hs) {
		return
	}
	failed := func(n *clusterNode) bool {
		h := hs[n.Server]
		return h != nil && (h.failed >= failAfter || h.reborn != "")
	}
	// Failover: each shard whose primary failed, to its best replica.
	for sh := 0; sh < int(snap.ShardCount); sh++ {
		var primary *clusterNode
		var replicas []*clusterNode
		for _, n := range snap.Nodes {
			if n.Shard != sh {
				continue
			}
			if n.Primary {
				primary = n
			} else if !failed(n) {
				replicas = append(replicas, n)
			}
		}
		if primary == nil || !failed(primary) || len(replicas) == 0 {
			continue
		}
		if err := c.takeOver(ctx, &snap, primary, replicas); err != nil {
			log.Printf("memorystore: %s: automatic failover of shard %d: %v", name, sh, err)
			return
		}
	}
	c.keepRoles(name, &snap)
	// Rejoin: the nodes that started again with a new identity, together,
	// once every node answers: a node still down would never come to know
	// the others, and the nodes of a shard all of whose nodes started
	// again rejoin as one (#3184).
	var reborn []*clusterNode
	allUp := true
	for _, n := range snap.Nodes {
		h := hs[n.Server]
		if h == nil || !h.up {
			allUp = false
		}
		if h != nil && h.reborn != "" {
			reborn = append(reborn, n)
		}
	}
	if len(reborn) > 0 && allUp {
		if err := c.rejoin(ctx, &snap, hs, reborn); err != nil {
			log.Printf("memorystore: %s: nodes %s rejoining the cluster: %v; trying again", name, nodeServers(reborn), err)
			return
		}
		for _, n := range reborn {
			log.Printf("memorystore: %s: node %s started again and rejoined the cluster", name, n.Server)
		}
		c.keepRoles(name, &snap)
	} else if err := c.releaseDark(ctx, &snap, hs); err != nil {
		// A shard with no node serving, while the others are a minority
		// of the primaries holding slots: its slots are released so the
		// others keep serving (clusterminority.go, #3194).
		log.Printf("memorystore: %s: release the slots of the shards with no node serving: %v; trying again", name, err)
		return
	}
	if c.api != nil && c.api.events != nil {
		c.api.events("memorystore", "repair", name, nil)
	}
}

// takeOver promotes the replica of replicas with the greatest replication
// offset in place of the failed primary old, unless one already serves as
// the primary.
func (c *clusters) takeOver(ctx context.Context, snap *clusterRecord, old *clusterNode, replicas []*clusterNode) error {
	var best *clusterNode
	var bestOff int64 = -1
	var errs []string
	for _, n := range replicas {
		_, primary, off, err := c.probe(ctx, snap, *n, 2*time.Second)
		if err != nil {
			errs = append(errs, n.Server+": "+err.Error())
			continue
		}
		if primary {
			best, bestOff = n, 1<<62
			break
		}
		if best == nil || off > bestOff {
			best, bestOff = n, off
		}
	}
	if best == nil {
		return fmt.Errorf("no replica of shard %d answers: %s", old.Shard, strings.Join(errs, "; "))
	}
	if bestOff != 1<<62 {
		log.Printf("memorystore: %s: the primary %s of shard %d failed; promoting %s", snap.Name, old.Server, old.Shard, best.Server)
		if err := c.do(ctx, snap, best, "CLUSTER", "FAILOVER", "TAKEOVER"); err != nil {
			return err
		}
	}
	if err := c.until(ctx, "the replica "+best.Server+" serves as the primary", func() bool {
		_, primary, _, err := c.probe(ctx, snap, *best, 2*time.Second)
		return err == nil && primary
	}); err != nil {
		return err
	}
	// The record's nodes are shared with snap's: flip the roles under mu.
	c.mu.Lock()
	old.Primary, best.Primary = false, true
	c.mu.Unlock()
	return nil
}

// rejoin brings reborn, nodes of snap that started again with new
// identities while other nodes kept theirs, back into the cluster through
// a node that answered as itself (#3184; not through a node that started
// again too, which knows nothing of the cluster).
//
// A shard with a primary that answers as itself (or one a failover just
// promoted) takes its nodes that started again as replicas: emptied and
// reset (CLUSTER RESET HARD) before their settings are set again, since a
// node that loaded keys from its persistence files took their slots at its
// start and CLUSTER REPLICATE refuses a node with keys or slots. A shard
// every node of which started again keeps its recorded primary as its
// primary, which keeps what it loaded from its persistence (RDB snapshot
// or AOF replay, as GCP recovers a shard whose primary and replica both
// failed) and the slots it took for those keys, and is given the rest of
// its shard's slots: those its old identity held, as the nodes that kept
// theirs saw it, and those of the shard's recorded layout (SlotLayout,
// #3180) that no node serves. The shards that kept their nodes are not
// touched but to forget the old identities.
//
// The nodes are worked on as copies: the record takes their new
// identities only once they serve, so a rejoin that fails half way finds
// them started again at the next check and is tried again from the start.
func (c *clusters) rejoin(ctx context.Context, snap *clusterRecord, hs map[string]*nodeHealth, reborn []*clusterNode) error {
	work := *snap
	work.Nodes = make([]*clusterNode, len(snap.Nodes))
	copyOf := map[*clusterNode]*clusterNode{}
	isReborn := map[*clusterNode]bool{}
	for _, n := range reborn {
		isReborn[n] = true
	}
	c.mu.Lock()
	for i, n := range snap.Nodes {
		m := *n
		work.Nodes[i], copyOf[n] = &m, &m
	}
	c.mu.Unlock()
	var via *clusterNode
	var live []*clusterNode
	for _, n := range snap.Nodes {
		if isReborn[n] {
			continue
		}
		m := copyOf[n]
		live = append(live, m)
		if via == nil || (!via.Primary && m.Primary) {
			via = m
		}
	}
	if via == nil {
		return fmt.Errorf("no node answers as itself")
	}
	owned, err := c.ownedSlots(ctx, &work, via)
	if err != nil {
		return err
	}
	ownedBy := map[int]string{}
	for id, slots := range owned {
		for _, s := range slots {
			ownedBy[s] = id
		}
	}
	layout := snap.slotLayout()
	var rejoining, primaries, replicas []*clusterNode
	want := map[*clusterNode][]int{}
	stale := map[string]bool{}
	for _, n := range reborn {
		m := copyOf[n]
		cur := hs[n.Server].reborn
		stale[n.id], stale[cur] = true, true
		rejoining = append(rejoining, m)
		if !m.Primary {
			replicas = append(replicas, m)
			continue
		}
		primaries = append(primaries, m)
		slots := map[int]bool{}
		for _, s := range owned[n.id] {
			slots[s] = true
		}
		if m.Shard < len(layout) {
			for _, s := range runSlots(layout[m.Shard]) {
				if id, ok := ownedBy[s]; !ok || id == n.id || id == cur {
					slots[s] = true
				}
			}
		}
		for s := range slots {
			want[m] = append(want[m], s)
		}
	}
	// FLUSHALL is a write: a secondary's node a rejoin that did not finish
	// left with a secondary's users refuses it. Writes are let through
	// until startNodes sets the record's users again.
	open := work
	open.dropCIR()
	if err := c.setWrites(ctx, &open, rejoining, false); err != nil {
		return err
	}
	for _, m := range replicas {
		if err := c.do(ctx, &work, m, "FLUSHALL"); err != nil {
			return err
		}
		if err := c.do(ctx, &work, m, "CLUSTER", "RESET", "HARD"); err != nil {
			return err
		}
	}
	// The nodes' settings again, and their new IDs, addresses and pod IPs.
	if err := c.startNodes(ctx, &work, rejoining); err != nil {
		return err
	}
	current := map[string]bool{}
	for _, m := range work.Nodes {
		current[m.id] = true
	}
	// The identities the nodes had, and those a reset replaced, are
	// forgotten by the nodes that kept theirs; a kept primary forgets the
	// peers a rejoin that did not finish introduced.
	for _, m := range live {
		for id := range stale {
			if id == "" || current[id] {
				continue
			}
			if err := c.do(ctx, &work, m, "CLUSTER", "FORGET", id); err != nil && !strings.Contains(err.Error(), "nknown node") {
				return err
			}
		}
	}
	for _, m := range primaries {
		if err := c.forgetPeers(ctx, &work, m, current); err != nil {
			return err
		}
		// The slots it took for the keys it loaded stay; the rest are added.
		mine, err := c.ownedSlots(ctx, &work, m)
		if err != nil {
			return err
		}
		taken := map[int]bool{}
		for _, s := range mine[m.id] {
			taken[s] = true
		}
		var missing []int
		for _, s := range want[m] {
			if !taken[s] {
				missing = append(missing, s)
			}
		}
		for _, rg := range slotRuns(missing) {
			if err := c.do(ctx, &work, m, "CLUSTER", "ADDSLOTSRANGE", rg[0], rg[1]); err != nil {
				return err
			}
		}
	}
	if err := c.meet(ctx, &work, via, rejoining); err != nil {
		return err
	}
	for _, m := range primaries {
		_ = c.do(ctx, &work, m, "CLUSTER", "BUMPEPOCH")
	}
	if err := c.replicate(ctx, &work, replicas, work.Nodes); err != nil {
		return err
	}
	if err := c.settle(ctx, &work, work.Nodes); err != nil {
		return err
	}
	c.mu.Lock()
	for _, n := range reborn {
		m := copyOf[n]
		n.id, n.addr, n.podIP, n.port, n.Primary = m.id, m.addr, m.podIP, m.port, m.Primary
	}
	c.mu.Unlock()
	return nil
}

// nodeServers are nodes' servers, comma-separated.
func nodeServers(nodes []*clusterNode) string {
	var out []string
	for _, n := range nodes {
		out = append(out, n.Server)
	}
	return strings.Join(out, ",")
}

// slotRuns are slots, sorted, as ranges.
func slotRuns(slots []int) [][2]int {
	s := append([]int(nil), slots...)
	sort.Ints(s)
	var out [][2]int
	for _, x := range s {
		if k := len(out); k > 0 && out[k-1][1] == x-1 {
			out[k-1][1] = x
			continue
		}
		out = append(out, [2]int{x, x})
	}
	return out
}

// keepRoles saves name's record with snap's roles, which share its nodes.
func (c *clusters) keepRoles(name string, snap *clusterRecord) {
	c.mu.Lock()
	defer c.mu.Unlock()
	r, ok := c.byName[name]
	if !ok {
		return
	}
	if err := c.save(r); err != nil {
		log.Printf("memorystore: %s: keep the roles: %v", name, err)
	}
	_ = snap
}
