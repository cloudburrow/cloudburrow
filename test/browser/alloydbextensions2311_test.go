//go:build browser

package browser

import (
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"testing"
	"time"
)

// alloyDBPage18 are the extensions Google's page lists
// (docs.cloud.google.com/alloydb/docs/reference/extensions, re-read
// 2026-12-02, "Last updated 2026-12-01") that a PostgreSQL 18 primary
// with no flags set lists: all but oracle_fdw (only on the user's
// acceptance of Oracle's terms, #2316) and pgaudit (with
// alloydb.enable_pgaudit, #2278). auto_explain is a library, not an
// extension.
var alloyDBPage18 = []string{
	"address_standardizer", "address_standardizer_data_us", "alloydb_scann", "amcheck", "anon", "autoinc", "bigquery_fdw",
	"bloom", "btree_gin", "btree_gist", "citext", "cube", "dblink", "dict_int", "earthdistance", "external_search_fdw",
	"fuzzystrmatch", "google_columnar_engine", "google_db_advisor", "google_ml_integration", "google_plan_management", "hll",
	"hstore", "hypopg", "insert_username", "intagg", "intarray", "ip4r", "isn", "lo", "ltree", "moddatetime", "orafce",
	"pageinspect", "parameterized_secure_views", "pg_background", "pg_bigm", "pg_buffercache", "pg_cron", "pg_freespacemap",
	"pg_hint_plan", "pg_ivm", "pg_partman", "pg_prewarm", "pg_proctab", "pg_repack", "pg_similarity", "pg_squeeze",
	"pg_stat_statements", "pg_textsearch", "pg_trgm", "pg_visibility", "pg_wait_sampling", "pgcrypto", "pgfincore",
	"pglogical", "pgrouting", "pgrowlocks", "pgstattuple", "pgtap", "pgtt", "plpgsql", "plproxy", "plv8", "postgis",
	"postgis_raster", "postgis_sfcgal", "postgis_tiger_geocoder", "postgis_topology", "postgres_fdw", "prefix", "rdkit",
	"refint", "rum", "sslinfo", "tablefunc", "tcn", "tds_fdw", "temporal_tables", "tsm_system_rows", "tsm_system_time",
	"unaccent", "uuid-ossp", "vector",
}

// TestAlloyDBExtensionsListThroughThePage2311 (#2311 round 4), in the sql
// shard: on a cluster Create cluster makes (PostgreSQL 18, the default),
// AlloyDB Studio, signed in as postgres, lists the extensions of
// pg_available_extensions: the page's, at its versions for the contrib
// modules 18 has later (citext 1.6, pg_stat_statements 1.10, pgcrypto
// 1.3), and no other but Google's other pages' parameterized_views and
// vector_assist; CREATE EXTENSION of one the page leaves out (seg) shows
// PostgreSQL's "not available" in the results.
func TestAlloyDBExtensionsListThroughThePage2311(t *testing.T) {
	needService(t, "alloydb")
	project := uniqueProject(t)
	detail := func(path ...string) string {
		t.Helper()
		q := url.Values{"project": {project}, "name": path}
		code, body := consoleDo(t, http.MethodGet, "/api/detail/alloydb?"+q.Encode(), "")
		if code != http.StatusOK {
			t.Fatalf("read %v through the console API = %d: %s", path, code, body)
		}
		return body
	}
	p := open(t)
	p.navigate("/alloydb/clusters?project=" + project)
	p.clickText("#view button", "Create cluster")
	p.waitFor(`["f-clusterId", "f-password", "f-instanceId"].every((id) => document.getElementById(id) !== null)`)
	p.submitForm(map[string]string{"clusterId": "ext-cl", "password": "Ext-pw-2311", "instanceId": "primary"}, "clusterId")
	cluster := "projects/" + project + "/locations/us-central1/clusters/ext-cl"
	p.waitFor(listedRow("/alloydb/clusters", "ext-cl"))
	t.Cleanup(func() {
		b := fmt.Sprintf(`{"Path":[%q],"Action":"delete","Values":{}}`, cluster)
		_, _ = consoleDo(t, http.MethodPost, "/api/actions/alloydb?project="+url.QueryEscape(project), b)
	})
	// The first server of a version builds its extensions images.
	deadline := time.Now().Add(12 * time.Minute)
	for !strings.Contains(detail(cluster), `"Ready"`) || strings.Contains(detail(cluster), `"Creating"`) {
		if time.Now().After(deadline) {
			t.Fatalf("the primary is not ready: %s", detail(cluster))
		}
		time.Sleep(2 * time.Second)
	}
	// A tab of its own: the wait above may outlive the first one's.
	k := open(t)
	k.navigate("/alloydb/clusters?project=" + project)
	k.follow(cluster)
	var clusterPath string
	k.eval(`location.pathname + location.search`, &clusterPath)
	k.navigate(clusterPath + "&tab=studio")
	k.dbStudioSignIn("postgres", "postgres", "Ext-pw-2311")
	k.waitFor(`document.querySelector("#dbs-explorer #dbs-current") !== null`)

	k.dbStudioRun("SELECT name, coalesce(default_version, '') AS default_version FROM pg_available_extensions ORDER BY name;")
	var rows [][]string
	k.eval(`[...document.querySelectorAll("#dbs-results-table tbody tr")].map((r) => [...r.querySelectorAll("td")].map((d) => d.textContent))`, &rows)
	have := map[string]string{}
	for _, r := range rows {
		if len(r) == 2 {
			have[r[0]] = r[1]
		}
	}
	var missing, unlisted []string
	want := map[string]bool{}
	for _, n := range alloyDBPage18 {
		want[n] = true
		if _, ok := have[n]; !ok {
			missing = append(missing, n)
		}
	}
	for n := range have {
		if !want[n] && n != "parameterized_views" && n != "vector_assist" {
			unlisted = append(unlisted, n)
		}
	}
	sort.Strings(unlisted)
	if len(missing) > 0 || len(unlisted) > 0 {
		t.Errorf("Studio's extensions list: missing the page's %v; not on the page %v (%d rows)", missing, unlisted, len(rows))
	}
	for n, v := range map[string]string{"citext": "1.6", "pg_stat_statements": "1.10", "pgcrypto": "1.3", "postgis": "3.6.4", "pgrouting": "3.6.2"} {
		if have[n] != v {
			t.Errorf("Studio lists %s %q, want %s", n, have[n], v)
		}
	}

	k.expected = append(k.expected, "/api/studio/")
	k.dbStudioRun("CREATE EXTENSION seg;")
	var msg string
	k.eval(`(document.getElementById("dbs-error") || {}).textContent || ""`, &msg)
	if !strings.Contains(msg, `extension "seg" is not available`) {
		t.Errorf("CREATE EXTENSION seg in Studio: %q, want it not available", msg)
	}
}
