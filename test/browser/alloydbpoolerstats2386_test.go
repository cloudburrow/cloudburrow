//go:build browser

package browser

import (
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestAlloyDBPoolerStatsUsersThroughThePage2386 (#2386), in the sql shard.
// A cluster made on the Create cluster page, its primary given Managed
// Connection Pooling with Edit instance, its Connection pooling stats
// users (the stats_users flag, gcloud's --connection-pooling-stats-users)
// filled in as a list: the Admin API answers the flag as the list, with
// pooler_count 1, and the flags field the dialog shows is the other
// flags', the users field the list. The cluster's Connectivity shows
// where the primary's 5432 and 6432 are served on this machine (round 2).
// The Edit instance dialog, with pooling on, meets WCAG 2.1 AA.
func TestAlloyDBPoolerStatsUsersThroughThePage2386(t *testing.T) {
	needService(t, "alloydb")
	project := uniqueProject(t)
	cluster := "projects/" + project + "/locations/us-central1/clusters/mcps-cl"
	instance := cluster + "/instances/primary"
	detail := func() string {
		t.Helper()
		q := url.Values{"project": {project}, "name": {cluster}}
		code, body := consoleDo(t, http.MethodGet, "/api/detail/alloydb?"+q.Encode(), "")
		if code != http.StatusOK {
			t.Fatalf("read the cluster through the console API = %d: %s", code, body)
		}
		return body
	}

	p := open(t)
	p.navigate("/alloydb/clusters/create?project=" + project)
	p.waitFor(`document.getElementById("f-clusterId") !== null`)
	alloyDBSubmitCluster(p, map[string]string{"clusterId": "mcps-cl", "password": "burrow-pw", "version": "POSTGRES_16", "instanceId": "primary"})
	p.waitFor(listedRow("/alloydb/clusters", "mcps-cl"))
	t.Cleanup(func() {
		b, _ := json.Marshal(map[string]any{"Path": []string{cluster}, "Action": "delete", "Values": map[string]string{}})
		_, _ = consoleDo(t, http.MethodPost, "/api/actions/alloydb?project="+url.QueryEscape(project), string(b))
	})
	for deadline := time.Now().Add(8 * time.Minute); ; {
		d := detail()
		if strings.Contains(d, `"Ready"`) && strings.Contains(d, "primary") && !strings.Contains(d, `"Creating"`) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the cluster's primary is not ready: %s", d)
		}
		time.Sleep(2 * time.Second)
	}
	p.navigate("/alloydb/clusters?project=" + project)
	p.waitFor(listedRow("/alloydb/clusters", "mcps-cl"))
	p.follow(cluster)
	var clusterPath string
	p.eval(`location.pathname + location.search`, &clusterPath)

	p.pageActionWithin("Edit instance", map[string]string{"instance": "primary", "pooling": "true",
		"poolFlags": "pool_mode=transaction", "poolStatsUsers": "statsreader, auditor"}, "", 5*time.Minute)

	type poolConfig struct {
		Enabled     bool              `json:"enabled"`
		Flags       map[string]string `json:"flags"`
		PoolerCount int               `json:"poolerCount"`
	}
	var in struct {
		State                string     `json:"state"`
		ConnectionPoolConfig poolConfig `json:"connectionPoolConfig"`
	}
	for deadline := time.Now().Add(5 * time.Minute); ; {
		if r, err := instanceHTTP.Get("http://" + endpoint(t, envAlloyDBBrowser) + "/v1/" + instance); err == nil {
			_ = json.NewDecoder(r.Body).Decode(&in)
			r.Body.Close()
		}
		if in.State == "READY" && in.ConnectionPoolConfig.Enabled {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the primary is %s, pooling %v, 5 minutes after Edit instance", in.State, in.ConnectionPoolConfig.Enabled)
		}
		time.Sleep(3 * time.Second)
	}
	if pc := in.ConnectionPoolConfig; pc.Flags["stats_users"] != "statsreader,auditor" || pc.Flags["pool_mode"] != "transaction" || pc.PoolerCount != 1 {
		t.Errorf("the primary's connectionPoolConfig %+v; want stats_users statsreader,auditor, pool_mode transaction, poolerCount 1", pc)
	}

	// The instance row's Edit shows the list in its own field.
	p.navigate(clusterPath)
	p.waitFor(settled + ` && document.querySelector("#view").textContent.includes("primary")`)
	code, body := consoleDo(t, http.MethodGet, "/api/detail/alloydb?"+url.Values{"project": {project}, "name": {cluster}}.Encode(), "")
	if code != http.StatusOK {
		t.Fatalf("the cluster's detail = %d", code)
	}
	if !strings.Contains(body, `"name":"poolStatsUsers"`) || !strings.Contains(body, `"default":"statsreader,auditor"`) {
		t.Errorf("the instance's Edit has no Connection pooling stats users field holding the list: %.2000s", body)
	}
	if strings.Contains(body, `stats_users=`) {
		t.Errorf("the instance's Edit puts stats_users in the flags field, whose commas would split it: %.2000s", body)
	}

	// Connectivity shows where this machine serves the primary's 5432 and
	// 6432 (its own address's, or ports of its own), and the page draws
	// them; psql or pgx reach the statistics console there.
	var cl struct {
		Sections []struct {
			Groups []struct {
				Heading    string `json:"heading"`
				Properties []struct {
					Label string `json:"label"`
					Value string `json:"value"`
				} `json:"properties"`
			} `json:"groups"`
		} `json:"sections"`
	}
	if err := json.Unmarshal([]byte(body), &cl); err != nil {
		t.Fatal(err)
	}
	ports := map[string]string{}
	for _, s := range cl.Sections {
		for _, g := range s.Groups {
			for _, p := range g.Properties {
				if g.Heading == "Connectivity" {
					ports[p.Label] = p.Value
				}
			}
		}
	}
	addr := regexp.MustCompile(`^[0-9.:\[\]a-f]+:[0-9]+$`)
	for _, l := range []string{"Port 5432 (direct)", "Port 6432 (connection pooling)"} {
		if !addr.MatchString(ports[l]) {
			t.Errorf("Connectivity's %s is %q, want host:port (%v)", l, ports[l], ports)
		}
	}
	if pooler := ports["Port 6432 (connection pooling)"]; pooler != "" {
		p.waitFor(`document.querySelector("#view").textContent.includes("Port 6432 (connection pooling)") && document.querySelector("#view").textContent.includes(` + strconv.Quote(pooler) + `)`)
	}

	auditScreens(t, []a11yPage{
		{"AlloyDB Edit instance with connection pooling stats users", clusterPath, settled,
			`(() => { const b = [...document.querySelectorAll("#view .page-actions button, #view .section-actions button")]
				.find((b) => b.textContent.trim() === "Edit instance" && b.getClientRects().length);
				if (b) b.click();
				setTimeout(() => { const f = document.querySelector(".modal.is-open #f-pooling");
					if (f) { f.checked = true; f.dispatchEvent(new Event("change", { bubbles: true })); } }, 200); })()`},
	})
}
