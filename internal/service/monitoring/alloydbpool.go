package monitoring

// AlloyDB's managed connection pooling metrics (#2261), as Google publishes
// them (docs.cloud.google.com/monitoring/api/metrics_gcp_a_b, the alloydb
// section, re-read 2026-12-02; docs.cloud.google.com/alloydb/docs/
// configure-managed-connection-pooling, "Monitor managed connection
// pooling"): database/conn_pool/client_connections (status ACTIVE,
// WAITING), server_connections (status ACTIVE, IDLE), num_pools and
// client_connections_avg_wait_time (microseconds), GAUGEs on the Database
// resource, each labelled with its pooler's ID. They are read from each
// pooler's PgBouncer SHOW POOLS and SHOW STATS (internal/poolstats), as
// Cloud SQL's per_database/conn_pool are (#2163). UNVERIFIED (re-read 2026-12-02):
// the status values' case is the descriptions' ("one [ACTIVE, WAITING]");
// Google shows no series.

import (
	"cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
)

const (
	AlloyDBPoolClientConns   = AlloyDBPrefix + "database/conn_pool/client_connections"
	AlloyDBPoolClientAvgWait = AlloyDBPrefix + "database/conn_pool/client_connections_avg_wait_time"
	AlloyDBPoolNumPools      = AlloyDBPrefix + "database/conn_pool/num_pools"
	AlloyDBPoolServerConns   = AlloyDBPrefix + "database/conn_pool/server_connections"
)

// AlloyDBPool is one database's pools in one pooler now.
type AlloyDBPool struct {
	Pooler, Database            string
	Pools                       int64
	ClientActive, ClientWaiting int64
	ServerActive, ServerIdle    int64
	AvgWaitUs                   int64
}

func init() {
	alloyDBDescriptors = append(alloyDBDescriptors,
		alloyDBDescriptor{AlloyDBPoolClientConns, "Client connections", "Number of client connections per database grouped by status.", "1",
			AlloyDBDatabaseResource, gauge, tInt, []string{"status", "pooler"}},
		alloyDBDescriptor{AlloyDBPoolClientAvgWait, "Average wait time",
			"Average wait time spent by clients waiting for a server connection per database in microseconds.", "us",
			AlloyDBDatabaseResource, gauge, tInt, []string{"pooler"}},
		alloyDBDescriptor{AlloyDBPoolNumPools, "Number of connection pools", "Number of connection pools per database.", "1",
			AlloyDBDatabaseResource, gauge, tInt, []string{"pooler"}},
		alloyDBDescriptor{AlloyDBPoolServerConns, "Server connections", "Number of server connections per database grouped by status.", "1",
			AlloyDBDatabaseResource, gauge, tInt, []string{"status", "pooler"}},
	)
	for i := range alloyDBDescriptors {
		alloyDBDescriptorByType[alloyDBDescriptors[i].typ] = &alloyDBDescriptors[i]
	}
}

// poolsLocked records in's poolers' figures now, each database's on its
// Database resource; the caller holds mu.
func (b *AlloyDBBuiltin) poolsLocked(in AlloyDBInstance, at *monitoringpb.TimeInterval) {
	for _, p := range in.Pools {
		res := alloyDBDatabaseRes(in, p.Database)
		lab := func(status string) map[string]string {
			l := map[string]string{"pooler": p.Pooler}
			if status != "" {
				l["status"] = status
			}
			return l
		}
		b.add(AlloyDBPoolClientConns, lab("ACTIVE"), clone(res), at, int64Value(p.ClientActive))
		b.add(AlloyDBPoolClientConns, lab("WAITING"), clone(res), at, int64Value(p.ClientWaiting))
		b.add(AlloyDBPoolServerConns, lab("ACTIVE"), clone(res), at, int64Value(p.ServerActive))
		b.add(AlloyDBPoolServerConns, lab("IDLE"), clone(res), at, int64Value(p.ServerIdle))
		b.add(AlloyDBPoolNumPools, lab(""), clone(res), at, int64Value(p.Pools))
		b.add(AlloyDBPoolClientAvgWait, lab(""), clone(res), at, int64Value(p.AvgWaitUs))
	}
}
