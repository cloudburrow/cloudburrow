//go:build browser

package browser

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// TestBigQueryDifferentialPrivacyBudgetOnTheViewPage (#1589), in the
// emulators shard. A view with a differential_privacy_policy shows, in the
// Analysis rules group of its Details tab, its epsilon and delta budget
// remaining (the resource's output-only epsilonBudgetRemaining and
// deltaBudgetRemaining), which go down by each differentially private
// query's epsilon and delta.
func TestBigQueryDifferentialPrivacyBudgetOnTheViewPage(t *testing.T) {
	needService(t, "bigquery")
	p := open(t)
	project := servedProject(t)
	ds := fmt.Sprintf("browser_dpbudget_%d", time.Now().UnixNano()%1e12)
	q := "?project=" + url.QueryEscape(project)
	if code, body := consoleDo(t, http.MethodPost, "/api/resources/bigquery"+q, `{"datasetId":"`+ds+`"}`); code != http.StatusOK {
		t.Fatalf("create a dataset through the console API = %d: %s", code, body)
	}
	t.Cleanup(func() { consoleDo(t, http.MethodDelete, "/api/resources/bigquery"+q+"&name="+ds, "") })
	run := func(mode, stmt string) {
		t.Helper()
		m := map[string]any{"Path": []string{ds}, "Statement": stmt}
		if mode != "" {
			m["Mode"] = mode
		}
		b, _ := json.Marshal(m)
		if code, body := consoleDo(t, http.MethodPost, "/api/query/bigquery"+q, string(b)); code != http.StatusOK {
			t.Fatalf("%s through the console API = %d: %s", stmt, code, body)
		}
	}
	sql := func(stmt string) { t.Helper(); run("read-write", stmt) }
	sql("CREATE TABLE " + ds + ".exams AS SELECT 'Wang' AS last_name, 'U25' AS test_id, 500 AS test_score")
	sql("CREATE VIEW " + ds + ".dp OPTIONS (privacy_policy = '" +
		`{"differential_privacy_policy": {"privacy_unit_column": "last_name", "max_epsilon_per_query": 10.01, ` +
		`"epsilon_budget": 25.6, "delta_per_query": 0.01, "delta_budget": 0.1}}` +
		"') AS SELECT * FROM " + ds + ".exams")

	details := func(want ...string) {
		t.Helper()
		var text string
		p.navigate("/bigquery/" + ds + "/dp" + q + "&tab=details")
		p.waitFor(`document.querySelector("#view").textContent.includes("Analysis rules")`)
		p.eval(`document.querySelector("#view").textContent`, &text)
		for _, w := range want {
			if !strings.Contains(text, w) {
				t.Errorf("the view's Details do not show %q: %.1500s", w, text)
			}
		}
	}
	details("Differential privacy", "Epsilon budget remaining", "25.6 of 25.6", "Delta budget remaining", "0.1 of 0.1")
	// A query, in the editor's default Read-only mode.
	run("", "SELECT WITH DIFFERENTIAL_PRIVACY OPTIONS (epsilon = 10) test_id, COUNT(*) AS n FROM "+ds+".dp GROUP BY test_id")
	details("15.6 of 25.6", "0.09 of 0.1")
}
