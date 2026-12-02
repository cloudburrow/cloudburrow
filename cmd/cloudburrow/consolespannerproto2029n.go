package main

import (
	"errors"
	"fmt"
	"strings"

	sppb "cloud.google.com/go/spanner/apiv1/spannerpb"
	"google.golang.org/protobuf/encoding/protojson"
)

// A saved plan opened in Spanner Studio (#2029). Google's query plan
// visualizer page (https://docs.cloud.google.com/spanner/docs/tune-query-with-visualizer,
// read 2026-12-02) lets a plan downloaded with DOWNLOAD JSON be viewed
// again: "Open a new query editor tab", "In the editor tab, enter:
// PROTO: CONTENT_OF_JSON", "Click Run", then "Select the Explanation tab
// below the query editor to view a visual representation of the
// downloaded execution plan". Nothing runs on the database: the text
// after PROTO: is the plan. Download JSON writes the QueryPlan as the API
// returns it (protojson); the text is read as that, or as the
// ResultSetStats that hold it (queryPlan with queryStats), either in the
// proto's JSON names or its field names. What Google's downloaded file
// holds besides the plan is not documented: UNVERIFIED (docs re-read 2026-12-02,
// still unanswered: the page above).

// spannerProtoPrefix is the keyword Google's page writes before the JSON.
const spannerProtoPrefix = "PROTO:"

// spannerProtoText is the JSON after the editor's PROTO: keyword, and
// whether the editor holds one. The keyword is matched as Google writes
// it, in any case, after leading space.
func spannerProtoText(sql string) (string, bool) {
	s := strings.TrimSpace(sql)
	if len(s) < len(spannerProtoPrefix) || !strings.EqualFold(s[:len(spannerProtoPrefix)], spannerProtoPrefix) {
		return "", false
	}
	return strings.TrimSpace(s[len(spannerProtoPrefix):]), true
}

// spannerStudioProtoPlan is the Explanation of a plan pasted after PROTO:.
func spannerStudioProtoPlan(text string) (*spannerStudioResult, error) {
	text = strings.TrimRight(text, "; \t\r\n")
	if text == "" {
		return nil, errors.New("PROTO: is followed by nothing: paste the JSON that Download JSON saved after it")
	}
	un := protojson.UnmarshalOptions{}
	var plan *sppb.QueryPlan
	var stats map[string]any
	rs := &sppb.ResultSetStats{}
	if err := un.Unmarshal([]byte(text), rs); err == nil && len(rs.GetQueryPlan().GetPlanNodes()) > 0 {
		plan = rs.GetQueryPlan()
		stats = rs.GetQueryStats().AsMap()
	} else {
		qp := &sppb.QueryPlan{}
		if err := un.Unmarshal([]byte(text), qp); err != nil {
			return nil, fmt.Errorf("PROTO: the text is not a query plan's JSON: %v", err)
		}
		plan = qp
	}
	if err := checkSpannerPlan(plan); err != nil {
		return nil, fmt.Errorf("PROTO: %w", err)
	}
	res := &spannerStudioResult{Kind: "plan",
		Message: fmt.Sprintf("Query plan read from the JSON (%d plan nodes). Select the Explanation tab to view it.", len(plan.GetPlanNodes()))}
	res.Plan, res.PlanJSON = spannerPlan(plan), spannerPlanJSON(plan)
	res.Stats = spannerStats(stats)
	return res, nil
}

// checkSpannerPlan refuses a plan the Explanation cannot draw: no nodes,
// an index other than the node's position (spanner.proto: "The PlanNode's
// index in node list"), or a child link to no node.
func checkSpannerPlan(plan *sppb.QueryPlan) error {
	nodes := plan.GetPlanNodes()
	if len(nodes) == 0 {
		return errors.New("the JSON has no planNodes")
	}
	for i, n := range nodes {
		if int(n.GetIndex()) != i {
			return fmt.Errorf("plan node %d has index %d; each node's index is its position in planNodes", i, n.GetIndex())
		}
		for _, l := range n.GetChildLinks() {
			if c := l.GetChildIndex(); c < 0 || int(c) >= len(nodes) {
				return fmt.Errorf("plan node %d links to child %d, which is not in planNodes", i, c)
			}
		}
	}
	return nil
}
