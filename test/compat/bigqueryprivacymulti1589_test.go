//go:build compat

package compat

import (
	"fmt"
	"math"
	"net/http"
	"sort"
	"strings"
	"testing"

	bq "google.golang.org/api/bigquery/v2"
)

// TestBigQueryDifferentialPrivacyTwoViews (#1589, was 501): a SELECT WITH
// DIFFERENTIAL_PRIVACY of two views with a differential_privacy_policy, as
// the v2 DifferentialPrivacyPolicy documents it: "There might be multiple
// charge attempts if a single query references multiple views. In this
// case there must be sufficient budget for all charges or the query is
// rejected". Through the official Go client (cloud.google.com/go/bigquery);
// the budgets are read with the generated client, as the Go client's
// ViewQuery has no privacy policy.
//
//   - The views are joined on their privacy unit column (GoogleSQL's
//     differential-privacy#dp_from_rules): USING (last_name) runs; a join
//     on another column, or a cross join, is 400.
//   - Each query charges each view's budget; the third query, past one
//     view's budget, is refused "Privacy budget is not sufficient for table
//     ..." and charges neither.
//   - An epsilon above either policy's max_epsilon_per_query is refused with
//     that view's name.
//   - UNVERIFIED (docs re-read 2026-11-30: no page gives the default of a
//     query of two views whose policies differ): epsilon left out is the
//     smaller max_epsilon_per_query.
//   - With no noise (epsilon 1e14), the join's counts are the rows' own.
//
// covers: bigquery.jobs.query, bigquery.jobs.insert, bigquery.tables.get
func TestBigQueryDifferentialPrivacyTwoViews(t *testing.T) {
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
	left := func(view string) (float64, float64) {
		t.Helper()
		tb, err := svc.Tables.Get(project, d, view).Context(ctx).Do()
		if err != nil {
			t.Fatalf("tables.get %s: %v", view, err)
		}
		if tb.View == nil || tb.View.PrivacyPolicy == nil || tb.View.PrivacyPolicy.DifferentialPrivacyPolicy == nil {
			t.Fatalf("tables.get %s: no view.privacyPolicy.differentialPrivacyPolicy", view)
		}
		p := tb.View.PrivacyPolicy.DifferentialPrivacyPolicy
		return p.EpsilonBudgetRemaining, p.DeltaBudgetRemaining
	}
	wantLeft := func(what, view string, eps, delta float64) {
		t.Helper()
		e, dl := left(view)
		if math.Abs(e-eps) > 1e-9 || math.Abs(dl-delta) > 1e-9 {
			t.Errorf("%s: %s has epsilon %v, delta %v remaining; want %v and %v", what, view, e, dl, eps, delta)
		}
	}
	policy := func(maxEps, epsBudget string) string {
		return `'{"differential_privacy_policy": {"privacy_unit_column": "last_name", "max_epsilon_per_query": ` + maxEps +
			`, "epsilon_budget": ` + epsBudget + `, "delta_per_query": 0.01, "delta_budget": 0.1, "max_groups_contributed": 2}}'`
	}
	run("CREATE TABLE `" + d + ".ExamTable` AS (" + privacyExam + ")")
	view := func(name, pol string) {
		run("CREATE VIEW `" + d + "." + name + "` OPTIONS (privacy_policy = " + pol + ") AS (SELECT * FROM `" + d + ".ExamTable`)")
	}
	view("ExamA", policy("10", "25"))
	view("ExamB", policy("5", "12"))

	join := func(opts, using string) string {
		return "SELECT WITH DIFFERENTIAL_PRIVACY OPTIONS(" + opts + ") a.test_id, " +
			"COUNT(*, contribution_bounds_per_group => (0, 100)) AS n FROM `" + d + ".ExamA` AS a JOIN `" + d +
			".ExamB` AS b " + using + " GROUP BY a.test_id"
	}
	if _, err := dpQueryRows(t, c, h, join("delta = 0.01", "USING (last_name)"), false); err != nil {
		t.Fatalf("a query of both views joined on last_name: %v", err)
	}
	// Epsilon left out: the smaller max_epsilon_per_query, 5, charged to each.
	wantLeft("after one query", "ExamA", 20, 0.09)
	wantLeft("after one query", "ExamB", 7, 0.09)

	_, err := dpQueryRows(t, c, h, join("epsilon = 6", "USING (last_name)"), false)
	wantReason(t, "epsilon 6", err, http.StatusBadRequest, "invalidQuery")
	if err == nil || !strings.Contains(err.Error(), "Epsilon is too high: 6, policy for table "+d+".ExamB allows max 5") {
		t.Errorf("epsilon 6: %v", err)
	}
	if _, err := dpQueryRows(t, c, h, join("epsilon = 5", "ON a.last_name = b.last_name"), true); err != nil {
		t.Fatalf("a query job of both views joined ON last_name: %v", err)
	}
	wantLeft("after two queries", "ExamA", 15, 0.08)
	wantLeft("after two queries", "ExamB", 2, 0.08)
	_, err = dpQueryRows(t, c, h, join("epsilon = 5", "USING (last_name)"), false)
	wantReason(t, "the third query", err, http.StatusBadRequest, "invalidQuery")
	if err == nil || !strings.Contains(err.Error(), "Privacy budget is not sufficient for table '"+d+".ExamB' in this query.") {
		t.Errorf("the third query: %v", err)
	}
	// Rejected, so neither view is charged.
	wantLeft("after a refused query", "ExamA", 15, 0.08)
	wantLeft("after a refused query", "ExamB", 2, 0.08)

	// Joins that are not on the privacy unit column (dp_from_rules).
	for _, bad := range []struct{ using, want string }{
		{"ON a.test_id = b.test_id", "must include the privacy unit column"},
		{"", ""},
	} {
		sql := join("epsilon = 1", bad.using)
		want := bad.want
		if bad.using == "" {
			sql = strings.Replace(join("epsilon = 1", ""), " JOIN `", ", `", 1)
			want = "Cross joins are disallowed"
		}
		_, err := dpQueryRows(t, c, h, sql, false)
		wantReason(t, sql, err, http.StatusBadRequest, "invalidQuery")
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", sql, err, want)
		}
	}
	wantLeft("after refused joins", "ExamA", 15, 0.08)

	// No noise: each unit's count is its pairs of rows. P91: Hansen 1x3,
	// Devi 1x2, Ivanov 1x2; U25: Wang 2x3, Devi 1x2, Ivanov 1x2, Silva 1x1.
	view("ExactA", policy("1e14", "1e15"))
	view("ExactB", policy("1e14", "1e15"))
	rows, err := dpQueryRows(t, c, h, "SELECT WITH DIFFERENTIAL_PRIVACY OPTIONS(epsilon = 1e14) a.test_id, "+
		"COUNT(*, contribution_bounds_per_group => (0, 100)) AS n FROM `"+d+".ExactA` AS a JOIN `"+d+
		".ExactB` AS b USING (last_name) GROUP BY a.test_id", false)
	if err != nil {
		t.Fatalf("the exact query: %v", err)
	}
	var got []string
	for _, r := range rows {
		got = append(got, fmt.Sprintf("%v %v", r[0], math.Round(dpNumber(r[1]))))
	}
	sort.Strings(got)
	g := strings.Join(got, ", ")
	if !strings.Contains(g, "P91 7") || !strings.Contains(g, "U25 11") {
		t.Errorf("the exact query's rows: %s, want P91 7 and U25 11 (C83 9 when kept)", g)
	}
}

// TestBigQueryPrivacyPolicyOneMethod (#1589): "Only one of the privacy
// methods is allowed per data source object" (the v2 PrivacyPolicy's
// oneof); "If you've already added an analysis rule to a view, you can't
// switch between aggregation threshold analysis rules and differential
// privacy analysis rules", and "You can't add an aggregation threshold
// analysis rule to a materialized view" (analysis-rules#limitations). Each
// is 400; the wording is CloudBurrow's (UNVERIFIED, docs re-read
// 2026-11-30: https://docs.cloud.google.com/bigquery/docs/analysis-rules).
//
// covers: bigquery.jobs.query, bigquery.tables.insert, bigquery.tables.patch
func TestBigQueryPrivacyPolicyOneMethod(t *testing.T) {
	h := New(t)
	c, project := bigqueryClient(t, h)
	ds := validationDataset(t, h, c)
	ctx := h.Context()
	d := ds.DatasetID
	run := func(sql string) error {
		t.Helper()
		return bqRun(ctx, c, sql, false)
	}
	refused := func(what string, err error, want string) {
		t.Helper()
		wantReason(t, what, err, http.StatusBadRequest, "invalidQuery")
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", what, err, want)
		}
	}
	at := `'{"aggregation_threshold_policy": {"threshold": 3, "privacy_unit_column": "last_name"}}'`
	dp := `'{"differential_privacy_policy": {"privacy_unit_column": "last_name", "max_epsilon_per_query": 10, ` +
		`"epsilon_budget": 20, "delta_per_query": 0.01, "delta_budget": 0.1}}'`
	both := `'{"aggregation_threshold_policy": {"threshold": 3, "privacy_unit_column": "last_name"}, ` +
		`"differential_privacy_policy": {"privacy_unit_column": "last_name", "max_epsilon_per_query": 10}}'`
	jr := `'{"join_restriction_policy": {"join_condition": "JOIN_NOT_REQUIRED", "join_allowed_columns": ["last_name"]}}'`
	if err := run("CREATE TABLE `" + d + ".ExamTable` AS (" + privacyExam + ")"); err != nil {
		t.Fatal(err)
	}
	body := " AS (SELECT * FROM `" + d + ".ExamTable`)"

	refused("CREATE VIEW with both methods",
		run("CREATE VIEW `"+d+".Both` OPTIONS (privacy_policy = "+both+")"+body), "only one of aggregation_threshold_policy")
	if err := run("CREATE VIEW `" + d + ".Rules` OPTIONS (privacy_policy = " + at + ")" + body); err != nil {
		t.Fatal(err)
	}
	refused("ALTER VIEW from aggregation threshold to differential privacy",
		run("ALTER VIEW `"+d+".Rules` SET OPTIONS (privacy_policy = "+dp+")"), "you can't switch")
	// The same method changed, and a join restriction alone, are allowed.
	for _, p := range []string{strings.Replace(at, "3", "4", 1), jr} {
		if err := run("ALTER VIEW `" + d + ".Rules` SET OPTIONS (privacy_policy = " + p + ")"); err != nil {
			t.Errorf("ALTER VIEW to %s: %v", p, err)
		}
	}
	if err := run("CREATE VIEW `" + d + ".DP` OPTIONS (privacy_policy = " + dp + ")" + body); err != nil {
		t.Fatal(err)
	}
	refused("ALTER VIEW from differential privacy to aggregation threshold",
		run("ALTER VIEW `"+d+".DP` SET OPTIONS (privacy_policy = "+at+")"), "you can't switch")
	// CREATE OR REPLACE makes a new view.
	if err := run("CREATE OR REPLACE VIEW `" + d + ".DP` OPTIONS (privacy_policy = " + at + ")" + body); err != nil {
		t.Errorf("CREATE OR REPLACE VIEW with the other method: %v", err)
	}

	refused("CREATE MATERIALIZED VIEW with a privacy_policy",
		run("CREATE MATERIALIZED VIEW `"+d+".MV` OPTIONS (privacy_policy = "+at+") AS SELECT last_name, COUNT(*) AS n "+
			"FROM `"+d+".ExamTable` GROUP BY last_name"), "materialized view")

	// The same through REST, with the generated client.
	svc := bigqueryService(t, h)
	viewQuery := "SELECT * FROM `" + d + ".ExamTable`"
	_, err := svc.Tables.Insert(project, d, &bq.Table{TableReference: &bq.TableReference{ProjectId: project, DatasetId: d,
		TableId: "RestBoth"}, View: &bq.ViewDefinition{Query: viewQuery, PrivacyPolicy: &bq.PrivacyPolicy{
		AggregationThresholdPolicy: &bq.AggregationThresholdPolicy{Threshold: 3, PrivacyUnitColumns: []string{"last_name"}},
		DifferentialPrivacyPolicy:  &bq.DifferentialPrivacyPolicy{PrivacyUnitColumn: "last_name", MaxEpsilonPerQuery: 1}}}}).Context(ctx).Do()
	wantReason(t, "tables.insert with both methods", err, http.StatusBadRequest, "invalid")
	_, err = svc.Tables.Patch(project, d, "DP", &bq.Table{View: &bq.ViewDefinition{Query: viewQuery,
		PrivacyPolicy: &bq.PrivacyPolicy{DifferentialPrivacyPolicy: &bq.DifferentialPrivacyPolicy{PrivacyUnitColumn: "last_name",
			MaxEpsilonPerQuery: 1, EpsilonBudget: 2, DeltaPerQuery: 0.01, DeltaBudget: 0.1}}}}).Context(ctx).Do()
	wantReason(t, "tables.patch of an aggregation threshold view to differential privacy", err, http.StatusBadRequest, "invalid")
}
