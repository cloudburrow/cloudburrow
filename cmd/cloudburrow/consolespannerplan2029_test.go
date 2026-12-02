package main

import (
	"testing"

	sppb "cloud.google.com/go/spanner/apiv1/spannerpb"
	"google.golang.org/protobuf/types/known/structpb"
)

// TestSpannerPlanOwnTimes: the visualizer's Latency and CPU time are what
// an operator added to its children's cumulative times, but a distributed
// operator's, which are cumulative; Cumulative latency is the plan's own.
func TestSpannerPlanOwnTimes(t *testing.T) {
	stats := func(lat, cpu string, extra map[string]any) *structpb.Struct {
		m := map[string]any{"rows": map[string]any{"total": "3", "unit": "rows"},
			"latency":           map[string]any{"total": lat, "unit": "msecs"},
			"cpu_time":          map[string]any{"total": cpu, "unit": "msecs"},
			"execution_summary": map[string]any{"num_executions": "1"}}
		for k, v := range extra {
			m[k] = v
		}
		s, _ := structpb.NewStruct(m)
		return s
	}
	link := func(i int32) []*sppb.PlanNode_ChildLink { return []*sppb.PlanNode_ChildLink{{ChildIndex: i}} }
	plan := &sppb.QueryPlan{PlanNodes: []*sppb.PlanNode{
		{Index: 0, Kind: sppb.PlanNode_RELATIONAL, DisplayName: "Distributed Union", ChildLinks: link(1),
			ExecutionStats: stats("4.34", "0.46", map[string]any{"remote_calls": map[string]any{"total": "0", "unit": "calls"}})},
		{Index: 1, Kind: sppb.PlanNode_RELATIONAL, DisplayName: "Serialize Result", ChildLinks: link(2), ExecutionStats: stats("0.95", "0.28", nil)},
		{Index: 2, Kind: sppb.PlanNode_RELATIONAL, DisplayName: "Filter Scan", ChildLinks: link(3), ExecutionStats: stats("0.90", "0.20", nil)},
		{Index: 3, Kind: sppb.PlanNode_RELATIONAL, DisplayName: "Scan", ExecutionStats: stats("0.85", "0.19",
			map[string]any{"scanned_rows": map[string]any{"total": "5", "unit": "rows"}})},
	}}
	nodes := spannerPlan(plan)
	for i, want := range []struct{ lat, cum, cpu, cumCPU, scanned, remote string }{
		{"4.34", "4.34", "0.46", "0.46", "", "0"},
		{"0.05", "0.95", "0.08", "0.28", "", ""},
		{"0.05", "0.90", "0.01", "0.20", "", ""},
		{"0.85", "0.85", "0.19", "0.19", "5", ""},
	} {
		s := nodes[i].Stats
		if s.Latency != want.lat || s.CumLatency != want.cum || s.CPU != want.cpu || s.CumCPU != want.cumCPU || s.Scanned != want.scanned || s.RemoteCalls != want.remote {
			t.Errorf("%s: stats %+v, want %+v", nodes[i].Name, *s, want)
		}
	}
	if st := spannerStats(map[string]any{"rows_returned": "3", "remote_server_calls": "1/1"}); st == nil || st.RemoteCalls != "1" {
		t.Errorf("Query summary %+v, want Remote calls 1", st)
	}
}

// TestSpannerPlanSeekCountAndOptimizerVersion (#2029): a Scan's "Seek
// Count" is the Iterator information's Seek count, and the query
// statistics' optimizer_version the Explanation tab's "Query optimizer
// version".
func TestSpannerPlanSeekCountAndOptimizerVersion(t *testing.T) {
	es, _ := structpb.NewStruct(map[string]any{"rows": map[string]any{"total": "1", "unit": "rows"},
		"Seek Count":        map[string]any{"total": "1", "unit": "times"},
		"execution_summary": map[string]any{"num_executions": "1"}})
	nodes := spannerPlan(&sppb.QueryPlan{PlanNodes: []*sppb.PlanNode{{Index: 0, Kind: sppb.PlanNode_RELATIONAL, DisplayName: "Scan", ExecutionStats: es}}})
	if nodes[0].Stats.SeekCount != "1" {
		t.Errorf("Seek count %q, want 1", nodes[0].Stats.SeekCount)
	}
	if st := spannerStats(map[string]any{"rows_returned": "1", "optimizer_version": "8"}); st == nil || st.OptimizerVersion != "8" {
		t.Errorf("Query summary %+v, want optimizer version 8", st)
	}
}
