package monitoring

// ---- AlloyDB for PostgreSQL: alloydb.googleapis.com/* (#2251) ----
//
// Google's AlloyDB metrics (https://docs.cloud.google.com/monitoring/api/metrics_gcp_a_b,
// the alloydb section, read 2026-11-25), "Sampled every 60 seconds", on
// the alloydb.googleapis.com/Cluster, Instance and Database resources
// (resource_container, location, cluster_id, instance_id, database). They
// are read from an AlloyDBSource: each instance's server, its pod's own
// counters as the kubelet reports them (CPU time, memory) and the
// server's own figures (pg_stat_activity, pg_stat_database,
// pg_stat_statements and the rest; internal/service/alloydb/insights.go).
// A GAUGE is the sample's reading; a DELTA the change since the last
// sample (none across a restart or a statistics reset, whose counters
// start again from zero). The per-execution metrics (latencies, lock
// time, wait events) and node/* are alloydbinsights.go's (#2253); the
// replication, version and mean connections metrics alloydbreplication.go's
// (#2261); docs/gaps.md lists those not served.

import (
	"math"
	"sort"
	"sync"
	"time"

	"cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
	"google.golang.org/genproto/googleapis/api/distribution"
	labelpb "google.golang.org/genproto/googleapis/api/label"
	metricpb "google.golang.org/genproto/googleapis/api/metric"
	"google.golang.org/genproto/googleapis/api/monitoredres"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// The AlloyDB metric types the console reads.
const (
	AlloyDBPrefix          = "alloydb.googleapis.com/"
	AlloyDBStorage         = AlloyDBPrefix + "cluster/storage/usage"
	AlloyDBLastBackup      = AlloyDBPrefix + "cluster/last_backup_timestamp"
	AlloyDBCPUAvg          = AlloyDBPrefix + "instance/cpu/average_utilization"
	AlloyDBCPUMax          = AlloyDBPrefix + "instance/cpu/maximum_utilization"
	AlloyDBVCPUs           = AlloyDBPrefix + "instance/cpu/vcpus"
	AlloyDBMemAvailable    = AlloyDBPrefix + "instance/memory/min_available_memory"
	AlloyDBConnections     = AlloyDBPrefix + "instance/postgres/total_connections"
	AlloyDBConnLimit       = AlloyDBPrefix + "instance/postgres/connections_limit"
	AlloyDBBackendsByState = AlloyDBPrefix + "instance/postgresql/backends_by_state"
	AlloyDBBackendsByApp   = AlloyDBPrefix + "instance/postgresql/backends_for_top_applications"
	AlloyDBTransactions    = AlloyDBPrefix + "instance/postgres/transaction_count"
	AlloyDBCommits         = AlloyDBPrefix + "instance/postgres/commit_count"
	AlloyDBAborts          = AlloyDBPrefix + "instance/postgres/abort_count"
	AlloyDBNodes           = AlloyDBPrefix + "instance/postgres/instances"
	AlloyDBReplicationLag  = AlloyDBPrefix + "instance/postgres/replication/maximum_lag"
	AlloyDBBlksHit         = AlloyDBPrefix + "instance/postgresql/blks_hit"
	AlloyDBBlksRead        = AlloyDBPrefix + "instance/postgresql/blks_read"
	AlloyDBDeadlocks       = AlloyDBPrefix + "instance/postgresql/deadlock_count"
	AlloyDBTuplesWritten   = AlloyDBPrefix + "instance/postgresql/written_tuples_count"
	AlloyDBTuplesInserted  = AlloyDBPrefix + "instance/postgresql/inserted_tuples_count"
	AlloyDBTuplesUpdated   = AlloyDBPrefix + "instance/postgresql/updated_tuples_count"
	AlloyDBTuplesDeleted   = AlloyDBPrefix + "instance/postgresql/deleted_tuples_count"
	AlloyDBTuplesFetched   = AlloyDBPrefix + "instance/postgresql/fetched_tuples_count"
	AlloyDBTuplesReturned  = AlloyDBPrefix + "instance/postgresql/returned_tuples_count"
	AlloyDBTempBytes       = AlloyDBPrefix + "instance/postgresql/temp_bytes_written_count"
	AlloyDBTempFiles       = AlloyDBPrefix + "instance/postgresql/temp_files_written_count"
	AlloyDBNewConnections  = AlloyDBPrefix + "instance/postgresql/new_connections_count"
	AlloyDBOldestXact      = AlloyDBPrefix + "database/postgresql/vacuum/oldest_transaction_age"
	AlloyDBXIDUtilization  = AlloyDBPrefix + "database/postgresql/vacuum/transaction_id_utilization"
	AlloyDBDBBackends      = AlloyDBPrefix + "database/postgresql/backends_for_top_databases"
	AlloyDBDBCommits       = AlloyDBPrefix + "database/postgresql/committed_transactions_for_top_databases"
	AlloyDBDBRollbacks     = AlloyDBPrefix + "database/postgresql/rolledback_transactions_for_top_databases"
	AlloyDBDBTuples        = AlloyDBPrefix + "database/postgresql/tuples"
	AlloyDBExecTime        = AlloyDBPrefix + "database/postgresql/insights/aggregate/execution_time"
	AlloyDBIOTime          = AlloyDBPrefix + "database/postgresql/insights/aggregate/io_time"
	AlloyDBLockTime        = AlloyDBPrefix + "database/postgresql/insights/aggregate/lock_time"
	AlloyDBRowCount        = AlloyDBPrefix + "database/postgresql/insights/aggregate/row_count"
	AlloyDBSharedBlks      = AlloyDBPrefix + "database/postgresql/insights/aggregate/shared_blk_access_count"
	AlloyDBStatements      = AlloyDBPrefix + "database/postgresql/statements_executed_count"

	AlloyDBClusterResource  = "alloydb.googleapis.com/Cluster"
	AlloyDBInstanceResource = "alloydb.googleapis.com/Instance"
	AlloyDBDatabaseResource = "alloydb.googleapis.com/Database"
)

// AlloyDBDatabase is one database's readings: pg_stat_database's
// counters since its statistics were reset, its connections now, and its
// rows by state where HasTuples.
type AlloyDBDatabase struct {
	Name                                          string
	Backends                                      int64
	Commits, Rollbacks, BlksHit, BlksRead         int64
	Returned, Fetched, Inserted, Updated, Deleted int64
	TempFiles, TempBytes, Deadlocks, Sessions     int64
	Live, Dead                                    int64
	HasTuples                                     bool
}

// AlloyDBLoad is one user's statement totals in one database since
// pg_stat_statements was reset; times in microseconds.
type AlloyDBLoad struct {
	User, Database                    string
	ExecUs, IOReadUs, IOWriteUs, Rows int64
	SharedHit, SharedRead             int64
}

// AlloyDBStatementCount is one database's statements of one operation type
// since pg_stat_statements was reset.
type AlloyDBStatementCount struct {
	Database, Operation string
	Calls               int64
}

// AlloyDBWait is the backends of one user in one database seen waiting on
// a lock of one type (lw, hw or buffer_pin) at the sample.
type AlloyDBWait struct {
	User, Database, LockType string
	Sessions                 int64
}

// AlloyDBInstance is one instance's readings at one sample.
type AlloyDBInstance struct {
	Project, Location, Cluster, Instance string
	// ReadPool is whether it is a read pool instance.
	ReadPool bool
	// VCPUs is each node's vCPUs; Nodes the nodes it is configured with.
	VCPUs, Nodes int64
	// Up is whether its server serves.
	Up bool
	// HasPod is whether the pod's counters below were read: its CPU time
	// since it started, its memory in use (the working set) and the
	// machine's memory (8 GB a vCPU, as AlloyDB's machines have).
	HasPod                    bool
	CPUSeconds                float64
	MemoryUsed, MemoryMachine int64
	// PodStarted is when the server's one pod started, the zero time when
	// it is not known (or more than one pod was read): its CPU time
	// counts from then (#2999).
	PodStarted time.Time
	// HasServer is whether the server's figures below were read.
	HasServer              bool
	MaxConnections         int64
	ByState, ByApplication map[string]int64
	Databases              []AlloyDBDatabase
	XIDUtilization         float64
	OldestAge              map[string]int64
	// Replica is whether the server is a standby, ReplayLagMs its lag.
	Replica     bool
	ReplayLagMs int64
	// HasLoad is whether pg_stat_statements was read into Load and
	// Statements.
	HasLoad    bool
	Load       []AlloyDBLoad
	Statements []AlloyDBStatementCount
	Waits      []AlloyDBWait
	// Queries are the top queries' pg_stat_statements totals (#2253).
	Queries []AlloyDBQuery
	// NodeID is the instance's node when it is its server (a primary, or
	// a read pool of one node): its ID in instance.nodes (a primary's
	// writable_node); "" publishes no node/*.
	NodeID string
	// NodeReadings, for a read pool of more than one node, are each
	// node's own readings, its NodeID set, from its own server (#2277):
	// they give each node's node/* series, and the instance's series are
	// theirs together (summed, the mean and maximum CPU, the least memory
	// available, the most lag); the fields above but its identity, VCPUs
	// and Nodes are then unused.
	NodeReadings []AlloyDBInstance
	// HasNet is whether the pod's network counters were read.
	HasNet           bool
	RxBytes, TxBytes int64
	// HasTelemetry is whether the collector reads the server (#2253):
	// its latency distributions, lock waits and wait events, cumulative.
	HasTelemetry bool
	// HasExecutions is whether Executions has every execution's figures
	// (#2261), which then give the execution, IO, row and block metrics
	// with their client_addr in place of Load's and Queries'.
	HasExecutions bool
	// UltraFastCache is whether the instance has the Ultra Fast Cache (a
	// C4A machine with local SSD); HasStorageReads whether its server's
	// container's storage reads (StorageReadBytes, of BlockSize blocks)
	// were read, for its hit rate (#2261).
	UltraFastCache, HasStorageReads bool
	StorageReadBytes, BlockSize     int64
	Executions                      []AlloyDBExec
	Latencies                       []AlloyDBLatency
	Locks                           []AlloyDBLockWait
	WaitEvents                      []AlloyDBWaitEvent
	// HasAudit is whether pgAudit is on (alloydb.enable_pgaudit) and the
	// collector reads the server: AuditBytes and AuditEntries are the
	// audit records' bytes and entries it processed, cumulative, and
	// AuditBacklog the bytes of the server's log it has not read (#2278).
	HasAudit                               bool
	AuditBytes, AuditEntries, AuditBacklog int64
	// HasML is whether the node's google_ml_integration readings are in
	// ML (#2285): its model calls and registered models.
	HasML bool
	ML    AlloyDBML
	// Autoscaled is whether a read pool's autoscaler is on (#2278): its
	// connections are then instance/postgres/autoscaler_total_connections.
	Autoscaled bool
	// HasTQF is whether TQF has the server's transparent query
	// forwarding counts by status, since it started (#2354).
	HasTQF bool
	TQF    map[string]int64
	// DatabaseVersion is its cluster's database_version, such as
	// POSTGRES_16 (#2261); "" publishes no instance/postgresql/version.
	DatabaseVersion string
	// Standbys are the standbys streaming from its server now, read with
	// HasServer (#2261): its read pools' nodes and its secondaries'
	// instances.
	Standbys []AlloyDBStandby
	// Pools are its managed connection poolers' figures now, by pooler and
	// database (#2261); none when it pools no connections.
	Pools []AlloyDBPool
}

// AlloyDBCluster is one cluster's readings at one sample: its primary's
// databases' size, and its newest backup of each type.
type AlloyDBCluster struct {
	Project, Location, Cluster string
	StorageBytes               int64
	HasStorage                 bool
	LastBackups                map[string]time.Time
}

// AlloyDBSource reads every AlloyDB cluster and instance now.
type AlloyDBSource interface {
	AlloyDBSample() ([]AlloyDBCluster, []AlloyDBInstance)
}

// AlloyDBBuiltin serves alloydb.googleapis.com metrics from an
// AlloyDBSource, sampled every 60 seconds; a read samples first when the
// last sample is older than minGap.
type AlloyDBBuiltin struct {
	src    AlloyDBSource
	now    func() time.Time
	minGap time.Duration

	mu sync.Mutex
	// mirror, while one instance is recorded, is its node: its Instance
	// and Database metrics are recorded on it too (#2253).
	mirror *alloyDBMirror
	// combine, while a read pool's nodes are sampled in turn, counts the
	// nodes' points each instance-wide series has at this sample: the
	// second and later are combined into its first (alloyDBCombine).
	combine map[string]int
	lastAt  time.Time
	// started is when the builtin began, with the process: the model
	// gateway's (#2285, #2286) and the pgAudit collector's (#2278) counts
	// start from zero then, so the first sample's deltas of them span
	// from it (#2697).
	started time.Time
	prev    map[string]AlloyDBInstance
	series  map[string]*monitoringpb.TimeSeries
}

// NewAlloyDBBuiltin returns AlloyDB's metrics, sampled from src.
func NewAlloyDBBuiltin(src AlloyDBSource, now func() time.Time) *AlloyDBBuiltin {
	return &AlloyDBBuiltin{src: src, now: now, minGap: 10 * time.Second, started: now(), prev: map[string]AlloyDBInstance{},
		series: map[string]*monitoringpb.TimeSeries{}}
}

// Sample reads every cluster and instance once.
func (b *AlloyDBBuiltin) Sample() { b.sampleAt(b.now()) }

func alloyDBClusterRes(project, location, cluster string) *monitoredres.MonitoredResource {
	return &monitoredres.MonitoredResource{Type: AlloyDBClusterResource, Labels: map[string]string{
		"resource_container": project, "location": location, "cluster_id": cluster}}
}

func alloyDBInstanceRes(in AlloyDBInstance) *monitoredres.MonitoredResource {
	return &monitoredres.MonitoredResource{Type: AlloyDBInstanceResource, Labels: map[string]string{
		"resource_container": in.Project, "location": in.Location, "cluster_id": in.Cluster, "instance_id": in.Instance}}
}

// alloyDBGenericNodeRes is the generic_node autoscaler_total_connections
// is on. UNVERIFIED (re-read 2026-11-29: docs.cloud.google.com/monitoring/api/metrics_gcp_a_b): its labels' values; Google documents only the
// resource type: the project, the region, the cluster as namespace and
// the instance as node_id.
func alloyDBGenericNodeRes(in AlloyDBInstance) *monitoredres.MonitoredResource {
	return &monitoredres.MonitoredResource{Type: "generic_node", Labels: map[string]string{
		"project_id": in.Project, "location": in.Location, "namespace": in.Cluster, "node_id": in.Instance}}
}

func alloyDBDatabaseRes(in AlloyDBInstance, db string) *monitoredres.MonitoredResource {
	r := alloyDBInstanceRes(in)
	r.Type = AlloyDBDatabaseResource
	r.Labels["database"] = db
	return r
}

// alloyDBMirror is the instance whose node mirrors its metrics.
type alloyDBMirror struct {
	project, location, cluster, instance, node string
}

// add appends a point to its series, and to its node's when the
// instance's node mirrors it; the caller holds mu.
func (b *AlloyDBBuiltin) add(metric string, labels map[string]string, res *monitoredres.MonitoredResource,
	iv *monitoringpb.TimeInterval, v *monitoringpb.TypedValue) {
	d := alloyDBDescriptorOf(metric)
	if d == nil {
		return
	}
	if labels == nil {
		labels = map[string]string{}
	}
	if m := b.mirror; m != nil && res.GetLabels()["instance_id"] == m.instance && res.GetLabels()["cluster_id"] == m.cluster &&
		res.GetLabels()["resource_container"] == m.project {
		if nm := alloyDBNodeMetric(metric); nm != "" {
			if nr := alloyDBNodeRes(res, m.node); nr != nil {
				nl := map[string]string{}
				for k, v := range labels {
					nl[k] = v
				}
				b.mirror = nil
				b.add(nm, nl, nr, iv, clone(v))
				b.mirror = m
			}
		}
	}
	ts := &monitoringpb.TimeSeries{Metric: &metricpb.Metric{Type: metric, Labels: labels}, Resource: res,
		MetricKind: d.kind, ValueType: d.vt, Unit: d.unit}
	k := seriesKey(ts)
	if cur := b.series[k]; cur != nil {
		ts = cur
	} else {
		b.series[k] = ts
	}
	if b.combine != nil && res.GetType() != AlloyDBNodeResource && res.GetType() != AlloyDBNodeDBResource {
		if n := b.combine[k]; n > 0 && len(ts.Points) > 0 {
			last := ts.Points[len(ts.Points)-1]
			last.Value = alloyDBCombine(metric, d.kind, last.GetValue(), v, n)
			b.combine[k] = n + 1
			return
		}
		b.combine[k] = 1
	}
	ts.Points = append(ts.Points, &monitoringpb.Point{Interval: iv, Value: v})
	if len(ts.Points) > tasksRing {
		ts.Points = ts.Points[len(ts.Points)-tasksRing:]
	}
}

// alloyDBDBCounters are the per-database DELTAs, each a pg_stat_database
// counter, and the instance-wide metric that sums it ("" for none).
var alloyDBDBCounters = []struct {
	db, instance string
	v            func(d AlloyDBDatabase) int64
}{
	{AlloyDBDBCommits, AlloyDBCommits, func(d AlloyDBDatabase) int64 { return d.Commits }},
	{AlloyDBDBRollbacks, AlloyDBAborts, func(d AlloyDBDatabase) int64 { return d.Rollbacks }},
	{AlloyDBPrefix + "database/postgresql/blks_hit_for_top_databases", AlloyDBBlksHit, func(d AlloyDBDatabase) int64 { return d.BlksHit }},
	{AlloyDBPrefix + "database/postgresql/blks_read_for_top_databases", AlloyDBBlksRead, func(d AlloyDBDatabase) int64 { return d.BlksRead }},
	{AlloyDBPrefix + "database/postgresql/deadlock_count_for_top_databases", AlloyDBDeadlocks, func(d AlloyDBDatabase) int64 { return d.Deadlocks }},
	{AlloyDBPrefix + "database/postgresql/inserted_tuples_count_for_top_databases", AlloyDBTuplesInserted, func(d AlloyDBDatabase) int64 { return d.Inserted }},
	{AlloyDBPrefix + "database/postgresql/updated_tuples_count_for_top_databases", AlloyDBTuplesUpdated, func(d AlloyDBDatabase) int64 { return d.Updated }},
	{AlloyDBPrefix + "database/postgresql/deleted_tuples_count_for_top_databases", AlloyDBTuplesDeleted, func(d AlloyDBDatabase) int64 { return d.Deleted }},
	{AlloyDBPrefix + "database/postgresql/written_tuples_count_for_top_databases", AlloyDBTuplesWritten, func(d AlloyDBDatabase) int64 { return d.Inserted + d.Updated + d.Deleted }},
	{AlloyDBPrefix + "database/postgresql/fetched_tuples_count_for_top_databases", AlloyDBTuplesFetched, func(d AlloyDBDatabase) int64 { return d.Fetched }},
	{AlloyDBPrefix + "database/postgresql/returned_tuples_count_for_top_databases", AlloyDBTuplesReturned, func(d AlloyDBDatabase) int64 { return d.Returned }},
	{AlloyDBPrefix + "database/postgresql/temp_bytes_written_for_top_databases", AlloyDBTempBytes, func(d AlloyDBDatabase) int64 { return d.TempBytes }},
	{AlloyDBPrefix + "database/postgresql/temp_files_written_for_top_databases", AlloyDBTempFiles, func(d AlloyDBDatabase) int64 { return d.TempFiles }},
	{AlloyDBPrefix + "database/postgresql/new_connections_for_top_databases", AlloyDBNewConnections, func(d AlloyDBDatabase) int64 { return d.Sessions }},
}

func (b *AlloyDBBuiltin) sampleAt(now time.Time) {
	clusters, instances := b.src.AlloyDBSample()
	b.mu.Lock()
	defer b.mu.Unlock()
	start := b.lastAt
	if !start.IsZero() && !now.After(start) {
		return
	}
	at := &monitoringpb.TimeInterval{StartTime: timestamppb.New(now), EndTime: timestamppb.New(now)}
	span := &monitoringpb.TimeInterval{StartTime: timestamppb.New(start), EndTime: timestamppb.New(now)}
	for _, c := range clusters {
		res := alloyDBClusterRes(c.Project, c.Location, c.Cluster)
		if c.HasStorage {
			b.add(AlloyDBStorage, nil, clone(res), at, int64Value(c.StorageBytes))
		}
		b.quotaLocked(c, at, span)
		for _, typ := range sqlKeys(c.LastBackups) {
			b.add(AlloyDBLastBackup, map[string]string{"backup_type": typ}, clone(res), at, int64Value(c.LastBackups[typ].UnixMicro()))
		}
	}
	// Each cluster's primary, for its read pools' replication lag.
	primaries := map[string]AlloyDBInstance{}
	for _, in := range instances {
		if !in.ReadPool {
			primaries[in.Project+"/"+in.Location+"/"+in.Cluster] = in
		}
	}
	seen := map[string]bool{}
	elapsed := now.Sub(start)
	for _, in := range instances {
		key := in.Project + "/" + in.Location + "/" + in.Cluster + "/" + in.Instance
		res := alloyDBInstanceRes(in)
		up := int64(0)
		if in.Up {
			up = in.Nodes
		}
		readings := []AlloyDBInstance{in}
		if len(in.NodeReadings) > 0 {
			// Each node's server (#2277): the instance's nodes that serve
			// are up, each on its own.
			readings, up = in.NodeReadings, 0
			for _, n := range in.NodeReadings {
				if n.Up {
					up++
				}
			}
			b.combine = map[string]int{}
		}
		b.add(AlloyDBNodes, map[string]string{"status": "up"}, clone(res), at, int64Value(up))
		b.add(AlloyDBNodes, map[string]string{"status": "down"}, clone(res), at, int64Value(max(in.Nodes-up, 0)))
		b.add(AlloyDBVCPUs, nil, clone(res), at, int64Value(in.VCPUs))
		for _, r := range readings {
			k := key
			if len(in.NodeReadings) > 0 {
				r.Project, r.Location, r.Cluster, r.Instance, r.ReadPool, r.VCPUs = in.Project, in.Location, in.Cluster, in.Instance, in.ReadPool, in.VCPUs
				k = key + "/" + r.NodeID
			}
			seen[k] = true
			b.sampleOneLocked(r, k, primaries, at, span, start, elapsed)
		}
		b.combine = nil
		b.instanceWideLocked(in, readings, res, at)
		if in.Autoscaled {
			// The connections the autoscaler reads (#2278), across the
			// pool's serving nodes.
			total, read := int64(0), false
			for _, r := range readings {
				if r.HasServer {
					read = true
					for _, n := range r.ByState {
						total += n
					}
				}
			}
			if read {
				b.add(AlloyDBAutoscalerConnections, nil, alloyDBGenericNodeRes(in), at, int64Value(total))
			}
		}
	}
	for k := range b.prev {
		if !seen[k] {
			delete(b.prev, k)
		}
	}
	b.lastAt = now
}

// sampleOneLocked records one server's readings, prev's under key: an
// instance's, or one node's of a read pool of more than one (#2277),
// whose instance-wide points are combined; the caller holds mu.
func (b *AlloyDBBuiltin) sampleOneLocked(in AlloyDBInstance, key string, primaries map[string]AlloyDBInstance,
	at, span *monitoringpb.TimeInterval, start time.Time, elapsed time.Duration) {
	res := alloyDBInstanceRes(in)
	prev, had := b.prev[key]
	withPrev := had && !start.IsZero() && elapsed > 0
	// The counts that start at zero with this process, as the builtin
	// does (the model gateway's, #2285, #2286, and the pgAudit collector's,
	// #2278): the first sample's are what they counted since then, over
	// the span from the builtin's start, not a baseline later samples
	// count from, which lost everything counted before it (#2697). The
	// pods' and servers' counters may predate the process and stay the
	// first sample's baseline.
	ownSpan, ownCounting := span, !start.IsZero() && elapsed > 0
	if end := at.GetEndTime().AsTime(); start.IsZero() && end.After(b.started) {
		ownSpan, ownCounting = &monitoringpb.TimeInterval{StartTime: timestamppb.New(b.started), EndTime: at.GetEndTime()}, true
	}
	b.mirror = nil
	if in.NodeID != "" {
		b.mirror = &alloyDBMirror{project: in.Project, location: in.Location, cluster: in.Cluster, instance: in.Instance, node: in.NodeID}
		nr := alloyDBNodeRes(res, in.NodeID)
		uptime := 0.0
		if in.Up {
			uptime = 1
		}
		b.add(AlloyDBNodeUptime, nil, nr, at, doubleValue(uptime))
		if withPrev && in.HasNet && prev.HasNet && in.RxBytes >= prev.RxBytes && in.TxBytes >= prev.TxBytes && prev.NodeID == in.NodeID {
			b.add(AlloyDBNodeReceived, nil, clone(nr), span, int64Value(in.RxBytes-prev.RxBytes))
			b.add(AlloyDBNodeSent, nil, clone(nr), span, int64Value(in.TxBytes-prev.TxBytes))
		}
		if in.HasServer && in.Replica && in.ReadPool {
			b.add(AlloyDBNodeReplayLag, nil, clone(nr), at, int64Value(in.ReplayLagMs))
		}
		if in.HasML {
			// AlloyDB AI's model calls (#2285), counted from the gateway's
			// start (ownSpan).
			b.mlLocked(in, prev, had, nr, at, ownSpan, ownCounting)
		}
		if !start.IsZero() && elapsed > 0 {
			// Transparent query forwarding (#2354).
			b.tqfLocked(in, prev, had, nr, span)
		}
		if in.HasAudit {
			// pgAudit's pipeline (#2278).
			b.add(AlloyDBAuditBacklog, nil, clone(nr), at, int64Value(in.AuditBacklog))
			// The collector's counts start at zero (with the server's
			// telemetry, or the flag turned on): with no earlier reading of
			// them, the interval's are all of them, the first sample's
			// since the builtin's start (ownSpan).
			var pb, pe int64
			if had && prev.HasAudit && prev.NodeID == in.NodeID {
				pb, pe = prev.AuditBytes, prev.AuditEntries
			}
			if ownCounting && in.AuditBytes >= pb && in.AuditEntries >= pe {
				b.add(AlloyDBAuditBytes, nil, clone(nr), ownSpan, int64Value(in.AuditBytes-pb))
				b.add(AlloyDBAuditEntries, nil, clone(nr), ownSpan, int64Value(in.AuditEntries-pe))
			}
		}
	}
	if in.HasPod {
		if in.MemoryMachine > 0 {
			avail := in.MemoryMachine - in.MemoryUsed
			if avail < 0 {
				avail = 0
			}
			b.add(AlloyDBMemAvailable, nil, clone(res), at, int64Value(avail))
		}
		// The span the CPU time is used over: since the last sample, or,
		// for a pod started since then (a new instance's server, or one
		// restarted), since the pod started, whose CPU time counts from
		// zero then. A new server's first reading is then the first
		// sample after it starts serving, not the second (#2999): up to
		// two minutes went by before System insights' CPU utilization
		// had a reading, as the page says it has after one.
		var used float64
		var over time.Duration
		from := start
		if from.IsZero() {
			from = b.started
		}
		samePod := in.PodStarted.IsZero() || prev.PodStarted.IsZero() || in.PodStarted.Equal(prev.PodStarted)
		switch {
		case withPrev && prev.HasPod && samePod && in.CPUSeconds >= prev.CPUSeconds:
			used, over = in.CPUSeconds-prev.CPUSeconds, elapsed
		case !in.PodStarted.IsZero() && in.PodStarted.After(from) && in.CPUSeconds > 0 &&
			at.GetEndTime().AsTime().Sub(in.PodStarted) >= b.minGap:
			used, over = in.CPUSeconds, at.GetEndTime().AsTime().Sub(in.PodStarted)
		}
		if over > 0 && in.VCPUs > 0 {
			// One server: its mean and maximum are the same; a read
			// pool's nodes' are combined (alloyDBCombine).
			pct := used / over.Seconds() / float64(in.VCPUs) * 100
			b.add(AlloyDBCPUAvg, nil, clone(res), at, doubleValue(pct))
			b.add(AlloyDBCPUMax, nil, clone(res), at, doubleValue(pct))
		}
	}
	if in.HasServer {
		total := int64(0)
		for _, st := range sqlKeys(in.ByState) {
			total += in.ByState[st]
			b.add(AlloyDBBackendsByState, map[string]string{"state": st}, clone(res), at, int64Value(in.ByState[st]))
		}
		for _, app := range sqlKeys(in.ByApplication) {
			b.add(AlloyDBBackendsByApp, map[string]string{"application_name": app}, clone(res), at, int64Value(in.ByApplication[app]))
		}
		b.add(AlloyDBConnections, nil, clone(res), at, int64Value(total))
		b.add(AlloyDBConnLimit, nil, clone(res), at, int64Value(in.MaxConnections))
		b.add(AlloyDBXIDUtilization, nil, clone(res), at, doubleValue(in.XIDUtilization))
		b.replicationLocked(in, res, at)
		for _, typ := range sqlKeys(in.OldestAge) {
			b.add(AlloyDBOldestXact, map[string]string{"type": typ}, clone(res), at, int64Value(in.OldestAge[typ]))
		}
		if in.Replica && in.ReadPool {
			if p, ok := primaries[in.Project+"/"+in.Location+"/"+in.Cluster]; ok {
				b.add(AlloyDBReplicationLag, map[string]string{"replica_instance_id": in.Instance}, alloyDBInstanceRes(p), at, int64Value(in.ReplayLagMs))
			}
		}
		for _, d := range in.Databases {
			b.add(AlloyDBDBBackends, nil, alloyDBDatabaseRes(in, d.Name), at, int64Value(d.Backends))
			if d.HasTuples {
				b.add(AlloyDBDBTuples, map[string]string{"state": "live"}, alloyDBDatabaseRes(in, d.Name), at, int64Value(d.Live))
				b.add(AlloyDBDBTuples, map[string]string{"state": "dead"}, alloyDBDatabaseRes(in, d.Name), at, int64Value(d.Dead))
			}
		}
		if withPrev && prev.HasServer {
			b.ufcLocked(in, prev, res, at)
			b.deltasLocked(in, prev, res, span)
			b.queriesLocked(in, prev, span)
		}
	}
	// Managed connection pooling (#2261).
	b.poolsLocked(in, at)
	switch {
	case withPrev && prev.HasTelemetry:
		b.telemetryLocked(in, prev, res, span)
		in.Executions = b.executionsLocked(in, prev, span)
	case in.HasTelemetry && ownCounting:
		// The collector's first reading of this server (#2723): its
		// latencies, lock waits, wait events and executions start at zero
		// with it, which began after the last sample (or with this
		// process, at the first), reading a server started since from its
		// start and one found running from then on. They are all this
		// span's, not a baseline, which lost up to a minute of every new
		// instance's queries. CloudBurrow's own statements (its set-up's,
		// on the server's socket, and the collector's) are never in them.
		base := AlloyDBInstance{HasTelemetry: true, HasExecutions: in.HasExecutions}
		b.telemetryLocked(in, base, res, ownSpan)
		in.Executions = b.executionsLocked(in, base, ownSpan)
	}
	b.mirror = nil
	b.prev[key] = in
}

// deltasLocked records in's DELTAs over span, against prev's counters;
// a counter that went down (a restart, a reset) records nothing.
func (b *AlloyDBBuiltin) deltasLocked(in, prev AlloyDBInstance, res *monitoredres.MonitoredResource, span *monitoringpb.TimeInterval) {
	old := map[string]AlloyDBDatabase{}
	for _, d := range prev.Databases {
		old[d.Name] = d
	}
	sums := map[string]int64{}
	sumsOK := map[string]bool{}
	var commits, aborts int64
	txOK := true
	for _, c := range alloyDBDBCounters {
		sumsOK[c.instance] = true
	}
	for _, d := range in.Databases {
		o, ok := old[d.Name]
		for _, c := range alloyDBDBCounters {
			if !ok {
				sumsOK[c.instance] = false
				continue
			}
			n := c.v(d) - c.v(o)
			if n < 0 {
				sumsOK[c.instance] = false
				continue
			}
			b.add(c.db, nil, alloyDBDatabaseRes(in, d.Name), span, int64Value(n))
			sums[c.instance] += n
			switch c.instance {
			case AlloyDBCommits:
				commits += n
			case AlloyDBAborts:
				aborts += n
			}
		}
		if !ok || d.Commits < o.Commits || d.Rollbacks < o.Rollbacks {
			txOK = false
		}
	}
	for _, c := range alloyDBDBCounters {
		// The instance-wide tuples written is the sum of the three below.
		if c.instance != "" && c.instance != AlloyDBTuplesWritten && sumsOK[c.instance] {
			b.add(c.instance, nil, clone(res), span, int64Value(sums[c.instance]))
		}
	}
	if sumsOK[AlloyDBTuplesInserted] && sumsOK[AlloyDBTuplesUpdated] && sumsOK[AlloyDBTuplesDeleted] {
		b.add(AlloyDBTuplesWritten, nil, clone(res), span, int64Value(sums[AlloyDBTuplesInserted]+sums[AlloyDBTuplesUpdated]+sums[AlloyDBTuplesDeleted]))
	}
	if txOK {
		b.add(AlloyDBTransactions, nil, clone(res), span, int64Value(commits+aborts))
	}
	if !in.HasLoad || !prev.HasLoad {
		return
	}
	b.loadLocked(in, prev, span)
	oldStmt := map[[2]string]int64{}
	for _, s := range prev.Statements {
		oldStmt[[2]string{s.Database, s.Operation}] = s.Calls
	}
	for _, s := range in.Statements {
		n := s.Calls - oldStmt[[2]string{s.Database, s.Operation}]
		if n < 0 {
			continue
		}
		b.add(AlloyDBStatements, map[string]string{"operation_type": s.Operation}, alloyDBDatabaseRes(in, s.Database), span, int64Value(n))
	}
}

// loadLocked records the insights aggregate DELTAs from pg_stat_statements'
// totals per user and database, where every execution's figures are not
// read (executionsLocked): with no client_addr, which pg_stat_statements
// does not record. The caller holds mu.
func (b *AlloyDBBuiltin) loadLocked(in, prev AlloyDBInstance, span *monitoringpb.TimeInterval) {
	if !alloyDBStatementTotals(in, prev) {
		return
	}
	oldLoad := map[[2]string]AlloyDBLoad{}
	for _, l := range prev.Load {
		oldLoad[[2]string{l.User, l.Database}] = l
	}
	for _, l := range in.Load {
		o, ok := oldLoad[[2]string{l.User, l.Database}]
		if !ok {
			// New since the last sample: its totals are this span's.
			o = AlloyDBLoad{}
		}
		if l.ExecUs < o.ExecUs || l.Rows < o.Rows || l.SharedHit < o.SharedHit || l.SharedRead < o.SharedRead ||
			l.IOReadUs < o.IOReadUs || l.IOWriteUs < o.IOWriteUs {
			continue
		}
		dr := alloyDBDatabaseRes(in, l.Database)
		lab := func(extra ...string) map[string]string {
			m := map[string]string{"user": l.User, "client_addr": ""}
			for i := 0; i+1 < len(extra); i += 2 {
				m[extra[i]] = extra[i+1]
			}
			return m
		}
		b.add(AlloyDBExecTime, lab(), clone(dr), span, int64Value(l.ExecUs-o.ExecUs))
		b.add(AlloyDBIOTime, lab("io_type", "read"), clone(dr), span, int64Value(l.IOReadUs-o.IOReadUs))
		b.add(AlloyDBIOTime, lab("io_type", "write"), clone(dr), span, int64Value(l.IOWriteUs-o.IOWriteUs))
		b.add(AlloyDBRowCount, lab(), clone(dr), span, int64Value(l.Rows-o.Rows))
		b.add(AlloyDBSharedBlks, lab("access_type", "hit"), clone(dr), span, int64Value(l.SharedHit-o.SharedHit))
		b.add(AlloyDBSharedBlks, lab("access_type", "miss"), clone(dr), span, int64Value(l.SharedRead-o.SharedRead))
	}
	// Lock time, without the collector's 1 s samples (telemetryLocked):
	// the backends seen waiting at this sample, times the span.
	us := span.GetEndTime().AsTime().Sub(span.GetStartTime().AsTime()).Microseconds()
	for _, w := range in.Waits {
		if in.HasTelemetry {
			break
		}
		b.add(AlloyDBLockTime, map[string]string{"user": w.User, "client_addr": "", "lock_type": w.LockType},
			alloyDBDatabaseRes(in, w.Database), span, int64Value(w.Sessions*us))
	}
}

// alloyDBDescriptor is one metric as Google publishes it.
type alloyDBDescriptor struct {
	typ, name, desc, unit, resource string
	kind                            metricpb.MetricDescriptor_MetricKind
	vt                              metricpb.MetricDescriptor_ValueType
	labels                          []string
}

const alloyDBSampled = " Sampled every 60 seconds. After sampling, data is not visible for up to 180 seconds."

var alloyDBDescriptors = []alloyDBDescriptor{
	{AlloyDBStorage, "Cluster storage usage", "The total AlloyDB storage in bytes across the entire cluster.", "By", AlloyDBClusterResource, gauge, tInt, nil},
	{AlloyDBLastBackup, "Creation timestamp of the latest backup for the cluster", "Creation timestamp of the latest backup for the cluster.", "us", AlloyDBClusterResource, gauge, tInt, []string{"backup_type"}},
	{AlloyDBCPUAvg, "Mean CPU utilization", "Mean CPU utilization across all currently serving nodes of the instance from 0 to 100.", "10^2.%", AlloyDBInstanceResource, gauge, tDouble, nil},
	{AlloyDBCPUMax, "Maximum CPU utilization", "Maximum CPU utilization across all currently serving nodes of the instance from 0 to 100.", "10^2.%", AlloyDBInstanceResource, gauge, tDouble, nil},
	{AlloyDBVCPUs, "vCPUs allocated per node", "The number of vCPUs allocated to each node in the instance.", "1", AlloyDBInstanceResource, gauge, tInt, nil},
	{AlloyDBMemAvailable, "Minimum available memory", "The minimum available memory across all currently serving nodes of the instance. The available memory is an estimate of memory in bytes available for allocation on the VM including memory that is currently used, but can be potentially freed.", "By", AlloyDBInstanceResource, gauge, tInt, nil},
	{AlloyDBConnections, "Total connections per instance", "The number of active and idle connections to the AlloyDB instance across serving nodes of the instance.", "1", AlloyDBInstanceResource, gauge, tInt, nil},
	{AlloyDBConnLimit, "Limit on connections per node", "The current limit on the number of connections per node of the AlloyDB instance.", "1", AlloyDBInstanceResource, gauge, tInt, nil},
	{AlloyDBBackendsByState, "Number of connections to the instance per connection state", "The current number of connections to the instance grouped by the state: idle, active, idle_in_transaction, idle_in_transaction_aborted, disabled, and fastpath_function_call.", "1", AlloyDBInstanceResource, gauge, tInt, []string{"state"}},
	{AlloyDBBackendsByApp, "Number of connections to the instance per application", "The current number of connections to the AlloyDB instance, grouped by applications for top 500 applications.", "1", AlloyDBInstanceResource, gauge, tInt, []string{"application_name"}},
	{AlloyDBTransactions, "Instance transaction count", "The number of committed and rolled back transactions across all serving nodes of the instance.", "1", AlloyDBInstanceResource, delta, tInt, nil},
	{AlloyDBCommits, "Instance commit count", "The number of committed transactions across all serving nodes of the instance.", "1", AlloyDBInstanceResource, delta, tInt, nil},
	{AlloyDBAborts, "Instance abort count", "The number of transactions that were rolled back across all serving nodes of the instance.", "1", AlloyDBInstanceResource, delta, tInt, nil},
	{AlloyDBNodes, "Number and status of nodes", "The number of nodes in the instance, along with their status, which can be either up or down.", "1", AlloyDBInstanceResource, gauge, tInt, []string{"status"}},
	{AlloyDBReplicationLag, "Maximum replication lag", "The maximum replication time lag calculated across all serving read replicas of the instance. The replication time lag is derived from the replay_lag value.", "ms", AlloyDBInstanceResource, gauge, tInt, []string{"replica_instance_id"}},
	{AlloyDBBlksHit, "Blocks hit", "Number of times Postgres found the requested block in the buffer cache.", "1", AlloyDBInstanceResource, delta, tInt, nil},
	{AlloyDBBlksRead, "Blocks miss", "Number of blocks read by Postgres that were not in the buffer cache.", "1", AlloyDBInstanceResource, delta, tInt, nil},
	{AlloyDBDeadlocks, "Number of deadlocks", "Number of deadlocks detected in the instance.", "1", AlloyDBInstanceResource, delta, tInt, nil},
	{AlloyDBTuplesWritten, "Number of tuples written", "Number of rows written while processing the queries in the instance since the last sample.", "1", AlloyDBInstanceResource, delta, tInt, nil},
	{AlloyDBTuplesInserted, "Number of tuples inserted", "Number of rows inserted while processing the queries in the instance since the last sample.", "1", AlloyDBInstanceResource, delta, tInt, nil},
	{AlloyDBTuplesUpdated, "Number of tuples updated", "Number of rows updated while processing the queries in the instance since the last sample.", "1", AlloyDBInstanceResource, delta, tInt, nil},
	{AlloyDBTuplesDeleted, "Number of tuples deleted", "Number of rows deleted while processing the queries in the instance since the last sample.", "1", AlloyDBInstanceResource, delta, tInt, nil},
	{AlloyDBTuplesFetched, "Number of tuples fetched", "Number of rows fetched while processing the queries in the instance since the last sample.", "1", AlloyDBInstanceResource, delta, tInt, nil},
	{AlloyDBTuplesReturned, "Number of tuples scanned", "Number of rows scanned while processing the queries in the instance since the last sample.", "1", AlloyDBInstanceResource, delta, tInt, nil},
	{AlloyDBTempBytes, "Bytes written to temporary files", "The total amount of data(in bytes) written to temporary files by the queries while performing internal algorithms like join, sort etc.", "By", AlloyDBInstanceResource, delta, tInt, nil},
	{AlloyDBTempFiles, "Temporary files used for writing data", "The number of temporary files used for writing data in the instance while performing internal algorithms like join, sort etc.", "1", AlloyDBInstanceResource, delta, tInt, nil},
	{AlloyDBNewConnections, "Number of new connections added to the instance", "The number of new connections added to the instance.", "1", AlloyDBInstanceResource, delta, tInt, nil},
	{AlloyDBOldestXact, "Oldest transaction age", "Current age of the oldest uncommitted transaction. It's measured in the number of transactions that started since the oldest transaction.", "1", AlloyDBInstanceResource, gauge, tInt, []string{"type"}},
	{AlloyDBXIDUtilization, "Transaction ID utilization", "The current percentage of transaction ID space consumed by the AlloyDB instance. It records the number of unvacuumed transactions as a percentage of the 2-billion maximum.", "1", AlloyDBInstanceResource, gauge, tDouble, nil},
	{AlloyDBDBBackends, "Number of connections to the instance per database", "The current number of connections per database to the instance for top 500 dbs.", "1", AlloyDBDatabaseResource, gauge, tInt, nil},
	{AlloyDBDBCommits, "Number of committed transactions per database", "Total number of transactions committed per database for top 500 databases.", "1", AlloyDBDatabaseResource, delta, tInt, nil},
	{AlloyDBDBRollbacks, "Number of rolledback transactions per database", "Total number of transactions rolledback per database for top 500 databases.", "1", AlloyDBDatabaseResource, delta, tInt, nil},
	{AlloyDBPrefix + "database/postgresql/blks_hit_for_top_databases", "Blocks hit per database", "Number of times Postgres found the requested block in the buffer cache per database for top 500 databases.", "1", AlloyDBDatabaseResource, delta, tInt, nil},
	{AlloyDBPrefix + "database/postgresql/blks_read_for_top_databases", "Blocks miss per database", "Number of blocks read by Postgres that were not in the buffer cache per database for top 500 databases.", "1", AlloyDBDatabaseResource, delta, tInt, nil},
	{AlloyDBPrefix + "database/postgresql/deadlock_count_for_top_databases", "Number of deadlocks per database", "Total number of deadlocks detected in the instance per database for top 500 dbs.", "1", AlloyDBDatabaseResource, delta, tInt, nil},
	{AlloyDBPrefix + "database/postgresql/inserted_tuples_count_for_top_databases", "Number of tuples inserted per database", "The total number of rows inserted per db for top 500 dbs as a result of the queries in the instance.", "1", AlloyDBDatabaseResource, delta, tInt, nil},
	{AlloyDBPrefix + "database/postgresql/updated_tuples_count_for_top_databases", "Number of tuples updated per database", "The total number of rows updated per db for top 500 dbs as a result of the queries in the instance.", "1", AlloyDBDatabaseResource, delta, tInt, nil},
	{AlloyDBPrefix + "database/postgresql/deleted_tuples_count_for_top_databases", "Number of tuples deleted per database", "The total number of rows deleted per db for top 500 dbs as a result of the queries in the instance.", "1", AlloyDBDatabaseResource, delta, tInt, nil},
	{AlloyDBPrefix + "database/postgresql/written_tuples_count_for_top_databases", "Number of tuples written", "The total number of rows written(inserted,updated,deleted) per db for top 500 dbs as a result of the queries in the instance.", "1", AlloyDBDatabaseResource, delta, tInt, nil},
	{AlloyDBPrefix + "database/postgresql/fetched_tuples_count_for_top_databases", "Number of tuples fetched per database", "The total number of rows fetched per db for top 500 dbs as a result of the queries in the instance.", "1", AlloyDBDatabaseResource, delta, tInt, nil},
	{AlloyDBPrefix + "database/postgresql/returned_tuples_count_for_top_databases", "Number of tuples scanned per database", "The total number of rows scanned per database for top 500 dbs while processing the queries in the instance.", "1", AlloyDBDatabaseResource, delta, tInt, nil},
	{AlloyDBPrefix + "database/postgresql/temp_bytes_written_for_top_databases", "Bytes written to temporary files per database", "The total amount of data(in bytes) written to temporary files by the queries per database for top 500 dbs.", "By", AlloyDBDatabaseResource, delta, tInt, nil},
	{AlloyDBPrefix + "database/postgresql/temp_files_written_for_top_databases", "Temporary files used for writing data per database", "The number of temporary files used for writing data per database while performing internal algorithms like join, sort etc for top 500 dbs.", "1", AlloyDBDatabaseResource, delta, tInt, nil},
	{AlloyDBPrefix + "database/postgresql/new_connections_for_top_databases", "Number of connections added per database", "Total number of new connections added per database for top 500 databases to the instance.", "1", AlloyDBDatabaseResource, delta, tInt, nil},
	{AlloyDBDBTuples, "Number of tuples (rows) in the database.", "Number of tuples (rows) by state per database in the instance. This metric will only be exposed when the number of db's is less than 50.", "1", AlloyDBDatabaseResource, gauge, tInt, []string{"state"}},
	{AlloyDBExecTime, "Execution time", "Accumulated query execution time since the last sample.This is the sum of CPU time, IO wait time, lock wait time, process context switch, and scheduling for all the processes involved in the query execution.", "us{CPU}", AlloyDBDatabaseResource, delta, tInt, []string{"user", "client_addr"}},
	{AlloyDBIOTime, "IO time", "Accumulated IO time since the last sample.", "us", AlloyDBDatabaseResource, delta, tInt, []string{"user", "client_addr", "io_type"}},
	{AlloyDBLockTime, "Lock time", "Accumulated lock wait time since the last sample.", "us", AlloyDBDatabaseResource, delta, tInt, []string{"user", "client_addr", "lock_type"}},
	{AlloyDBRowCount, "Affected rows", "The number of retrieved or affected rows since the last sample.", "1", AlloyDBDatabaseResource, delta, tInt, []string{"user", "client_addr"}},
	{AlloyDBSharedBlks, "Shared blocks cache access", "Shared blocks (regular tables and indexed) accessed by statement execution.", "1", AlloyDBDatabaseResource, delta, tInt, []string{"user", "client_addr", "access_type"}},
	{AlloyDBStatements, "Statements executed count", "Total count of statements executed in the instance per database per operation_type. Only available for instances with Query insights enabled.", "1", AlloyDBDatabaseResource, delta, tInt, []string{"operation_type"}},
}

var alloyDBDescriptorByType = func() map[string]*alloyDBDescriptor {
	m := map[string]*alloyDBDescriptor{}
	for i := range alloyDBDescriptors {
		m[alloyDBDescriptors[i].typ] = &alloyDBDescriptors[i]
	}
	return m
}()

func alloyDBDescriptorOf(t string) *alloyDBDescriptor { return alloyDBDescriptorByType[t] }

func (b *AlloyDBBuiltin) Descriptors(project string) []*metricpb.MetricDescriptor {
	out := make([]*metricpb.MetricDescriptor, 0, len(alloyDBDescriptors))
	for _, d := range alloyDBDescriptors {
		md := &metricpb.MetricDescriptor{Name: descriptorName(project, d.typ), Type: d.typ, MetricKind: d.kind, ValueType: d.vt,
			Unit: d.unit, DisplayName: d.name, Description: d.desc + alloyDBSampledText(d.typ), MonitoredResourceTypes: []string{d.resource}}
		for _, l := range d.labels {
			md.Labels = append(md.Labels, &labelpb.LabelDescriptor{Key: l, ValueType: labelpb.LabelDescriptor_STRING})
		}
		out = append(out, md)
	}
	return out
}

func (b *AlloyDBBuiltin) Series(project, metricType string, start, end time.Time) ([]*monitoringpb.TimeSeries, error) {
	if alloyDBDescriptorOf(metricType) == nil {
		return nil, nil
	}
	at := b.now()
	b.mu.Lock()
	stale := b.lastAt.IsZero() || at.Sub(b.lastAt) >= b.minGap
	b.mu.Unlock()
	if stale && !end.Before(at) {
		b.sampleAt(at)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []*monitoringpb.TimeSeries
	for _, ts := range b.series {
		if l := ts.GetResource().GetLabels(); ts.GetMetric().GetType() != metricType || l["resource_container"] != project && l["project_id"] != project {
			continue
		}
		c := &monitoringpb.TimeSeries{Metric: clone(ts.Metric), Resource: clone(ts.Resource),
			MetricKind: ts.MetricKind, ValueType: ts.ValueType, Unit: ts.Unit}
		for _, p := range ts.Points {
			e := p.GetInterval().GetEndTime().AsTime()
			if !e.Before(start) && !e.After(end) {
				c.Points = append(c.Points, clone(p))
			}
		}
		if len(c.Points) > 0 {
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return seriesKey(out[i]) < seriesKey(out[j]) })
	return out, nil
}

// alloyDBCombine is an instance-wide point of a read pool's nodes (#2277)
// with one more node's value v, after n nodes' (old): a DELTA's sum; a
// gauge's sum of connections, the nodes' mean CPU utilization and Ultra
// Fast Cache hit rate, their least available memory, and otherwise their
// largest (the maximum CPU utilization and replication lag, the oldest
// transaction, the database's tuples, which every node holds alike).
func alloyDBCombine(metric string, kind metricpb.MetricDescriptor_MetricKind, old, v *monitoringpb.TypedValue, n int) *monitoringpb.TypedValue {
	num := func(t *monitoringpb.TypedValue) float64 {
		if _, ok := t.GetValue().(*monitoringpb.TypedValue_Int64Value); ok {
			return float64(t.GetInt64Value())
		}
		return t.GetDoubleValue()
	}
	pick := func(f float64) *monitoringpb.TypedValue {
		if _, ok := old.GetValue().(*monitoringpb.TypedValue_Int64Value); ok {
			return int64Value(int64(math.Round(f)))
		}
		return doubleValue(f)
	}
	if kind == delta {
		if d := old.GetDistributionValue(); d != nil {
			return &monitoringpb.TypedValue{Value: &monitoringpb.TypedValue_DistributionValue{DistributionValue: mergeDistributions(d, v.GetDistributionValue())}}
		}
		if _, ok := old.GetValue().(*monitoringpb.TypedValue_Int64Value); ok {
			return int64Value(old.GetInt64Value() + v.GetInt64Value())
		}
		return doubleValue(old.GetDoubleValue() + v.GetDoubleValue())
	}
	a, b := num(old), num(v)
	switch metric {
	case AlloyDBConnections, AlloyDBBackendsByState, AlloyDBBackendsByApp, AlloyDBDBBackends:
		return pick(a + b)
	case AlloyDBCPUAvg, AlloyDBUFCHitRate:
		return pick(a + (b-a)/float64(n+1))
	case AlloyDBMemAvailable:
		return pick(math.Min(a, b))
	}
	return pick(math.Max(a, b))
}

// mergeDistributions is a and b's values together, of the same buckets.
func mergeDistributions(a, b *distribution.Distribution) *distribution.Distribution {
	if b == nil || b.GetCount() == 0 {
		return a
	}
	if a.GetCount() == 0 {
		return b
	}
	na, nb := float64(a.GetCount()), float64(b.GetCount())
	out := &distribution.Distribution{Count: a.GetCount() + b.GetCount(), BucketOptions: a.GetBucketOptions()}
	out.Mean = (a.GetMean()*na + b.GetMean()*nb) / (na + nb)
	d := a.GetMean() - b.GetMean()
	out.SumOfSquaredDeviation = a.GetSumOfSquaredDeviation() + b.GetSumOfSquaredDeviation() + d*d*na*nb/(na+nb)
	n := max(len(a.GetBucketCounts()), len(b.GetBucketCounts()))
	out.BucketCounts = make([]int64, n)
	for i := range out.BucketCounts {
		if i < len(a.GetBucketCounts()) {
			out.BucketCounts[i] += a.GetBucketCounts()[i]
		}
		if i < len(b.GetBucketCounts()) {
			out.BucketCounts[i] += b.GetBucketCounts()[i]
		}
	}
	return out
}
