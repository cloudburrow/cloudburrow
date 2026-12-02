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
	"cloud.google.com/go/pubsub/v2"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
)

// pythonJSONUDF is a Python UDF (templates/create-template-udf) that
// uppercases a JSON message's name, and fails on one whose name is
// "boom", so that the message goes to the template's dead-letter output.
const pythonJSONUDF = "import json\n\ndef transform(message):\n  d = json.loads(message)\n" +
	"  if d['name'] == 'boom':\n    raise ValueError('boom')\n  d['name'] = d['name'].upper()\n  return json.dumps(d)\n"

// xlangStream is what the streaming Xlang tests share: their clients, a
// bucket, a dataset, and their launch, wait and stop steps.
type xlangStream struct {
	t       *testing.T
	ctx     context.Context
	c       dataflowClients
	bq      *bigquery.Client
	ps      *pubsub.Client
	project string
	suffix  string
	bucket  string
	ds      string
	put     func(string, string)
}

func newXlangStream(t *testing.T, name string) (*Harness, *xlangStream, context.CancelFunc) {
	h, _, c := dataflowEnv(t)
	h.Endpoint(EnvStorage)
	h.Endpoint(EnvBigQuery)
	h.Endpoint(EnvPubSub)
	bq, project := bigqueryClient(t, h)
	ps := pubsubClient(t, h)
	sc := storageClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	suffix := fmt.Sprint(time.Now().UnixNano() % 1e6)
	bucket := fmt.Sprintf("%s-dataflow-%s-%s", project, name, suffix)
	dataflowBucket(t, ctx, sc, project, bucket)
	ds := "provided_" + name + "_" + suffix
	if err := bq.Dataset(ds).Create(ctx, nil); err != nil {
		t.Fatal(err)
	}
	return h, &xlangStream{t: t, ctx: ctx, c: c, bq: bq, ps: ps, project: project, suffix: suffix, bucket: bucket, ds: ds,
		put: bucketWriter(t, ctx, sc, bucket)}, cancel
}

// topicSub makes a topic and a subscription to it.
func (x *xlangStream) topicSub(name string) (string, string) {
	x.t.Helper()
	topic := fmt.Sprintf("projects/%s/topics/%s-%s", x.project, name, x.suffix)
	sub := fmt.Sprintf("projects/%s/subscriptions/%s-%s", x.project, name, x.suffix)
	if _, err := x.ps.TopicAdminClient.CreateTopic(x.ctx, &pubsubpb.Topic{Name: topic}); err != nil {
		x.t.Fatal(err)
	}
	if _, err := x.ps.SubscriptionAdminClient.CreateSubscription(x.ctx, &pubsubpb.Subscription{Name: sub, Topic: topic}); err != nil {
		x.t.Fatal(err)
	}
	return topic, sub
}

func (x *xlangStream) publish(topic string, data ...[]byte) {
	x.t.Helper()
	var msgs []*pubsubpb.PubsubMessage
	for _, d := range data {
		msgs = append(msgs, &pubsubpb.PubsubMessage{Data: d})
	}
	if _, err := x.ps.TopicAdminClient.Publish(x.ctx, &pubsubpb.PublishRequest{Topic: topic, Messages: msgs}); err != nil {
		x.t.Fatal(err)
	}
}

// launch launches the Google-provided Flex Template name through
// LaunchFlexTemplate, at Google's path.
func (x *xlangStream) launch(name, job string, p map[string]string) string {
	x.t.Helper()
	resp, err := x.c.flex.LaunchFlexTemplate(x.ctx, &dataflowpb.LaunchFlexTemplateRequest{ProjectId: x.project, Location: "us-central1",
		LaunchParameter: &dataflowpb.LaunchFlexTemplateParameter{JobName: job + "-" + x.suffix,
			Template:    &dataflowpb.LaunchFlexTemplateParameter_ContainerSpecGcsPath{ContainerSpecGcsPath: "gs://dataflow-templates-us-central1/latest/flex/" + name},
			Parameters:  p,
			Environment: &dataflowpb.FlexTemplateRuntimeEnvironment{TempLocation: "gs://" + x.bucket + "/tmp"}}})
	if err != nil {
		x.t.Fatalf("LaunchFlexTemplate(%s): %v", name, err)
	}
	// A streaming job runs until it is stopped: a failed test cancels it.
	cancelOnFailure(x.t, x.c, x.project, resp.GetJob().GetId())
	return resp.GetJob().GetId()
}

// running waits for the job to run as a streaming job.
func (x *xlangStream) running(name, id string) {
	x.t.Helper()
	j := waitDataflowJob(x.t, x.ctx, x.c, x.project, id, dataflowpb.JobState_JOB_STATE_RUNNING, dataflowpb.JobState_JOB_STATE_FAILED)
	if j.CurrentState != dataflowpb.JobState_JOB_STATE_RUNNING || j.Type != dataflowpb.JobType_JOB_TYPE_STREAMING {
		x.t.Fatalf("%s's job is %s %s:\n%s", name, j.CurrentState, j.Type, jobMessages(x.t, x.ctx, x.c, x.project, id))
	}
}

// rowsWithin polls a query until it answers want, calling feed (when
// not nil) before each poll.
func (x *xlangStream) rowsWithin(id, sql, want string, feed func()) {
	x.t.Helper()
	got := ""
	for deadline := time.Now().Add(7 * time.Minute); ; {
		if feed != nil {
			feed()
		}
		time.Sleep(10 * time.Second)
		if got = providedRows(x.t, x.ctx, x.bq, sql); got == want {
			return
		}
		if time.Now().After(deadline) {
			x.t.Fatalf("%s answers %q; want %q:\n%s", sql, got, want, jobMessages(x.t, x.ctx, x.c, x.project, id))
		}
	}
}

// cancelJob cancels a streaming job and waits for it to be CANCELLED.
func (x *xlangStream) cancelJob(id string) {
	x.t.Helper()
	if _, err := x.c.jobs.UpdateJob(x.ctx, &dataflowpb.UpdateJobRequest{ProjectId: x.project, Location: "us-central1", JobId: id,
		Job: &dataflowpb.Job{RequestedState: dataflowpb.JobState_JOB_STATE_CANCELLED}}); err != nil {
		x.t.Fatalf("cancel: %v", err)
	}
	if j := waitDataflowJob(x.t, x.ctx, x.c, x.project, id, dataflowpb.JobState_JOB_STATE_CANCELLED, dataflowpb.JobState_JOB_STATE_FAILED); j.CurrentState != dataflowpb.JobState_JOB_STATE_CANCELLED {
		x.t.Fatalf("the job ended %s:\n%s", j.CurrentState, jobMessages(x.t, x.ctx, x.c, x.project, id))
	}
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestDataflowProvidedXlangPubSubToBigQuery (#2256): Google's
// PubSub_to_BigQuery_Xlang (Pub/Sub to BigQuery with Python UDFs,
// templates/provided/pubsub-to-bigquery), launched at Google's path,
// runs each JSON message of its subscription through the Python UDF
// pythonExternalTextTransformGcsPath names (in a Python SDK harness beside
// the Java one, for as long as the streaming job runs) and streams the
// result into the existing table; a message the UDF raises on goes to the
// dead-letter table (outputDeadletterTable) instead.
func TestDataflowProvidedXlangPubSubToBigQuery(t *testing.T) {
	_, x, cancel := newXlangStream(t, "xlangps")
	defer cancel()
	schema := bigquery.Schema{{Name: "name", Type: bigquery.StringFieldType}, {Name: "age", Type: bigquery.IntegerFieldType}}
	if err := x.bq.Dataset(x.ds).Table("people").Create(x.ctx, &bigquery.TableMetadata{Schema: schema}); err != nil {
		t.Fatal(err)
	}
	x.put("udf/udf.py", pythonJSONUDF)
	topic, sub := x.topicSub("xlangps")
	id := x.launch("PubSub_to_BigQuery_Xlang", "provided-xlang-ps-bq", map[string]string{"inputSubscription": sub,
		"outputTableSpec": x.project + ":" + x.ds + ".people", "outputDeadletterTable": x.project + ":" + x.ds + ".people_errors",
		"pythonExternalTextTransformGcsPath": "gs://" + x.bucket + "/udf/udf.py", "pythonExternalTextTransformFunctionName": "transform"})
	x.running("PubSub_to_BigQuery_Xlang", id)
	published := false
	x.rowsWithin(id, "SELECT DISTINCT name, age FROM `"+x.project+"."+x.ds+".people` ORDER BY name", "ADA=36,GRACE=45", func() {
		if !published || read(t, x.ctx, x.c, x.project, id, "ReadPubSubSubscription") == 0 {
			x.publish(topic, []byte(`{"name": "Ada", "age": 36}`), []byte(`{"name": "Grace", "age": 45}`), []byte(`{"name": "boom", "age": 1}`))
			published = true
		}
	})
	// The failed message's row holds the original payload and the UDF's
	// error.
	x.rowsWithin(id, "SELECT DISTINCT payloadString, STARTS_WITH(errorMessage, '') FROM `"+x.project+"."+x.ds+".people_errors`",
		`{"name": "boom", "age": 1}=true`, nil)
	x.cancelJob(id)
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestDataflowProvidedXlangPubSubProtoToBigQuery (#2256): Google's
// PubSub_Proto_to_BigQuery_Xlang (Pub/Sub Proto to BigQuery with Python
// UDF, templates/provided/pubsub-proto-to-bigquery) decodes each protobuf
// message by the descriptor set in Cloud Storage, runs its JSON through
// the Python UDF, and writes the result into a table whose schema it
// derives from the message.
func TestDataflowProvidedXlangPubSubProtoToBigQuery(t *testing.T) {
	_, x, cancel := newXlangStream(t, "xlangproto")
	defer cancel()
	topic, sub := x.topicSub("xlangproto")
	dead, _ := x.topicSub("xlangprotodead")
	fd := &descriptorpb.FileDescriptorProto{Name: proto.String("cbfruit.proto"), Package: proto.String("cbtest"), Syntax: proto.String("proto3"),
		MessageType: []*descriptorpb.DescriptorProto{{Name: proto.String("Fruit"), Field: []*descriptorpb.FieldDescriptorProto{
			{Name: proto.String("name"), Number: proto.Int32(1), Type: descriptorpb.FieldDescriptorProto_TYPE_STRING.Enum(),
				Label: descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(), JsonName: proto.String("name")},
			{Name: proto.String("n"), Number: proto.Int32(2), Type: descriptorpb.FieldDescriptorProto_TYPE_INT64.Enum(),
				Label: descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(), JsonName: proto.String("n")}}}}}
	set, err := proto.Marshal(&descriptorpb.FileDescriptorSet{File: []*descriptorpb.FileDescriptorProto{fd}})
	if err != nil {
		t.Fatal(err)
	}
	x.put("proto/fruit.pb", string(set))
	x.put("udf/udf.py", pythonJSONUDF)
	f, err := protodesc.NewFile(fd, nil)
	if err != nil {
		t.Fatal(err)
	}
	fruit := f.Messages().ByName("Fruit")
	msg := dynamicpb.NewMessage(fruit)
	msg.Set(fruit.Fields().ByName("name"), protoreflect.ValueOfString("plum"))
	msg.Set(fruit.Fields().ByName("n"), protoreflect.ValueOfInt64(7))
	plum, err := proto.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	id := x.launch("PubSub_Proto_to_BigQuery_Xlang", "provided-xlang-proto-bq", map[string]string{"inputSubscription": sub,
		"protoSchemaPath": "gs://" + x.bucket + "/proto/fruit.pb", "fullMessageName": "cbtest.Fruit", "preserveProtoFieldNames": "true",
		"outputTableSpec": x.project + ":" + x.ds + ".fruit", "outputTopic": dead,
		"pythonExternalTextTransformGcsPath": "gs://" + x.bucket + "/udf/udf.py", "pythonExternalTextTransformFunctionName": "transform"})
	x.running("PubSub_Proto_to_BigQuery_Xlang", id)
	published := false
	x.rowsWithin(id, "SELECT name, n FROM `"+x.project+"."+x.ds+".fruit` GROUP BY name, n", "PLUM=7", func() {
		if !published || read(t, x.ctx, x.c, x.project, id, "Read From Pubsub") == 0 {
			x.publish(topic, plum)
			published = true
		}
	})
	x.cancelJob(id)
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestGcloudDataflowProvidedXlangStreamTextToBigQuery (#2256): `gcloud
// dataflow flex-template run` of Google's Stream_GCS_Text_to_BigQuery_Xlang
// (Cloud Storage Text to BigQuery (Stream) with Python UDF,
// templates/provided/text-to-bigquery-stream) watches a file pattern and
// streams each new file's lines, through the Python UDF, into BigQuery;
// the job runs until it is cancelled (gcloud dataflow jobs cancel).
func TestGcloudDataflowProvidedXlangStreamTextToBigQuery(t *testing.T) {
	h, x, cancel := newXlangStream(t, "xlangtext")
	defer cancel()
	// The streaming template's schema file is a TableSchema: a top-level
	// "fields" array.
	x.put("stream/schema.json", `{"fields": [{"name": "name", "type": "STRING"}, {"name": "age", "type": "INTEGER"}]}`)
	x.put("stream/udf.py", pythonUDF)
	gc := gcloudDataflow(t, h, x.project)
	out, err := gc("dataflow", "flex-template", "run", "provided-xlang-stream-text-"+x.suffix, "--region=us-central1",
		"--template-file-gcs-location=gs://dataflow-templates-us-central1/latest/flex/Stream_GCS_Text_to_BigQuery_Xlang",
		"--temp-location=gs://"+x.bucket+"/tmp",
		"--parameters=inputFilePattern=gs://"+x.bucket+"/stream/in/*.csv,JSONPath=gs://"+x.bucket+"/stream/schema.json"+
			",outputTable="+x.project+":"+x.ds+".people,bigQueryLoadingTemporaryDirectory=gs://"+x.bucket+"/bqtmp"+
			",pythonExternalTextTransformGcsPath=gs://"+x.bucket+"/stream/udf.py,pythonExternalTextTransformFunctionName=transform",
		"--format=value(job.id)")
	id := strings.TrimSpace(out)
	if err != nil || id == "" || strings.ContainsAny(id, " \n") {
		t.Fatalf("flex-template run: %v\n%s", err, out)
	}
	x.running("Stream_GCS_Text_to_BigQuery_Xlang", id)
	// A file that appears while the job runs is read.
	x.put("stream/in/people.csv", "Ada,36\nGrace,45\n")
	x.rowsWithin(id, "SELECT name, age FROM `"+x.project+"."+x.ds+".people` GROUP BY name, age ORDER BY name", "ADA=36,GRACE=45", nil)
	if out, err := gc("dataflow", "jobs", "cancel", id, "--region=us-central1"); err != nil {
		t.Fatalf("jobs cancel: %v\n%s", err, out)
	}
	if j := waitDataflowJob(t, x.ctx, x.c, x.project, id, dataflowpb.JobState_JOB_STATE_CANCELLED, dataflowpb.JobState_JOB_STATE_FAILED); j.CurrentState != dataflowpb.JobState_JOB_STATE_CANCELLED {
		t.Fatalf("the job ended %s:\n%s", j.CurrentState, jobMessages(t, x.ctx, x.c, x.project, id))
	}
}
