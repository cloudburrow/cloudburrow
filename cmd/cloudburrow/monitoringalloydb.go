package main

// AlloyDB's metrics in Cloud Monitoring (#2251) are read from each
// instance's server: its pod's CPU time and memory from the kubelet's
// /stats/summary (as Cloud SQL's are, monitoringsql.go) and the server's
// own figures through alloydb.Server.NodeStats, and the collector's
// per-execution readings through alloydb.Server.NodeTelemetry (#2253). A
// cluster's storage is what its primary stores: its databases and its WAL
// files; its last backups are its READY backups'. Each node has node/*
// too, its node_id its ID in instance.nodes (a primary's writable_node):
// a read pool of more than one node runs a server per node (#2277), each
// read on its own (monitoring.AlloyDBInstance.NodeReadings).

import (
	"context"
	"strings"
	"time"
	"unicode/utf8"

	alloydbpb "cloud.google.com/go/alloydb/apiv1/alloydbpb"

	"github.com/cloudburrow/cloudburrow/internal/service/alloydb"
	"github.com/cloudburrow/cloudburrow/internal/service/monitoring"
)

// alloyDBMachineBytes is an AlloyDB machine's memory a vCPU: Google's
// machines have 8 GB a vCPU (2 vCPU, 16 GB and up).
const alloyDBMachineBytes = 8 << 30

// monitoringAlloyDB is monitoring.AlloyDBSource over the instance's
// AlloyDB: project's clusters, or every project's when it is "".
type monitoringAlloyDB struct {
	srv                            func() *alloydb.Server
	kubeconfig, namespace, project string
}

func (m monitoringAlloyDB) AlloyDBSample() ([]monitoring.AlloyDBCluster, []monitoring.AlloyDBInstance) {
	srv := m.srv()
	if srv == nil {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), sqlMetricsTimeout)
	defer cancel()
	all := srv.MetricInstances(m.project)
	clusters := srv.MetricClusters(m.project)
	if len(all) == 0 && len(clusters) == 0 {
		return nil, nil
	}
	pods := monitoringSQL{kubeconfig: m.kubeconfig, namespace: m.namespace}.pods(ctx)
	storage := map[string]int64{}
	// Each server's instance, for the standbys a server's
	// pg_stat_replication names (#2261): every project's, as a secondary
	// cluster's instance may be another project's.
	byServer := map[string]alloydb.MetricInstance{}
	every := all
	if m.project != "" {
		every = srv.MetricInstances("")
	}
	for _, mi := range every {
		for _, sv := range mi.Servers {
			byServer[sv] = mi
		}
	}
	var out []monitoring.AlloyDBInstance
	for _, mi := range all {
		r := monitoring.AlloyDBInstance{Project: mi.Project, Location: mi.Location, Cluster: mi.Cluster, Instance: mi.Instance,
			ReadPool: mi.Type == alloydbpb.Instance_READ_POOL, VCPUs: int64(mi.CPUs), Nodes: int64(mi.Nodes),
			MemoryMachine: int64(mi.CPUs) * alloyDBMachineBytes, UltraFastCache: alloydb.UltraFastCache(mi.MachineType),
			Autoscaled: mi.Autoscaled, DatabaseVersion: mi.Version}
		if len(mi.Servers) > 1 {
			for i := range mi.Servers {
				n := r
				m.readNode(ctx, srv, mi, i, pods, &n)
				r.NodeReadings = append(r.NodeReadings, n)
			}
			out = append(out, r)
			continue
		}
		if size, ok := m.readNode(ctx, srv, mi, 0, pods, &r); ok && !r.ReadPool {
			storage[mi.Project+"/"+mi.Location+"/"+mi.Cluster] = size
		}
		r.Standbys = alloyDBStandbys(mi, r.Standbys, byServer)
		out = append(out, r)
	}
	var cs []monitoring.AlloyDBCluster
	for _, c := range clusters {
		mc := monitoring.AlloyDBCluster{Project: c.Project, Location: c.Location, Cluster: c.Cluster, LastBackups: c.LastBackups}
		mc.StorageBytes, mc.HasStorage = storage[c.Project+"/"+c.Location+"/"+c.Cluster]
		cs = append(cs, mc)
	}
	return cs, out
}

// readNode reads node i's server of instance mi into r: its pod's
// counters, its server's figures and the collector's readings. ok is
// whether its databases' size and WAL (size) were read.
func (m monitoringAlloyDB) readNode(ctx context.Context, srv *alloydb.Server, mi alloydb.MetricInstance, i int,
	pods map[string]sqlPodStats, r *monitoring.AlloyDBInstance) (size int64, ok bool) {
	server := mi.Server
	if i < len(mi.Servers) {
		server = mi.Servers[i]
	}
	// The server's Deployment is its name: its pods are
	// SERVER-<replica set hash>-<id> (a read pool's other nodes' servers,
	// SERVER-<n>, have one more hyphen).
	pod := 0
	var started time.Time
	for name, st := range pods {
		rest, found := strings.CutPrefix(name, server+"-")
		if !found || strings.Count(rest, "-") != 1 {
			continue
		}
		pod++
		r.HasPod = true
		r.CPUSeconds += st.cpuSeconds
		started = st.started
		r.MemoryUsed += st.working
		r.RxBytes += int64(st.rx)
		r.TxBytes += int64(st.tx)
	}
	if pod == 1 {
		// One pod: its CPU time counts from its start (#2999).
		r.PodStarted = started
	}
	if pod == 1 && i < len(mi.NodeIDs) && (len(mi.Servers) > 1 || mi.Nodes == 1) {
		// One pod, the node's server.
		r.NodeID, r.HasNet = mi.NodeIDs[i], true
	}
	if !mi.Serving {
		return 0, false
	}
	if st, err := srv.NodeStats(ctx, mi.Name, i); err == nil {
		r.Up, r.HasServer = true, true
		r.MaxConnections, r.ByState, r.ByApplication = st.MaxConnections, st.ByState, st.ByApplication
		r.XIDUtilization, r.OldestAge, r.Replica, r.ReplayLagMs = st.XIDUtilization, st.OldestAge, st.Replica, st.ReplayLagMs
		r.HasStorageReads, r.StorageReadBytes, r.BlockSize = st.HasStorageReads, st.StorageReadBytes, st.BlockSize
		// Transparent query forwarding's counts (#2354).
		r.HasTQF, r.TQF = st.HasTQF, st.TQF
		for _, sb := range st.Standbys {
			// Its instance is alloyDBStandbys'.
			r.Standbys = append(r.Standbys, monitoring.AlloyDBStandby{ApplicationName: sb.ApplicationName, ClientAddr: sb.ClientAddr,
				State: sb.State, FlushLagMs: sb.FlushLagMs, ReplayLagMs: sb.ReplayLagMs})
		}
		for _, d := range st.Databases {
			size += d.SizeBytes
			r.Databases = append(r.Databases, monitoring.AlloyDBDatabase{Name: d.Name, Backends: d.Backends, Commits: d.Commits,
				Rollbacks: d.Rollbacks, BlksHit: d.BlksHit, BlksRead: d.BlksRead, Returned: d.Returned, Fetched: d.Fetched,
				Inserted: d.Inserted, Updated: d.Updated, Deleted: d.Deleted, TempFiles: d.TempFiles, TempBytes: d.TempBytes,
				Deadlocks: d.Deadlocks, Sessions: d.Sessions, Live: d.Live, Dead: d.Dead, HasTuples: d.HasTuples})
		}
		ok = st.HasWAL
		size += st.WALBytes
		for _, q := range st.Queries {
			r.Queries = append(r.Queries, monitoring.AlloyDBQuery{QueryHash: alloydb.QueryHash(q.QueryID),
				QueryString: truncateQuery(q.Query, queryLength(mi)), User: q.User, Database: q.Database, ExecUs: q.ExecUs,
				IOReadUs: q.IOReadUs, IOWriteUs: q.IOWriteUs, Rows: q.Rows, SharedHit: q.SharedHit, SharedRead: q.SharedRead})
		}
		r.HasLoad = st.HasLoad
		for _, l := range st.Load {
			r.Load = append(r.Load, monitoring.AlloyDBLoad{User: l.User, Database: l.Database, ExecUs: l.ExecUs,
				IOReadUs: l.IOReadUs, IOWriteUs: l.IOWriteUs, Rows: l.Rows, SharedHit: l.SharedHit, SharedRead: l.SharedRead})
		}
		for _, s := range st.Statements {
			r.Statements = append(r.Statements, monitoring.AlloyDBStatementCount{Database: s.Database, Operation: s.Operation, Calls: s.Calls})
		}
		for _, w := range st.Waits {
			r.Waits = append(r.Waits, monitoring.AlloyDBWait{User: w.User, Database: w.Database, LockType: w.LockType, Sessions: w.Sessions})
		}
	}
	// Managed connection pooling's poolers (#2261).
	if pools, err := srv.NodePoolStats(ctx, mi.Name, i); err == nil {
		for _, p := range pools {
			for _, d := range p.Databases {
				r.Pools = append(r.Pools, monitoring.AlloyDBPool{Pooler: p.Pooler, Database: d.Database, Pools: d.Pools,
					ClientActive: d.ClientActive, ClientWaiting: d.ClientWaiting, ServerActive: d.ServerActive,
					ServerIdle: d.ServerIdle, AvgWaitUs: d.AvgWaitUs})
			}
		}
	}
	t := srv.NodeTelemetry(mi.Name, i)
	alloyDBTelemetryInto(r, t)
	if t.Reading && strings.EqualFold(mi.Flags["alloydb.enable_pgaudit"], "on") {
		// pgAudit's pipeline (#2278).
		r.HasAudit, r.AuditBytes, r.AuditEntries, r.AuditBacklog = true, t.AuditBytes, t.AuditEntries, t.AuditBacklog
	}
	// AlloyDB AI's model calls and registered models (#2285).
	r.HasML, r.ML = alloyDBMLInto(srv.MLTelemetry(server))
	return size, ok
}

// alloyDBStandbys are the standbys streaming from mi's server that are
// AlloyDB servers (by application name, a server's cluster_name), each
// with its instance: a node of a read pool of mi's cluster, or a
// secondary cluster's instance. Other WAL senders (a client's own
// pg_basebackup or pg_receivewal) are left out.
func alloyDBStandbys(mi alloydb.MetricInstance, in []monitoring.AlloyDBStandby, byServer map[string]alloydb.MetricInstance) []monitoring.AlloyDBStandby {
	var out []monitoring.AlloyDBStandby
	for _, sb := range in {
		o, ok := byServer[sb.ApplicationName]
		if !ok || o.Name == mi.Name {
			continue
		}
		sb.Project, sb.Location, sb.Cluster, sb.Instance = o.Project, o.Location, o.Cluster, o.Instance
		sb.Secondary = o.Type == alloydbpb.Instance_SECONDARY
		if !sb.Secondary && (o.Type != alloydbpb.Instance_READ_POOL || o.Project != mi.Project || o.Location != mi.Location || o.Cluster != mi.Cluster) {
			continue
		}
		out = append(out, sb)
	}
	return out
}

// alloyDBMLInto is a server's model gateway counts as the sampler reads
// them; has is false when the server made no call and registered none.
func alloyDBMLInto(st alloydb.MLStats) (has bool, out monitoring.AlloyDBML) {
	for k, v := range st.Calls {
		out.Calls = append(out.Calls, monitoring.AlloyDBMLCount{Provider: k.Provider, ModelType: k.ModelType, QualifiedName: k.QualifiedName, Count: v})
	}
	for k, v := range st.Errors {
		out.Errors = append(out.Errors, monitoring.AlloyDBMLCount{Provider: k.Provider, ModelType: k.ModelType, QualifiedName: k.QualifiedName,
			ErrorCode: k.ErrorCode, Count: v})
	}
	for f, v := range st.Functions {
		out.Functions = append(out.Functions, monitoring.AlloyDBMLFunction{Function: f, Calls: v})
	}
	for k, h := range st.Latencies {
		out.Latencies = append(out.Latencies, monitoring.AlloyDBMLFunction{Function: k.Function, Model: k.Model,
			Hist: monitoring.AlloyDBHistogram{Count: h.Count, Sum: h.Sum, SumSq: h.SumSq, Buckets: h.Buckets}})
	}
	for _, m := range st.Models {
		out.Models = append(out.Models, monitoring.AlloyDBMLModel{ModelID: m.ModelID, Provider: labelOrUnspecified(m.Provider),
			ModelType: labelOrUnspecified(m.ModelType), QualifiedName: m.QualifiedName, Database: m.Database})
	}
	for k, v := range st.Events {
		out.Events = append(out.Events, monitoring.AlloyDBMLEvent{Kind: k.Kind, Status: k.Status, Count: v})
	}
	// Each function type's proxy models (#2286): stored, rows evaluated,
	// tokens saved.
	types := map[string]bool{}
	for f := range st.ProxyModels {
		types[f] = true
	}
	for f := range st.ProxyRows {
		types[f] = true
	}
	for f := range st.ProxyTokens {
		types[f] = true
	}
	for f := range types {
		out.Proxies = append(out.Proxies, monitoring.AlloyDBMLProxy{FunctionType: f, Models: st.ProxyModels[f], Rows: st.ProxyRows[f],
			Tokens: st.ProxyTokens[f]})
	}
	has = len(out.Calls)+len(out.Errors)+len(out.Functions)+len(out.Latencies)+len(out.Models)+len(out.Events)+len(out.Proxies) > 0
	return has, out
}

func labelOrUnspecified(v string) string {
	if v == "" {
		return "unspecified"
	}
	return v
}

// queryLength is the instance's query_string_length (1024 by default).
func queryLength(mi alloydb.MetricInstance) int {
	if n := int(mi.Insights.GetQueryStringLength()); n > 0 {
		return n
	}
	return 1024
}

// truncateQuery is q's first n bytes, as Query insights keeps them,
// without splitting a character.
func truncateQuery(q string, n int) string {
	if len(q) <= n {
		return q
	}
	for n > 0 && !utf8.RuneStart(q[n]) {
		n--
	}
	return q[:n]
}

// alloyDBTelemetryInto copies the collector's readings into r.
func alloyDBTelemetryInto(r *monitoring.AlloyDBInstance, t alloydb.Telemetry) {
	if !t.Reading {
		return
	}
	r.HasTelemetry = true
	tags := func(h string) monitoring.AlloyDBTags {
		v := t.TagValues[h]
		return monitoring.AlloyDBTags{Action: v.Action, Application: v.Application, Controller: v.Controller, DBDriver: v.DBDriver,
			Framework: v.Framework, Route: v.Route}
	}
	hist := func(h alloydb.Histogram) monitoring.AlloyDBHistogram {
		return monitoring.AlloyDBHistogram{Count: h.Count, Sum: h.Sum, SumSq: h.SumSq, Buckets: h.Buckets}
	}
	query := func(id int64) (string, string) {
		if id == 0 {
			return "", ""
		}
		return alloydb.QueryHash(id), truncateQuery(t.Queries[id], t.QueryStringLength)
	}
	for _, group := range [][]alloydb.LatencyStat{t.Aggregate, t.PerQuery, t.PerTag} {
		for _, l := range group {
			qh, qs := query(l.QueryID)
			r.Latencies = append(r.Latencies, monitoring.AlloyDBLatency{Database: l.Database, User: l.User, Client: l.Client,
				QueryHash: qh, QueryString: qs, TagHash: l.TagHash, Tags: tags(l.TagHash), Hist: hist(l.Hist)})
		}
	}
	r.HasExecutions = t.Executions
	for _, group := range [][]alloydb.ExecStat{t.AggregateExec, t.PerQueryExec, t.PerTagExec} {
		for _, e := range group {
			qh, qs := query(e.QueryID)
			r.Executions = append(r.Executions, monitoring.AlloyDBExec{Database: e.Database, User: e.User, Client: e.Client,
				QueryHash: qh, QueryString: qs, TagHash: e.TagHash, Tags: tags(e.TagHash), Calls: e.Calls, ExecUs: e.ExecUs,
				Rows: e.Rows, SharedHit: e.SharedHit, SharedRead: e.SharedRead, IOReadUs: e.IOReadUs, IOWriteUs: e.IOWriteUs})
		}
	}
	for _, l := range t.Locks {
		qh, qs := query(l.QueryID)
		r.Locks = append(r.Locks, monitoring.AlloyDBLockWait{Database: l.Database, User: l.User, Client: l.Client, LockType: l.LockType,
			QueryHash: qh, QueryString: qs, TagHash: l.TagHash, Tags: tags(l.TagHash), Us: l.Us})
	}
	for _, w := range t.Waits {
		r.WaitEvents = append(r.WaitEvents, monitoring.AlloyDBWaitEvent{Type: w.Type, Name: w.Name, Count: w.Count, Us: w.Us})
	}
}

// The latency distributions' buckets are the collector's.
func init() { monitoring.AlloyDBLatencyBuckets = alloydb.LatencyBuckets }
