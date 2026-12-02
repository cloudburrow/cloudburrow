//go:build browser

package browser

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// TestManagedKafkaThroughThePage (#2358), in the managedkafka shard. From
// Managed Service for Apache Kafka's menu under Integration services:
// Create cluster on one page with Google's defaults (3 vCPUs, 3 GiB, the
// default subnet), the list showing it until its brokers serve and it is
// Active; the cluster's page with its bootstrap URL and brokers; Create
// topic from it, the Topics tab listing the topic, and the topic's page.
// The console API reads each result back. Every screen meets WCAG 2.1 AA
// and is walked by keyboard.
func TestManagedKafkaThroughThePage(t *testing.T) {
	needService(t, "managedkafka")
	project := uniqueProject(t)
	detail := func(path ...string) string {
		t.Helper()
		q := url.Values{"project": {project}, "name": path}
		code, body := consoleDo(t, http.MethodGet, "/api/detail/managedkafka?"+q.Encode(), "")
		if code != http.StatusOK {
			t.Fatalf("read %v through the console API = %d: %s", path, code, body)
		}
		return body
	}
	const cluster = "us-central1/browser-kafka"
	t.Cleanup(func() {
		consoleDo(t, http.MethodDelete, "/api/resources/managedkafka?project="+url.QueryEscape(project)+"&name="+url.QueryEscape(cluster), "")
	})
	p := open(t)
	p.navigateByDrawer("Integration services", "/managedkafka/clusters", "Managed Service for Apache Kafka")

	p.navigate("/managedkafka/clusters?project=" + project)
	p.clickText("#view button, #view a", "Create cluster")
	p.waitFor(`["f-clusterId", "f-region", "f-vcpus", "f-memoryGib", "f-subnets"].every((id) => document.getElementById(id) !== null)`)
	p.submitForm(map[string]string{"clusterId": "browser-kafka"}, "clusterId")
	p.waitForWithin(`location.pathname === "/managedkafka/clusters" &&
		[...document.querySelectorAll("#view tbody tr")].some((r) => r.textContent.includes("browser-kafka"))`, time.Minute)
	deadline := time.Now().Add(8 * time.Minute)
	for !strings.Contains(detail(cluster), `"Active"`) {
		if time.Now().After(deadline) {
			t.Fatalf("the cluster never became Active: %s", detail(cluster))
		}
		time.Sleep(5 * time.Second)
	}
	if got := detail(cluster); !strings.Contains(got, "bootstrap.browser-kafka.us-central1.managedkafka.") {
		t.Errorf("the cluster reads back as %s", got)
	}

	p.navigate("/managedkafka/clusters?project=" + project)
	find := `[...document.querySelectorAll("#view tbody a")].find((a) => a.textContent.includes("browser-kafka") && a.getClientRects().length)`
	p.waitFor(find + ` !== undefined`)
	var href string
	p.eval(find+`.getAttribute("href")`, &href)
	p.navigate(href)
	p.waitFor(`document.querySelector("#view").textContent.includes("Bootstrap URL")`)
	var clusterPath string
	p.eval(`location.pathname + location.search`, &clusterPath)

	p.clickText("#view button", "Create topic")
	p.submitForm(map[string]string{"topicId": "browser-topic"}, "topicId")
	p.waitForWithin(`document.querySelector(".modal") === null`, 2*time.Minute)
	if got := detail(cluster, "topics", "browser-topic"); !strings.Contains(got, "Partitions") {
		t.Errorf("the topic reads back as %s", got)
	}
	p.navigate(clusterPath)
	p.clickText("#view [role=tab]", "Topics")
	p.waitForWithin(`document.querySelector("#view").textContent.includes("browser-topic")`, time.Minute)
	tfind := `[...document.querySelectorAll("#view tbody a")].find((a) => a.textContent.includes("browser-topic") && a.getClientRects().length)`
	p.waitFor(tfind + ` !== undefined`)
	p.eval(tfind+`.getAttribute("href")`, &href)
	p.navigate(href)
	p.waitFor(`document.querySelector("#view").textContent.includes("Replication factor")`)
	var topicPath string
	p.eval(`location.pathname + location.search`, &topicPath)

	auditScreens(t, []a11yPage{
		screen("Managed Service for Apache Kafka clusters", "/managedkafka/clusters", project),
		screen("create a Managed Service for Apache Kafka cluster", "/managedkafka/clusters/create", project),
		{"Managed Service for Apache Kafka cluster", clusterPath, settled, ""},
		{"Managed Service for Apache Kafka topic", topicPath, settled, ""},
	})
}
