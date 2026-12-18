package redisadmin

import (
	"context"
	"fmt"
	"log"
	"strings"
)

// A cluster-mode instance every node of which started again (#3180): a
// Memorystore for Valkey instance in CLUSTER mode, or a Redis cluster.
//
// GCP keeps an instance's shards and slot assignment across node failures
// and replacements, and its data as far as its persistence keeps it:
// "Nodes with replicas prioritize data recovery from the replica", but "if
// both the primary and the replica fail simultaneously, then the nodes
// recover from the most recent snapshot" (about-rdb-persistence); with AOF
// "the server replays AOF file commands sequentially to restore your data"
// (about-aof-persistence); and "Persistence provides disaster recovery for
// rare events when all nodes in a shard fail and HA can't help"
// (persistence-overview). Without persistence nothing is kept.
//
// A node keeps its cluster configuration in /tmp (cluster.go), so a node
// whose pod started again has a new identity, no peers and no slots, and
// the cluster refuses every key (CLUSTERDOWN). When one of its nodes kept
// its identity, the health check's repair rejoins the others through it
// (clusterfailover.go). When none did, there is nothing to rejoin through:
// once every node answers, the cluster is formed again here, as a create
// forms it, with the slot layout it had (SlotLayout, which the health
// check records while the cluster is healthy; a layout a migration placed
// is kept too). With persistence (RDB or AOF) each shard's primary keeps
// what it loaded from its files at its start (Valkey takes the slots of
// the keys it loaded itself: those stay with it, and the rest of its
// shard's slots are added), and its replicas are emptied and sync from
// it; without persistence every node is emptied. Each node is reset
// (CLUSTER RESET HARD) but a primary that keeps its keys, which forgets
// its peers instead.
//
// Keeping nodes.conf on the node's volume was not taken: a pod starts
// again with a new IP, so a node of a cluster all of whose pods started
// again finds none of the peers its file names, and a primary that started
// again quickly with its old identity but without persistence would keep
// its slots empty, its replica syncing the emptiness, where GCP fails over
// to the replica and keeps the data.
//
// This covers a cluster-mode former primary of cross-instance replication
// detached while still down after a switchover that found it unavailable
// (switchoverdown.go, #3175): detached, it is checked again, and its nodes
// coming back are formed again here, keeping their persisted data as any
// instance's. One still to rejoin is formed again by its rejoin instead,
// emptied, as it replicates its new primary.

// slotLayout is the slots of each of r's shards: as recorded, or spread
// evenly as a create spreads them.
func (r *clusterRecord) slotLayout() [][][2]int {
	if len(r.SlotLayout) == int(r.ShardCount) {
		return r.SlotLayout
	}
	var out [][][2]int
	for _, rg := range slotRanges(int(r.ShardCount)) {
		out = append(out, [][2]int{rg})
	}
	return out
}

// recordLayout keeps name's slot layout, read through a primary of nodes,
// which all answered as themselves, when it covers every slot and differs
// from the one kept.
func (c *clusters) recordLayout(ctx context.Context, snap *clusterRecord, nodes []clusterNode) {
	shardOf := map[string]int{}
	var via *clusterNode
	for i := range nodes {
		shardOf[nodes[i].id] = nodes[i].Shard
		if via == nil && nodes[i].Primary {
			via = &nodes[i]
		}
	}
	if via == nil {
		return
	}
	owned, err := c.ownedSlots(ctx, snap, via)
	if err != nil {
		return
	}
	layout := make([][][2]int, snap.ShardCount)
	total := 0
	for id, slots := range owned {
		sh, ok := shardOf[id]
		if !ok || sh < 0 || sh >= len(layout) {
			return
		}
		if len(slots) == 0 {
			continue
		}
		layout[sh] = append(layout[sh], slotRuns(slots)...)
		total += len(slots)
	}
	if total != totalSlots {
		return
	}
	for sh := range layout {
		layout[sh] = slotRuns(runSlots(layout[sh]))
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	r, ok := c.byName[snap.Name]
	if !ok || r.ShardCount != snap.ShardCount || fmt.Sprint(r.SlotLayout) == fmt.Sprint(layout) {
		return
	}
	r.SlotLayout = layout
	_ = c.save(r)
}

// runSlots are the slots of runs.
func runSlots(runs [][2]int) []int {
	var out []int
	for _, rg := range runs {
		for s := rg[0]; s <= rg[1]; s++ {
			out = append(out, s)
		}
	}
	return out
}

// isReforming is whether name is being formed again after every node
// started again: a reform that did not finish is tried again.
func (c *clusters) isReforming(name string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reforming[name]
}

func (c *clusters) setReforming(name string, on bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !on {
		delete(c.reforming, name)
		return
	}
	if c.reforming == nil {
		c.reforming = map[string]bool{}
	}
	c.reforming[name] = true
}

// reformRestarted forms snap (its nodes the record's), every node of which
// started again with a new identity, into a cluster again: its shards and
// slot layout as before, each primary keeping what it loaded from its
// persistence files when the instance has persistence. Then a secondary of
// cross-instance replication is linked again, as at a create.
func (c *clusters) reformRestarted(ctx context.Context, snap *clusterRecord) error {
	persisted := snap.persistenceMode() != ""
	keep := map[*clusterNode]bool{}
	for _, n := range snap.Nodes {
		keep[n] = persisted && n.Primary
	}
	// FLUSHALL is a write: a secondary's nodes a reform that did not
	// finish left with a secondary's users refuse it. Writes are let
	// through until startNodes and the link refuse them again.
	open := *snap
	open.dropCIR()
	if err := c.setWrites(ctx, &open, open.Nodes, false); err != nil {
		return err
	}
	for _, n := range snap.Nodes {
		if keep[n] {
			// Its keys stay; CLUSTER RESET refuses a primary holding
			// keys, so the peers a reform that did not finish introduced
			// are forgotten instead.
			if err := c.forgetPeers(ctx, snap, n, nil); err != nil {
				return err
			}
			continue
		}
		if err := c.do(ctx, snap, n, "FLUSHALL"); err != nil {
			return err
		}
		if err := c.do(ctx, snap, n, "CLUSTER", "RESET", "HARD"); err != nil {
			return err
		}
	}
	// Each node's settings and ACL users again, and its new ID.
	if err := c.startNodes(ctx, snap, snap.Nodes); err != nil {
		return err
	}
	// The slots each kept primary took for the keys it loaded.
	taken := map[int]bool{}
	for _, n := range snap.Nodes {
		if !keep[n] {
			continue
		}
		owned, err := c.ownedSlots(ctx, snap, n)
		if err != nil {
			return err
		}
		for _, s := range owned[n.id] {
			taken[s] = true
		}
	}
	layout := snap.slotLayout()
	for _, n := range snap.Nodes {
		if !n.Primary || n.Shard >= len(layout) {
			continue
		}
		var missing []int
		for _, s := range runSlots(layout[n.Shard]) {
			if !taken[s] {
				missing = append(missing, s)
			}
		}
		for _, rg := range slotRuns(missing) {
			if err := c.do(ctx, snap, n, "CLUSTER", "ADDSLOTSRANGE", rg[0], rg[1]); err != nil {
				return err
			}
		}
	}
	if err := c.meet(ctx, snap, snap.Nodes[0], snap.Nodes[1:]); err != nil {
		return err
	}
	if err := c.replicate(ctx, snap, snap.Nodes, snap.Nodes); err != nil {
		return err
	}
	if err := c.settle(ctx, snap, snap.Nodes); err != nil {
		return err
	}
	return c.linkSecondary(ctx, snap.Name)
}

// forgetPeers makes n forget every other node it knows but those of keep
// (#3184).
func (c *clusters) forgetPeers(ctx context.Context, snap *clusterRecord, n *clusterNode, keep map[string]bool) error {
	cl := c.dial(n.addr, snap.password(), snap.TransitCA)
	defer cl.Close()
	v, err := cl.Do(ctx, "CLUSTER", "NODES")
	if err != nil {
		return fmt.Errorf("CLUSTER NODES on node %s: %w", n.Server, err)
	}
	for _, line := range strings.Split(fmt.Sprint(v), "\n") {
		f := strings.Fields(line)
		if len(f) < 3 || strings.Contains(","+f[2]+",", ",myself,") || keep[f[0]] {
			continue
		}
		if _, err := cl.Do(ctx, "CLUSTER", "FORGET", f[0]); err != nil && !strings.Contains(err.Error(), "nknown node") {
			return fmt.Errorf("CLUSTER FORGET %s on node %s: %w", f[0], n.Server, err)
		}
	}
	return nil
}

// repairRestarted forms name again when none of its nodes answers as
// itself (every one started again, or a reform is to be tried again), once
// every node answers; it reports whether it handled the repair.
func (c *clusters) repairRestarted(ctx context.Context, name string, snap *clusterRecord, hs map[string]*nodeHealth) bool {
	own, allUp := false, true
	for _, n := range snap.Nodes {
		h := hs[n.Server]
		up := h != nil && h.up
		if !up {
			allUp = false
		}
		if up && h.reborn == "" {
			own = true
		}
	}
	if own && !c.isReforming(name) {
		return false
	}
	if !allUp {
		// Some nodes have not started again yet.
		return true
	}
	if !c.isReforming(name) {
		log.Printf("memorystore: %s: every node started again with a new identity; forming the cluster again with its slots as before (persistence %q)", name, snap.persistenceMode())
	}
	c.setReforming(name, true)
	if err := c.reformRestarted(ctx, snap); err != nil {
		log.Printf("memorystore: %s: forming the cluster again after every node started again: %v; trying again", name, err)
		c.keepRoles(name, snap)
		return true
	}
	c.setReforming(name, false)
	c.keepRoles(name, snap)
	log.Printf("memorystore: %s: formed again after every node started again", name)
	return true
}
