package alloydb

// Managed connection pooling's metrics (#2261): AlloyDB publishes
// database/conn_pool/client_connections, server_connections, num_pools
// and client_connections_avg_wait_time on the Database resource, each
// labelled with its pooler's ID (docs.cloud.google.com/alloydb/docs/
// configure-managed-connection-pooling, "Monitor managed connection
// pooling", re-read 2026-12-02). Each node of a pooled instance runs two
// poolers here (components.AlloyDBPoolers): the direct clients' on 6432
// and the connectors' and Auth Proxy's, as Google keeps them a pool of
// their own. Their IDs are Google's (#2386): the page names each
// pooler's statistics console alloydb_mcp_stats_{pooler_id}, "The ID is
// 1, up to the number of poolers running on the instance", and the Auth
// Proxy pooler's alloydb_mcp_stats_authproxy_pooler1; node i's poolers
// are i+1 and authproxy_pooler{i+1}, and the metrics' pooler label is
// that ID.

import (
	"context"
	"strconv"

	"github.com/cloudburrow/cloudburrow/internal/poolstats"
)

// PoolerReading is one pooler's figures now, by database.
type PoolerReading struct {
	// Pooler is its ID, the metrics' pooler label.
	Pooler    string
	Databases []poolstats.Database
}

// PoolerID is node's pooler's ID: its direct clients' (node+1), or the
// connectors' and Auth Proxy's (authproxy_pooler{node+1}) when
// connectors. Its statistics console is StatsDatabasePrefix + the ID.
func PoolerID(node int, connectors bool) string {
	if connectors {
		return "authproxy_pooler" + strconv.Itoa(node+1)
	}
	return strconv.Itoa(node + 1)
}

// NodePoolStats reads the poolers of instance name's node (its index in
// MetricInstance.Servers); none when it pools no connections. A pooler
// that cannot be read is left out, and its error returned when none was.
func (s *Server) NodePoolStats(ctx context.Context, name string, node int) ([]PoolerReading, error) {
	if _, _, err := s.serverOf(name); err != nil {
		return nil, err
	}
	s.mu.Lock()
	in := s.instances[name]
	pooled := in != nil && poolerOf(in) != nil
	s.mu.Unlock()
	if !pooled {
		return nil, nil
	}
	server := nodeServer(name, node)
	ctx, cancel := context.WithTimeout(ctx, insightsTimeout)
	defer cancel()
	var out []PoolerReading
	var last error
	for _, connectors := range []bool{false, true} {
		addr := s.opts.Engine.PoolerAddr(server, connectors)
		if addr == "" {
			continue
		}
		dbs, err := poolstats.Read(ctx, addr)
		if err != nil {
			last = err
			continue
		}
		out = append(out, PoolerReading{Pooler: PoolerID(node, connectors), Databases: dbs})
	}
	if len(out) == 0 {
		return nil, last
	}
	return out, nil
}
