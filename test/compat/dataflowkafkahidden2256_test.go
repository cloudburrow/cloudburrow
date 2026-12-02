//go:build compat

package compat

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/bigquery"
	"cloud.google.com/go/dataflow/apiv1beta3/dataflowpb"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
)

// Google's hidden Kafka templates (#2256): Kafka_to_BigQuery,
// Kafka_to_GCS and PubSub_to_Kafka, the older templates of module
// googlecloud-and-kafka (their @Template hidden, "hidden from the UI"),
// staged at Google's paths like the others and launched by path. They
// read and write the broker on a Compute Engine VM of the job's network
// (newKafkaBroker: Apache Kafka's own image).

// kafkaHiddenEnv is a broker, a bucket and the clients for one test.
type kafkaHiddenEnv struct {
	h       *Harness
	c       dataflowClients
	ctx     context.Context
	project string
	suffix  string
	bucket  string
	k       *kafkaBroker
}

func newKafkaHiddenEnv(t *testing.T, name string) *kafkaHiddenEnv {
	t.Helper()
	h, _, c := dataflowEnv(t)
	h.Endpoint(EnvStorage)
	_, project := bigqueryClient(t, h)
	sc := storageClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	t.Cleanup(cancel)
	suffix := fmt.Sprint(time.Now().UnixNano() % 1e6)
	bucket := fmt.Sprintf("%s-dataflow-%s-%s", project, name, suffix)
	dataflowBucket(t, ctx, sc, project, bucket)
	k := newKafkaBroker(t, ctx, h, project, name+"-"+suffix)
	return &kafkaHiddenEnv{h: h, c: c, ctx: ctx, project: project, suffix: suffix, bucket: bucket, k: k}
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestDataflowProvidedHiddenKafkaToBigQuery (#2256): Google's hidden
// Kafka_to_BigQuery, launched at Google's path, reads JSON messages from
// the broker's topic (readBootstrapServers, kafkaReadTopics) and streams
// each into the BigQuery table outputTableSpec; a message that is not
// JSON goes to the dead-letter table it names <table>_error_records when
// outputDeadletterTable is not given, which it creates.
func TestDataflowProvidedHiddenKafkaToBigQuery(t *testing.T) {
	e := newKafkaHiddenEnv(t, "kafka-hbq")
	bq, _ := bigqueryClient(t, e.h)
	ds := "kafka_hbq_" + e.suffix
	if err := bq.Dataset(ds).Create(e.ctx, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bq.Dataset(ds).DeleteWithContents(context.Background()) })
	if err := bq.Dataset(ds).Table("orders").Create(e.ctx, &bigquery.TableMetadata{Schema: bigquery.Schema{
		{Name: "fruit", Type: bigquery.StringFieldType}, {Name: "qty", Type: bigquery.IntegerFieldType}}}); err != nil {
		t.Fatal(err)
	}
	e.k.topic(t, e.ctx, "orders")
	e.k.produce(t, e.ctx, "orders", [2]string{"", `{"fruit":"apple","qty":3}`}, [2]string{"", `{"fruit":"kiwi","qty":5}`},
		[2]string{"", "not json"})

	id := launchProvidedFlex(t, e.ctx, e.c, e.project, "Kafka_to_BigQuery", "provided-kafka-hbq-"+e.suffix, "gs://"+e.bucket+"/tmp", map[string]string{
		"readBootstrapServers": e.k.Bootstrap, "kafkaReadTopics": "orders", "outputTableSpec": e.project + ":" + ds + ".orders"})
	cancelOnFailure(t, e.c, e.project, id)
	streamingRunning(t, e.ctx, e.c, e.project, "Kafka_to_BigQuery", id)
	q := fmt.Sprintf("SELECT fruit, qty FROM `%s.%s.orders` ORDER BY fruit", e.project, ds)
	kafkaWait(t, e.ctx, e.c, e.project, id, "the table", "apple=3,kiwi=5", 4*time.Minute, func() string { return providedRows(t, e.ctx, bq, q) })
	e.k.produce(t, e.ctx, "orders", [2]string{"", `{"fruit":"plum","qty":7}`})
	kafkaWait(t, e.ctx, e.c, e.project, id, "the table", "apple=3,kiwi=5,plum=7", 2*time.Minute, func() string { return providedRows(t, e.ctx, bq, q) })
	dlq := fmt.Sprintf("SELECT payloadString, errorMessage != '' FROM `%s.%s.orders_error_records`", e.project, ds)
	// Its payloadString is the record as the template's KVPayloadExtractor
	// writes it: "key: " + key + "value: " + value.
	kafkaWait(t, e.ctx, e.c, e.project, id, "the dead-letter table", "key: value: not json=true", 2*time.Minute, func() string { return providedRows(t, e.ctx, bq, dlq) })
	endJob(t, e.ctx, e.c, e.project, id, dataflowpb.JobState_JOB_STATE_CANCELLED)
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestGcloudDataflowProvidedHiddenKafkaToGCS (#2256): `gcloud dataflow
// flex-template run` of Google's hidden Kafka_to_GCS at its path reads
// the broker's topic (bootstrapServers, inputTopics) and writes each
// window's message values as text files under outputDirectory, named by
// outputFilenamePrefix, in numShards files (required by its metadata).
func TestGcloudDataflowProvidedHiddenKafkaToGCS(t *testing.T) {
	e := newKafkaHiddenEnv(t, "kafka-hgcs")
	sc := storageClient(t, e.h)
	e.k.topic(t, e.ctx, "events")
	e.k.produce(t, e.ctx, "events", [2]string{"a", "mango"}, [2]string{"b", "lime"})
	gc := gcloudDataflow(t, e.h, e.project)
	out, err := gc("dataflow", "flex-template", "run", "provided-kafka-hgcs-"+e.suffix, "--region=us-central1",
		"--template-file-gcs-location=gs://dataflow-templates-us-central1/latest/flex/Kafka_to_GCS",
		"--temp-location=gs://"+e.bucket+"/tmp",
		"--parameters=^~^bootstrapServers="+e.k.Bootstrap+"~inputTopics=events~outputFileFormat=TEXT~windowDuration=10s~numShards=1"+
			"~outputDirectory=gs://"+e.bucket+"/out/~outputFilenamePrefix=fruit-",
		"--format=value(job.id)")
	if err != nil {
		t.Fatalf("gcloud dataflow flex-template run: %v\n%s", err, out)
	}
	id := strings.TrimSpace(out)
	cancelOnFailure(t, e.c, e.project, id)
	streamingRunning(t, e.ctx, e.c, e.project, "Kafka_to_GCS", id)
	kafkaWait(t, e.ctx, e.c, e.project, id, "the output", "lime,mango", 4*time.Minute, func() string {
		return strings.Join(readPrefix(t, e.ctx, sc, e.bucket, "out/fruit-"), ",")
	})
	if out, err := gc("dataflow", "jobs", "cancel", id, "--region=us-central1"); err != nil {
		t.Fatalf("gcloud dataflow jobs cancel: %v\n%s", err, out)
	}
	if j := waitDataflowJob(t, e.ctx, e.c, e.project, id, dataflowpb.JobState_JOB_STATE_CANCELLED, dataflowpb.JobState_JOB_STATE_FAILED); j.CurrentState != dataflowpb.JobState_JOB_STATE_CANCELLED {
		t.Fatalf("the cancelled job is %s", j.CurrentState)
	}
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestDataflowProvidedPubSubToKafka (#2256): Google's hidden
// PubSub_to_Kafka, launched at Google's path, reads the messages
// published to its Pub/Sub inputTopic while it runs and writes each to
// the broker's outputTopic (bootstrapServer), with no credentials
// (no secretStoreUrl: "an unauthorized connection"); its metadata requires
// a dead-letter topic (outputDeadLetterTopic).
func TestDataflowProvidedPubSubToKafka(t *testing.T) {
	e := newKafkaHiddenEnv(t, "kafka-ps")
	ps := pubsubClient(t, e.h)
	topic := fmt.Sprintf("projects/%s/topics/to-kafka-%s", e.project, e.suffix)
	if _, err := ps.TopicAdminClient.CreateTopic(e.ctx, &pubsubpb.Topic{Name: topic}); err != nil {
		t.Fatal(err)
	}
	dlq := topic + "-dlq"
	if _, err := ps.TopicAdminClient.CreateTopic(e.ctx, &pubsubpb.Topic{Name: dlq}); err != nil {
		t.Fatal(err)
	}
	e.k.topic(t, e.ctx, "from-pubsub")
	id := launchProvidedFlex(t, e.ctx, e.c, e.project, "PubSub_to_Kafka", "provided-ps-kafka-"+e.suffix, "gs://"+e.bucket+"/tmp", map[string]string{
		"inputTopic": topic, "bootstrapServer": e.k.Bootstrap, "outputTopic": "from-pubsub", "outputDeadLetterTopic": dlq})
	cancelOnFailure(t, e.c, e.project, id)
	streamingRunning(t, e.ctx, e.c, e.project, "PubSub_to_Kafka", id)
	// The job reads the topic through a subscription of its own, made as
	// its read starts: publish until the broker has the messages.
	kafkaWait(t, e.ctx, e.c, e.project, id, "the topic from-pubsub", "=apple,=kiwi", 4*time.Minute, func() string {
		got := e.k.consume(t, e.ctx, "from-pubsub", 2, 5*time.Second)
		if len(got) == 0 {
			if _, err := ps.TopicAdminClient.Publish(e.ctx, &pubsubpb.PublishRequest{Topic: topic, Messages: []*pubsubpb.PubsubMessage{
				{Data: []byte("apple")}, {Data: []byte("kiwi")}}}); err != nil {
				t.Fatalf("publish: %v", err)
			}
		}
		return strings.Join(dedupe(got), ",")
	})
	endJob(t, e.ctx, e.c, e.project, id, dataflowpb.JobState_JOB_STATE_CANCELLED)
}

// dedupe answers sorted ss without repeats.
func dedupe(ss []string) []string {
	var out []string
	for i, s := range ss {
		if i == 0 || s != ss[i-1] {
			out = append(out, s)
		}
	}
	return out
}
