package redisadmin

import (
	"context"
	"log"
	"sort"
	"strings"
)

// A minority of shards serving (#3194). Valkey marks the cluster fail on a
// node that reaches fewer than a majority of the primaries serving slots
// (clusterUpdateState's minority partition), whatever
// cluster-require-full-coverage says. So with #3188's
// cluster-require-full-coverage no alone, one shard down of two, or in
// general half or more of the shards down, took the shards still serving
// down too: every key answered CLUSTERDOWN.
//
// GCP keeps them serving. "Each shard is designed to fail independently"
// and "shard failure limits the impact to the shard responsible for
// serving the slot" (ha-and-replicas, Valkey's and Redis Cluster's), and,
// of a zone outage in an instance without replicas, only "the portion of
// the keyspace that is provisioned in the affected zone" is "unavailable
// for writes or reads for the duration of the outage": whatever share of
// the primaries that zone held, the rest of the keyspace serves
// (https://docs.cloud.google.com/memorystore/docs/valkey/ha-and-replicas,
// https://docs.cloud.google.com/memorystore/docs/cluster/ha-and-replicas,
// "Keyspace impact of a single zone outage"; re-read 2026-12-18).
//
// So when a shard has no node serving (every node of it failed the health
// check failAfter times in a row, or started again with a new identity
// that has not rejoined), and the primaries still serving are fewer than a
// majority of those holding slots, the nodes still serving are told to
// release the dark shards' slots (CLUSTER DELSLOTSRANGE, on each node's own
// view): a primary with no slots does not count toward Valkey's majority,
// so the serving primaries are the whole of it and their nodes say
// cluster_state:ok again. A key of a dark shard then answers "CLUSTERDOWN
// Hash slot not served" (no node serves its slot), as the shard is down.
// With a majority still serving nothing is released, and such a key keeps
// answering MOVED to the down primary (#3188).
//
// The slots are released as soon as the checks find the shard failed
// (failAfter checks, about 3 seconds), before the nodes do themselves
// (cluster-node-timeout, 5 seconds): a primary that has found itself in a
// minority waits as long again before it says ok (Valkey's rejoin delay),
// so waiting for the nodes to say fail first would leave the serving
// shards refusing keys for some 10 seconds. The checks are trusted for
// this as for a failover (#1910). Should they have found a shard failed
// that serves (its tunnels alone failing), its primary claims its slots
// again in its next heartbeat to each node: a slot no node holds goes to
// the node that claims it.
//
// The node table keeps the dark nodes, so their rejoin (#3184) finds them;
// it gives the shard's primary its slots again from the recorded layout
// (SlotLayout, #3180), as no node owns them. A dark node that comes back
// with its identity claims its slots again itself: no node owns them, so
// the others take its claim.
func (c *clusters) releaseDark(ctx context.Context, snap *clusterRecord, hs map[string]*nodeHealth) error {
	failed := func(n *clusterNode) bool {
		h := hs[n.Server]
		return h != nil && (h.failed >= failAfter || h.reborn != "")
	}
	dark := map[int]bool{}
	for _, n := range snap.Nodes {
		if _, ok := dark[n.Shard]; !ok {
			dark[n.Shard] = true
		}
		if !failed(n) {
			dark[n.Shard] = false
		}
	}
	darkIDs := map[string]bool{}
	var live []*clusterNode
	var shards []int
	for _, n := range snap.Nodes {
		switch {
		case dark[n.Shard]:
			if n.id != "" {
				darkIDs[n.id] = true
			}
		case !failed(n):
			live = append(live, n)
		}
	}
	for sh, d := range dark {
		if d {
			shards = append(shards, sh)
		}
	}
	if len(darkIDs) == 0 || len(live) == 0 {
		return nil
	}
	sort.Ints(shards)
	logged := false
	for _, m := range live {
		owned, err := c.ownedSlots(ctx, snap, m)
		if err != nil {
			return err
		}
		slots := minorityDarkSlots(owned, darkIDs)
		if len(slots) == 0 {
			continue
		}
		if !logged {
			logged = true
			log.Printf("memorystore: %s: shards %v have no node serving, and the shards still serving are a minority of the primaries holding slots; "+
				"their slots are released on the nodes still serving, which keep serving their own (#3194)", snap.Name, shards)
		}
		for _, rg := range slotRuns(slots) {
			if err := c.do(ctx, snap, m, "CLUSTER", "DELSLOTSRANGE", rg[0], rg[1]); err != nil && !strings.Contains(err.Error(), "already unassigned") {
				return err
			}
		}
	}
	return nil
}

// minorityDarkSlots is the slots to release on a node whose view of who
// holds which slots is owned (CLUSTER SHARDS, by primary ID): those of the
// dark primaries, when the primaries holding slots that are not dark are
// fewer than Valkey's majority of all those holding slots, (size / 2) + 1;
// none otherwise.
func minorityDarkSlots(owned map[string][]int, darkIDs map[string]bool) []int {
	size, serving := 0, 0
	var slots []int
	for id, s := range owned {
		if len(s) == 0 {
			continue
		}
		size++
		if darkIDs[id] {
			slots = append(slots, s...)
		} else {
			serving++
		}
	}
	if len(slots) == 0 || serving == 0 || serving >= size/2+1 {
		return nil
	}
	return slots
}
