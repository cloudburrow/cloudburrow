package bigqueryfront

import (
	"strings"
	"testing"
)

// TestDPJoinedOnUnits (#1589): a SELECT WITH DIFFERENTIAL_PRIVACY of two
// views with a differential_privacy_policy must join them on the privacy
// unit column (GoogleSQL's differential-privacy#dp_from_rules), never by a
// cross join; reads in different FROM clauses are 501.
func TestDPJoinedOnUnits(t *testing.T) {
	cols := map[string]bool{"id": true, "item": true, "n": true}
	reads := func(sql string) []privacyRead {
		trs, _, _ := tableReads(sql, "p", "")
		var out []privacyRead
		for _, tr := range trs {
			if tr.table == "a" || tr.table == "b" {
				out = append(out, privacyRead{tr: tr, name: "ds." + tr.table, columns: cols,
					pol: privacyPolicy{dp: true, dpPolicy: dpPolicy{unit: "id"}}})
			}
		}
		return out
	}
	for _, c := range []struct {
		sql, want string
		unsup     bool
	}{
		{"SELECT WITH DIFFERENTIAL_PRIVACY COUNT(*) FROM ds.a", "", false},
		{"SELECT WITH DIFFERENTIAL_PRIVACY item, COUNT(*) FROM ds.a JOIN ds.b USING (id) GROUP BY item", "", false},
		{"SELECT WITH DIFFERENTIAL_PRIVACY COUNT(*) FROM ds.a x JOIN ds.b y ON x.id = y.id", "", false},
		{"SELECT WITH DIFFERENTIAL_PRIVACY COUNT(*) FROM ds.a x LEFT JOIN ds.b y ON y.id = x.id AND x.n = y.n", "", false},
		{"SELECT WITH DIFFERENTIAL_PRIVACY COUNT(*) FROM ds.a JOIN ds.o USING (item) JOIN ds.b USING (id)", "", false},
		{"SELECT WITH DIFFERENTIAL_PRIVACY COUNT(*) FROM ds.a JOIN ds.b USING (item)", "must include the privacy unit column", false},
		{"SELECT WITH DIFFERENTIAL_PRIVACY COUNT(*) FROM ds.a x JOIN ds.b y ON x.n = y.n", "must include the privacy unit column", false},
		{"SELECT WITH DIFFERENTIAL_PRIVACY COUNT(*) FROM ds.a, ds.b", "Cross joins are disallowed", false},
		{"SELECT WITH DIFFERENTIAL_PRIVACY COUNT(*) FROM ds.a CROSS JOIN ds.b", "Cross joins are disallowed", false},
		{"SELECT WITH DIFFERENTIAL_PRIVACY COUNT(*) FROM ds.a JOIN (SELECT * FROM ds.b) USING (id)", "different FROM clauses", true},
	} {
		msg, unsup := dpJoinedOnUnits(reads(c.sql))
		if unsup != c.unsup || (c.want == "") != (msg == "") || !strings.Contains(msg, c.want) {
			t.Errorf("%s: %q unsupported=%v, want %q unsupported=%v", c.sql, msg, unsup, c.want, c.unsup)
		}
	}
}

// TestDPPolicyOptions (#1589): the options of a query of two views, each
// policy's limits, the defaults the smallest.
func TestDPPolicyOptions(t *testing.T) {
	read := func(name, unit string, eps, delta float64, groups int64) privacyRead {
		return privacyRead{name: name, pol: privacyPolicy{dp: true, dpPolicy: dpPolicy{unit: unit, maxEps: eps,
			deltaPerQuery: delta, maxGroups: groups}}}
	}
	a, b := read("ds.a", "id", 10, 0.01, 3), read("ds.b", "id", 5, 0.01, 2)
	var o dpOptions
	if msg := dpPolicyOptions(&o, []privacyRead{a, b}); msg != "" || o.eps != 5 || o.delta != 0.01 || o.maxGroups != 2 || o.groupsSet {
		t.Errorf("defaults: %q %+v, want epsilon 5, delta 0.01, max_groups_contributed 2", msg, o)
	}
	o = dpOptions{eps: 7, hasEps: true}
	if msg := dpPolicyOptions(&o, []privacyRead{a, b}); !strings.Contains(msg, "Epsilon is too high: 7, policy for table ds.b allows max 5") {
		t.Errorf("epsilon 7: %q", msg)
	}
	o = dpOptions{maxGroups: 3, groupsSet: true}
	if msg := dpPolicyOptions(&o, []privacyRead{a, b}); !strings.Contains(msg, "at most 2") {
		t.Errorf("max_groups_contributed 3: %q", msg)
	}
	o = dpOptions{}
	if msg := dpPolicyOptions(&o, []privacyRead{a, read("ds.b", "id", 5, 0.02, 0)}); !strings.Contains(msg, "delta_per_query of the policy for table ds.b") {
		t.Errorf("two delta_per_query: %q", msg)
	}
	o = dpOptions{}
	if msg := dpPolicyOptions(&o, []privacyRead{a, read("ds.b", "other", 5, 0.01, 0)}); !strings.Contains(msg, "one and only one privacy unit column") {
		t.Errorf("two privacy unit columns: %q", msg)
	}
	o = dpOptions{}
	if msg := dpPolicyOptions(&o, []privacyRead{read("ds.a", "id", 10, 0.01, 0)}); msg != "" || o.eps != 10 || o.maxGroups != 0 {
		t.Errorf("one policy without max_groups_contributed: %q %+v", msg, o)
	}
}

// TestPrivacyPolicySwitch (#1589): one privacy method per policy, and a
// view's analysis rule never switched to the other method.
func TestPrivacyPolicySwitch(t *testing.T) {
	at := `{"aggregation_threshold_policy": {"threshold": 3, "privacy_unit_column": "id"}}`
	dp := `{"differential_privacy_policy": {"privacy_unit_column": "id", "max_epsilon_per_query": 1}}`
	jr := `{"join_restriction_policy": {"join_condition": "JOIN_ANY", "join_allowed_columns": ["id"]}}`
	both := `{"aggregationThresholdPolicy": {"threshold": "3"}, "differentialPrivacyPolicy": {"privacyUnitColumn": "id"}}`
	atJR := `{"aggregation_threshold_policy": {"threshold": 3, "privacy_unit_column": "id"}, "join_restriction_policy": {"join_condition": "JOIN_BLOCKED"}}`
	for _, c := range []struct {
		old, next, want string
	}{
		{"", at, ""}, {"", dp, ""}, {"", atJR, ""},
		{"", both, "only one of aggregation_threshold_policy and differential_privacy_policy"},
		{at, at, ""}, {dp, dp, ""}, {at, jr, ""}, {jr, dp, ""}, {at, `{}`, ""},
		{at, dp, "has an aggregation threshold analysis rule; you can't switch"},
		{dp, at, "has a differential privacy analysis rule; you can't switch"},
		{atJR, `{"differentialPrivacyPolicy": {"privacyUnitColumn": "id"}}`, "you can't switch"},
	} {
		got := privacyPolicySwitch("ds.v", c.old, c.next)
		if (c.want == "") != (got == "") || !strings.Contains(got, c.want) {
			t.Errorf("%s -> %s: %q, want %q", c.old, c.next, got, c.want)
		}
	}
	if _, msg := readMoreOption("privacy_policy", mustLex(t, "'"+both+"'"), ""); !strings.Contains(msg, "only one of") {
		t.Errorf("the DDL option with both methods: %q", msg)
	}
}
