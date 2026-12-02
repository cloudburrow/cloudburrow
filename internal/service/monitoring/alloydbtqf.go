package monitoring

// AlloyDB's transparent query forwarding metric (#2354), as Google
// publishes it (docs.cloud.google.com/monitoring/api/metrics_gcp_a_b, the
// alloydb section, read 2026-12-01):
// node/postgres/workload/distributed/tqf_query_count, BETA, "TQF query
// count", DELTA INT64 "1" on alloydb.googleapis.com/InstanceNode, "The
// cumulative count of queries handled by transparent query forwarding.
// Available on Postgres 16 and newer. Sampled every 60 seconds.", by
// status: completed (executed on a replica), fallback (executed on the
// primary), disqualified (could not be forwarded). Each sample's points
// are a node's counts since the last sample, read from its server's
// alloydb_tqf library (17 and 18; a 16 server forwards nothing, so has no
// counts). The forwarding page names the metric
// alloydb.googleapis.com/internal/database/postgresql/workload/distributed/tqf_query_count,
// CUMULATIVE: an internal name Google's metric list does not publish.

import (
	"cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
	"google.golang.org/genproto/googleapis/api/monitoredres"
)

// AlloyDBTQFQueries is the metric.
const AlloyDBTQFQueries = AlloyDBPrefix + "node/postgres/workload/distributed/tqf_query_count"

// AlloyDBTQFStatuses are its status label's values.
var AlloyDBTQFStatuses = []string{"completed", "fallback", "disqualified"}

func init() {
	alloyDBDescriptors = append(alloyDBDescriptors,
		alloyDBDescriptor{AlloyDBTQFQueries, "TQF query count",
			"The cumulative count of queries handled by transparent query forwarding. Available on Postgres 16 and newer.", "1",
			AlloyDBNodeResource, delta, tInt, []string{"status"}})
	for i := range alloyDBDescriptors {
		alloyDBDescriptorByType[alloyDBDescriptors[i].typ] = &alloyDBDescriptors[i]
	}
}

// tqfLocked records a node's forwarding counts since prev's, every status
// each sample. The server's counts start at zero when it starts: with no
// earlier reading of the same node's (a node just made, or its first
// reading), the interval's are all of them, as pgAudit's are; a count
// lower than prev's is a restart, all of it since. The caller holds mu.
func (b *AlloyDBBuiltin) tqfLocked(in, prev AlloyDBInstance, had bool, nr *monitoredres.MonitoredResource, span *monitoringpb.TimeInterval) {
	if !in.HasTQF {
		return
	}
	var base map[string]int64
	if had && prev.HasTQF && prev.NodeID == in.NodeID {
		base = prev.TQF
	}
	for _, st := range AlloyDBTQFStatuses {
		d := in.TQF[st] - base[st]
		if d < 0 {
			d = in.TQF[st]
		}
		b.add(AlloyDBTQFQueries, map[string]string{"status": st}, clone(nr), span, int64Value(d))
	}
}
