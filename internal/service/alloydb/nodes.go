package alloydb

// A read pool instance's nodes (#2277). Google runs one VM per read pool
// node ("each read pool instance uses one VM per node",
// docs.cloud.google.com/alloydb/quotas) behind the instance's one
// address, and scales node_count without downtime: "When you increase the
// node count, client connections remain unaffected"; "When you decrease
// the node count, any clients connected to a node that's being shut down
// can reconnect to the other nodes using the instance endpoint"
// (docs.cloud.google.com/alloydb/docs/instance-read-pool-scale, read
// 2026-11-29). So each node here is its own PostgreSQL server, a
// streaming replica of the cluster's primary: node 0's is the instance's
// own server (serverName), node i's that name and "-i". The instance's
// address hands each new connection to the next serving node in turn
// (the docs advise new connections to spread load over added nodes, so
// a connection stays on its node), and every node's server is read for
// its own node/* series, its node_id the node's ID in instance.nodes.
// A cluster's read pools have at most 20 nodes between them.

import (
	"context"
	"fmt"
	"sync/atomic"

	alloydbpb "cloud.google.com/go/alloydb/apiv1/alloydbpb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// maxClusterPoolNodes is the most nodes a cluster's read pools have
// between them ("you cannot have more than 20 nodes across all read pool
// instances in a cluster", instance-read-pool-scale).
const maxClusterPoolNodes = 20

// nodeServer is the server of instance's node i.
func nodeServer(instance string, i int) string {
	if i == 0 {
		return serverName(instance)
	}
	return fmt.Sprintf("%s-%d", serverName(instance), i)
}

// nodeCount is the servers in runs on: a read pool's nodes (its
// node_count, or the nodes its autoscaler scaled it to, #2278, which
// stampAddresses lists), one otherwise (a primary's standby is not a
// server here).
func nodeCount(in *alloydbpb.Instance) int {
	if in.GetInstanceType() == alloydbpb.Instance_READ_POOL {
		if n := len(in.GetNodes()); n > 1 {
			return n
		}
		if n := int(in.GetReadPoolConfig().GetNodeCount()); n > 1 && len(in.GetNodes()) == 0 {
			return n
		}
	}
	return 1
}

// serversOf are in's servers, node 0's first.
func serversOf(in *alloydbpb.Instance) []string {
	out := make([]string, nodeCount(in))
	for i := range out {
		out[i] = nodeServer(in.GetName(), i)
	}
	return out
}

// NodeIDs are in's serving nodes' IDs, as instance.nodes names them, by
// server: a read pool's nodes, or a primary's writable node.
func NodeIDs(in *alloydbpb.Instance) []string {
	if in.GetInstanceType() == alloydbpb.Instance_READ_POOL {
		out := make([]string, 0, len(in.GetNodes()))
		for _, n := range in.GetNodes() {
			out = append(out, n.GetId())
		}
		return out
	}
	if w := in.GetWritableNode(); w != nil {
		return []string{w.GetId()}
	}
	return nil
}

// nodeSpecs are in's servers' specs; the caller holds mu.
func (s *Server) nodeSpecs(in *alloydbpb.Instance) ([]ServerSpec, error) {
	spec, err := s.specOf(in)
	if err != nil {
		return nil, err
	}
	out := make([]ServerSpec, nodeCount(in))
	for i := range out {
		out[i] = spec
		out[i].Server = nodeServer(in.GetName(), i)
	}
	return out, nil
}

// startNodes starts each spec's server in turn: each read pool node
// takes its own base backup of the primary, which, one at a time, needs
// no more of the primary's WAL senders than one.
func (s *Server) startNodes(ctx context.Context, specs []ServerSpec) error {
	for _, sp := range specs {
		if err := s.opts.Engine.Start(ctx, sp); err != nil {
			return err
		}
	}
	return nil
}

// stopNodes, restartNodes and removeNodes apply to each server.
func (s *Server) stopNodes(ctx context.Context, servers []string) error {
	for _, srv := range servers {
		if err := s.opts.Engine.Stop(ctx, srv); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) restartNodes(ctx context.Context, servers []string) error {
	for _, srv := range servers {
		if err := s.opts.Engine.Restart(ctx, srv); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) removeNodes(ctx context.Context, servers []string) error {
	for _, srv := range servers {
		if err := s.opts.Engine.Remove(ctx, srv); err != nil {
			return err
		}
	}
	return nil
}

// checkClusterPoolNodes refuses n nodes for instance name when the
// cluster's other read pools have so many that the cluster's would be
// more than maxClusterPoolNodes; the caller holds mu.
func (s *Server) checkClusterPoolNodes(cluster, name string, n int32) error {
	total := n
	for _, k := range sortedKeys(s.instances, cluster+"/instances/") {
		if in := s.instances[k]; k != name && in.GetInstanceType() == alloydbpb.Instance_READ_POOL {
			total += in.GetReadPoolConfig().GetNodeCount()
		}
	}
	if total > maxClusterPoolNodes {
		// UNVERIFIED: Google's message and code; the limit is
		// instance-read-pool-scale's.
		// (re-read 2026-11-29: docs.cloud.google.com/alloydb/docs/instance-read-pool-scale.)
		return apierror.InvalidArgument("cluster %s would have %d read pool nodes: a cluster's read pool instances have at most %d nodes between them",
			cluster, total, maxClusterPoolNodes)
	}
	return nil
}

// balancer is the instance address's turn among a read pool's nodes.
type balancer struct{ next atomic.Uint64 }

// nodeAddr is the address of the next of in's nodes that serves, its
// PostgreSQL's or its pooler's (the connectors' pool when connectors).
func (s *Server) nodeAddr(in *alloydbpb.Instance, pooled, connectors bool) string {
	servers := serversOf(in)
	start := 0
	if len(servers) > 1 {
		v, _ := s.turns.LoadOrStore(in.GetName(), &balancer{})
		start = int(v.(*balancer).next.Add(1)-1) % len(servers)
	}
	for k := range servers {
		srv := servers[(start+k)%len(servers)]
		var a string
		if pooled {
			a = s.opts.Engine.PoolerAddr(srv, connectors)
		} else {
			a = s.opts.Engine.Addr(srv)
		}
		if a != "" {
			return a
		}
	}
	return ""
}

// NodeServers are instance name's servers, node 0's first, for the
// metrics; nil when it is not recorded.
func (s *Server) NodeServers(name string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	in, ok := s.instances[name]
	if !ok {
		return nil
	}
	return serversOf(in)
}
