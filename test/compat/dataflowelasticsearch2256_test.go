//go:build compat

package compat

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"testing"
	"time"
)

// Elasticsearch for Google's Elasticsearch templates (#2256):
// GCS_to_Elasticsearch, BigQuery_to_Elasticsearch,
// PubSub_to_Elasticsearch_Flex and their Xlang variants, of module
// googlecloud-to-elasticsearch, index into "an Elasticsearch host ...
// reachable from the Dataflow workers" (templates/provided/
// cloud-storage-to-elasticsearch, read 2026-12-01): here a VM on the
// job's network, at its internal IP. The server is Elasticsearch OSS
// 7.10.2, the last Apache-2.0 build (its image's own LICENSE.txt), whose
// version the templates' ElasticsearchIO accepts; no Elastic- or
// SSPL-licensed build is used. Its directory, with its bundled Java
// runtime (glibc-linked), is copied into the debian-12 VM and run there
// as a user of its own, single-node, without security (the templates'
// apiKey header is not checked). The test reads the indices through its
// REST API over an SSH tunnel.

// elasticsearchImage is the server's image, pinned by its index digest
// (dependencies.json realTools.elasticsearchOSS).
const elasticsearchImage = "docker.elastic.co/elasticsearch/elasticsearch-oss:7.10.2@sha256:2c257b68f361872e13bdd476cba152e232a314ec61b0eedfc1f71b628ba39432"

// elasticsearch is a running server on a VM.
type elasticsearch struct {
	// URL is the server's address on the job's network
	// (http://IP:9200), the templates' connectionUrl.
	URL  string
	rest *http.Client
	base string
}

// newElasticsearch starts a single-node server on a new debian-12 VM
// named vm.
func newElasticsearch(t *testing.T, ctx context.Context, h *Harness, project, vm string) *elasticsearch {
	t.Helper()
	v := newVMServer(t, ctx, h, project, vm)
	es := imageArchive(t, elasticsearchImage, "/usr/share/elasticsearch")
	v.script(t, "set -e; "+untarTo(es, "/opt")+"; sudo useradd -r -M -d /opt/elasticsearch elasticsearch"+
		"; sudo chown -R elasticsearch: /opt/elasticsearch"+
		"; sudo systemd-run --unit elasticsearch --uid=elasticsearch --property=Restart=on-failure --property=LimitNOFILE=65535"+
		" --setenv=ES_JAVA_OPTS='-Xms512m -Xmx512m' /opt/elasticsearch/bin/elasticsearch -Ediscovery.type=single-node -Enetwork.host=0.0.0.0"+
		"; for i in $(seq 1 120); do curl -sf http://127.0.0.1:9200/_cluster/health?wait_for_status=yellow\\&timeout=1s >/dev/null 2>&1 && echo ES-UP && exit 0; sleep 1; done"+
		"; sudo journalctl -u elasticsearch --no-pager | tail -40; exit 1", "ES-UP", es)
	local := freePort(t)
	v.tunnel(t, local, 9200)
	return &elasticsearch{URL: "http://" + v.IP + ":9200",
		rest: &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{DialContext: vmDial, DisableKeepAlives: true}},
		base: fmt.Sprintf("http://127.0.0.1:%d/", local)}
}

// docs answers the documents of index, each its fields' "k=v" sorted and
// joined with ";", sorted; "" while the index does not exist.
func (e *elasticsearch) docs(t *testing.T, ctx context.Context, index string, fields ...string) string {
	t.Helper()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, e.base+index+"/_search?size=100", nil)
	resp, err := e.rest.Do(req)
	if err != nil {
		t.Fatalf("search %s: %v", index, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode == http.StatusNotFound {
		return ""
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("search %s: %s %s", index, resp.Status, b)
	}
	var r struct {
		Hits struct {
			Hits []struct {
				Source map[string]any `json:"_source"`
			} `json:"hits"`
		} `json:"hits"`
	}
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatalf("search %s: %v: %s", index, err, b)
	}
	var out []string
	for _, h := range r.Hits.Hits {
		var kv []string
		for _, f := range fields {
			kv = append(kv, fmt.Sprintf("%s=%v", f, h.Source[f]))
		}
		out = append(out, strings.Join(kv, ";"))
	}
	sort.Strings(out)
	return strings.Join(out, ",")
}

// esWait waits until index's documents are want, failing with the job's
// messages after within.
func (e *elasticsearch) wait(t *testing.T, ctx context.Context, c dataflowClients, project, id, index, want string, within time.Duration, fields ...string) {
	t.Helper()
	kafkaWait(t, ctx, c, project, id, "index "+index, want, within, func() string { return e.docs(t, ctx, index, fields...) })
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestDataflowProvidedGCSToElasticsearch (#2256): Google's
// GCS_to_Elasticsearch, launched at Google's path, indexes each row of a
// CSV file with a header line as a document of its fields
// (containsHeaders); GCS_to_Elasticsearch_Xlang indexes each line of a
// CSV file as the document a Python UDF makes of it, run in a Python SDK
// harness beside the Java one.
func TestDataflowProvidedGCSToElasticsearch(t *testing.T) {
	e := newProvidedEnv(t, "gcses", EnvBigQuery, EnvCompute)
	bq, bqp := bigqueryClient(t, e.h)
	ds := "gcs_es_" + e.suffix
	if err := bq.Dataset(ds).Create(e.ctx, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bq.Dataset(ds).DeleteWithContents(context.Background()) })
	es := newElasticsearch(t, e.ctx, e.h, e.project, "es-gcs-"+e.suffix)
	e.put(t, "in/fruit.csv", "fruit,qty\napple,3\nkiwi,5\n")
	id := launchProvidedFlex(t, e.ctx, e.c, e.project, "GCS_to_Elasticsearch", "provided-gcs-es-"+e.suffix, "gs://"+e.bucket+"/tmp", map[string]string{
		"inputFileSpec": "gs://" + e.bucket + "/in/fruit.csv", "containsHeaders": "true", "deadletterTable": bqp + ":" + ds + ".dlq",
		"connectionUrl": es.URL, "apiKey": "unused", "index": "fruit"})
	e.done(t, "GCS_to_Elasticsearch", id)
	if got := es.docs(t, e.ctx, "fruit", "fruit", "qty"); got != "fruit=apple;qty=3,fruit=kiwi;qty=5" {
		t.Fatalf("index fruit holds %q", got)
	}

	e.put(t, "in/veg.csv", "leek,2\nkale,4\n")
	e.put(t, "udf/udf.py", "import json\n\ndef to_doc(line):\n  name, qty = line.split(',')\n"+
		"  return json.dumps({'veg': name.upper(), 'qty': int(qty)})\n")
	id = launchProvidedFlex(t, e.ctx, e.c, e.project, "GCS_to_Elasticsearch_Xlang", "provided-gcs-es-x-"+e.suffix, "gs://"+e.bucket+"/tmp", map[string]string{
		"inputFileSpec": "gs://" + e.bucket + "/in/veg.csv", "deadletterTable": bqp + ":" + ds + ".dlq",
		"pythonExternalTextTransformGcsPath": "gs://" + e.bucket + "/udf/udf.py", "pythonExternalTextTransformFunctionName": "to_doc",
		"connectionUrl": es.URL, "apiKey": "unused", "index": "veg"})
	e.done(t, "GCS_to_Elasticsearch_Xlang", id)
	if got := es.docs(t, e.ctx, "veg", "veg", "qty"); got != "veg=KALE;qty=4,veg=LEEK;qty=2" {
		t.Fatalf("index veg holds %q", got)
	}
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestGcloudDataflowProvidedBigQueryToElasticsearch (#2256): `gcloud
// dataflow flex-template run` of Google's BigQuery_to_Elasticsearch, as
// its guide gives it, indexes each row of a BigQuery table
// (inputTableSpec, read with the Storage Read API) as a document, and of
// BigQuery_to_Elasticsearch_Xlang each row of a query's result as the
// document a Python UDF makes of its JSON.
func TestGcloudDataflowProvidedBigQueryToElasticsearch(t *testing.T) {
	e := newProvidedEnv(t, "bqes", EnvBigQuery, EnvCompute)
	bq, bqp := bigqueryClient(t, e.h)
	// The jobs, and the VM on their network, are in the project BigQuery
	// serves: BigQueryIO runs a query (its dry run, then the query job) in
	// the job's project, and the instance's BigQuery serves one project.
	e.project = bqp
	ds := "bq_es_" + e.suffix
	if err := bq.Dataset(ds).Create(e.ctx, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bq.Dataset(ds).DeleteWithContents(context.Background()) })
	if _, err := bq.Query(fmt.Sprintf("CREATE TABLE `%s.%s.people` AS SELECT 'Ada' AS name, 36 AS age UNION ALL SELECT 'Grace', 45", bqp, ds)).Read(e.ctx); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(2 * time.Second) {
		if md, err := bq.Dataset(ds).Table("people").Metadata(e.ctx); err == nil && md.NumRows == 2 {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("the table people: %v", err)
		}
	}
	es := newElasticsearch(t, e.ctx, e.h, e.project, "es-bq-"+e.suffix)
	gc := gcloudDataflow(t, e.h, e.project)
	run := func(name, job, params string) string {
		t.Helper()
		out, err := gc("dataflow", "flex-template", "run", job+"-"+e.suffix, "--region=us-central1",
			"--template-file-gcs-location=gs://dataflow-templates-us-central1/latest/flex/"+name,
			"--temp-location=gs://"+e.bucket+"/tmp", "--parameters=^~^connectionUrl="+es.URL+"~apiKey=unused~"+params, "--format=value(job.id)")
		if err != nil {
			t.Fatalf("gcloud dataflow flex-template run %s: %v\n%s", name, err, out)
		}
		return strings.TrimSpace(out)
	}
	id := run("BigQuery_to_Elasticsearch", "provided-bq-es", "index=people~inputTableSpec="+bqp+":"+ds+".people")
	e.done(t, "BigQuery_to_Elasticsearch", id)
	if got := es.docs(t, e.ctx, "people", "name", "age"); got != "name=Ada;age=36,name=Grace;age=45" {
		t.Fatalf("index people holds %q", got)
	}

	e.put(t, "udf/udf.py", "import json\n\ndef shout(row):\n  r = json.loads(row)\n  r['name'] = r['name'].upper()\n  return json.dumps(r)\n")
	id = run("BigQuery_to_Elasticsearch_Xlang", "provided-bq-es-x", "index=shout~query=SELECT name, age FROM `"+bqp+"."+ds+".people` WHERE age > 40"+
		"~pythonExternalTextTransformGcsPath=gs://"+e.bucket+"/udf/udf.py~pythonExternalTextTransformFunctionName=shout")
	e.done(t, "BigQuery_to_Elasticsearch_Xlang", id)
	if got := es.docs(t, e.ctx, "shout", "name", "age"); got != "name=GRACE;age=45" {
		t.Fatalf("index shout holds %q", got)
	}
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestDataflowProvidedPubSubToElasticsearch (#2256): Google's
// PubSub_to_Elasticsearch_Flex, launched at Google's path, indexes each
// JSON message of its subscription in the index its dataset and
// namespace name (logs-gcp.pubsub-default), and
// PubSub_to_Elasticsearch_Xlang each message a Python UDF transforms, in
// logs-gcp.pubsub-<namespace>.
func TestDataflowProvidedPubSubToElasticsearch(t *testing.T) {
	h, x, cancel := newXlangStream(t, "pses")
	defer cancel()
	h.Endpoint(EnvCompute)
	es := newElasticsearch(t, x.ctx, h, x.project, "es-ps-"+x.suffix)
	errTopic, _ := x.topicSub("pses-err")
	topic, sub := x.topicSub("pses")
	id := x.launch("PubSub_to_Elasticsearch_Flex", "provided-ps-es", map[string]string{"inputSubscription": sub,
		"errorOutputTopic": errTopic, "connectionUrl": es.URL, "apiKey": "unused"})
	x.running("PubSub_to_Elasticsearch_Flex", id)
	x.publish(topic, []byte(`{"fruit": "apple", "qty": 3}`), []byte(`{"fruit": "kiwi", "qty": 5}`))
	es.wait(t, x.ctx, x.c, x.project, id, "logs-gcp.pubsub-default", "fruit=apple;qty=3,fruit=kiwi;qty=5", 5*time.Minute, "fruit", "qty")
	x.cancelJob(id)

	x.put("udf/udf.py", "import json\n\ndef shout(msg):\n  m = json.loads(msg)\n  m['fruit'] = m['fruit'].upper()\n  return json.dumps(m)\n")
	topic2, sub2 := x.topicSub("pses2")
	id = x.launch("PubSub_to_Elasticsearch_Xlang", "provided-ps-es-x", map[string]string{"inputSubscription": sub2,
		"errorOutputTopic": errTopic, "connectionUrl": es.URL, "apiKey": "unused", "namespace": "shout",
		"pythonExternalTextTransformGcsPath": "gs://" + x.bucket + "/udf/udf.py", "pythonExternalTextTransformFunctionName": "shout"})
	x.running("PubSub_to_Elasticsearch_Xlang", id)
	x.publish(topic2, []byte(`{"fruit": "plum", "qty": 7}`))
	es.wait(t, x.ctx, x.c, x.project, id, "logs-gcp.pubsub-shout", "fruit=PLUM;qty=7", 5*time.Minute, "fruit", "qty")
	x.cancelJob(id)
}
