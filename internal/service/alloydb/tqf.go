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
//   - an IAM user's role has cloudburrow.iam_authenticated=on as its own
//     setting (ALTER ROLE ... SET, markIAMRoles), as "IAM-based
//     authentication isn't supported": its sessions' queries are not
//     forwarded however they sign in, through the connectors' proxy, the
//     managed connection pooler (PgBouncer signs in to the server as the
//     client's role) or AlloyDB Studio. The setting is superuser-only
//     (PGC_SUSET), so the role cannot turn it off; the role is marked when
//     it is created, when a primary's roles are set up, and by the
//     collector for a role made before (#2354).

import (
	"context"
	"fmt"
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
	// TQFIAMSetting marks an IAM user's role and so its sessions.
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
	// IAM users' roles made before their marking (#2354).
	if err := markIAMRoles(ctx, c, s.iamRolesOf(fmt.Sprintf("projects/%s/locations/%s/clusters/%s", mi.Project, mi.Location, mi.Cluster)), true); err != nil {
		return err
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

// markIAMRoles gives each of roles cloudburrow.iam_authenticated=on as
// its own setting, on a server with alloydb_tqf (17 and 18; others are
// left alone). With missing set, only the roles that lack it are
// altered (the collector's reconciliation).
func markIAMRoles(ctx context.Context, c *pgx.Conn, roles []string, missing bool) error {
	if len(roles) == 0 {
		return nil
	}
	var cur *string
	if err := c.QueryRow(ctx, "SELECT /* "+insightsMarker+" */ current_setting('"+TQFIAMSetting+"', true)").Scan(&cur); err != nil {
		return err
	}
	if cur == nil {
		return nil
	}
	todo := roles
	if missing {
		todo = nil
		rows, err := c.Query(ctx, `SELECT /* `+insightsMarker+` */ r.rolname FROM pg_roles r WHERE r.rolname = ANY($1)
			AND NOT EXISTS (SELECT 1 FROM pg_db_role_setting s WHERE s.setrole = r.oid AND s.setdatabase = 0
			AND $2 = ANY(s.setconfig)) ORDER BY 1`, roles, TQFIAMSetting+"=on")
		if err != nil {
			return err
		}
		for rows.Next() {
			var r string
			if rows.Scan(&r) == nil {
				todo = append(todo, r)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
	}
	for _, r := range todo {
		if _, err := c.Exec(ctx, iamRoleStatement(r)); err != nil {
			return err
		}
	}
	return nil
}

// iamRoleStatement marks an IAM user's role.
func iamRoleStatement(role string) string {
	return "ALTER ROLE " + quoteIdent(role) + " SET " + TQFIAMSetting + " = on"
}

// iamRolesOf are the roles of cluster's IAM users.
func (s *Server) iamRolesOf(cluster string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, k := range sortedKeys(s.users, cluster+"/users/") {
		if s.users[k].GetUserType() == alloydbpb.User_ALLOYDB_IAM_USER {
			out = append(out, roleName(k[strings.LastIndex(k, "/")+1:]))
		}
	}
	return out
}
