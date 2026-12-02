package alloydb

// Transparent query forwarding (#2354), as
// docs.cloud.google.com/alloydb/docs/transparent-query-forwarding
// describes it (Preview, read 2026-12-01): with
// alloydb.enable_query_forwarding on for a session or a database, a
// PostgreSQL 17 or 18 cluster's primary forwards eligible read-only
// SELECTs to an underutilized node of one of its in-region read pool
// instances ("Queries are not forwarded to secondary clusters"), with
// read-your-writes consistency, and runs them itself when it cannot.
//
// The forwarding is the servers' own: the alloydb_tqf library
// (components/alloydbtqf.c.in) on every 17 and 18 server. Here:
//
//   - the collector keeps each primary's cloudburrow.query_forwarding_nodes
//     to its cluster's serving read pool nodes, host:vCPUs each (a node's
//     server is reached at its name, its Service in the cluster), every
//     logReadEvery seconds, with ALTER SYSTEM and a reload: a read pool
//     created, scaled, stopped or deleted is a destination, or no longer
//     one, within seconds (a node gone before then is a fallback);
//   - NodeStats reads the server's counts by status
//     (cloudburrow.query_forwarding_counts), which
//     node/postgres/workload/distributed/tqf_query_count publishes;
//   - an IAM user's connection through the connectors' proxy carries
//     cloudburrow.iam_authenticated=on (IAMStartup), as "IAM-based
//     authentication isn't supported": its queries are not forwarded.

import (
	"context"
	"sort"
	"strconv"
	"strings"

	alloydbpb "cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"github.com/jackc/pgx/v5"
)

const (
	// TQFSetting is the setting that turns forwarding on.
	TQFSetting = "alloydb.enable_query_forwarding"
	// tqfNodesSetting is the read pool nodes the primary forwards to.
	tqfNodesSetting = "cloudburrow.query_forwarding_nodes"
	// tqfCountsSetting is the server's counts by status.
	tqfCountsSetting = "cloudburrow.query_forwarding_counts"
	// TQFIAMSetting marks an IAM user's session.
	TQFIAMSetting = "cloudburrow.iam_authenticated"
)

// TQFStatuses are tqf_query_count's status label's values.
var TQFStatuses = []string{"completed", "fallback", "disqualified"}

// forwardingNodes is cloudburrow.query_forwarding_nodes for primary,
// among all its project's instances: its cluster's serving read pools'
// nodes, server:vCPUs, in order.
func forwardingNodes(primary MetricInstance, all []MetricInstance) string {
	var out []string
	for _, mi := range all {
		if mi.Type != alloydbpb.Instance_READ_POOL || !mi.Serving || mi.Project != primary.Project ||
			mi.Location != primary.Location || mi.Cluster != primary.Cluster {
			continue
		}
		cpus := mi.CPUs
		if cpus < 1 {
			cpus = 1
		}
		for _, srv := range mi.Servers {
			out = append(out, srv+":"+strconv.Itoa(int(cpus)))
		}
	}
	sort.Strings(out)
	return strings.Join(out, ",")
}

// syncForwarding sets the primary's read pool nodes when they changed;
// a server without the library (14 to 16, or Omni's) is left alone.
func (s *Server) syncForwarding(ctx context.Context, c *pgx.Conn, mi MetricInstance) error {
	if mi.Type != alloydbpb.Instance_PRIMARY {
		return nil
	}
	var cur *string
	if err := c.QueryRow(ctx, "SELECT /* "+insightsMarker+" */ current_setting('"+tqfNodesSetting+"', true)").Scan(&cur); err != nil {
		return err
	}
	if cur == nil {
		return nil
	}
	want := forwardingNodes(mi, s.MetricInstances(mi.Project))
	if *cur == want {
		return nil
	}
	if _, err := c.Exec(ctx, "ALTER SYSTEM SET "+tqfNodesSetting+" = '"+strings.ReplaceAll(want, "'", "''")+"'"); err != nil {
		return err
	}
	_, err := c.Exec(ctx, "SELECT /* "+insightsMarker+" */ pg_reload_conf()")
	return err
}

// readForwarding reads the server's counts by status, on a server with
// the library.
func readForwarding(ctx context.Context, c *pgx.Conn, st *InstanceStats) {
	var v *string
	if c.QueryRow(ctx, "SELECT /* "+insightsMarker+" */ current_setting('"+tqfCountsSetting+"', true)").Scan(&v) != nil || v == nil {
		return
	}
	counts, ok := ParseTQFCounts(*v)
	if ok {
		st.TQF, st.HasTQF = counts, true
	}
}

// ParseTQFCounts parses "completed=N fallback=N disqualified=N".
func ParseTQFCounts(v string) (map[string]int64, bool) {
	out := map[string]int64{}
	for _, f := range strings.Fields(v) {
		k, n, ok := strings.Cut(f, "=")
		if !ok {
			return nil, false
		}
		x, err := strconv.ParseInt(n, 10, 64)
		if err != nil || x < 0 {
			return nil, false
		}
		out[k] = x
	}
	for _, k := range TQFStatuses {
		if _, ok := out[k]; !ok {
			return nil, false
		}
	}
	return out, true
}

// IAMStartup is an IAM user's startup message for the server: startup
// with cloudburrow.iam_authenticated=on, any value the client sent for it
// replaced.
func IAMStartup(startup []byte) []byte {
	return withStartupParam(startup, TQFIAMSetting, "on")
}

// withStartupParam is a startup message with key set to value.
func withStartupParam(startup []byte, key, value string) []byte {
	if len(startup) < 8 {
		return startup
	}
	body := startup[8:]
	var out []byte
	out = append(out, startup[:8]...)
	for len(body) > 0 && body[0] != 0 {
		k, rest, ok := cutNul(body)
		if !ok {
			return startup
		}
		v, rest2, ok := cutNul(rest)
		if !ok {
			return startup
		}
		body = rest2
		if k == key {
			continue
		}
		out = append(append(append(append(out, k...), 0), v...), 0)
	}
	out = append(append(append(append(out, key...), 0), value...), 0)
	out = append(out, 0)
	n := len(out)
	out[0], out[1], out[2], out[3] = byte(n>>24), byte(n>>16), byte(n>>8), byte(n)
	return out
}

func cutNul(b []byte) (string, []byte, bool) {
	for i, c := range b {
		if c == 0 {
			return string(b[:i]), b[i+1:], true
		}
	}
	return "", nil, false
}

// isPoolerAddr is whether addr is a managed connection pooler's.
func (s *Server) isPoolerAddr(addr string) bool {
	if s.opts.Engine == nil {
		return false
	}
	s.mu.Lock()
	var servers []string
	for _, k := range sortedKeys(s.instances, "") {
		if s.instances[k].GetConnectionPoolConfig().GetEnabled() {
			servers = append(servers, serversOf(s.instances[k])...)
		}
	}
	s.mu.Unlock()
	for _, srv := range servers {
		if a := s.opts.Engine.PoolerAddr(srv, false); a != "" && a == addr {
			return true
		}
		if a := s.opts.Engine.PoolerAddr(srv, true); a != "" && a == addr {
			return true
		}
	}
	return false
}
