//go:build browser

package browser

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"
)

// TestAlloyDBQueryForwardingThroughThePage2354 (#2354), in the sql shard,
// whose instance serves AlloyDB and Cloud Monitoring: transparent query
// forwarding, which Google's console has no control of its own for (it
// is the session's or database's alloydb.enable_query_forwarding), on a
// PostgreSQL 18 cluster made on the Create cluster page, with a read pool
// added with Add read pool instance:
//   - AlloyDB Studio runs SET alloydb.enable_query_forwarding = on and
//     EXPLAIN of an eligible query, whose plan ends with "Query
//     Forwarding: Eligible. (overhead=N)", and then the query itself;
//   - Metrics explorer lists node/postgres/workload/distributed/
//     tqf_query_count under the Instance node resource and shows the
//     primary's node's completed count.
//
// Both screens meet WCAG 2.1 AA.
func TestAlloyDBQueryForwardingThroughThePage2354(t *testing.T) {
	needService(t, "alloydb")
	needService(t, "monitoring-explorer")
	project := uniqueProject(t)
	cluster := "projects/" + project + "/locations/us-central1/clusters/tqf-cl"
	detail := func() string {
		t.Helper()
		q := url.Values{"project": {project}, "name": {cluster}}
		code, body := consoleDo(t, http.MethodGet, "/api/detail/alloydb?"+q.Encode(), "")
		if code != http.StatusOK {
			t.Fatalf("read the cluster through the console API = %d: %s", code, body)
		}
		return body
	}
	ready := func(what string) {
		t.Helper()
		deadline := time.Now().Add(8 * time.Minute)
		for d := detail(); !strings.Contains(d, `"Ready"`) || strings.Contains(d, `"Creating"`) ||
			strings.Contains(d, `{"label":"Status","value":"Maintenance"}`) || !strings.Contains(d, what); d = detail() {
			if time.Now().After(deadline) {
				t.Fatalf("the cluster is not ready with %s: %s", what, d)
			}
			time.Sleep(2 * time.Second)
		}
	}

	p := open(t)
	p.navigate("/alloydb/clusters/create?project=" + project)
	p.waitFor(`document.getElementById("f-clusterId") !== null`)
	p.submitForm(map[string]string{"clusterId": "tqf-cl", "password": "burrow-pw", "version": "POSTGRES_18", "instanceId": "primary"}, "clusterId")
	p.waitFor(listedRow("/alloydb/clusters", "tqf-cl"))
	t.Cleanup(func() {
		b, _ := json.Marshal(map[string]any{"Path": []string{cluster}, "Action": "delete", "Values": map[string]string{}})
		_, _ = consoleDo(t, http.MethodPost, "/api/actions/alloydb?project="+url.QueryEscape(project), string(b))
	})
	ready("primary")
	b, _ := json.Marshal(map[string]any{"Path": []string{cluster}, "Action": "add-read-pool",
		"Values": map[string]string{"instanceId": "pool", "nodes": "1", "cpu": "2"}})
	if code, body := consoleDo(t, http.MethodPost, "/api/actions/alloydb?project="+url.QueryEscape(project), string(b)); code != http.StatusOK {
		t.Fatalf("add-read-pool = %d: %s", code, body)
	}
	ready("pool")
	dbStudioAPI(t, "alloydb", project, cluster, "postgres", "postgres", "burrow-pw",
		"CREATE TABLE tqf_items AS SELECT n AS id, md5(n::text) AS v FROM generate_series(1, 100000) AS n; ANALYZE tqf_items")

	p = open(t)
	p.navigate("/alloydb/clusters?project=" + project)
	p.follow(cluster)
	var clusterPath string
	p.eval(`location.pathname + location.search`, &clusterPath)
	studio := strings.Split(clusterPath, "&tab=")[0] + "&tab=studio"
	p.navigate(studio)
	p.dbStudioSignIn("postgres", "postgres", "burrow-pw")
	p.waitFor(`document.querySelector("#dbs-explorer #dbs-current") !== null`)

	const query = "SELECT count(*), max(a.v) FROM tqf_items a, (SELECT 1 FROM tqf_items LIMIT 20) b"
	line := regexp.MustCompile(`^Query Forwarding: Eligible\. \(overhead=[0-9]+\.[0-9]{2}\)$`)
	// cells is every result's cells, each result picked in turn.
	cells := func() []string {
		var out []string
		p.eval(`(() => { const all = document.getElementById("dbs-all-results"); const n = all ? all.options.length : 1; const out = [];
			for (let i = 0; i < n; i++) { if (all) { all.value = String(i); all.dispatchEvent(new Event("change", { bubbles: true })); }
				out.push(...[...document.querySelectorAll("#dbs-results-table td")].map((c) => c.textContent)); }
			return out; })()`, &out)
		return out
	}
	// The primary learns of its read pool within seconds.
	var plan []string
	for deadline := time.Now().Add(2 * time.Minute); ; {
		p.dbStudioRun("SET alloydb.enable_query_forwarding = on; EXPLAIN " + query + ";")
		plan = cells()
		if len(plan) > 1 && line.MatchString(plan[len(plan)-1]) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("Studio's EXPLAIN never ends with the query forwarding line: %q", plan)
		}
		time.Sleep(5 * time.Second)
	}
	for i := 0; i < 3; i++ {
		p.dbStudioRun("SET alloydb.enable_query_forwarding = on; " + query + ";")
	}
	if got := cells(); len(got) != 2 || got[0] != "2000000" {
		t.Errorf("the forwarded query's results = %q, want 2000000 and the largest v", got)
	}

	// Metrics explorer: the primary's node's completed count.
	metric := "alloydb.googleapis.com/node/postgres/workload/distributed/tqf_query_count"
	filter := `resource.labels.cluster_id = "tqf-cl" AND resource.labels.instance_id = "primary" AND metric.labels.status = "completed"`
	explorer := "/monitoring/metrics-explorer?project=" + url.QueryEscape(project) + "&resource=" + url.QueryEscape("alloydb.googleapis.com/InstanceNode") +
		"&metric=" + url.QueryEscape(metric) + "&filter=" + url.QueryEscape(filter)
	p.navigate(explorer)
	p.waitFor(fmt.Sprintf(`[...document.querySelectorAll("#explorer-metric option")].some((o) => o.value === %q)`, metric))
	var label string
	p.eval(fmt.Sprintf(`[...document.querySelectorAll("#explorer-metric option")].find((o) => o.value === %q).textContent`, metric), &label)
	if !strings.Contains(label, "TQF query count") {
		t.Errorf("Metrics explorer names tqf_query_count %q, want TQF query count", label)
	}
	// Sampled every 60 seconds: reload until the forwarded queries show.
	for deadline := time.Now().Add(4 * time.Minute); ; {
		var rows []string
		p.eval(`[...document.querySelectorAll("#view .explorer-table tbody tr")].map((r) => r.textContent)`, &rows)
		if strings.Contains(strings.Join(rows, "|"), "completed") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("Metrics explorer shows no completed tqf_query_count for the primary's node: %q", rows)
		}
		time.Sleep(15 * time.Second)
		p.navigate(explorer)
		p.waitFor(fmt.Sprintf(`[...document.querySelectorAll("#explorer-metric option")].some((o) => o.value === %q)`, metric))
	}

	auditScreens(t, []a11yPage{
		{"AlloyDB Studio, EXPLAIN with Query Forwarding", studio, `document.getElementById("dbs-signin-title") !== null`,
			dbStudioSignInJS("postgres", "postgres", "burrow-pw") + `;
			const e = document.getElementById("dbs-editor"); e.value = "SET alloydb.enable_query_forwarding = on; EXPLAIN ` + query + `;";
			e.dispatchEvent(new Event("input", { bubbles: true })); document.getElementById("dbs-run").click();
			await new Promise((r) => { const end = Date.now() + 30000; const look = () =>
				(document.getElementById("dbs-results-table") || Date.now() > end) ? r() : setTimeout(look, 50); look(); })`},
		{"tqf_query_count in Metrics explorer", explorer, settled + ` && document.querySelector("#view .explorer-table tbody tr") !== null`, ""},
	})
}
