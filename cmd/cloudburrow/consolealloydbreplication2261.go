package main

// System insights' replication chart (#2261).

import (
	"context"
	"time"

	"cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/monitoring"
)

// alloyDBReplicaStates are the WAL sender states Google's
// instance/postgres/replication/replicas has, in its order.
var alloyDBReplicaStates = []string{"startup", "catchup", "streaming", "backup", "stopping"}

// alloyDBReplicaSeries is a read pool view's "Nodes and replication status"
// (System insights metrics reference, re-read 2026-12-01: a read pool
// metric): the pool's nodes connected to the primary (psc, its scope), a
// chart for each state seen in the last hour, in Google's order; one chart
// when none was (#2261).
func alloyDBReplicaSeries(ctx context.Context, a monitoringAdmin, psc alloyDBScope, pool string) []console.ChartSeries {
	const label = "Nodes and replication status"
	c := alloyDBChart{label: label, metric: monitoring.AlloyDBReplicas, unit: "nodes", resource: monitoring.AlloyDBInstanceResource,
		labels: map[string]string{"replica_instance_id": pool}, gauge: true, scale: 1}
	if _, err := a.server(); err != nil || psc.instance == "" {
		return alloyDBCharts(ctx, a, psc, []alloyDBChart{c})
	}
	end := time.Now().UTC().Truncate(time.Minute).Add(time.Minute)
	ts, err := alloyDBRead(ctx, a, psc, c.metric, c.resource, c.labels, end.Add(-sqlChartWindow*time.Minute))
	if err != nil {
		return []console.ChartSeries{{Label: label, Unit: c.unit, Unavailable: err.Error()}}
	}
	var out []console.ChartSeries
	for _, st := range alloyDBReplicaStates {
		var mine []*monitoringpb.TimeSeries
		for _, s := range ts {
			if s.GetMetric().GetLabels()["state"] == st {
				mine = append(mine, s)
			}
		}
		if len(mine) == 0 {
			continue
		}
		sc := c.sql()
		sc.label = label + " - " + st
		out = append(out, sqlChartSeries(sc, mine, end))
	}
	if len(out) == 0 {
		out = append(out, sqlChartSeries(c.sql(), nil, end))
	}
	return out
}
