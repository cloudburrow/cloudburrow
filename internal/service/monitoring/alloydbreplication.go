package monitoring

// AlloyDB's last metric families with a local reading (#2261), as Google
// publishes them (docs.cloud.google.com/monitoring/api/metrics_gcp_a_b,
// the alloydb section, re-read 2026-12-01):
//
//   - instance/postgres/replication/replicas: the standbys streaming from
//     a primary (or a secondary) instance's server, read from its
//     pg_stat_replication, by state and read pool (System insights' "Nodes
//     and replication status", a read pool view's chart:
//     docs.cloud.google.com/alloydb/docs/reference/system-insights-metrics);
//   - instance/postgres/replication/maximum_secondary_lag and network_lag:
//     each secondary cluster's instance streaming from the primary, its
//     pg_stat_replication replay_lag and flush_lag (network_lag's
//     description is PostgreSQL's own of flush_lag);
//   - instance/postgres/average_connections: the instance's connections
//     over its serving nodes;
//   - instance/postgresql/version: the cluster's database_version, a
//     STRING gauge;
//   - node/postgres/written_tuples_count: a node's rows written, the
//     instance's mirrored on its node (alloyDBNodeMetric).
//
// node/postgres/workload/distributed/tqf_query_count is not served:
// transparent query forwarding is not built (docs/gaps.md).

import (
	"sort"

	"cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
	metricpb "google.golang.org/genproto/googleapis/api/metric"
	"google.golang.org/genproto/googleapis/api/monitoredres"
)

const (
	AlloyDBAvgConnections    = AlloyDBPrefix + "instance/postgres/average_connections"
	AlloyDBVersion           = AlloyDBPrefix + "instance/postgresql/version"
	AlloyDBReplicas          = AlloyDBPrefix + "instance/postgres/replication/replicas"
	AlloyDBSecondaryLag      = AlloyDBPrefix + "instance/postgres/replication/maximum_secondary_lag"
	AlloyDBNetworkLag        = AlloyDBPrefix + "instance/postgres/replication/network_lag"
	AlloyDBNodeTuplesWritten = AlloyDBPrefix + "node/postgres/written_tuples_count"
)

// tString is the STRING value type.
var tString = metricpb.MetricDescriptor_STRING

// AlloyDBStandby is one standby streaming from an instance's server (a
// row of its pg_stat_replication): the instance it is a server of, a read
// pool node of the same cluster or a secondary cluster's instance, its
// WAL sender's state, and its flush and replay lag in milliseconds.
type AlloyDBStandby struct {
	Project, Location, Cluster, Instance string
	// Secondary is whether it is a secondary cluster's instance.
	Secondary                          bool
	ApplicationName, ClientAddr, State string
	FlushLagMs, ReplayLagMs            int64
}

func init() {
	sec := []string{"secondary_project", "secondary_location", "secondary_cluster_id", "secondary_instance_id"}
	alloyDBDescriptors = append(alloyDBDescriptors,
		alloyDBDescriptor{AlloyDBAvgConnections, "Mean connections per node",
			"The mean number of active and idle connections to AlloyDB across serving nodes of the instance.", "1", AlloyDBInstanceResource, gauge, tDouble, nil},
		alloyDBDescriptor{AlloyDBVersion, "The version of the Postgres database.",
			"The version of the Postgres database (e.g. POSTGRES_14, POSTGRES_15 etc).", "", AlloyDBInstanceResource, gauge, tString, nil},
		alloyDBDescriptor{AlloyDBReplicas, "AlloyDB replica count", "The number of read replicas connected to the primary instance.", "1",
			AlloyDBInstanceResource, gauge, tInt, []string{"state", "replica_instance_id"}},
		alloyDBDescriptor{AlloyDBSecondaryLag, "Maximum secondary cluster replication lag",
			"The maximum replication time lag calculated from primary to secondary cluster. The replication time lag is derived from the replay_lag value.",
			"ms", AlloyDBInstanceResource, gauge, tInt, append([]string{"application_name", "client_addr"}, sec...)},
		alloyDBDescriptor{AlloyDBNetworkLag, "Network lag",
			"Time elapsed between flushing recent WAL locally and receiving notification that this standby server has written and flushed it (but not yet applied it).",
			"ms", AlloyDBInstanceResource, gauge, tInt, append([]string{"client_addr", "application_name"}, sec...)},
		alloyDBDescriptor{AlloyDBNodeTuplesWritten, "Number of tuples written",
			"Number of rows written while processing the queries in the node since the last sample.", "1", AlloyDBNodeResource, delta, tInt, nil},
	)
	for i := range alloyDBDescriptors {
		alloyDBDescriptorByType[alloyDBDescriptors[i].typ] = &alloyDBDescriptors[i]
	}
}

func stringValue(s string) *monitoringpb.TypedValue {
	return &monitoringpb.TypedValue{Value: &monitoringpb.TypedValue_StringValue{StringValue: s}}
}

// replicationLocked records the standbys streaming from in's server now:
// the read pools' nodes by state, and each secondary's lag; the caller
// holds mu.
func (b *AlloyDBBuiltin) replicationLocked(in AlloyDBInstance, res *monitoredres.MonitoredResource, at *monitoringpb.TimeInterval) {
	counts := map[[2]string]int64{}
	for _, s := range in.Standbys {
		if !s.Secondary {
			counts[[2]string{s.State, s.Instance}]++
			continue
		}
		lab := func() map[string]string {
			return map[string]string{"application_name": s.ApplicationName, "client_addr": s.ClientAddr, "secondary_project": s.Project,
				"secondary_location": s.Location, "secondary_cluster_id": s.Cluster, "secondary_instance_id": s.Instance}
		}
		b.add(AlloyDBSecondaryLag, lab(), clone(res), at, int64Value(s.ReplayLagMs))
		b.add(AlloyDBNetworkLag, lab(), clone(res), at, int64Value(s.FlushLagMs))
	}
	keys := make([][2]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i][1]+"/"+keys[i][0] < keys[j][1]+"/"+keys[j][0] })
	for _, k := range keys {
		b.add(AlloyDBReplicas, map[string]string{"state": k[0], "replica_instance_id": k[1]}, clone(res), at, int64Value(counts[k]))
	}
}

// instanceWideLocked records in's version, and the mean connections over
// its serving nodes' servers (readings: its one, or each node's); the
// caller holds mu.
func (b *AlloyDBBuiltin) instanceWideLocked(in AlloyDBInstance, readings []AlloyDBInstance, res *monitoredres.MonitoredResource, at *monitoringpb.TimeInterval) {
	if in.DatabaseVersion != "" {
		b.add(AlloyDBVersion, nil, clone(res), at, stringValue(in.DatabaseVersion))
	}
	total, serving := int64(0), 0
	for _, r := range readings {
		if !r.HasServer {
			continue
		}
		serving++
		for _, n := range r.ByState {
			total += n
		}
	}
	if serving > 0 {
		b.add(AlloyDBAvgConnections, nil, clone(res), at, doubleValue(float64(total)/float64(serving)))
	}
}
