//go:build compat

package compat

import (
	"math"
	"net/http"
	"strings"
	"testing"

	bq "google.golang.org/api/bigquery/v2"
)

// TestBigQueryDifferentialPrivacyBudgetRemaining (#1589): a view's
// view.privacyPolicy in its tables.get resource, with the output-only
// epsilonBudgetRemaining and deltaBudgetRemaining of its
// differentialPrivacyPolicy (the v2 resource, "Output only. The epsilon
// budget remaining. If budget is exhausted, no more queries are allowed."),
// read with the generated client, whose DifferentialPrivacyPolicy has both
// fields (the Go client's ViewQuery has no privacy policy).
//
//   - UNVERIFIED: a policy set by CREATE VIEW OPTIONS (privacy_policy) is
//     the view's view.privacyPolicy, in the resource's camel case.
//
// Docs re-read 2026-11-29, still unanswered: https://docs.cloud.google.com/bigquery/docs/reference/standard-sql/data-definition-language
//
//   - Each query charges its epsilon and delta: 25.6 then 15.6 then 5.6
//     remaining, delta 0.1, 0.09, 0.08; a refused query charges nothing.
//   - ALTER VIEW SET OPTIONS of the policy resets the budget, as the
//     analysis rules say.
//   - A policy set by tables.patch has the fields too; tables.update with
//     them sent back keeps neither, nor resets the budget.
//
// covers: bigquery.jobs.query, bigquery.tables.get, bigquery.tables.patch, bigquery.tables.update
func TestBigQueryDifferentialPrivacyBudgetRemaining(t *testing.T) {
	h := New(t)
	c, project := bigqueryClient(t, h)
	ds := validationDataset(t, h, c)
	ctx := h.Context()
	d := ds.DatasetID
	run := func(sql string) {
		t.Helper()
		if err := bqRun(ctx, c, sql, false); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	svc := bigqueryService(t, h)
	dpOf := func(view string) *bq.DifferentialPrivacyPolicy {
		t.Helper()
		tb, err := svc.Tables.Get(project, d, view).Context(ctx).Do()
		if err != nil {
			t.Fatalf("tables.get %s: %v", view, err)
		}
		if tb.View == nil || tb.View.PrivacyPolicy == nil || tb.View.PrivacyPolicy.DifferentialPrivacyPolicy == nil {
			t.Fatalf("tables.get %s: view %+v, want a view.privacyPolicy.differentialPrivacyPolicy", view, tb.View)
		}
		return tb.View.PrivacyPolicy.DifferentialPrivacyPolicy
	}
	near := func(got, want float64) bool { return math.Abs(got-want) < 1e-9 }
	wantLeft := func(what, view string, eps, delta float64) {
		t.Helper()
		p := dpOf(view)
		if !near(p.EpsilonBudgetRemaining, eps) || !near(p.DeltaBudgetRemaining, delta) {
			t.Errorf("%s: epsilonBudgetRemaining %v, deltaBudgetRemaining %v; want %v and %v",
				what, p.EpsilonBudgetRemaining, p.DeltaBudgetRemaining, eps, delta)
		}
	}

	policy := `'{"differential_privacy_policy": {"privacy_unit_column": "last_name", "max_epsilon_per_query": 10.01, ` +
		`"epsilon_budget": 25.6, "delta_per_query": 0.01, "delta_budget": 0.1, "max_groups_contributed": 2}}'`
	run("CREATE TABLE `" + d + ".ExamTable` AS (" + privacyExam + ")")
	run("CREATE VIEW `" + d + ".ExamView` OPTIONS (privacy_policy = " + policy + ") AS (SELECT * FROM `" + d + ".ExamTable`)")
	p := dpOf("ExamView")
	if p.PrivacyUnitColumn != "last_name" || p.MaxEpsilonPerQuery != 10.01 || p.EpsilonBudget != 25.6 ||
		p.DeltaPerQuery != 0.01 || p.DeltaBudget != 0.1 || p.MaxGroupsContributed != 2 {
		t.Errorf("the DDL's policy in tables.get: %+v", p)
	}
	wantLeft("before any query", "ExamView", 25.6, 0.1)

	query := func(eps string) string {
		return "SELECT WITH DIFFERENTIAL_PRIVACY OPTIONS(epsilon=" + eps + ") test_id, AVG(test_score) AS a " +
			"FROM `" + d + ".ExamView` GROUP BY test_id"
	}
	if _, err := dpQueryRows(t, c, h, query("10"), false); err != nil {
		t.Fatalf("first query: %v", err)
	}
	wantLeft("after one query of epsilon 10", "ExamView", 15.6, 0.09)
	if _, err := dpQueryRows(t, c, h, query("10"), true); err != nil {
		t.Fatalf("second query: %v", err)
	}
	wantLeft("after two", "ExamView", 5.6, 0.08)
	_, err := dpQueryRows(t, c, h, query("10"), false)
	wantReason(t, "the third query", err, http.StatusBadRequest, "invalidQuery")
	if err == nil || !strings.Contains(err.Error(), "Privacy budget is not sufficient") {
		t.Errorf("third query: %v", err)
	}
	wantLeft("after a refused query", "ExamView", 5.6, 0.08)
	_, err = dpQueryRows(t, c, h, query("1e20"), false)
	wantReason(t, "an epsilon above max_epsilon_per_query", err, http.StatusBadRequest, "invalidQuery")
	wantLeft("after an epsilon too high", "ExamView", 5.6, 0.08)

	// "When you update a differential privacy analysis rule, the privacy
	// budgets are reset."
	run("ALTER VIEW `" + d + ".ExamView` SET OPTIONS (privacy_policy = " + strings.Replace(policy, "25.6", "30", 1) + ")")
	wantLeft("after ALTER VIEW", "ExamView", 30, 0.1)

	// tables.patch of a view with a differentialPrivacyPolicy.
	viewQuery := "SELECT * FROM `" + d + ".ExamTable`"
	run("CREATE VIEW `" + d + ".Patched` AS " + viewQuery)
	if _, err := svc.Tables.Patch(project, d, "Patched", &bq.Table{View: &bq.ViewDefinition{Query: viewQuery,
		PrivacyPolicy: &bq.PrivacyPolicy{DifferentialPrivacyPolicy: &bq.DifferentialPrivacyPolicy{
			PrivacyUnitColumn: "last_name", MaxEpsilonPerQuery: 5, EpsilonBudget: 12, DeltaPerQuery: 0.001,
			DeltaBudget: 0.01, MaxGroupsContributed: 1}}}}).Context(ctx).Do(); err != nil {
		t.Fatalf("tables.patch: %v", err)
	}
	wantLeft("a patched view", "Patched", 12, 0.01)
	pq := "SELECT WITH DIFFERENTIAL_PRIVACY OPTIONS(epsilon=4) test_id, COUNT(*) AS n FROM `" + d + ".Patched` GROUP BY test_id"
	if _, err := dpQueryRows(t, c, h, pq, false); err != nil {
		t.Fatalf("a query of the patched view: %v", err)
	}
	wantLeft("a patched view after epsilon 4", "Patched", 8, 0.009)

	// tables.update with the resource tables.get gave, its output-only
	// fields sent back: they are not kept, so the policy and its budget
	// spent stay as they were.
	tb, err := svc.Tables.Get(project, d, "Patched").Context(ctx).Do()
	if err != nil {
		t.Fatalf("tables.get: %v", err)
	}
	tb.View.PrivacyPolicy.DifferentialPrivacyPolicy.EpsilonBudgetRemaining = 99
	if _, err := svc.Tables.Update(project, d, "Patched", tb).Context(ctx).Do(); err != nil {
		t.Fatalf("tables.update: %v", err)
	}
	wantLeft("after tables.update sent the output-only fields back", "Patched", 8, 0.009)
}
