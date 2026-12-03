//go:build compat

package compat

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/bigquery"
	"cloud.google.com/go/bigtable"
	"cloud.google.com/go/dataflow/apiv1beta3/dataflowpb"
	"cloud.google.com/go/datastore"
	"cloud.google.com/go/pubsub/v2"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"cloud.google.com/go/spanner"
	"cloud.google.com/go/storage"

	"github.com/cloudburrow/cloudburrow/internal/localclient"
)

// The rest of the v1 module's classic templates whose sources and sinks
// the instance serves (#2256 round 5; DataflowTemplates' v1/ module at
// 2026-11-18-00_RC00 and Google's provided-templates pages, read
// 2026-12-02), launched at gs://dataflow-templates-REGION/latest/NAME.

// classicStreaming waits until the streaming job id runs.
func classicStreaming(t *testing.T, e *providedEnv, name, id string) {
	t.Helper()
	streamingRunning(t, e.ctx, e.c, e.project, name, id)
}

// covers: google.dataflow.v1beta3.TemplatesService/LaunchTemplate
//
// TestGcloudDataflowProvidedCSVToBigQuery (#2256): `gcloud dataflow jobs
// run` of Google's GCS_CSV_to_BigQuery
// (templates/provided/cloud-storage-csv-to-bigquery) loads a CSV file with
// a header into a table made with the schema file's schema; a row of the
// wrong shape goes to badRecordsOutputTable.
func TestGcloudDataflowProvidedCSVToBigQuery(t *testing.T) {
	e := newProvidedEnv(t, "dataflow-prov-csv", EnvBigQuery)
	bq, project := bigqueryClient(t, e.h)
	e.project = project
	ds := "provided_csv_" + e.suffix
	if err := bq.Dataset(ds).Create(e.ctx, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bq.Dataset(ds).DeleteWithContents(context.Background()) })
	e.put(t, "csv/people.csv", "name,age\nAda,36\nGrace,45\nBad\n")
	e.put(t, "csv/schema.json", `{"BigQuery Schema": [{"name": "name", "type": "STRING"}, {"name": "age", "type": "INTEGER"}]}`)
	run := gcloudDataflow(t, e.h, project)
	out, err := run("dataflow", "jobs", "run", "provided-csv-"+e.suffix, "--gcs-location="+providedBase+"GCS_CSV_to_BigQuery", "--region=us-central1",
		"--staging-location=gs://"+e.bucket+"/tmp",
		// gcloud splits --parameters on commas; the delimiter is one, so
		// the list takes ^;^ as its own (gcloud topic escaping).
		"--parameters=^;^inputFilePattern=gs://"+e.bucket+"/csv/people.csv;schemaJSONPath=gs://"+e.bucket+"/csv/schema.json;"+
			"outputTable="+project+":"+ds+".people;bigQueryLoadingTemporaryDirectory=gs://"+e.bucket+"/bqtmp;"+
			"badRecordsOutputTable="+project+":"+ds+".bad;delimiter=,;csvFormat=Default;containsHeaders=true", "--format=json")
	if err != nil {
		t.Fatalf("jobs run: %v\n%s", err, out)
	}
	var launched struct{ ID string }
	if err := json.Unmarshal([]byte(out), &launched); err != nil || launched.ID == "" {
		t.Fatalf("jobs run printed %s (%v); want the job", out, err)
	}
	e.done(t, "GCS_CSV_to_BigQuery", launched.ID)
	if got := providedRows(t, e.ctx, bq, "SELECT name, age FROM `"+project+"."+ds+".people` ORDER BY name"); got != "Ada=36,Grace=45" {
		t.Errorf("the table holds %q; want Ada=36,Grace=45", got)
	}
	if got := providedRows(t, e.ctx, bq, "SELECT COUNT(*), 'bad' FROM `"+project+"."+ds+".bad`"); got != "1=bad" {
		t.Errorf("the bad records table holds %q; want 1 row", got)
	}
}

// covers: google.dataflow.v1beta3.TemplatesService/LaunchTemplate
//
// TestDataflowProvidedStreamTextToBigQueryClassic (#2256): Google's
// Stream_GCS_Text_to_BigQuery (templates/provided/
// cloud-storage-to-bigquery-stream, classic) watches a file pattern and
// streams each new file's lines through a JavaScript UDF into a table.
func TestDataflowProvidedStreamTextToBigQueryClassic(t *testing.T) {
	e := newProvidedEnv(t, "dataflow-prov-stbq", EnvBigQuery)
	bq, project := bigqueryClient(t, e.h)
	e.project = project
	ds := "provided_stbq_" + e.suffix
	if err := bq.Dataset(ds).Create(e.ctx, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bq.Dataset(ds).DeleteWithContents(context.Background()) })
	if err := bq.Dataset(ds).Table("people").Create(e.ctx, &bigquery.TableMetadata{Schema: bigquery.Schema{
		{Name: "name", Type: bigquery.StringFieldType}, {Name: "age", Type: bigquery.IntegerFieldType}}}); err != nil {
		t.Fatal(err)
	}
	e.put(t, "text/schema.json", `{"BigQuery Schema": [{"name": "name", "type": "STRING"}, {"name": "age", "type": "INTEGER"}]}`)
	e.put(t, "text/udf.js", "function transform(line) {\n  var v = line.split(',');\n  return JSON.stringify({name: v[0].toUpperCase(), age: parseInt(v[1])});\n}\n")
	id := e.launch(t, "Stream_GCS_Text_to_BigQuery", "provided-stbq", map[string]string{
		"inputFilePattern": "gs://" + e.bucket + "/in/*.csv", "JSONPath": "gs://" + e.bucket + "/text/schema.json",
		"outputTable": project + ":" + ds + ".people", "bigQueryLoadingTemporaryDirectory": "gs://" + e.bucket + "/bqtmp",
		"javascriptTextTransformGcsPath": "gs://" + e.bucket + "/text/udf.js", "javascriptTextTransformFunctionName": "transform",
		"outputDeadletterTable": project + ":" + ds + ".dead"})
	cancelOnFailure(t, e.c, e.project, id)
	classicStreaming(t, e, "Stream_GCS_Text_to_BigQuery", id)
	e.put(t, "in/people.csv", "Ada,36\nGrace,45\n")
	q := "SELECT name, age FROM `" + project + "." + ds + ".people` ORDER BY name"
	kafkaWait(t, e.ctx, e.c, e.project, id, "the table", "ADA=36,GRACE=45", 5*time.Minute, func() string { return providedRows(t, e.ctx, bq, q) })
	endJob(t, e.ctx, e.c, e.project, id, dataflowpb.JobState_JOB_STATE_CANCELLED)
}

// covers: google.dataflow.v1beta3.TemplatesService/LaunchTemplate
//
// TestDataflowProvidedStreamTextToPubSub (#2256): Google's
// Stream_GCS_Text_to_Cloud_PubSub (templates/provided/
// cloud-storage-text-to-pubsub-stream) publishes each line of each new
// file matching its pattern to a topic.
func TestDataflowProvidedStreamTextToPubSub(t *testing.T) {
	e := newProvidedEnv(t, "dataflow-prov-stps", EnvPubSub)
	ps := pubsubClient(t, e.h)
	topic, sub := e.topicSub(t, ps, "stps")
	id := e.launch(t, "Stream_GCS_Text_to_Cloud_PubSub", "provided-stps", map[string]string{
		"inputFilePattern": "gs://" + e.bucket + "/in/*.txt", "outputTopic": topic})
	cancelOnFailure(t, e.c, e.project, id)
	classicStreaming(t, e, "Stream_GCS_Text_to_Cloud_PubSub", id)
	e.put(t, "in/lines.txt", "hello\n")
	if got := pullOne(t, e.ctx, ps, sub, 5*time.Minute); got != "hello" {
		t.Errorf("the topic's message is %q; want hello", got)
	}
	endJob(t, e.ctx, e.c, e.project, id, dataflowpb.JobState_JOB_STATE_CANCELLED)
}

// covers: google.dataflow.v1beta3.TemplatesService/LaunchTemplate
//
// TestTerraformDataflowProvidedPubSubToPubSub (#2256): a Terraform
// google_dataflow_job of Google's Cloud_PubSub_to_Cloud_PubSub
// (templates/provided/pubsub-to-pubsub) copies the subscription's
// messages whose filterKey attribute is filterValue to the output topic,
// and drops the others; destroy drains the job.
func TestTerraformDataflowProvidedPubSubToPubSub(t *testing.T) {
	e := newProvidedEnv(t, "dataflow-prov-psps", EnvPubSub)
	ps := pubsubClient(t, e.h)
	topic, sub := e.topicSub(t, ps, "psps-in")
	out, outSub := e.topicSub(t, ps, "psps-out")
	m := newTFModule(t)
	m.write(fmt.Sprintf(`
resource "google_dataflow_job" "j" {
  project           = %q
  region            = "us-central1"
  name              = %q
  template_gcs_path = "%sCloud_PubSub_to_Cloud_PubSub"
  temp_gcs_location = "gs://%s/tmp"
  parameters = {
    inputSubscription = %q
    outputTopic       = %q
    filterKey         = "color"
    filterValue       = "red"
  }
}
output "id" {
  value = google_dataflow_job.j.job_id
}
`, e.project, "tf-psps-"+e.suffix, providedBase, e.bucket, sub, out))
	m.must("init", "-input=false", "-no-color")
	m.apply()
	id := strings.TrimSpace(m.stdout("output", "-raw", "id"))
	cancelOnFailure(t, e.c, e.project, id)
	classicStreaming(t, e, "Cloud_PubSub_to_Cloud_PubSub", id)
	pub := ps.Publisher(topic)
	for _, m := range []struct{ data, color string }{{"blue one", "blue"}, {"red one", "red"}} {
		if _, err := pub.Publish(e.ctx, &pubsub.Message{Data: []byte(m.data), Attributes: map[string]string{"color": m.color}}).Get(e.ctx); err != nil {
			t.Fatal(err)
		}
	}
	pub.Stop()
	if got := pullOne(t, e.ctx, ps, outSub, 5*time.Minute); got != "red one" {
		t.Errorf("the output topic's message is %q; want red one", got)
	}
	// The blue message was filtered out: nothing more arrives.
	pctx, pcancel := context.WithTimeout(e.ctx, 15*time.Second)
	defer pcancel()
	if resp, err := ps.SubscriptionAdminClient.Pull(pctx, &pubsubpb.PullRequest{Subscription: outSub, MaxMessages: 5}); err == nil && len(resp.GetReceivedMessages()) > 0 {
		t.Errorf("the output topic got %q too; want only the red message", resp.GetReceivedMessages()[0].GetMessage().GetData())
	}
	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	if j := waitDataflowJob(t, e.ctx, e.c, e.project, id, dataflowpb.JobState_JOB_STATE_DRAINED, dataflowpb.JobState_JOB_STATE_CANCELLED, dataflowpb.JobState_JOB_STATE_FAILED); j.CurrentState != dataflowpb.JobState_JOB_STATE_DRAINED {
		t.Errorf("after destroy the job is %s; want DRAINED", j.CurrentState)
	}
}

// covers: google.dataflow.v1beta3.TemplatesService/LaunchTemplate
//
// TestDataflowProvidedPubSubToAvroClassic (#2256): Google's classic
// Cloud_PubSub_to_Avro (templates/provided/pubsub-to-avro) windows a
// topic's messages into Avro files under outputDirectory, written when
// the drained job closes its window.
func TestDataflowProvidedPubSubToAvroClassic(t *testing.T) {
	e := newProvidedEnv(t, "dataflow-prov-psavro", EnvPubSub)
	ps := pubsubClient(t, e.h)
	topic, _ := e.topicSub(t, ps, "psavro")
	id := e.launch(t, "Cloud_PubSub_to_Avro", "provided-psavro", map[string]string{
		"inputTopic": topic, "outputDirectory": "gs://" + e.bucket + "/avro/", "avroTempDirectory": "gs://" + e.bucket + "/avrotmp/",
		"outputFilenamePrefix": "msgs-"})
	cancelOnFailure(t, e.c, e.project, id)
	classicStreaming(t, e, "Cloud_PubSub_to_Avro", id)
	// The job's own subscription takes the messages published after it
	// is made: publish a few, a few seconds apart, then drain, which
	// closes the window and writes its file.
	for i := 0; i < 4; i++ {
		fruitMessages(t, e.ctx, ps, topic, "avro message")
		time.Sleep(5 * time.Second)
	}
	endJob(t, e.ctx, e.c, e.project, id, dataflowpb.JobState_JOB_STATE_DRAINED)
	files := providedObjects(t, e, "avro/msgs-")
	if len(files) == 0 {
		t.Fatalf("no Avro file under avro/msgs-:\n%s", jobMessages(t, e.ctx, e.c, e.project, id))
	}
	b := objectBytes(t, e.ctx, e.sc, e.bucket, files[0])
	if !strings.HasPrefix(string(b), "Obj\x01") || !strings.Contains(string(b), "avro message") {
		t.Errorf("%s is not an Avro file of the message (%d bytes)", files[0], len(b))
	}
}

// providedObjects lists the test bucket's objects under prefix, sorted.
func providedObjects(t *testing.T, e *providedEnv, prefix string) []string {
	t.Helper()
	var out []string
	it := e.sc.Bucket(e.bucket).Objects(e.ctx, &storage.Query{Prefix: prefix})
	for {
		a, err := it.Next()
		if err != nil {
			break
		}
		out = append(out, a.Name)
	}
	sort.Strings(out)
	return out
}

// covers: google.dataflow.v1beta3.TemplatesService/LaunchTemplate
//
// TestDataflowProvidedDatastoreTemplates (#2256): Google's Datastore
// templates (templates/provided/datastore-to-cloud-storage,
// cloud-storage-to-datastore, bulk-delete-datastore, and their Firestore
// (Datastore mode) names) against the instance's Datastore: entities
// written with the official client are exported as JSON lines by a GQL
// query, imported back as another kind through a JavaScript UDF, and
// deleted by a GQL query; Cloud_BigQuery_to_Cloud_Datastore (hidden) makes
// an entity of each row of a query.
func TestDataflowProvidedDatastoreTemplates(t *testing.T) {
	e := newProvidedEnv(t, "dataflow-prov-ds", EnvDatastore, EnvBigQuery)
	bq, project := bigqueryClient(t, e.h)
	e.project = project
	dc := datastoreClient(t, e.h, project)
	kind := "Fruit" + e.suffix
	for _, f := range []struct {
		name string
		qty  int64
	}{{"apple", 3}, {"kiwi", 5}} {
		if _, err := dc.Put(e.ctx, datastore.NameKey(kind, f.name, nil), &struct{ Qty int64 }{f.qty}); err != nil {
			t.Fatal(err)
		}
	}
	names := func(k string) string {
		keys, err := dc.GetAll(e.ctx, datastore.NewQuery(k).KeysOnly(), nil)
		if err != nil {
			return "error: " + err.Error()
		}
		var out []string
		for _, key := range keys {
			out = append(out, key.Name)
		}
		sort.Strings(out)
		return strings.Join(out, ",")
	}
	for _, v := range []struct{ name, prefix string }{{"Datastore_to_GCS_Text", "datastore"}, {"Firestore_to_GCS_Text", "firestore"}} {
		id := e.launch(t, v.name, "provided-ds-export-"+v.prefix, map[string]string{
			v.prefix + "ReadGqlQuery": "SELECT * FROM " + kind, v.prefix + "ReadProjectId": project,
			"textWritePrefix": "gs://" + e.bucket + "/" + v.prefix + "/out-"})
		e.done(t, v.name, id)
		lines := readPrefix(t, e.ctx, e.sc, e.bucket, v.prefix+"/out-")
		if len(lines) != 2 || !strings.Contains(lines[0], `"apple"`) || !strings.Contains(lines[1], `"kiwi"`) {
			t.Fatalf("%s wrote %v; want the two entities as JSON", v.name, lines)
		}
	}
	// The import's UDF names each entity's new kind, as the guide's
	// example rewrites an exported entity.
	e.put(t, "udf/kind.js", fmt.Sprintf("function transform(line) {\n  var e = JSON.parse(line);\n  e.key.path[0].kind = '%sCopy';\n  return JSON.stringify(e);\n}\n", kind))
	for _, v := range []struct{ name, prefix, kind string }{{"GCS_Text_to_Datastore", "datastore", kind + "Copy"}, {"GCS_Text_to_Firestore", "firestore", kind + "Copy"}} {
		id := e.launch(t, v.name, "provided-ds-import-"+v.prefix, map[string]string{
			"textReadPattern": "gs://" + e.bucket + "/" + v.prefix + "/out-*", v.prefix + "WriteProjectId": project,
			"javascriptTextTransformGcsPath": "gs://" + e.bucket + "/udf/kind.js", "javascriptTextTransformFunctionName": "transform",
			"errorWritePath": "gs://" + e.bucket + "/" + v.prefix + "/errors"})
		e.done(t, v.name, id)
		if got := names(v.kind); got != "apple,kiwi" {
			t.Fatalf("after %s the kind %s holds %q; want apple,kiwi", v.name, v.kind, got)
		}
	}
	id := e.launch(t, "Firestore_to_Firestore_Delete", "provided-ds-delete-fs", map[string]string{
		"firestoreReadGqlQuery": "SELECT __key__ FROM " + kind + "Copy WHERE Qty > 4", "firestoreReadProjectId": project, "firestoreDeleteProjectId": project})
	e.done(t, "Firestore_to_Firestore_Delete", id)
	if got := names(kind + "Copy"); got != "apple" {
		t.Fatalf("after Firestore_to_Firestore_Delete the kind holds %q; want apple", got)
	}
	id = e.launch(t, "Datastore_to_Datastore_Delete", "provided-ds-delete", map[string]string{
		"datastoreReadGqlQuery": "SELECT __key__ FROM " + kind, "datastoreReadProjectId": project, "datastoreDeleteProjectId": project})
	e.done(t, "Datastore_to_Datastore_Delete", id)
	if got := names(kind); got != "" {
		t.Fatalf("after Datastore_to_Datastore_Delete the kind holds %q; want none", got)
	}
	// BigQuery to Datastore (hidden): each row of the query an entity of
	// the kind, keyed by its first column.
	ds := "provided_bqds_" + e.suffix
	if err := bq.Dataset(ds).Create(e.ctx, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bq.Dataset(ds).DeleteWithContents(context.Background()) })
	if err := bq.Dataset(ds).Table("fruit").Create(e.ctx, &bigquery.TableMetadata{Schema: bigquery.Schema{
		{Name: "fruit", Type: bigquery.StringFieldType}, {Name: "qty", Type: bigquery.IntegerFieldType}}}); err != nil {
		t.Fatal(err)
	}
	if err := bq.Dataset(ds).Table("fruit").Inserter().Put(e.ctx, []*bigquery.ValuesSaver{
		{Schema: bigquery.Schema{{Name: "fruit", Type: bigquery.StringFieldType}, {Name: "qty", Type: bigquery.IntegerFieldType}}, Row: []bigquery.Value{"plum", 7}},
	}); err != nil {
		t.Fatal(err)
	}
	id = e.launch(t, "Cloud_BigQuery_to_Cloud_Datastore", "provided-bq-ds", map[string]string{
		"readQuery": "SELECT fruit, qty FROM `" + project + "." + ds + ".fruit`", "readIdColumn": "fruit",
		"datastoreWriteProjectId": project, "datastoreWriteEntityKind": kind + "BQ", "errorWritePath": "gs://" + e.bucket + "/bqds/errors",
		// Optional in the metadata, but the template writes its rows that
		// make no entity there whether or not any fail, so a job without
		// it fails (the release's BigQueryToDatastore, as on Google).
		"invalidOutputPath": "gs://" + e.bucket + "/bqds/invalid"})
	e.done(t, "Cloud_BigQuery_to_Cloud_Datastore", id)
	if got := names(kind + "BQ"); got != "plum" {
		t.Fatalf("after Cloud_BigQuery_to_Cloud_Datastore the kind holds %q; want plum", got)
	}
}

// bigtableFruit writes apple and kiwi rows to the table's info family.
func bigtableFruit(t *testing.T, ctx context.Context, bt *bigtable.Client, table string) {
	t.Helper()
	tbl := bt.Open(table)
	for _, f := range [][2]string{{"apple", "3"}, {"kiwi", "5"}} {
		mut := bigtable.NewMutation()
		mut.Set("info", "qty", bigtable.Timestamp(1000), []byte(f[1]))
		if err := tbl.Apply(ctx, f[0], mut); err != nil {
			t.Fatal(err)
		}
	}
}

// bigtableRows is the table's info cells as key=value, sorted.
func bigtableRows(ctx context.Context, bt *bigtable.Client, table string) string {
	var got []string
	err := bt.Open(table).ReadRows(ctx, bigtable.InfiniteRange(""), func(r bigtable.Row) bool {
		for _, c := range r["info"] {
			got = append(got, r.Key()+"="+string(c.Value))
		}
		return true
	})
	if err != nil {
		return "error: " + err.Error()
	}
	sort.Strings(got)
	return strings.Join(got, ",")
}

// covers: google.dataflow.v1beta3.TemplatesService/LaunchTemplate
//
// TestDataflowProvidedBigtableAvroParquet (#2256): Google's Bigtable
// Avro templates (templates/provided/bigtable-to-avro, avro-to-bigtable)
// copy a table's rows to Avro files in Cloud Storage and from them into a
// new table of the instance's Bigtable, and Cloud_Bigtable_to_GCS_Parquet
// (bigtable-to-parquet) writes them as a Parquet file of the BigtableRow
// schema. GCS_Parquet_to_Cloud_Bigtable is not offered (docs/gaps.md).
func TestDataflowProvidedBigtableAvroParquet(t *testing.T) {
	e := newProvidedEnv(t, "dataflow-prov-bt", EnvBigtable)
	src := "dfbtsrc" + e.suffix
	_, bt := bigtableTable(t, e.h, src)
	bigtableFruit(t, e.ctx, bt, src)
	id := e.launch(t, "Cloud_Bigtable_to_GCS_Avro", "provided-bt-avro", map[string]string{
		"bigtableProjectId": e.project, "bigtableInstanceId": bigtableInstance, "bigtableTableId": src,
		"outputDirectory": "gs://" + e.bucket + "/avro/", "filenamePrefix": "fruit-"})
	e.done(t, "Cloud_Bigtable_to_GCS_Avro", id)
	dst := "dfbtavro" + e.suffix
	bigtableTable(t, e.h, dst)
	id = e.launch(t, "GCS_Avro_to_Cloud_Bigtable", "provided-bt-avro-in", map[string]string{
		"bigtableProjectId": e.project, "bigtableInstanceId": bigtableInstance, "bigtableTableId": dst,
		"inputFilePattern": "gs://" + e.bucket + "/avro/fruit-*"})
	e.done(t, "GCS_Avro_to_Cloud_Bigtable", id)
	if got := bigtableRows(e.ctx, bt, dst); got != "apple=3,kiwi=5" {
		t.Fatalf("after the Avro export and import the table holds %q; want apple=3,kiwi=5", got)
	}
	id = e.launch(t, "Cloud_Bigtable_to_GCS_Parquet", "provided-bt-parquet", map[string]string{
		"bigtableProjectId": e.project, "bigtableInstanceId": bigtableInstance, "bigtableTableId": src,
		"outputDirectory": "gs://" + e.bucket + "/parquet/", "filenamePrefix": "fruit-"})
	e.done(t, "Cloud_Bigtable_to_GCS_Parquet", id)
	files := providedObjects(t, e, "parquet/fruit-")
	if len(files) != 1 {
		t.Fatalf("Cloud_Bigtable_to_GCS_Parquet wrote %v; want one file", files)
	}
	b := objectBytes(t, e.ctx, e.sc, e.bucket, files[0])
	if !strings.HasPrefix(string(b), "PAR1") || !strings.HasSuffix(string(b), "PAR1") ||
		!strings.Contains(string(b), "apple") || !strings.Contains(string(b), "kiwi") || !strings.Contains(string(b), "BigtableRow") {
		t.Errorf("%s is not a Parquet file of the BigtableRow schema with both rows (%d bytes)", files[0], len(b))
	}
}

// covers: google.dataflow.v1beta3.TemplatesService/LaunchTemplate
//
// TestDataflowProvidedBigtableJSONAndSequenceFile (#2256): Google's
// Cloud_Bigtable_to_GCS_Json (templates/provided/bigtable-to-json) writes
// a table's rows as JSON lines, and the SequenceFile templates
// (bigtable-to-sequencefile, sequencefile-to-bigtable; Google's
// bigtable-beam-import jobs) copy the table out and into a new table.
func TestDataflowProvidedBigtableJSONAndSequenceFile(t *testing.T) {
	e := newProvidedEnv(t, "dataflow-prov-btj", EnvBigtable)
	src := "dfbtj" + e.suffix
	_, bt := bigtableTable(t, e.h, src)
	bigtableFruit(t, e.ctx, bt, src)
	id := e.launch(t, "Cloud_Bigtable_to_GCS_Json", "provided-bt-json", map[string]string{
		"bigtableProjectId": e.project, "bigtableInstanceId": bigtableInstance, "bigtableTableId": src,
		"outputDirectory": "gs://" + e.bucket + "/json/", "filenamePrefix": "fruit-"})
	e.done(t, "Cloud_Bigtable_to_GCS_Json", id)
	lines := readPrefix(t, e.ctx, e.sc, e.bucket, "json/fruit-")
	if len(lines) != 2 || !strings.Contains(lines[0], "apple") || !strings.Contains(lines[1], "kiwi") {
		t.Fatalf("Cloud_Bigtable_to_GCS_Json wrote %v; want the two rows", lines)
	}
	id = e.launch(t, "Cloud_Bigtable_to_GCS_SequenceFile", "provided-bt-seq", map[string]string{
		"bigtableProject": e.project, "bigtableInstanceId": bigtableInstance, "bigtableTableId": src,
		"destinationPath": "gs://" + e.bucket + "/seq/", "filenamePrefix": "fruit-"})
	e.done(t, "Cloud_Bigtable_to_GCS_SequenceFile", id)
	dst := "dfbtseq" + e.suffix
	bigtableTable(t, e.h, dst)
	id = e.launch(t, "GCS_SequenceFile_to_Cloud_Bigtable", "provided-bt-seq-in", map[string]string{
		"bigtableProject": e.project, "bigtableInstanceId": bigtableInstance, "bigtableTableId": dst,
		"sourcePattern": "gs://" + e.bucket + "/seq/fruit-*"})
	e.done(t, "GCS_SequenceFile_to_Cloud_Bigtable", id)
	if got := bigtableRows(e.ctx, bt, dst); got != "apple=3,kiwi=5" {
		t.Fatalf("after the SequenceFile export and import the table holds %q; want apple=3,kiwi=5", got)
	}
}

// covers: google.dataflow.v1beta3.TemplatesService/LaunchTemplate
//
// TestDataflowProvidedVectorEmbeddings (#2256): Google's
// Cloud_Spanner_vectors_to_Cloud_Storage and
// Cloud_Bigtable_to_Vector_Embeddings (templates/provided/
// spanner-vectors-to-vector-search, bigtable-to-vector-embeddings) write a
// Spanner table's and a Bigtable table's embeddings as Vertex AI Vector
// Search's JSON lines ({"id": ..., "embedding": [...]}). The Spanner
// template writes each array element as a JSON string (its
// SpannerConverters writes value.toString(), at the release built).
func TestDataflowProvidedVectorEmbeddings(t *testing.T) {
	e := newProvidedEnv(t, "dataflow-prov-vec", EnvSpanner, EnvBigtable)
	addr := e.h.Endpoint(EnvSpanner)
	t.Setenv("SPANNER_EMULATOR_HOST", addr)
	t.Setenv("SPANNER_DISABLE_BUILTIN_METRICS", "true")
	inst := "vec-" + e.suffix
	db := spannerDatabase(t, e.ctx, addr, e.project, inst, "vecs",
		"CREATE TABLE items (id STRING(64) NOT NULL, embedding ARRAY<FLOAT64>) PRIMARY KEY (id)")
	sp, err := localclient.Spanner(e.ctx, db, spannerOpts(addr)...)
	if err != nil {
		t.Fatal(err)
	}
	defer sp.Close()
	if _, err := sp.Apply(e.ctx, []*spanner.Mutation{
		spanner.Insert("items", []string{"id", "embedding"}, []any{"a", []float64{1, 2}}),
		spanner.Insert("items", []string{"id", "embedding"}, []any{"b", []float64{3, 4}})}); err != nil {
		t.Fatal(err)
	}
	id := e.launch(t, "Cloud_Spanner_vectors_to_Cloud_Storage", "provided-spvec", map[string]string{
		"spannerProjectId": e.project, "spannerInstanceId": inst, "spannerDatabaseId": "vecs", "spannerTable": "items",
		"spannerColumnsToExport": "id, embedding", "gcsOutputFolder": "gs://" + e.bucket + "/spanner/", "gcsOutputFilePrefix": "vecs"})
	e.done(t, "Cloud_Spanner_vectors_to_Cloud_Storage", id)
	if got := strings.Join(readPrefix(t, e.ctx, e.sc, e.bucket, "spanner/vecs"), "\n"); !strings.Contains(got, `{"id":"a","embedding":["1.0","2.0"]}`) || !strings.Contains(got, `{"id":"b","embedding":["3.0","4.0"]}`) {
		t.Errorf("Cloud_Spanner_vectors_to_Cloud_Storage wrote %q; want a's and b's embeddings", got)
	}
	table := "dfbtvec" + e.suffix
	_, bt := bigtableTable(t, e.h, table)
	tbl := bt.Open(table)
	for _, r := range []struct {
		key string
		vec []float64
	}{{"a", []float64{1, 2}}, {"b", []float64{3, 4}}} {
		mut := bigtable.NewMutation()
		mut.Set("info", "embedding", bigtable.Timestamp(1000), floatBytes(r.vec))
		if err := tbl.Apply(e.ctx, r.key, mut); err != nil {
			t.Fatal(err)
		}
	}
	id = e.launch(t, "Cloud_Bigtable_to_Vector_Embeddings", "provided-btvec", map[string]string{
		"bigtableProjectId": e.project, "bigtableInstanceId": bigtableInstance, "bigtableTableId": table,
		"outputDirectory": "gs://" + e.bucket + "/bigtable/", "filenamePrefix": "vecs-", "idColumn": "_key",
		"embeddingColumn": "info:embedding", "embeddingByteSize": "8"})
	e.done(t, "Cloud_Bigtable_to_Vector_Embeddings", id)
	if got := strings.Join(readPrefix(t, e.ctx, e.sc, e.bucket, "bigtable/vecs-"), "\n"); !strings.Contains(got, `"a"`) || !strings.Contains(got, "3.0") {
		t.Errorf("Cloud_Bigtable_to_Vector_Embeddings wrote %q; want a's and b's embeddings", got)
	}
}

// floatBytes is vec as big-endian IEEE 754 doubles, as Bigtable to Vector
// Embeddings reads an embedding of embeddingByteSize 8.
func floatBytes(vec []float64) []byte {
	b := make([]byte, 0, 8*len(vec))
	for _, f := range vec {
		b = binary.BigEndian.AppendUint64(b, math.Float64bits(f))
	}
	return b
}
