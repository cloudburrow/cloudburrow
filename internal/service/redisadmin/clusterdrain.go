package redisadmin

import (
	"context"
	"time"
)

// A replaced node's drain (#3109). Google's "About maintenance" for
// Memorystore for Valkey (re-read 2026-12-17:
// https://docs.cloud.google.com/memorystore/docs/valkey/about-maintenance):
// a node is replaced create-before-destroy, "the primary node is first
// converted to a replica before removing the node", and Memorystore
// "keeps the replica node running the earlier software around for a
// certain drain period", "typically on the order of minutes, during which
// it starts redirecting the incoming read requests to the primary node of
// its shard"; "Any new requests sent to the previous replica node continue
// to be redirected to the new primary node". Only "if the client tries to
// reach a removed node after the drain period" does "the attempt fail",
// which "triggers a node topology refresh on the connecting client".
//
// A cluster client holds the nodes' addresses from its last CLUSTER
// SLOTS, and refreshes them on a MOVED (or periodically: go-redis every
// 10 s), not on a refused connection. With the old node removed at once,
// a client that had not been redirected since the failover found every
// address it knew refusing: main run 50075765438's
// TestValkeyNodeTypeReplacesNodes2750 read CLUSTER NODES through the old
// primary's address, refused for 9 s, until go-redis's periodic refresh
// fell back to the discovery endpoint.
//
// So a replaced node of a cluster-mode instance (or Redis cluster) is
// retired, not just removed, when the runtime is a NodeRetirer: its
// server goes at once, as before (it has left the cluster: CLUSTER RESET
// and FORGET), and for clusterDrain its address carries each connection
// to a replica of its shard, the node that replaced it when that is one,
// else to the shard's primary. A replica answers a client's keyed command
// with MOVED to the shard's primary, as Google's draining node does, and
// CLUSTER SLOTS and CLUSTER NODES with the cluster as it is now, so the
// client's next refresh has the new nodes. A CLUSTER_DISABLED instance's
// nodes are reached only through its primary and reader endpoints, which
// stay, so its replaced nodes are removed at once.

// NodeRetirer is a ClusterRuntime that can retire a node: remove its
// server as Remove does, and, for drain, carry each connection to the
// node's address to the server to's address instead.
type NodeRetirer interface {
	Retire(ctx context.Context, server, to string, drain time.Duration) error
}

// clusterDrain is how long a replaced node's address is kept: "on the
// order of minutes".
var clusterDrain = 2 * time.Minute

// retireNode removes old, replaced in snap, from its runtime: retired
// (NodeRetirer) to a node of its shard in a cluster-mode instance.
func (c *clusters) retireNode(snap *clusterRecord, old *clusterNode) {
	rr, ok := c.rt.(NodeRetirer)
	to := drainTarget(snap, old)
	if !ok || snap.standalone() || clusterDrain <= 0 || to == nil {
		c.removeNodes([]*clusterNode{old})
		return
	}
	ctx, cancel := context.WithTimeout(c.bg, clusterWait)
	defer cancel()
	_ = rr.Retire(ctx, old.Server, to.Server, clusterDrain)
}

// drainTarget is where old's address leads while it drains: the newest
// replica of its shard among snap's nodes (the node that replaced it, when
// that is a replica), else its shard's primary; nil when its shard has no
// node with an address.
func drainTarget(snap *clusterRecord, old *clusterNode) *clusterNode {
	var replica, primary *clusterNode
	for _, n := range snap.Nodes {
		if n == old || n.Shard != old.Shard || n.addr == "" {
			continue
		}
		if n.Primary {
			primary = n
		} else {
			replica = n
		}
	}
	if replica != nil {
		return replica
	}
	return primary
}
