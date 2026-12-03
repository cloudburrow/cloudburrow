//go:build compat

package compat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/bigquery"
	"cloud.google.com/go/bigtable"
	"cloud.google.com/go/dataflow/apiv1beta3/dataflowpb"
	"cloud.google.com/go/pubsub/v2"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"cloud.google.com/go/spanner"
	"google.golang.org/api/googleapi"

	"github.com/cloudburrow/cloudburrow/internal/localclient"
)

// The yaml module's templates that read and write only Google's services
// (#2256 round 5): Google's Beam YAML templates
// (templates/provided-yaml, DataflowTemplates' yaml/ module at
// 2026-11-18-00_RC00, read 2026-12-02) whose sources and sinks are
// Pub/Sub, Cloud Storage, BigQuery, Bigtable and Spanner, run by the same
// pipeline-yaml launcher as #2266 round 5's, launched at
// gs://dataflow-templates-REGION/latest/flex/NAME. Pub/Sub to Spanner's
// streaming SpannerIO write runs since #2396's runner fix.

// fruitMessages publishes JSON fruit messages to topic.
func fruitMessages(t *testing.T, ctx context.Context, ps *pubsub.Client, topic string, msgs ...string) {
	t.Helper()
	pub := ps.Publisher(topic)
	defer pub.Stop()
	for _, m := range msgs {
		if _, err := pub.Publish(ctx, &pubsub.Message{Data: []byte(m)}).Get(ctx); err != nil {
			t.Fatal(err)
		}
	}
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestDataflowProvidedPubSubToSpannerYaml (#2256): Google's
// PubSub_To_Spanner_Yaml (templates/provided-yaml/pubsub-to-spanner),
// launched through LaunchFlexTemplate at Google's path, reads a topic's
// JSON messages and, in fixed windows, writes each as a row of the Spanner
// table with Beam's streaming SpannerIO write; a message published while
// the job runs arrives too. The rows are read back with the official
// Spanner client.
func TestDataflowProvidedPubSubToSpannerYaml(t *testing.T) {
	e, _ := yamlEnv(t, "psspy", EnvSpanner, EnvPubSub)
	ctx, cancel := context.WithTimeout(e.ctx, 14*time.Minute)
	defer cancel()
	addr := e.h.Endpoint(EnvSpanner)
	t.Setenv("SPANNER_EMULATOR_HOST", addr)
	t.Setenv("SPANNER_DISABLE_BUILTIN_METRICS", "true")
	inst := "psspy-" + e.suffix
	db := spannerDatabase(t, ctx, addr, e.project, inst, "shop",
		"CREATE TABLE stock (fruit STRING(64) NOT NULL, qty INT64) PRIMARY KEY (fruit)")
	sp, err := localclient.Spanner(ctx, db, spannerOpts(addr)...)
	if err != nil {
		t.Fatal(err)
	}
	defer sp.Close()
	ps := pubsubClient(t, e.h)
	topic, _ := e.topicSub(t, ps, "psspy")
	fruitMessages(t, ctx, ps, topic, `{"fruit":"apple","qty":3}`, `{"fruit":"kiwi","qty":5}`)
	id := launchProvidedFlex(t, ctx, e.c, e.project, "PubSub_To_Spanner_Yaml", "provided-ps-spy-"+e.suffix, "gs://"+e.bucket+"/tmp", map[string]string{
		"topic": topic, "format": "JSON", "schema": fruitJSONSchema,
		"projectId": e.project, "instanceId": inst, "databaseId": "shop", "tableId": "stock", "size": "5"})
	cancelOnFailure(t, e.c, e.project, id)
	streamingRunning(t, ctx, e.c, e.project, "PubSub_To_Spanner_Yaml", id)
	rows := func() string {
		var got []string
		err := sp.Single().Query(ctx, spanner.Statement{SQL: "SELECT fruit, qty FROM stock"}).Do(func(r *spanner.Row) error {
			var f string
			var n spanner.NullInt64
			if err := r.Columns(&f, &n); err != nil {
				return err
			}
			got = append(got, fmt.Sprintf("%s=%d", f, n.Int64))
			return nil
		})
		if err != nil {
			return "error: " + err.Error()
		}
		sort.Strings(got)
		return strings.Join(got, ",")
	}
	// The subscription the template makes on the topic exists once the job
	// runs: messages published before it are not the job's (as on Google),
	// so publish again until the first rows arrive.
	kafkaWait(t, ctx, e.c, e.project, id, "the Spanner table", "apple=3,kiwi=5", 5*time.Minute, func() string {
		got := rows()
		if got == "" {
			fruitMessages(t, ctx, ps, topic, `{"fruit":"apple","qty":3}`, `{"fruit":"kiwi","qty":5}`)
		}
		return got
	})
	fruitMessages(t, ctx, ps, topic, `{"fruit":"plum","qty":7}`)
	kafkaWait(t, ctx, e.c, e.project, id, "the Spanner table", "apple=3,kiwi=5,plum=7", 3*time.Minute, rows)
	endJob(t, ctx, e.c, e.project, id, dataflowpb.JobState_JOB_STATE_CANCELLED)
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestDataflowProvidedPubSubToBigtableYaml (#2256): Google's
// PubSub_To_Bigtable_Yaml (templates/provided-yaml/pubsub-to-bigtable)
// reads a subscription's JSON messages, maps each to a Bigtable mutation
// with Python expressions (fields) and, windowed, writes them to the
// table; a message whose mapping raises goes to
// outputDeadLetterPubSubTopic. As for Kafka_To_Bigtable_Yaml, the fields
// include timestamp_micros, which Beam 2.78's Bigtable write requires.
func TestDataflowProvidedPubSubToBigtableYaml(t *testing.T) {
	e, _ := yamlEnv(t, "psbty", EnvBigtable, EnvPubSub)
	ctx, cancel := context.WithTimeout(e.ctx, 14*time.Minute)
	defer cancel()
	table := "dfpsbt" + e.suffix
	_, bt := bigtableTable(t, e.h, table)
	ps := pubsubClient(t, e.h)
	topic, _ := e.topicSub(t, ps, "psbty")
	dlq, dlqSub := e.topicSub(t, ps, "psbty-dlq")
	// An empty fruit's key raises (ZeroDivisionError), so its message is a
	// mapping error.
	fields := `{"key": {"expression": "(fruit * (len(fruit) // len(fruit))).encode('utf-8')", "output_type": "bytes"}, "type": {"expression": "'SetCell'", "output_type": "string"}, ` +
		`"family_name": {"expression": "'info'", "output_type": "string"}, "column_qualifier": {"expression": "b'qty'", "output_type": "bytes"}, ` +
		`"value": {"expression": "str(qty).encode('utf-8')", "output_type": "bytes"}, "timestamp_micros": {"expression": "1000", "output_type": "integer"}}`
	id := launchProvidedFlex(t, ctx, e.c, e.project, "PubSub_To_Bigtable_Yaml", "provided-ps-bty-"+e.suffix, "gs://"+e.bucket+"/tmp", map[string]string{
		// topic or subscription: Beam's ReadFromPubSub takes one.
		"topic": topic, "format": "JSON", "schema": fruitJSONSchema, "language": "python", "fields": fields,
		"projectId": e.h.Project(), "instanceId": bigtableInstance, "tableId": table, "windowing": `{"type": "fixed", "size": "5s"}`,
		"outputDeadLetterPubSubTopic": dlq})
	cancelOnFailure(t, e.c, e.project, id)
	streamingRunning(t, ctx, e.c, e.project, "PubSub_To_Bigtable_Yaml", id)
	tbl := bt.Open(table)
	rows := func() string {
		var got []string
		err := tbl.ReadRows(ctx, bigtable.InfiniteRange(""), func(r bigtable.Row) bool {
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
	// The job's subscription to the topic takes the messages published
	// after it is made: publish until the first rows arrive.
	kafkaWait(t, ctx, e.c, e.project, id, "the table", "apple=3,kiwi=5", 5*time.Minute, func() string {
		got := rows()
		if got == "" {
			fruitMessages(t, ctx, ps, topic, `{"fruit":"apple","qty":3}`, `{"fruit":"kiwi","qty":5}`, `{"fruit":"","qty":0}`)
		}
		return got
	})
	fruitMessages(t, ctx, ps, topic, `{"fruit":"plum","qty":7}`)
	kafkaWait(t, ctx, e.c, e.project, id, "the table", "apple=3,kiwi=5,plum=7", 3*time.Minute, rows)
	got := pullOne(t, ctx, ps, dlqSub, 3*time.Minute)
	if !strings.Contains(got, "ZeroDivisionError") && !strings.Contains(got, "division") {
		t.Errorf("the dead-letter topic's message is %q; want the mapping's error", got)
	}
	endJob(t, ctx, e.c, e.project, id, dataflowpb.JobState_JOB_STATE_CANCELLED)
}

// pullOne pulls one message from sub, within the time given, and
// answers its data.
func pullOne(t *testing.T, ctx context.Context, ps *pubsub.Client, sub string, within time.Duration) string {
	t.Helper()
	for deadline := time.Now().Add(within); ; time.Sleep(2 * time.Second) {
		resp, err := ps.SubscriptionAdminClient.Pull(ctx, &pubsubpb.PullRequest{Subscription: sub, MaxMessages: 1})
		if err == nil && len(resp.GetReceivedMessages()) > 0 {
			m := resp.GetReceivedMessages()[0]
			_ = ps.SubscriptionAdminClient.Acknowledge(ctx, &pubsubpb.AcknowledgeRequest{Subscription: sub, AckIds: []string{m.GetAckId()}})
			return string(m.GetMessage().GetData())
		}
		if time.Now().After(deadline) {
			t.Fatalf("no message on %s within %v (last error %v)", sub, within, err)
		}
	}
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestDataflowProvidedPubSubSubscriptionToBigQueryYaml (#2256): Google's
// PubSub_Subscription_To_BigQuery_Yaml
// (templates/provided-yaml/pubsub-subscription-to-bigquery) streams a
// subscription's JSON messages into an existing BigQuery table, in fixed
// windows.
func TestDataflowProvidedPubSubSubscriptionToBigQueryYaml(t *testing.T) {
	e, bq := yamlEnv(t, "pssbqy", EnvPubSub)
	ctx, cancel := context.WithTimeout(e.ctx, 14*time.Minute)
	defer cancel()
	ds := "ps_sub_bqy_" + e.suffix
	fruitTable(t, ctx, bq, ds, "fruit")
	ps := pubsubClient(t, e.h)
	topic, sub := e.topicSub(t, ps, "pssbqy")
	fruitMessages(t, ctx, ps, topic, `{"fruit":"apple","qty":3}`, `{"fruit":"kiwi","qty":5}`)
	id := launchProvidedFlex(t, ctx, e.c, e.project, "PubSub_Subscription_To_BigQuery_Yaml", "provided-ps-sbqy-"+e.suffix, "gs://"+e.bucket+"/tmp", map[string]string{
		"subscription": sub, "format": "JSON", "schema": fruitJSONSchema, "table": e.project + ":" + ds + ".fruit", "size": "5"})
	cancelOnFailure(t, e.c, e.project, id)
	streamingRunning(t, ctx, e.c, e.project, "PubSub_Subscription_To_BigQuery_Yaml", id)
	q := fmt.Sprintf("SELECT fruit, qty FROM `%s.%s.fruit` ORDER BY fruit", e.project, ds)
	kafkaWait(t, ctx, e.c, e.project, id, "the table", "apple=3,kiwi=5", 5*time.Minute, func() string { return providedRows(t, ctx, bq, q) })
	fruitMessages(t, ctx, ps, topic, `{"fruit":"plum","qty":7}`)
	kafkaWait(t, ctx, e.c, e.project, id, "the table", "apple=3,kiwi=5,plum=7", 3*time.Minute, func() string { return providedRows(t, ctx, bq, q) })
	endJob(t, ctx, e.c, e.project, id, dataflowpb.JobState_JOB_STATE_CANCELLED)
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestGcloudDataflowProvidedPubSubTopicToBigQueryYaml (#2256): `gcloud
// dataflow flex-template run` of Google's PubSub_Topic_To_BigQuery_Yaml
// (templates/provided-yaml/pubsub-topic-to-bigquery) streams a topic's
// JSON messages into an existing BigQuery table; `gcloud dataflow jobs
// cancel` ends it.
func TestGcloudDataflowProvidedPubSubTopicToBigQueryYaml(t *testing.T) {
	e, bq := yamlEnv(t, "pstbqy", EnvPubSub)
	ctx, cancel := context.WithTimeout(e.ctx, 14*time.Minute)
	defer cancel()
	ds := "ps_topic_bqy_" + e.suffix
	fruitTable(t, ctx, bq, ds, "fruit")
	ps := pubsubClient(t, e.h)
	topic, _ := e.topicSub(t, ps, "pstbqy")
	run := gcloudDataflow(t, e.h, e.project)
	name := "provided-ps-tbqy-" + e.suffix
	// gcloud splits --parameters on commas; the schema has some, so the
	// parameters take ^;^ as their delimiter (gcloud topic escaping).
	out, err := run("dataflow", "flex-template", "run", name,
		"--template-file-gcs-location=gs://dataflow-templates-us-central1/latest/flex/PubSub_Topic_To_BigQuery_Yaml",
		"--region=us-central1", "--temp-location=gs://"+e.bucket+"/tmp",
		"--parameters=^;^topic="+topic+";format=JSON;schema="+fruitJSONSchema+";table="+e.project+":"+ds+".fruit;size=5", "--format=json")
	if err != nil {
		t.Fatalf("flex-template run: %v\n%s", err, out)
	}
	var launched struct {
		Job struct{ ID string } `json:"job"`
	}
	if err := json.Unmarshal([]byte(out), &launched); err != nil || launched.Job.ID == "" {
		t.Fatalf("flex-template run printed %s (%v); want the job", out, err)
	}
	id := launched.Job.ID
	cancelOnFailure(t, e.c, e.project, id)
	streamingRunning(t, ctx, e.c, e.project, "PubSub_Topic_To_BigQuery_Yaml", id)
	q := fmt.Sprintf("SELECT DISTINCT fruit, qty FROM `%s.%s.fruit` ORDER BY fruit", e.project, ds)
	// The job's own subscription takes the topic's messages published
	// after it is made: publish until the first rows arrive (so a
	// message may arrive more than once: the rows are counted distinct).
	kafkaWait(t, ctx, e.c, e.project, id, "the table", "apple=3,kiwi=5", 5*time.Minute, func() string {
		got := providedRows(t, ctx, bq, q)
		if got == "" {
			fruitMessages(t, ctx, ps, topic, `{"fruit":"apple","qty":3}`, `{"fruit":"kiwi","qty":5}`)
		}
		return got
	})
	if out, err := run("dataflow", "jobs", "cancel", id, "--region=us-central1"); err != nil {
		t.Fatalf("jobs cancel: %v\n%s", err, out)
	}
	if j := waitDataflowJob(t, ctx, e.c, e.project, id, dataflowpb.JobState_JOB_STATE_CANCELLED, dataflowpb.JobState_JOB_STATE_FAILED); j.CurrentState != dataflowpb.JobState_JOB_STATE_CANCELLED {
		t.Fatalf("the job ended %s", j.CurrentState)
	}
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestDataflowProvidedPubSubToPubSubYaml (#2256): Google's
// PubSub_Subscription_to_PubSub_Topic_Yaml
// (templates/provided-yaml/pubsub-subscription-to-pubsub-topic) copies a
// subscription's JSON messages to another topic, re-encoded as JSON of
// the schema.
func TestDataflowProvidedPubSubToPubSubYaml(t *testing.T) {
	e, _ := yamlEnv(t, "pspsy", EnvPubSub)
	ctx, cancel := context.WithTimeout(e.ctx, 14*time.Minute)
	defer cancel()
	ps := pubsubClient(t, e.h)
	topic, sub := e.topicSub(t, ps, "pspsy-in")
	out, outSub := e.topicSub(t, ps, "pspsy-out")
	fruitMessages(t, ctx, ps, topic, `{"fruit":"apple","qty":3}`)
	id := launchProvidedFlex(t, ctx, e.c, e.project, "PubSub_Subscription_to_PubSub_Topic_Yaml", "provided-ps-psy-"+e.suffix, "gs://"+e.bucket+"/tmp", map[string]string{
		"subscription": sub, "format": "JSON", "schema": fruitJSONSchema, "outputTopic": out, "size": "5"})
	cancelOnFailure(t, e.c, e.project, id)
	streamingRunning(t, ctx, e.c, e.project, "PubSub_Subscription_to_PubSub_Topic_Yaml", id)
	var m map[string]any
	if err := json.Unmarshal([]byte(pullOne(t, ctx, ps, outSub, 5*time.Minute)), &m); err != nil || m["fruit"] != "apple" || m["qty"] != float64(3) {
		t.Fatalf("the output topic's message is %v (%v); want apple, 3", m, err)
	}
	endJob(t, ctx, e.c, e.project, id, dataflowpb.JobState_JOB_STATE_CANCELLED)
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestDataflowProvidedGCSToBigQueryYaml (#2256): Google's
// GCS_Text_to_BigQuery_Yaml and GCS_CSV_to_BigQuery_Yaml
// (templates/provided-yaml/gcs-text-to-bigquery, gcs-csv-to-bigquery),
// batch jobs launched through LaunchFlexTemplate: a text file's lines
// into a one-column table, and a CSV file's rows (its header naming the
// columns) into a table, with the file's name in filenameColumn.
func TestDataflowProvidedGCSToBigQueryYaml(t *testing.T) {
	e, bq := yamlEnv(t, "gcsbqy")
	ctx, cancel := context.WithTimeout(e.ctx, 14*time.Minute)
	defer cancel()
	ds := "gcs_bqy_" + e.suffix
	fruitTable(t, ctx, bq, ds, "fruit")
	if err := bq.Dataset(ds).Table("lines").Create(ctx, &bigquery.TableMetadata{Schema: bigquery.Schema{
		{Name: "line", Type: bigquery.StringFieldType}}}); err != nil {
		t.Fatal(err)
	}
	e.put(t, "in/lines.txt", "first line\nsecond line\n")
	e.put(t, "in/fruit.csv", "fruit,qty\napple,3\nkiwi,5\n")
	id := launchProvidedFlex(t, ctx, e.c, e.project, "GCS_Text_to_BigQuery_Yaml", "provided-gcs-tbqy-"+e.suffix, "gs://"+e.bucket+"/tmp", map[string]string{
		"inputPath": "gs://" + e.bucket + "/in/lines.txt", "table": e.project + ":" + ds + ".lines"})
	e.done(t, "GCS_Text_to_BigQuery_Yaml", id)
	q := fmt.Sprintf("SELECT line, 1 FROM `%s.%s.lines` ORDER BY line", e.project, ds)
	if got := providedRows(t, ctx, bq, q); got != "first line=1,second line=1" {
		t.Errorf("the lines table holds %q; want first line=1,second line=1", got)
	}
	id = launchProvidedFlex(t, ctx, e.c, e.project, "GCS_CSV_to_BigQuery_Yaml", "provided-gcs-cbqy-"+e.suffix, "gs://"+e.bucket+"/tmp", map[string]string{
		"csvPath": "gs://" + e.bucket + "/in/fruit.csv", "table": e.project + ":" + ds + ".fruit2",
		"filenameColumn": "file", "createDisposition": "CREATE_IF_NEEDED"})
	e.done(t, "GCS_CSV_to_BigQuery_Yaml", id)
	q = fmt.Sprintf("SELECT fruit, CONCAT(CAST(qty AS STRING), '@', file) FROM `%s.%s.fruit2` ORDER BY fruit", e.project, ds)
	want := fmt.Sprintf("apple=3@gs://%[1]s/in/fruit.csv,kiwi=5@gs://%[1]s/in/fruit.csv", e.bucket)
	if got := providedRows(t, ctx, bq, q); got != want {
		t.Errorf("the CSV table holds %q; want %q", got, want)
	}
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestTerraformDataflowProvidedWordCountYaml (#2256): a Terraform
// google_dataflow_flex_template_job of Google's Word_Count_Yaml
// (templates/provided-yaml/word-count) counts the words of
// gs://dataflow-samples/shakespeare/kinglear.txt, the path its pipeline
// names (it takes no input parameter), into outputPath. Google serves
// that public sample; the instance serves only its own buckets, so the
// test makes the bucket dataflow-samples and puts a text there, as a user
// does before running the template here.
func TestTerraformDataflowProvidedWordCountYaml(t *testing.T) {
	e, _ := yamlEnv(t, "wcy")
	ctx, cancel := context.WithTimeout(e.ctx, 14*time.Minute)
	defer cancel()
	if err := e.sc.Bucket("dataflow-samples").Create(ctx, e.project, nil); err != nil && !bucketExists(err) {
		t.Fatal(err)
	}
	w := e.sc.Bucket("dataflow-samples").Object("shakespeare/kinglear.txt").NewWriter(ctx)
	if _, err := io.WriteString(w, "Nothing will come of nothing\nspeak again\n"); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	m := newTFModule(t)
	m.write(fmt.Sprintf(`
resource "google_dataflow_flex_template_job" "j" {
  project                 = %q
  region                  = "us-central1"
  name                    = %q
  container_spec_gcs_path = "gs://dataflow-templates-us-central1/latest/flex/Word_Count_Yaml"
  temp_location           = "gs://%s/tmp"
  on_delete               = "cancel"
  parameters = {
    outputPath = "gs://%s/out/counts"
  }
}
output "id" {
  value = google_dataflow_flex_template_job.j.job_id
}
`, e.project, "tf-wcy-"+e.suffix, e.bucket, e.bucket))
	m.must("init", "-input=false", "-no-color")
	m.apply()
	id := strings.TrimSpace(m.stdout("output", "-raw", "id"))
	e.done(t, "Word_Count_Yaml", id)
	got := readPrefix(t, ctx, e.sc, e.bucket, "out/counts")
	want := []string{"again: 1", "come: 1", "nothing: 2", "of: 1", "speak: 1", "will: 1"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("Word_Count_Yaml wrote %v; want %v", got, want)
	}
	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
}

// bucketExists answers whether err is Cloud Storage's 409 for a bucket
// that exists (already the caller's).
func bucketExists(err error) bool {
	var ge *googleapi.Error
	return errors.As(err, &ge) && ge.Code == 409
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestDataflowProvidedPubSubIcebergBigtableYaml (#2256): Google's
// PubSub_To_Iceberg_Yaml (templates/provided-yaml/pubsub-to-iceberg)
// streams a topic's JSON messages into an Iceberg table of a Hadoop
// catalog whose warehouse is in Cloud Storage (the templates' own example
// catalogProperties), committing a snapshot every triggeringFrequencySeconds;
// then Google's Iceberg_To_Bigtable_Yaml (iceberg-to-bigtable), a batch
// job, reads the table back and writes each row's cells to Bigtable by its
// Python fields.
func TestDataflowProvidedPubSubIcebergBigtableYaml(t *testing.T) {
	e, _ := yamlEnv(t, "psicey", EnvBigtable, EnvPubSub)
	ctx, cancel := context.WithTimeout(e.ctx, 14*time.Minute)
	defer cancel()
	ps := pubsubClient(t, e.h)
	topic, _ := e.topicSub(t, ps, "psicey")
	catalog := fmt.Sprintf(`{"type": "hadoop", "warehouse": "gs://%s/warehouse"}`, e.bucket)
	id := launchProvidedFlex(t, ctx, e.c, e.project, "PubSub_To_Iceberg_Yaml", "provided-ps-icey-"+e.suffix, "gs://"+e.bucket+"/tmp", map[string]string{
		"topic": topic, "format": "JSON", "schema": fruitJSONSchema, "table": "shop.fruit", "catalogName": "lake",
		"catalogProperties": catalog, "triggeringFrequencySeconds": "5"})
	cancelOnFailure(t, e.c, e.project, id)
	streamingRunning(t, ctx, e.c, e.project, "PubSub_To_Iceberg_Yaml", id)
	// A snapshot's metadata file appears once the table has data: publish
	// until one does (the job's subscription takes the messages published
	// after it is made).
	kafkaWait(t, ctx, e.c, e.project, id, "the Iceberg table's data files", "found", 6*time.Minute, func() string {
		if len(providedObjects(t, e, "warehouse/shop/fruit/data/")) > 0 && len(providedObjects(t, e, "warehouse/shop/fruit/metadata/snap-")) > 0 {
			return "found"
		}
		fruitMessages(t, ctx, ps, topic, `{"fruit":"apple","qty":3}`)
		time.Sleep(5 * time.Second)
		return "none"
	})
	endJob(t, ctx, e.c, e.project, id, dataflowpb.JobState_JOB_STATE_CANCELLED)

	table := "dfice" + e.suffix
	_, bt := bigtableTable(t, e.h, table)
	fields := `{"key": {"expression": "fruit.encode('utf-8')", "output_type": "bytes"}, "type": {"expression": "'SetCell'", "output_type": "string"}, ` +
		`"family_name": {"expression": "'info'", "output_type": "string"}, "column_qualifier": {"expression": "b'qty'", "output_type": "bytes"}, ` +
		`"value": {"expression": "str(qty).encode('utf-8')", "output_type": "bytes"}, "timestamp_micros": {"expression": "1000", "output_type": "integer"}}`
	id = launchProvidedFlex(t, ctx, e.c, e.project, "Iceberg_To_Bigtable_Yaml", "provided-ice-bty-"+e.suffix, "gs://"+e.bucket+"/tmp", map[string]string{
		"table": "shop.fruit", "catalogName": "lake", "catalogProperties": catalog, "language": "python", "fields": fields,
		"projectId": e.h.Project(), "instanceId": bigtableInstance, "tableId": table, "errorPath": "gs://" + e.bucket + "/errors/ice"})
	e.done(t, "Iceberg_To_Bigtable_Yaml", id)
	if got := bigtableRows(ctx, bt, table); got != "apple=3" {
		t.Errorf("after Iceberg_To_Bigtable_Yaml the table holds %q; want apple=3", got)
	}
}
