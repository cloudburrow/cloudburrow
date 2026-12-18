package redisadmin

import (
	"context"
	"fmt"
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
// SLOTS, and refreshes them on a MOVED (or periodically: go-redis v9.23
// on the first command once its map is 60 s old), not on a refused
// connection. With the old node removed at once,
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

// A drain with in-transit encryption (#3138). The node a replaced node's
// address leads to answers its TLS handshakes with its own server
// certificate, which names its own addresses; a client that dialed the
// replaced node's and checks the certificate's names (go-redis does)
// would refuse it. Memorystore's draining node "continues" to serve
// "new requests" for the drain period, so it presents a certificate
// valid for its address. Google documents that Memorystore puts DNS
// names in its server certificates' subject alternative names
// (https://docs.cloud.google.com/memorystore/docs/cluster/use-customer-managed-ca,
// re-read 2026-12-17: "Allow DNS names in subject alternative names
// (SAN)", "don't set any restrictions on the format for the DNS names"),
// not which. So the runtime gives the node the address leads to a
// certificate of the same CA that also names the replaced node's
// addresses for the drain (TLSNodeRetirer), and one without them after.

// CertLoader gives the node of server, of the cluster it was handed for,
// a new server certificate (ClusterCertRotator.StageNodeCert), loaded at
// once (CONFIG SET tls-cert-file), as a rotation does.
type CertLoader func(ctx context.Context, server string) error

// TLSNodeRetirer is a NodeRetirer that, retiring a node of a cluster with
// in-transit encryption, gives the nodes its addresses lead to
// certificates that name them, with load (#3138).
type TLSNodeRetirer interface {
	RetireTLS(ctx context.Context, server, to string, drain time.Duration, load CertLoader) error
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
	if tr, ok := c.rt.(TLSNodeRetirer); ok && snap.TransitCA != "" {
		_ = tr.RetireTLS(ctx, old.Server, to.Server, clusterDrain, c.certLoader(snap.Name))
		return
	}
	_ = rr.Retire(ctx, old.Server, to.Server, clusterDrain)
}

// certLoader is a CertLoader of the nodes of the cluster name, as it is
// when it is called.
func (c *clusters) certLoader(name string) CertLoader {
	return func(ctx context.Context, server string) error {
		rot, ok := c.rt.(ClusterCertRotator)
		if !ok {
			return fmt.Errorf("node %s cannot load a new server certificate while it runs", server)
		}
		c.mu.Lock()
		var snap clusterRecord
		var node *clusterNode
		if r, ok := c.byName[name]; ok {
			snap = *r
			for _, n := range r.Nodes {
				if n.Server == server && n.addr != "" {
					node = n
				}
			}
		}
		c.mu.Unlock()
		if node == nil {
			return fmt.Errorf("%s has no node %s", name, server)
		}
		cert, key, err := rot.StageNodeCert(ctx, snap.spec(server))
		if err != nil {
			return err
		}
		if err := c.do(ctx, &snap, node, "CONFIG", "SET", "tls-cert-file", cert, "tls-key-file", key); err != nil {
			return fmt.Errorf("load the new server certificate: %w", err)
		}
		return nil
	}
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
