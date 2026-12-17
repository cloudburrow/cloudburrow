//go:build browser

package browser

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// TestAlloyDBVectorSearchThroughThePage2317 (#2317 round 4), in the sql
// shard: AlloyDB's vector search tooling from Google's console. A
// PostgreSQL 17 cluster made with Create cluster; in its AlloyDB Studio,
// signed in as postgres:
//   - ScaNN's filtered vector search: EXPLAIN of a filtered nearest
//     neighbour search shows inline filtering's Custom Scan (vector scan),
//     "Bitmap assisted vector Scan" over the filter's Bitmap Index Scan;
//   - evaluate_query_recall (measure-vector-query-recall): its rows,
//     index_type scann;
//   - vector_assist: define_spec's recommendations, apply_spec's HNSW
//     index;
//
// and the instance row's Edit, whose database flags picker sets
// vector_assist.enabled off, after which Studio shows vector_assist's
// refusal; both screens pass the WCAG audit.
func TestAlloyDBVectorSearchThroughThePage2317(t *testing.T) {
	needService(t, "alloydb")
	project := uniqueProject(t)
	cluster := "projects/" + project + "/locations/us-central1/clusters/vec-cl"
	detail := func() string {
		t.Helper()
		q := url.Values{"project": {project}, "name": {cluster}}
		code, body := consoleDo(t, http.MethodGet, "/api/detail/alloydb?"+q.Encode(), "")
		if code != http.StatusOK {
			t.Fatalf("read the cluster through the console API = %d: %s", code, body)
		}
		return body
	}
	ready := func() {
		t.Helper()
		deadline := time.Now().Add(8 * time.Minute)
		// The primary's row too (alloyDBBusy): the flag Edit below
		// restarts it, and Studio refuses it until the restart ends.
		for d := detail(); alloyDBBusy(d); d = detail() {
			if time.Now().After(deadline) || strings.Contains(d, `"Status":"Failed"`) {
				t.Fatalf("the cluster is not ready: %s", d)
			}
			time.Sleep(2 * time.Second)
		}
	}

	p := open(t)
	p.navigate("/alloydb/clusters/create?project=" + project)
	p.waitFor(`document.getElementById("f-clusterId") !== null`)
	alloyDBSubmitCluster(p, map[string]string{"clusterId": "vec-cl", "password": "vec-pw-2317", "version": "POSTGRES_17", "instanceId": "primary"})
	p.waitFor(listedRow("/alloydb/clusters", "vec-cl"))
	t.Cleanup(func() {
		b, _ := json.Marshal(map[string]any{"Path": []string{cluster}, "Action": "delete", "Values": map[string]string{}})
		_, _ = consoleDo(t, http.MethodPost, "/api/actions/alloydb?project="+url.QueryEscape(project), string(b))
	})
	ready()

	// A tab of its own: the wait above may outlive the first one's.
	p = open(t)
	p.navigate("/alloydb/clusters?project=" + project)
	p.follow(cluster)
	var clusterPath string
	p.eval(`location.pathname + location.search`, &clusterPath)
	clusterPath = strings.Split(clusterPath, "&tab=")[0]

	// studio signs in to AlloyDB Studio on a fresh tab.
	studio := func() *tab {
		k := open(t)
		k.navigate(clusterPath + "&tab=studio")
		k.dbStudioSignIn("postgres", "postgres", "vec-pw-2317")
		k.waitFor(`document.querySelector("#dbs-explorer #dbs-current") !== null`)
		return k
	}
	// cells runs sql (Run clears the last results first) and answers its
	// first result's cells, or its error.
	cells := func(k *tab, sql string) string {
		t.Helper()
		k.dbStudioRun(sql)
		k.waitFor(`document.getElementById("dbs-results-table") !== null || document.getElementById("dbs-error") !== null || document.getElementById("dbs-message") !== null`)
		var out string
		k.eval(`(() => { const e = document.getElementById("dbs-error"); if (e) return "ERROR: " + e.textContent;
			return [...document.querySelectorAll("#dbs-results-table td")].map((c) => c.textContent).join("\n"); })()`, &out)
		return out
	}

	k := studio()
	if out := cells(k, `CREATE EXTENSION IF NOT EXISTS alloydb_scann CASCADE;
CREATE EXTENSION IF NOT EXISTS vector_assist;
CREATE TABLE products (id int, color text, embedding vector(3));
INSERT INTO products SELECT i, CASE WHEN i % 100 = 3 THEN 'black' ELSE 'white' END, ARRAY[(i % 97) / 97.0, (i % 89) / 89.0, (i % 83) / 83.0]::vector FROM generate_series(1, 50000) i;
CREATE INDEX color_index ON products (color);
CREATE INDEX products_embedding_index ON products USING scann (embedding cosine) WITH (mode = 'AUTO');
ANALYZE products;`); strings.HasPrefix(out, "ERROR") {
		t.Fatalf("the setup: %s", out)
	}
	// Inline filtering's plan.
	plan := cells(k, "EXPLAIN (COSTS OFF) SELECT id FROM products WHERE color = 'black' ORDER BY embedding <=> '[0.3,0.5,0.7]' LIMIT 10;")
	for _, want := range []string{"Custom Scan (vector scan) on products", "Execution Strategy: Bitmap assisted vector Scan on products_embedding_index",
		"Bitmap Index Scan on color_index", "Index Cond: (color = 'black'::text)"} {
		if !strings.Contains(plan, want) {
			t.Errorf("Studio's plan of the filtered search lacks %q:\n%s", want, plan)
		}
	}
	// evaluate_query_recall's row.
	recall := cells(k, `SELECT id, recall, index_type FROM evaluate_query_recall($$SELECT id FROM products ORDER BY embedding <=> '[0.3,0.5,0.7]' LIMIT 10$$, '{"scann.num_leaves_to_search": 300}', ARRAY['scann']);`)
	if recall != "1\n1\nscann" {
		t.Errorf("evaluate_query_recall in Studio: %q", recall)
	}
	// vector_assist: a spec's recommendations, applied.
	recs := cells(k, `SELECT recommendation_id, query FROM vector_assist.define_spec(table_name => 'products', vector_column_name => 'embedding', target_recall => 0.9) ORDER BY recommendation_id;`)
	if !strings.Contains(recs, "products_embedding_spec_1") || !strings.Contains(recs, "USING hnsw (embedding vector_cosine_ops)") || !strings.Contains(recs, "SET hnsw.ef_search TO ") {
		t.Errorf("define_spec in Studio: %q", recs)
	}
	if out := cells(k, `SELECT vector_assist.apply_spec(spec_id => 'products_embedding_spec');`); out != "t" {
		t.Errorf("apply_spec in Studio: %q", out)
	}
	if out := cells(k, `SELECT indexname FROM pg_indexes WHERE tablename = 'products' AND indexdef LIKE '%USING hnsw%';`); out != "products_embedding_hnsw_idx" {
		t.Errorf("the HNSW index apply_spec made: %q", out)
	}

	// The instance row's Edit: Add flag, vector_assist.enabled from the
	// list (PostgreSQL 17's), off, Update instance.
	p.navigate(clusterPath + "&tab=instances")
	p.waitFor(`document.querySelector("#view tbody tr .overflow-trigger") !== null`)
	openInstanceEdit := `(() => { const r = [...document.querySelectorAll("#view tbody tr")].find((r) => [...r.querySelectorAll("td, th")].some((c) => c.textContent.trim() === "primary"));
		r.querySelector(".overflow-trigger").click();
		[...document.querySelectorAll(".overflow-item")].find((b) => b.textContent.trim() === "Edit").click(); })()`
	p.eval(openInstanceEdit, nil)
	p.waitFor(`document.querySelector(".modal.is-open .group-add") !== null`)
	p.clickText(".modal.is-open .group-add", "Add flag")
	var listed bool
	p.eval(`(() => { const rows = document.querySelectorAll(".modal.is-open .group-row"); const r = rows[rows.length - 1];
		const s = r.querySelector("select"); if (![...s.options].some((o) => o.value === "vector_assist.enabled")) return false;
		s.value = "vector_assist.enabled"; s.dispatchEvent(new Event("change", { bubbles: true }));
		const v = r.querySelector("input"); v.value = "off"; v.dispatchEvent(new Event("input", { bubbles: true })); return true; })()`, &listed)
	if !listed {
		t.Fatal("the New database flag list has no vector_assist.enabled on PostgreSQL 17")
	}
	p.clickText(".modal.is-open button[type=submit]", "Update instance")
	p.waitForWithin(`document.querySelector(".modal.is-open") === null`, 2*time.Minute)
	ready()
	deadline := time.Now().Add(5 * time.Minute)
	for {
		k = studio()
		out := cells(k, `SHOW vector_assist.enabled;`)
		if out == "off" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the server does not run with vector_assist.enabled off: %s", out)
		}
		time.Sleep(5 * time.Second)
		ready()
	}
	if out := cells(k, `SELECT vector_assist.generate_query(spec_id => 'products_embedding_spec', search_vector => '[1,2,3]');`); !strings.Contains(out, "vector assist is disabled") {
		t.Errorf("vector_assist with its flag off, in Studio: %q", out)
	}

	// WCAG 2.2 AA: Studio (its sign-in dialog) and the Edit dialog with the
	// flag's row. The sign-in dialog opens only once Studio's options call
	// answers, after the page has settled, so the audit waits for it: an
	// audit that began before it opened tagged the page behind it, and the
	// dialog then took focus in the middle of the Tab walk, which never came
	// back to its first stop (main run 47623891617).
	auditScreens(t, []a11yPage{
		{"AlloyDB Studio sign-in", clusterPath + "&tab=studio",
			settled + ` && document.getElementById("dbs-signin-title") !== null && document.querySelector(".modal.is-open") !== null`, ""},
		{"instance edit dialog with vector_assist.enabled", clusterPath + "&tab=instances", settled + ` && document.querySelector("#view tbody tr .overflow-trigger") !== null`, openInstanceEdit},
	})
}
