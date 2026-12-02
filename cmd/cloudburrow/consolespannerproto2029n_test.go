package main

import (
	"strings"
	"testing"

	sppb "cloud.google.com/go/spanner/apiv1/spannerpb"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/structpb"
)

// TestSpannerStudioProtoPlan: the editor's PROTO: followed by the JSON
// Download JSON saved draws that plan (Google's visualizer page), whether
// the JSON is the QueryPlan or the ResultSetStats holding it, in JSON or
// field names; a malformed plan is refused by name.
func TestSpannerStudioProtoPlan(t *testing.T) {
	if _, ok := spannerProtoText("SELECT 1"); ok {
		t.Fatal("SELECT 1 read as PROTO:")
	}
	if text, ok := spannerProtoText("  proto: {}"); !ok || text != "{}" {
		t.Fatalf("spannerProtoText(proto: {}) = %q, %v", text, ok)
	}
	es, _ := structpb.NewStruct(map[string]any{"rows": map[string]any{"total": "2", "unit": "rows"},
		"latency": map[string]any{"total": "1.5", "unit": "msecs"}, "cpu_time": map[string]any{"total": "1", "unit": "msecs"},
		"execution_summary": map[string]any{"num_executions": "1"}})
	md, _ := structpb.NewStruct(map[string]any{"scan_type": "TableScan", "scan_target": "Singers", "Full scan": "true"})
	plan := &sppb.QueryPlan{PlanNodes: []*sppb.PlanNode{
		{Index: 0, Kind: sppb.PlanNode_RELATIONAL, DisplayName: "Serialize Result", ChildLinks: []*sppb.PlanNode_ChildLink{{ChildIndex: 1}}, ExecutionStats: es},
		{Index: 1, Kind: sppb.PlanNode_RELATIONAL, DisplayName: "Scan", Metadata: md, ExecutionStats: es},
	}}
	downloaded := string(spannerPlanJSON(plan))
	res, err := spannerStudioProtoPlan(downloaded)
	if err != nil {
		t.Fatalf("the downloaded plan: %v", err)
	}
	if res.Kind != "plan" || len(res.Plan) != 2 || res.Plan[1].Meta["scan_target"] != "Singers" || res.Plan[1].Stats.Rows != "2" || res.Stats != nil {
		t.Fatalf("the downloaded plan read as %+v", res)
	}
	if !strings.Contains(res.Message, "2 plan nodes") || len(res.PlanJSON) == 0 {
		t.Errorf("message %q, planJson %d bytes", res.Message, len(res.PlanJSON))
	}

	qs, _ := structpb.NewStruct(map[string]any{"rows_returned": "2", "elapsed_time": "3.1 msecs", "optimizer_version": "8"})
	full, _ := protojson.MarshalOptions{UseProtoNames: true}.Marshal(&sppb.ResultSetStats{QueryPlan: plan, QueryStats: qs})
	res, err = spannerStudioProtoPlan(string(full) + ";")
	if err != nil {
		t.Fatalf("ResultSetStats in field names: %v", err)
	}
	if len(res.Plan) != 2 || res.Stats == nil || res.Stats.RowsReturned != "2" || res.Stats.OptimizerVersion != "8" {
		t.Fatalf("ResultSetStats read as plan %d nodes, stats %+v", len(res.Plan), res.Stats)
	}

	for in, want := range map[string]string{
		"":                              "followed by nothing",
		"SELECT 1":                      "not a query plan's JSON",
		`{"planNodes": []}`:             "no planNodes",
		`{"planNodes": [{"index": 3}]}`: "has index 3",
		`{"planNodes": [{"childLinks": [{"childIndex": 4}]}]}`: "child 4",
	} {
		if _, err := spannerStudioProtoPlan(in); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("spannerStudioProtoPlan(%q) = %v; want an error with %q", in, err, want)
		}
	}
}
