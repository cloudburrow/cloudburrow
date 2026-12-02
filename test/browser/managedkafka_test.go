//go:build browser

package browser

import (
	"fmt"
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

// TestManagedKafkaConnectThroughThePage (#2358 round 2), in the
// managedkafka shard. On a cluster made through the console API: the
// cluster's ACLs tab, Create ACL on its page, the ACL's page with Add
// entry; then Connect clusters (Google's Kafka Connect page): Create
// Connect cluster on one page, Active once its workers serve, its page
// with Create connector (a MirrorMaker 2.0 Heartbeat, which needs nothing
// but Kafka), the connector's page with Pause. The console API reads each
// result back. Every screen meets WCAG 2.1 AA and is walked by keyboard.
func TestManagedKafkaConnectThroughThePage(t *testing.T) {
	needService(t, "managedkafka")
	project := uniqueProject(t)
	detailOf := func(service string, path ...string) string {
		t.Helper()
		q := url.Values{"project": {project}, "name": path}
		code, body := consoleDo(t, http.MethodGet, "/api/detail/"+service+"?"+q.Encode(), "")
		if code != http.StatusOK {
			t.Fatalf("read %s %v through the console API = %d: %s", service, path, code, body)
		}
		return body
	}
	waitFor := func(what string, within time.Duration, read func() string, want string) {
		t.Helper()
		deadline := time.Now().Add(within)
		for got := read(); !strings.Contains(got, want); got = read() {
			if time.Now().After(deadline) {
				t.Fatalf("%s never held %q: %s", what, want, got)
			}
			time.Sleep(5 * time.Second)
		}
	}
	const cluster, connect = "us-central1/browser-acl", "us-central1/browser-connect"
	q := "?project=" + url.QueryEscape(project)
	if code, body := consoleDo(t, http.MethodPost, "/api/resources/managedkafka"+q,
		`{"clusterId":"browser-acl","region":"us-central1","vcpus":"3","memoryGib":"3","subnets":"default"}`); code != http.StatusOK {
		t.Fatalf("create the cluster = %d: %s", code, body)
	}
	t.Cleanup(func() {
		consoleDo(t, http.MethodDelete, "/api/resources/managedkafka-connect"+q+"&name="+url.QueryEscape(connect), "")
		consoleDo(t, http.MethodDelete, "/api/resources/managedkafka"+q+"&name="+url.QueryEscape(cluster), "")
	})
	waitFor("the cluster", 8*time.Minute, func() string { return detailOf("managedkafka", cluster) }, `"Active"`)

	p := open(t)
	// A row's page, opened from its link, as someone would.
	openRow := func(list, text string) string {
		t.Helper()
		if list != "" {
			p.navigate(list)
		}
		find := fmt.Sprintf(`[...document.querySelectorAll("#view tbody a")].find((a) => a.textContent.includes(%q) && a.getClientRects().length)`, text)
		p.waitForWithin(find+` !== undefined`, time.Minute)
		var href string
		p.eval(find+`.getAttribute("href")`, &href)
		p.navigate(href)
		return href
	}
	clusterPath := openRow("/managedkafka/clusters?project="+project, "browser-acl")
	p.clickText("#view [role=tab]", "ACLs")
	p.clickText("#view button", "Create ACL")
	p.submitForm(map[string]string{"aclId": "topic/orders", "principal": "User:app@" + project + ".iam.gserviceaccount.com", "operation": "WRITE"}, "aclId")
	p.waitForWithin(`document.querySelector(".modal") === null`, time.Minute)
	waitFor("the ACL", time.Minute, func() string { return detailOf("managedkafka", cluster, "acls", "topic/orders") }, "WRITE")
	p.navigate(clusterPath)
	p.clickText("#view [role=tab]", "ACLs")
	openRow("", "topic/orders")
	p.waitFor(`document.querySelector("#view").textContent.includes("ACL entries")`)
	var aclPath string
	p.eval(`location.pathname + location.search`, &aclPath)
	p.clickText("#view button", "Add entry")
	p.submitForm(map[string]string{"principal": "User:reader@" + project + ".iam.gserviceaccount.com", "operation": "READ"}, "principal")
	p.waitForWithin(`document.querySelector(".modal") === null`, time.Minute)
	waitFor("the ACL's entries", time.Minute, func() string { return detailOf("managedkafka", cluster, "acls", "topic/orders") }, "reader@")

	p.navigateByDrawer("Integration services", "/managedkafka/clusters", "Managed Service for Apache Kafka")
	p.navigate("/managedkafka/connect-clusters?project=" + project)
	p.clickText("#view button, #view a", "Create Connect cluster")
	p.submitForm(map[string]string{"connectClusterId": "browser-connect", "kafkaCluster": "browser-acl"}, "connectClusterId")
	p.waitForWithin(`location.pathname === "/managedkafka/connect-clusters" &&
		[...document.querySelectorAll("#view tbody tr")].some((r) => r.textContent.includes("browser-connect"))`, time.Minute)
	waitFor("the Connect cluster", 8*time.Minute, func() string { return detailOf("managedkafka-connect", connect) }, `"Active"`)
	connectPath := openRow("/managedkafka/connect-clusters?project="+project, "browser-connect")
	p.waitFor(`document.querySelector("#view").textContent.includes("Primary Kafka cluster")`)
	var bootstrap string
	if body := detailOf("managedkafka", cluster); true {
		i := strings.Index(body, "bootstrap.browser-acl.")
		if i < 0 {
			t.Fatalf("no bootstrap address: %s", body)
		}
		bootstrap = body[i:i+strings.IndexAny(body[i:], `":\ ,`)] + ":9092"
	}
	p.clickText("#view button", "Create connector")
	p.submitForm(map[string]string{"connectorId": "hb", "class": "org.apache.kafka.connect.mirror.MirrorHeartbeatConnector",
		"configs": "tasks.max=1\nsource.cluster.alias=source\ntarget.cluster.alias=target\nsource.cluster.bootstrap.servers=" +
			bootstrap + "\ntarget.cluster.bootstrap.servers=" + bootstrap}, "connectorId")
	p.waitForWithin(`document.querySelector(".modal") === null`, 2*time.Minute)
	waitFor("the connector", 3*time.Minute, func() string { return detailOf("managedkafka-connect", connect, "connectors", "hb") }, "Running")
	p.navigate(connectPath)
	p.clickText("#view [role=tab]", "Connectors")
	openRow("", "hb")
	p.waitFor(`document.querySelector("#view").textContent.includes("Connector class")`)
	var connectorPath string
	p.eval(`location.pathname + location.search`, &connectorPath)
	p.clickText("#view button", "Pause")
	waitFor("the paused connector", 2*time.Minute, func() string { return detailOf("managedkafka-connect", connect, "connectors", "hb") }, "Paused")

	auditScreens(t, []a11yPage{
		{"Managed Service for Apache Kafka ACL", aclPath, settled, ""},
		screen("Managed Kafka Connect clusters", "/managedkafka/connect-clusters", project),
		screen("create a Managed Kafka Connect cluster", "/managedkafka/connect-clusters/create", project),
		{"Managed Kafka Connect cluster", connectPath, settled, ""},
		{"Managed Kafka Connect connector", connectorPath, settled, ""},
	})
}
