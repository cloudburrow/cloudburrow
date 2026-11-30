package bigqueryfront

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http/httptest"
	"reflect"
	"testing"
)

// TestResourcePolicy (#1589): a DDL privacy_policy as the REST resource's
// view.privacyPolicy: camel case keys, int64 fields as strings.
func TestResourcePolicy(t *testing.T) {
	var raw any
	if err := json.Unmarshal([]byte(`{"differential_privacy_policy": {"privacy_unit_column": "u", "max_epsilon_per_query": 10.01,
		"epsilon_budget": 25.6, "max_groups_contributed": 2}, "join_restriction_policy": {"join_condition": "JOIN_ANY",
		"join_allowed_columns": ["a_b"]}, "aggregationThresholdPolicy": {"threshold": 3}}`), &raw); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"differentialPrivacyPolicy": map[string]any{"privacyUnitColumn": "u", "maxEpsilonPerQuery": 10.01,
			"epsilonBudget": 25.6, "maxGroupsContributed": "2"},
		"joinRestrictionPolicy":      map[string]any{"joinCondition": "JOIN_ANY", "joinAllowedColumns": []any{"a_b"}},
		"aggregationThresholdPolicy": map[string]any{"threshold": "3"},
	}
	if got := resourcePolicy(raw); !reflect.DeepEqual(got, want) {
		t.Errorf("resourcePolicy = %v, want %v", got, want)
	}
	for in, want := range map[string]string{"join_allowed_columns": "joinAllowedColumns", "threshold": "threshold",
		"privacyUnitColumn": "privacyUnitColumn"} {
		if got := camelCase(in); got != want {
			t.Errorf("camelCase(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestDPBudgetRefund (#1589): a refund gives back what a charge spent,
// never below nothing.
func TestDPBudgetRefund(t *testing.T) {
	s := &dpBudgetStore{spent: map[string][2]float64{}}
	p := dpPolicy{epsBudget: 25, deltaBudget: 0.1, hasEpsBudget: true, hasDeltaBg: true}
	if !s.charge("k", p, 10, 0.01) || !s.charge("k", p, 10, 0.01) {
		t.Fatal("charges within the budget refused")
	}
	s.refund("k", 10, 0.01)
	if got := s.spent["k"]; got[0] != 10 || got[1] != 0.01 {
		t.Errorf("after a refund: %v, want [10 0.01]", got)
	}
	s.refund("k", 20, 1)
	if got := s.spent["k"]; got[0] != 0 || got[1] != 0 {
		t.Errorf("after refunding more than spent: %v, want [0 0]", got)
	}
	s.refund("none", 1, 1)
	if _, ok := s.spent["none"]; ok {
		t.Error("a refund of a key never charged made it")
	}
}

// TestWithoutBudgetRemaining (#1589): a tables.update body's output-only
// budget remaining fields are not sent on; other bodies are left as they are.
func TestWithoutBudgetRemaining(t *testing.T) {
	in := `{"view":{"query":"SELECT 1","privacyPolicy":{"differentialPrivacyPolicy":{"epsilonBudget":12,` +
		`"epsilonBudgetRemaining":8,"deltaBudgetRemaining":0.009}}}}`
	r := httptest.NewRequest("PUT", "/x", bytes.NewReader([]byte(in)))
	out := withoutBudgetRemaining(r, []byte(in))
	sent, _ := io.ReadAll(r.Body)
	want := `{"view":{"privacyPolicy":{"differentialPrivacyPolicy":{"epsilonBudget":12}},"query":"SELECT 1"}}`
	if string(out) != want || string(sent) != want {
		t.Errorf("withoutBudgetRemaining = %s, sent %s; want %s", out, sent, want)
	}
	plain := `{"view":{"query":"SELECT 1"}}`
	if got := withoutBudgetRemaining(httptest.NewRequest("PUT", "/x", nil), []byte(plain)); string(got) != plain {
		t.Errorf("a body without them: %s", got)
	}
}
