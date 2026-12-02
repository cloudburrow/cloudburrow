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

// TestAlloyDBReplicationStatusThroughThePage2261 (#2261), in the sql shard,
// whose instance serves AlloyDB and Cloud Monitoring. A cluster made on
// the Create cluster page, and a read pool added with Add read pool
// instance:
//   - the read pool's System insights view has Google's "Nodes and
//     replication status" (instance/postgres/replication/replicas, a read
//     pool metric): its node, streaming from the primary, charted;
//   - Metrics explorer lists the new AlloyDB metrics under the Instance
//     resource and shows the primary's instance/postgresql/version, a
//     STRING, as the cluster's version.
//
// Both screens meet WCAG 2.1 AA.
func TestAlloyDBReplicationStatusThroughThePage2261(t *testing.T) {
	needService(t, "alloydb")
	needService(t, "monitoring-explorer")
	project := uniqueProject(t)
	cluster := "projects/" + project + "/locations/us-central1/clusters/rep-cl"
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
	action := func(id string, values map[string]string) {
		t.Helper()
		b, _ := json.Marshal(map[string]any{"Path": []string{cluster}, "Action": id, "Values": values})
		if code, body := consoleDo(t, http.MethodPost, "/api/actions/alloydb?project="+url.QueryEscape(project), string(b)); code != http.StatusOK {
			t.Fatalf("%s = %d: %s", id, code, body)
		}
	}

	p := open(t)
	p.navigate("/alloydb/clusters/create?project=" + project)
	p.waitFor(`document.getElementById("f-clusterId") !== null`)
	p.submitForm(map[string]string{"clusterId": "rep-cl", "password": "burrow-pw", "version": "POSTGRES_16", "instanceId": "primary"}, "clusterId")
	p.waitFor(listedRow("/alloydb/clusters", "rep-cl"))
	t.Cleanup(func() {
		b, _ := json.Marshal(map[string]any{"Path": []string{cluster}, "Action": "delete", "Values": map[string]string{}})
		_, _ = consoleDo(t, http.MethodPost, "/api/actions/alloydb?project="+url.QueryEscape(project), string(b))
	})
	ready("primary")
	action("add-read-pool", map[string]string{"instanceId": "pool", "nodes": "1", "cpu": "2"})
	ready("pool")

	p.follow(cluster)
	var clusterPath string
	p.eval(`location.pathname + location.search`, &clusterPath)
	clusterPath = strings.Split(clusterPath, "&tab=")[0]

	// The read pool's view: Nodes and replication status, its node
	// streaming, once the sampler has read the primary's WAL senders.
	poolView := clusterPath + "&tab=system-insights&subtab=si-pool"
	const streaming = "Nodes and replication status - streaming"
	deadline := time.Now().Add(4 * time.Minute)
	for d := detail(); !strings.Contains(d, `"label":"`+streaming+`"`); d = detail() {
		if time.Now().After(deadline) {
			t.Fatalf("the read pool's view has no %s chart: %s", streaming, d)
		}
		time.Sleep(10 * time.Second)
	}
	p.navigate(poolView)
	p.waitFor(`document.querySelector("#view #overview-chart-metric") !== null`)
	var charts []string
	p.eval(`[...document.querySelectorAll("#view #overview-chart-metric option")].map((o) => o.textContent)`, &charts)
	if !strings.Contains(strings.Join(charts, "|"), streaming) || !strings.Contains(strings.Join(charts, "|"), "Read pool replication lag") {
		t.Errorf("the read pool's Chart list = %v, want %s and Read pool replication lag", charts, streaming)
	}

	// Metrics explorer: the primary's version, a STRING gauge.
	metric := "alloydb.googleapis.com/instance/postgresql/version"
	filter := `resource.labels.cluster_id = "rep-cl" AND resource.labels.instance_id = "primary"`
	explorer := "/monitoring/metrics-explorer?project=" + url.QueryEscape(project) + "&resource=" + url.QueryEscape("alloydb.googleapis.com/Instance") +
		"&metric=" + url.QueryEscape(metric) + "&filter=" + url.QueryEscape(filter)
	p.navigate(explorer)
	var metrics []string
	p.waitFor(fmt.Sprintf(`[...document.querySelectorAll("#explorer-metric option")].some((o) => o.value === %q)`, metric))
	p.eval(`[...document.querySelectorAll("#explorer-metric option")].map((o) => o.value)`, &metrics)
	for _, want := range []string{"instance/postgres/replication/replicas", "instance/postgres/replication/maximum_secondary_lag",
		"instance/postgres/replication/network_lag", "instance/postgres/average_connections"} {
		if !strings.Contains(strings.Join(metrics, "|"), "alloydb.googleapis.com/"+want) {
			t.Errorf("Metrics explorer's Instance metrics lack %s: %v", want, metrics)
		}
	}
	p.waitForWithin(`[...document.querySelectorAll("#view .explorer-table tbody tr")].some((r) => r.textContent.includes("POSTGRES_16"))`, 2*time.Minute)

	auditScreens(t, []a11yPage{
		{"System insights, read pool, Nodes and replication status", poolView, settled + ` && document.querySelector("#view #overview-chart-metric") !== null`, ""},
		{"the AlloyDB version in Metrics explorer", explorer, settled + ` && document.querySelector("#view .explorer-table tbody tr") !== null`, ""},
	})
}
