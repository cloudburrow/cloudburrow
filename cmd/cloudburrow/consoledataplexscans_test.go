package main

import (
	"testing"

	pb "cloud.google.com/go/dataplex/apiv1/dataplexpb"
	"google.golang.org/protobuf/proto"
)

// TestDataplexScanRulesRoundTrip (#3064): every rule type the Data
// profiling & quality page offers reads back as the rule it was, and an
// edit keeps a named rule's debug queries.
func TestDataplexScanRulesRoundTrip(t *testing.T) {
	rules := []*pb.DataQualityRule{
		{Name: "a", Column: "c", Dimension: "COMPLETENESS", RuleType: &pb.DataQualityRule_NonNullExpectation_{NonNullExpectation: &pb.DataQualityRule_NonNullExpectation{}}},
		{Column: "c", Dimension: "VALIDITY", Threshold: 0.95, IgnoreNull: true, RuleType: &pb.DataQualityRule_RangeExpectation_{RangeExpectation: &pb.DataQualityRule_RangeExpectation{MinValue: "1", MaxValue: "9", StrictMaxEnabled: true}}},
		{Column: "c", Dimension: "VALIDITY", RuleType: &pb.DataQualityRule_SetExpectation_{SetExpectation: &pb.DataQualityRule_SetExpectation{Values: []string{"x", "y"}}}},
		{Column: "c", Dimension: "VALIDITY", RuleType: &pb.DataQualityRule_RegexExpectation_{RegexExpectation: &pb.DataQualityRule_RegexExpectation{Regex: "^a"}}},
		{Column: "c", Dimension: "UNIQUENESS", RuleType: &pb.DataQualityRule_UniquenessExpectation_{UniquenessExpectation: &pb.DataQualityRule_UniquenessExpectation{}}},
		{Column: "c", Dimension: "ACCURACY", RuleType: &pb.DataQualityRule_StatisticRangeExpectation_{StatisticRangeExpectation: &pb.DataQualityRule_StatisticRangeExpectation{
			Statistic: pb.DataQualityRule_StatisticRangeExpectation_MAX, MaxValue: "5"}}},
		{Dimension: "VALIDITY", RuleType: &pb.DataQualityRule_RowConditionExpectation_{RowConditionExpectation: &pb.DataQualityRule_RowConditionExpectation{SqlExpression: "c > 0"}}},
		{Dimension: "VOLUME", RuleType: &pb.DataQualityRule_TableConditionExpectation_{TableConditionExpectation: &pb.DataQualityRule_TableConditionExpectation{SqlExpression: "COUNT(*) > 0"}}},
		{Dimension: "VALIDITY", RuleType: &pb.DataQualityRule_SqlAssertion_{SqlAssertion: &pb.DataQualityRule_SqlAssertion{SqlStatement: "SELECT 1"}}},
	}
	got, err := dpParseRules(dpRulesJSON(rules), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(rules) {
		t.Fatalf("got %d rules; want %d", len(got), len(rules))
	}
	for i := range rules {
		if !proto.Equal(got[i], rules[i]) {
			t.Errorf("rule %d = %v; want %v", i, got[i], rules[i])
		}
	}
	prev := []*pb.DataQualityRule{{Name: "a", DebugQueries: []*pb.DataQualityRule_DebugQuery{{SqlStatement: "SELECT 2"}}}}
	kept, err := dpParseRules(dpRulesJSON(rules[:1]), prev)
	if err != nil || len(kept[0].GetDebugQueries()) != 1 {
		t.Errorf("the edited rule = %v, %v; want its debug query kept", kept, err)
	}
	for in, want := range map[string]string{
		"p.d.t": "//bigquery.googleapis.com/projects/p/datasets/d/tables/t",
		"d.t":   "//bigquery.googleapis.com/projects/proj/datasets/d/tables/t",
		"p:d.t": "//bigquery.googleapis.com/projects/p/datasets/d/tables/t",
	} {
		if s, err := dpSource("proj", in); err != nil || s.GetResource() != want {
			t.Errorf("dpSource(%q) = %v, %v; want %s", in, s, err, want)
		}
	}
	if s, _ := dpSource("proj", "projects/p/locations/l/lakes/k/zones/z/entities/e"); s.GetEntity() == "" {
		t.Errorf("an entity's name is not read as an entity: %v", s)
	}
	if _, err := dpSource("proj", "t"); err == nil {
		t.Error("a bare table name is accepted")
	}
}
