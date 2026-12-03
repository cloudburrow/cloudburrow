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

	"github.com/chromedp/chromedp"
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

// TestManagedKafkaCMEKAndMTLSThroughThePage (#2358 round 3), in the
// managedkafka shard, whose instance serves Cloud KMS: Create Kafka
// cluster's Encryption has Google's two choices, Google-managed chosen and
// no key field until Cloud KMS key is; its Optional mTLS configuration has
// Add CA Pool and the SSL principal mapping rules. A cluster made there
// with a key of this instance's Cloud KMS, a CA pool and Google's example
// rule reads back with them, and its page names the key, the version in
// use, the pool, the rules and the mTLS bootstrap URL at 9192. Every
// screen meets WCAG 2.1 AA and is walked by keyboard.
func TestManagedKafkaCMEKAndMTLSThroughThePage(t *testing.T) {
	needService(t, "managedkafka")
	needService(t, "kms")
	project := uniqueProject(t)
	q := "?project=" + project
	ring := "projects/" + project + "/locations/us-central1/keyRings/browser-kafka"
	key := ring + "/cryptoKeys/k"
	if code, body := consoleDo(t, http.MethodPost, "/api/resources/kms"+q, `{"keyRingId":"browser-kafka","location":"us-central1"}`); code != http.StatusOK {
		t.Fatalf("create a key ring through the console API = %d: %s", code, body)
	}
	create, _ := json.Marshal(map[string]any{"Path": []string{ring}, "Action": "createkey", "Values": map[string]string{"cryptoKeyId": "k"}})
	if code, body := consoleDo(t, http.MethodPost, "/api/actions/kms"+q, string(create)); code != http.StatusOK {
		t.Fatalf("create a key through the console API = %d: %s", code, body)
	}
	const cluster = "us-central1/browser-mtls"
	pool := "projects/" + project + "/locations/us-central1/caPools/browser-pool"
	rules := `RULE:^.*[Cc][Nn]=([a-zA-Z0-9.-]*).*$/$1/L,DEFAULT`
	t.Cleanup(func() {
		consoleDo(t, http.MethodDelete, "/api/resources/managedkafka"+q+"&name="+url.QueryEscape(cluster), "")
	})
	p := open(t)
	p.navigate("/managedkafka/clusters" + q)
	p.clickText("#view button, #view a", "Create cluster")
	p.waitFor(`document.getElementById("f-clusterId") !== null`)
	var form struct {
		Options  []string
		Labels   []string
		Checked  string
		KeyShown bool
		AddPool  bool
		Rules    bool
	}
	read := `(() => { const rs = [...document.querySelectorAll("input[type=radio][name='f-encryption-choice'], input[type=radio][name='f-encryption']")];
		const k = document.getElementById("f-kmsKey");
		return { Options: rs.map((r) => r.value), Labels: rs.map((r) => (r.closest("label") || r.parentElement).textContent.trim()),
			Checked: (rs.find((r) => r.checked) || {}).value || "", KeyShown: !!k && !k.closest("[hidden]") && k.offsetParent !== null,
			AddPool: [...document.querySelectorAll("#view .group-add")].some((b) => b.textContent.trim() === "Add CA Pool"),
			Rules: document.getElementById("f-mappingRules") !== null } })()`
	p.eval(read, &form)
	if strings.Join(form.Options, ",") != "GOOGLE,CMEK" || form.Checked != "GOOGLE" || form.KeyShown || !form.AddPool || !form.Rules ||
		!strings.Contains(strings.Join(form.Labels, "|"), "Google-managed encryption key") || !strings.Contains(strings.Join(form.Labels, "|"), "Cloud KMS key") {
		t.Fatalf("Create Kafka cluster's encryption and mTLS = %+v", form)
	}
	p.eval(`(() => { document.querySelector("input[type=radio][value='CMEK']").click(); return true })()`, nil)
	p.waitFor(`(() => { const k = document.getElementById("f-kmsKey"); return !!k && !k.closest("[hidden]") && k.offsetParent !== null })()`)
	p.run(chromedp.SendKeys(chromedp.CSS(`#f-kmsKey`), key))
	p.clickText("#view .group-add", "Add CA Pool")
	p.eval(`(() => { const rows = document.querySelectorAll("#view .group-row"); const v = rows[rows.length - 1].querySelector("input");
		v.value = `+"`"+pool+"`"+`; v.dispatchEvent(new Event("input", { bubbles: true })); return true; })()`, nil)
	p.run(chromedp.SendKeys(chromedp.CSS(`#f-mappingRules`), rules))
	p.submitForm(map[string]string{"clusterId": "browser-mtls"}, "clusterId")
	p.waitForWithin(`location.pathname === "/managedkafka/clusters" &&
		[...document.querySelectorAll("#view tbody tr")].some((r) => r.textContent.includes("browser-mtls"))`, time.Minute)
	qd := url.Values{"project": {project}, "name": {cluster}}
	var body string
	deadline := time.Now().Add(8 * time.Minute)
	for {
		var code int
		code, body = consoleDo(t, http.MethodGet, "/api/detail/managedkafka?"+qd.Encode(), "")
		if code == http.StatusOK && strings.Contains(body, `"Active"`) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the cluster never became Active: %d %s", code, body)
		}
		time.Sleep(5 * time.Second)
	}
	for _, want := range []string{"Customer-managed (Cloud KMS)", key + "/cryptoKeyVersions/1", pool, ":9192"} {
		if !strings.Contains(body, want) {
			t.Errorf("the cluster's detail lacks %q: %s", want, body)
		}
	}
	p.navigate("/managedkafka/clusters" + q)
	find := `[...document.querySelectorAll("#view tbody a")].find((a) => a.textContent.includes("browser-mtls") && a.getClientRects().length)`
	p.waitFor(find + ` !== undefined`)
	var href string
	p.eval(find+`.getAttribute("href")`, &href)
	p.navigate(href)
	p.waitFor(`document.querySelector("#view").textContent.includes("mTLS configuration") && document.querySelector("#view").textContent.includes("` + key + `")`)
	var clusterPath string
	p.eval(`location.pathname + location.search`, &clusterPath)
	auditScreens(t, []a11yPage{
		screen("create a Managed Service for Apache Kafka cluster with encryption and mTLS", "/managedkafka/clusters/create", project),
		{"Managed Service for Apache Kafka cluster with a key and mTLS", clusterPath, settled, ""},
	})
}

// TestManagedKafkaSchemaRegistryThroughThePage (#2358 round 6), in the
// managedkafka shard; no Kafka cluster is made. From Managed Service for
// Apache Kafka's menu: Schema registries, Create schema registry on one
// page (its ID and region); the registry's page with Create subject (an
// Avro schema in the default context), the Subjects tab listing it; the
// subject's page with its version and schema, Add version with a
// compatible schema, and Edit setting its compatibility. The console API
// reads each result back. Every screen meets WCAG 2.1 AA and is walked by
// keyboard.
func TestManagedKafkaSchemaRegistryThroughThePage(t *testing.T) {
	needService(t, "managedkafka")
	project := uniqueProject(t)
	detail := func(path ...string) string {
		t.Helper()
		q := url.Values{"project": {project}, "name": path}
		code, body := consoleDo(t, http.MethodGet, "/api/detail/managedkafka-schemaregistry?"+q.Encode(), "")
		if code != http.StatusOK {
			t.Fatalf("read %v through the console API = %d: %s", path, code, body)
		}
		return body
	}
	const reg = "us-central1/browser_registry"
	t.Cleanup(func() {
		consoleDo(t, http.MethodDelete, "/api/resources/managedkafka-schemaregistry?project="+url.QueryEscape(project)+"&name="+url.QueryEscape(reg), "")
	})
	p := open(t)
	p.navigateByDrawer("Integration services", "/managedkafka/clusters", "Managed Service for Apache Kafka")
	p.navigate("/managedkafka/schema-registries?project=" + project)
	p.clickText("#view button, #view a", "Create schema registry")
	p.submitForm(map[string]string{"schemaRegistryId": "browser_registry"}, "schemaRegistryId")
	p.waitForWithin(`location.pathname === "/managedkafka/schema-registries" &&
		[...document.querySelectorAll("#view tbody tr")].some((r) => r.textContent.includes("browser_registry"))`, time.Minute)
	if got := detail(reg); !strings.Contains(got, "BACKWARD") || !strings.Contains(got, "READWRITE") {
		t.Fatalf("the registry reads back as %s", got)
	}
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
		var path string
		p.eval(`location.pathname + location.search`, &path)
		return path
	}
	regPath := openRow("/managedkafka/schema-registries?project="+project, "browser_registry")
	p.waitFor(`document.querySelector("#view").textContent.includes("Create subject")`)
	p.clickText("#view button", "Create subject")
	p.submitForm(map[string]string{"subject": "users-value",
		"schema": `{"type":"record","name":"User","fields":[{"name":"name","type":"string"}]}`}, "subject")
	deadline := time.Now().Add(time.Minute)
	for !strings.Contains(detail(reg), "users-value") {
		if time.Now().After(deadline) {
			t.Fatalf("the subject never appeared: %s", detail(reg))
		}
		time.Sleep(time.Second)
	}
	p.navigate(regPath)
	p.clickText("#view [role=tab]", "Subjects")
	subjectPath := openRow("", "users-value")
	p.waitFor(`document.querySelector("#view").textContent.includes("Schema definition")`)
	p.clickText("#view button", "Add version")
	p.submitForm(map[string]string{"schema": `{"type":"record","name":"User","fields":[{"name":"name","type":"string"},{"name":"age","type":"int","default":0}]}`}, "schema")
	p.waitForWithin(`document.querySelector(".modal") === null`, time.Minute)
	if got := detail(reg, "subjects", "users-value"); !strings.Contains(got, `"age"`) && !strings.Contains(got, `\"age\"`) {
		t.Errorf("the subject's version 2 reads back as %s", got)
	}
	p.navigate(subjectPath)
	p.clickText("#view button", "Edit")
	p.submitForm(map[string]string{"compatibility": "FULL"}, "compatibility")
	p.waitForWithin(`document.querySelector(".modal") === null`, time.Minute)
	if got := detail(reg, "subjects", "users-value"); !strings.Contains(got, "FULL") {
		t.Errorf("after Edit, the subject reads back as %s", got)
	}

	auditScreens(t, []a11yPage{
		screen("Managed Service for Apache Kafka schema registries", "/managedkafka/schema-registries", project),
		screen("create a Managed Service for Apache Kafka schema registry", "/managedkafka/schema-registries/create", project),
		{"Managed Service for Apache Kafka schema registry", regPath, settled, ""},
		{"Managed Service for Apache Kafka schema registry subject", subjectPath, settled, ""},
	})
}
