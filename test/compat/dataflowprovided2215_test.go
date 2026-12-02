//go:build compat

package compat

import (
	"compress/gzip"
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
	"cloud.google.com/go/dataflow/apiv1beta3/dataflowpb"
	"cloud.google.com/go/pubsub/v2"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"cloud.google.com/go/spanner"
	"cloud.google.com/go/storage"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/cloudburrow/cloudburrow/internal/localclient"
)

// The Google-provided classic templates (#2215), as the provided-templates
// guides run them, from Google's own paths
// (gs://dataflow-templates-REGION/latest/NAME), which the instance serves
// from its build of Google's DataflowTemplates sources (never from
// Google's Cloud Storage). Each template is a test of its own, on its own
// bucket, datasets and topics, so that the nightly's dataflow parts can
// spread them (docs/ci.md, "No job over 15 minutes"; as one test,
// TestDataflowProvidedTemplates, they took up to 1,206 s, and
// TestDataflowProvidedTemplatesMore 709 s):
//   - TestDataflowProvidedTemplateMetadata: GetTemplate answers each
//     template's metadata (its parameters), and a name Google does not
//     provide is not a template;
//   - TestDataflowProvidedWordCount: Word_Count through `gcloud dataflow
//     jobs run --gcs-location` counts a Cloud Storage file's words into
//     Cloud Storage;
//   - TestDataflowProvidedGCSTextToBigQuery: GCS_Text_to_BigQuery
//     (templates/provided/cloud-storage-to-bigquery) loads a CSV file
//     through a JavaScript UDF into a new BigQuery table;
//   - TestDataflowProvidedPubSubSubscriptionToBigQuery and
//     TestDataflowProvidedPubSubTopicToBigQuery:
//     PubSub_Subscription_to_BigQuery and PubSub_to_BigQuery
//     (templates/provided/pubsub-to-bigquery) stream a subscription's or
//     topic's JSON messages into an existing BigQuery table, and drain;
//   - TestDataflowProvidedGCSTextToPubSub: GCS_Text_to_Cloud_PubSub
//     (templates/provided/cloud-storage-to-pubsub) publishes each line of a
//     Cloud Storage file to a topic;
//   - TestDataflowProvidedPubSubToGCSText: Cloud_PubSub_to_GCS_Text
//     (templates/provided/pubsub-to-cloud-storage-text) windows a topic's
//     messages into text files, written when the drained job closes its
//     window;
//   - TestDataflowProvidedBulkCompressAndDecompress:
//     Bulk_Compress_GCS_Files and Bulk_Decompress_GCS_Files
//     (templates/provided/bulk-compress-cloud-storage, ...-decompress-...)
//     gzip a bucket's files and back;
//   - TestDataflowProvidedSpannerToGCSText: Spanner_to_GCS_Text
//     (templates/provided/cloud-spanner-to-cloud-storage) exports a Spanner
//     table as CSV, from the instance's Spanner.

// providedBase is the provided classic templates' Cloud Storage path.
const providedBase = "gs://dataflow-templates-us-central1/latest/"

// providedEnv is what each provided-template test starts from: the
// Dataflow clients, the instance's project, a context of 75 minutes (a
// first use builds DataflowTemplates with Maven), a name suffix of its own
// and a new bucket.
type providedEnv struct {
	h       *Harness
	c       dataflowClients
	ctx     context.Context
	project string
	suffix  string
	bucket  string
	sc      *storage.Client
}

// newProvidedEnv asks for the Dataflow and Cloud Storage endpoints and the
// others given, before any container runs, and makes the test's bucket,
// named <project>-<prefix>-<suffix>.
func newProvidedEnv(t *testing.T, prefix string, endpoints ...string) *providedEnv {
	t.Helper()
	h, _, c := dataflowEnv(t)
	h.Endpoint(EnvStorage)
	for _, e := range endpoints {
		h.Endpoint(e)
	}
	e := &providedEnv{h: h, c: c, project: h.Project(), sc: storageClient(t, h)}
	ctx, cancel := context.WithTimeout(context.Background(), 75*time.Minute)
	t.Cleanup(cancel)
	e.ctx = ctx
	e.suffix = fmt.Sprint(time.Now().UnixNano() % 1e6)
	e.bucket = fmt.Sprintf("%s-%s-%s", h.Project(), prefix, e.suffix)
	dataflowBucket(t, ctx, e.sc, h.Project(), e.bucket)
	return e
}

// put writes text to the test's bucket as object.
func (e *providedEnv) put(t *testing.T, object, text string) {
	t.Helper()
	w := e.sc.Bucket(e.bucket).Object(object).NewWriter(e.ctx)
	if _, err := io.WriteString(w, text); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
}

// launch launches the provided template name as job-<suffix>, its
// temporary location in the test's bucket, and answers the job's ID.
func (e *providedEnv) launch(t *testing.T, name, job string, params map[string]string) string {
	t.Helper()
	resp, err := e.c.tmpl.LaunchTemplate(e.ctx, &dataflowpb.LaunchTemplateRequest{ProjectId: e.project, Location: "us-central1",
		Template: &dataflowpb.LaunchTemplateRequest_GcsPath{GcsPath: providedBase + name},
		LaunchParameters: &dataflowpb.LaunchTemplateParameters{JobName: job + "-" + e.suffix, Parameters: params,
			Environment: &dataflowpb.RuntimeEnvironment{TempLocation: "gs://" + e.bucket + "/tmp"}}})
	if err != nil {
		t.Fatalf("LaunchTemplate(%s): %v", name, err)
	}
	return resp.GetJob().GetId()
}

// done waits for the job to be DONE and fails the test if it is not.
func (e *providedEnv) done(t *testing.T, name, id string) {
	t.Helper()
	if j := waitDataflowJob(t, e.ctx, e.c, e.project, id, dataflowpb.JobState_JOB_STATE_DONE, dataflowpb.JobState_JOB_STATE_FAILED); j.CurrentState != dataflowpb.JobState_JOB_STATE_DONE {
		t.Fatalf("%s's job is %s:\n%s", name, j.CurrentState, jobMessages(t, e.ctx, e.c, e.project, id))
	}
}

// topicSub makes a topic and a subscription to it, named id-<suffix>.
func (e *providedEnv) topicSub(t *testing.T, ps *pubsub.Client, id string) (string, string) {
	t.Helper()
	topic, sub := fmt.Sprintf("projects/%s/topics/%s-%s", e.project, id, e.suffix), fmt.Sprintf("projects/%s/subscriptions/%s-%s", e.project, id, e.suffix)
	if _, err := ps.TopicAdminClient.CreateTopic(e.ctx, &pubsubpb.Topic{Name: topic}); err != nil {
		t.Fatal(err)
	}
	if _, err := ps.SubscriptionAdminClient.CreateSubscription(e.ctx, &pubsubpb.Subscription{Name: sub, Topic: topic}); err != nil {
		t.Fatal(err)
	}
	return topic, sub
}

// covers: google.dataflow.v1beta3.TemplatesService/GetTemplate
func TestDataflowProvidedTemplateMetadata(t *testing.T) {
	h, _, c := dataflowEnv(t)
	_, project := bigqueryClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 75*time.Minute)
	defer cancel()
	const base = providedBase
	for _, name := range []string{"Word_Count", "GCS_Text_to_BigQuery", "PubSub_Subscription_to_BigQuery"} {
		tm, err := c.tmpl.GetTemplate(ctx, &dataflowpb.GetTemplateRequest{ProjectId: project, Location: "us-central1",
			Template: &dataflowpb.GetTemplateRequest_GcsPath{GcsPath: base + name}})
		if err != nil {
			t.Fatalf("GetTemplate(%s): %v", name, err)
		}
		if tm.GetTemplateType() != dataflowpb.GetTemplateResponse_LEGACY || len(tm.GetMetadata().GetParameters()) == 0 {
			t.Errorf("GetTemplate(%s) = %v; want a LEGACY template with its parameters", name, tm)
		}
	}
	if _, err := c.tmpl.GetTemplate(ctx, &dataflowpb.GetTemplateRequest{ProjectId: project, Location: "us-central1",
		Template: &dataflowpb.GetTemplateRequest_GcsPath{GcsPath: base + "No_Such_Template"}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("GetTemplate of an unknown provided template = %v; want INVALID_ARGUMENT", err)
	}
}

// covers: google.dataflow.v1beta3.TemplatesService/LaunchTemplate
func TestDataflowProvidedWordCount(t *testing.T) {
	e := newProvidedEnv(t, "dataflow-prov-wc")
	h, c, ctx, project, suffix, bucket, sc := e.h, e.c, e.ctx, e.project, e.suffix, e.bucket, e.sc
	const base = providedBase
	put := func(object, text string) { t.Helper(); e.put(t, object, text) }
	put("in/words.txt", "the cat and the hat\nthe end\n")
	run := gcloudDataflow(t, h, project)
	name := "provided-wc-" + suffix
	out, err := run("dataflow", "jobs", "run", name, "--gcs-location="+base+"Word_Count", "--region=us-central1",
		"--parameters=inputFile=gs://"+bucket+"/in/words.txt,output=gs://"+bucket+"/out/counts", "--format=json")
	if err != nil {
		t.Fatalf("jobs run: %v\n%s", err, out)
	}
	var launched struct{ ID, Name string }
	if err := json.Unmarshal([]byte(out), &launched); err != nil || launched.ID == "" || launched.Name != name {
		t.Fatalf("jobs run printed %s (%v); want the job", out, err)
	}
	j := waitDataflowJob(t, ctx, c, project, launched.ID, dataflowpb.JobState_JOB_STATE_DONE, dataflowpb.JobState_JOB_STATE_FAILED)
	if j.CurrentState != dataflowpb.JobState_JOB_STATE_DONE {
		t.Fatalf("Word_Count's job is %s:\n%s", j.CurrentState, jobMessages(t, ctx, c, project, launched.ID))
	}
	if l := j.GetLabels()["goog-dataflow-provided-template-name"]; l != "word_count" {
		t.Errorf("the job's goog-dataflow-provided-template-name label is %q; want word_count", l)
	}
	got := readPrefix(t, ctx, sc, bucket, "out/counts")
	want := []string{"and: 1", "cat: 1", "end: 1", "hat: 1", "the: 3"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("Word_Count wrote %v; want %v", got, want)
	}
}

// covers: google.dataflow.v1beta3.TemplatesService/LaunchTemplate
func TestDataflowProvidedGCSTextToBigQuery(t *testing.T) {
	e := newProvidedEnv(t, "dataflow-prov-text", EnvBigQuery)
	c, ctx, suffix, bucket := e.c, e.ctx, e.suffix, e.bucket
	bq, project := bigqueryClient(t, e.h)
	const base = providedBase
	put := func(object, text string) { t.Helper(); e.put(t, object, text) }
	ds := "provided_text_" + suffix
	if err := bq.Dataset(ds).Create(ctx, nil); err != nil {
		t.Fatal(err)
	}
	put("text/people.csv", "Ada,36\nGrace,45\n")
	put("text/schema.json", `{"BigQuery Schema": [{"name": "name", "type": "STRING"}, {"name": "age", "type": "INTEGER"}]}`)
	put("text/udf.js", "function transform(line) {\n  var v = line.split(',');\n  return JSON.stringify({name: v[0].toUpperCase(), age: parseInt(v[1])});\n}\n")
	resp, err := c.tmpl.LaunchTemplate(ctx, &dataflowpb.LaunchTemplateRequest{ProjectId: project, Location: "us-central1",
		Template: &dataflowpb.LaunchTemplateRequest_GcsPath{GcsPath: base + "GCS_Text_to_BigQuery"},
		LaunchParameters: &dataflowpb.LaunchTemplateParameters{JobName: "provided-text-" + suffix, Parameters: map[string]string{
			"inputFilePattern":                    "gs://" + bucket + "/text/people.csv",
			"JSONPath":                            "gs://" + bucket + "/text/schema.json",
			"outputTable":                         project + ":" + ds + ".people",
			"bigQueryLoadingTemporaryDirectory":   "gs://" + bucket + "/bqtmp",
			"javascriptTextTransformGcsPath":      "gs://" + bucket + "/text/udf.js",
			"javascriptTextTransformFunctionName": "transform",
		}}})
	if err != nil {
		t.Fatalf("LaunchTemplate: %v", err)
	}
	id := resp.GetJob().GetId()
	j := waitDataflowJob(t, ctx, c, project, id, dataflowpb.JobState_JOB_STATE_DONE, dataflowpb.JobState_JOB_STATE_FAILED)
	if j.CurrentState != dataflowpb.JobState_JOB_STATE_DONE {
		t.Fatalf("GCS_Text_to_BigQuery's job is %s:\n%s", j.CurrentState, jobMessages(t, ctx, c, project, id))
	}
	if got := providedRows(t, ctx, bq, "SELECT name, age FROM `"+project+"."+ds+".people` ORDER BY name"); got != "ADA=36,GRACE=45" {
		t.Errorf("the table has %s; want ADA=36,GRACE=45", got)
	}
}

// covers: google.dataflow.v1beta3.TemplatesService/LaunchTemplate
func TestDataflowProvidedPubSubSubscriptionToBigQuery(t *testing.T) {
	providedPubSubToBigQuery(t, "PubSub_Subscription_to_BigQuery", "inputSubscription")
}

// covers: google.dataflow.v1beta3.TemplatesService/LaunchTemplate
func TestDataflowProvidedPubSubTopicToBigQuery(t *testing.T) {
	providedPubSubToBigQuery(t, "PubSub_to_BigQuery", "inputTopic")
}

// providedPubSubToBigQuery streams a subscription's or a topic's JSON
// messages into an existing BigQuery table through the template tc.name,
// whose input parameter is tc.param, and drains the job.
func providedPubSubToBigQuery(t *testing.T, name, param string) {
	t.Helper()
	e := newProvidedEnv(t, "dataflow-prov-ps", EnvBigQuery, EnvPubSub)
	c, ctx, suffix, bucket := e.c, e.ctx, e.suffix, e.bucket
	bq, project := bigqueryClient(t, e.h)
	ps := pubsubClient(t, e.h)
	const base = providedBase
	tc := struct{ name, param string }{name, param}
	ds := fmt.Sprintf("provided_ps_%s_%s", strings.ToLower(tc.param), suffix)
	if err := bq.Dataset(ds).Create(ctx, nil); err != nil {
		t.Fatal(err)
	}
	schema := bigquery.Schema{{Name: "name", Type: bigquery.StringFieldType}, {Name: "age", Type: bigquery.IntegerFieldType}}
	if err := bq.Dataset(ds).Table("people").Create(ctx, &bigquery.TableMetadata{Schema: schema}); err != nil {
		t.Fatal(err)
	}
	topic := fmt.Sprintf("projects/%s/topics/prov-%s-%s", project, strings.ToLower(tc.param), suffix)
	sub := fmt.Sprintf("projects/%s/subscriptions/prov-%s-%s", project, strings.ToLower(tc.param), suffix)
	if _, err := ps.TopicAdminClient.CreateTopic(ctx, &pubsubpb.Topic{Name: topic}); err != nil {
		t.Fatal(err)
	}
	input := topic
	if tc.param == "inputSubscription" {
		if _, err := ps.SubscriptionAdminClient.CreateSubscription(ctx, &pubsubpb.Subscription{Name: sub, Topic: topic}); err != nil {
			t.Fatal(err)
		}
		input = sub
	}
	resp, err := c.tmpl.LaunchTemplate(ctx, &dataflowpb.LaunchTemplateRequest{ProjectId: project, Location: "us-central1",
		Template: &dataflowpb.LaunchTemplateRequest_GcsPath{GcsPath: base + tc.name},
		LaunchParameters: &dataflowpb.LaunchTemplateParameters{JobName: "provided-ps-" + strings.ToLower(tc.param) + "-" + suffix, Parameters: map[string]string{
			tc.param:          input,
			"outputTableSpec": project + ":" + ds + ".people",
		}, Environment: &dataflowpb.RuntimeEnvironment{TempLocation: "gs://" + bucket + "/tmp"}}})
	if err != nil {
		t.Fatalf("LaunchTemplate: %v", err)
	}
	id := resp.GetJob().GetId()
	j := waitDataflowJob(t, ctx, c, project, id, dataflowpb.JobState_JOB_STATE_RUNNING, dataflowpb.JobState_JOB_STATE_FAILED)
	if j.CurrentState != dataflowpb.JobState_JOB_STATE_RUNNING || j.Type != dataflowpb.JobType_JOB_TYPE_STREAMING {
		t.Fatalf("%s's job is %s %s:\n%s", tc.name, j.CurrentState, j.Type, jobMessages(t, ctx, c, project, id))
	}
	// A topic read's subscription is the job's own, made as it
	// starts: what is published before it reads is not its.
	want := "Ada=36,Grace=45"
	for deadline := time.Now().Add(10 * time.Minute); ; {
		for _, m := range []string{`{"name": "Ada", "age": 36}`, `{"name": "Grace", "age": 45}`} {
			if _, err := ps.TopicAdminClient.Publish(ctx, &pubsubpb.PublishRequest{Topic: topic, Messages: []*pubsubpb.PubsubMessage{{Data: []byte(m)}}}); err != nil {
				t.Fatal(err)
			}
		}
		time.Sleep(15 * time.Second)
		got := providedRows(t, ctx, bq, "SELECT DISTINCT name, age FROM `"+project+"."+ds+".people` ORDER BY name")
		if got == want {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the table has %s; want %s:\n%s", got, want, jobMessages(t, ctx, c, project, id))
		}
		if tc.param == "inputSubscription" {
			time.Sleep(15 * time.Second)
		}
	}
	if _, err := c.jobs.UpdateJob(ctx, &dataflowpb.UpdateJobRequest{ProjectId: project, Location: "us-central1", JobId: id,
		Job: &dataflowpb.Job{RequestedState: dataflowpb.JobState_JOB_STATE_DRAINED}}); err != nil {
		t.Fatalf("drain: %v", err)
	}
	if j := waitDataflowJob(t, ctx, c, project, id, dataflowpb.JobState_JOB_STATE_DRAINED, dataflowpb.JobState_JOB_STATE_FAILED, dataflowpb.JobState_JOB_STATE_CANCELLED); j.CurrentState != dataflowpb.JobState_JOB_STATE_DRAINED {
		t.Fatalf("%s's job ended %s:\n%s", tc.name, j.CurrentState, jobMessages(t, ctx, c, project, id))
	}
}

// covers: google.dataflow.v1beta3.TemplatesService/LaunchTemplate
func TestDataflowProvidedGCSTextToPubSub(t *testing.T) {
	e := newProvidedEnv(t, "dataflow-prov2-tps", EnvPubSub)
	ctx := e.ctx
	bucket := e.bucket
	ps := pubsubClient(t, e.h)
	put := func(object, text string) { t.Helper(); e.put(t, object, text) }
	launch, done := e.launch, e.done
	topicSub := func(t *testing.T, id string) (string, string) { t.Helper(); return e.topicSub(t, ps, id) }
	put("topubsub/lines.txt", "alpha\nbeta\n")
	topic, sub := topicSub(t, "prov-text-ps")
	done(t, "GCS_Text_to_Cloud_PubSub", launch(t, "GCS_Text_to_Cloud_PubSub", "provided-text-ps", map[string]string{
		"inputFilePattern": "gs://" + bucket + "/topubsub/*.txt", "outputTopic": topic}))
	var got []string
	for deadline := time.Now().Add(time.Minute); len(got) < 2 && time.Now().Before(deadline); {
		r, err := ps.SubscriptionAdminClient.Pull(ctx, &pubsubpb.PullRequest{Subscription: sub, MaxMessages: 10})
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range r.ReceivedMessages {
			got = append(got, string(m.Message.Data))
		}
	}
	sort.Strings(got)
	if strings.Join(got, ",") != "alpha,beta" {
		t.Errorf("the topic received %v; want alpha, beta", got)
	}
}

// covers: google.dataflow.v1beta3.TemplatesService/LaunchTemplate
func TestDataflowProvidedPubSubToGCSText(t *testing.T) {
	e := newProvidedEnv(t, "dataflow-prov2-pst", EnvPubSub)
	c, ctx, project, bucket, sc := e.c, e.ctx, e.project, e.bucket, e.sc
	ps := pubsubClient(t, e.h)
	launch := e.launch
	topicSub := func(t *testing.T, id string) (string, string) { t.Helper(); return e.topicSub(t, ps, id) }
	topic, _ := topicSub(t, "prov-ps-text")
	id := launch(t, "Cloud_PubSub_to_GCS_Text", "provided-ps-text", map[string]string{
		"inputTopic": topic, "outputDirectory": "gs://" + bucket + "/pstext/", "outputFilenamePrefix": "messages-",
		"userTempLocation": "gs://" + bucket + "/pstexttmp/"})
	j := waitDataflowJob(t, ctx, c, project, id, dataflowpb.JobState_JOB_STATE_RUNNING, dataflowpb.JobState_JOB_STATE_FAILED)
	if j.CurrentState != dataflowpb.JobState_JOB_STATE_RUNNING || j.Type != dataflowpb.JobType_JOB_TYPE_STREAMING {
		t.Fatalf("the job is %s %s:\n%s", j.CurrentState, j.Type, jobMessages(t, ctx, c, project, id))
	}
	// The job's subscription to the topic is made as it starts reading:
	// publish until its window step (WINDOWDURATION Window, after Read
	// PubSub Events) has counted one. Any step's count would not do:
	// the read's Impulse counts its one element before a message is read.
	for deadline := time.Now().Add(5 * time.Minute); ; {
		if _, err := ps.TopicAdminClient.Publish(ctx, &pubsubpb.PublishRequest{Topic: topic, Messages: []*pubsubpb.PubsubMessage{{Data: []byte("kiwi")}}}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Second)
		if read(t, ctx, c, project, id, " Window") > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the job read none of the messages:\n%s", jobMessages(t, ctx, c, project, id))
		}
	}
	if _, err := c.jobs.UpdateJob(ctx, &dataflowpb.UpdateJobRequest{ProjectId: project, Location: "us-central1", JobId: id,
		Job: &dataflowpb.Job{RequestedState: dataflowpb.JobState_JOB_STATE_DRAINED}}); err != nil {
		t.Fatalf("drain: %v", err)
	}
	if j := waitDataflowJob(t, ctx, c, project, id, dataflowpb.JobState_JOB_STATE_DRAINED, dataflowpb.JobState_JOB_STATE_FAILED, dataflowpb.JobState_JOB_STATE_CANCELLED); j.CurrentState != dataflowpb.JobState_JOB_STATE_DRAINED {
		t.Fatalf("the job ended %s:\n%s", j.CurrentState, jobMessages(t, ctx, c, project, id))
	}
	got := readPrefix(t, ctx, sc, bucket, "pstext/messages-")
	if len(got) == 0 || got[0] != "kiwi" {
		// What the write left (its temporary files, under
		// userTempLocation, say which of its stages did not run).
		var left []string
		it := sc.Bucket(bucket).Objects(ctx, &storage.Query{Prefix: "pstext"})
		for a, err := it.Next(); err == nil; a, err = it.Next() {
			left = append(left, a.Name)
		}
		t.Errorf("the windowed files hold %v; want the kiwi messages (objects: %v):\n%s", got, left, jobMessages(t, ctx, c, project, id))
	}
}

// covers: google.dataflow.v1beta3.TemplatesService/LaunchTemplate
func TestDataflowProvidedBulkCompressAndDecompress(t *testing.T) {
	e := newProvidedEnv(t, "dataflow-prov2-bulk")
	ctx, bucket, sc := e.ctx, e.bucket, e.sc
	put := func(object, text string) { t.Helper(); e.put(t, object, text) }
	launch, done := e.launch, e.done
	put("bulk/in/a.txt", "the cat sat\n")
	put("bulk/in/b.txt", "on the mat\n")
	done(t, "Bulk_Compress_GCS_Files", launch(t, "Bulk_Compress_GCS_Files", "provided-compress", map[string]string{
		"inputFilePattern": "gs://" + bucket + "/bulk/in/*.txt", "outputDirectory": "gs://" + bucket + "/bulk/gz",
		"outputFailureFile": "gs://" + bucket + "/bulk/compress-failed.csv", "compression": "GZIP"}))
	r, err := sc.Bucket(bucket).Object("bulk/gz/a.txt.gz").NewReader(ctx)
	if err != nil {
		t.Fatalf("the compressed a.txt.gz: %v", err)
	}
	gz, err := gzip.NewReader(r)
	if err != nil {
		t.Fatalf("a.txt.gz is not gzip: %v", err)
	}
	b, _ := io.ReadAll(gz)
	r.Close()
	if string(b) != "the cat sat\n" {
		t.Errorf("a.txt.gz holds %q", b)
	}
	done(t, "Bulk_Decompress_GCS_Files", launch(t, "Bulk_Decompress_GCS_Files", "provided-decompress", map[string]string{
		"inputFilePattern": "gs://" + bucket + "/bulk/gz/*.gz", "outputDirectory": "gs://" + bucket + "/bulk/out",
		"outputFailureFile": "gs://" + bucket + "/bulk/decompress-failed.csv"}))
	if got := readPrefix(t, ctx, sc, bucket, "bulk/out/"); strings.Join(got, ",") != "on the mat,the cat sat" {
		t.Errorf("the decompressed files hold %v", got)
	}
}

// covers: google.dataflow.v1beta3.TemplatesService/LaunchTemplate
func TestDataflowProvidedSpannerToGCSText(t *testing.T) {
	e := newProvidedEnv(t, "dataflow-prov2-sp", EnvSpanner)
	spannerAddr := e.h.Endpoint(EnvSpanner)
	ctx, project, suffix, bucket, sc := e.ctx, e.project, e.suffix, e.bucket, e.sc
	launch, done := e.launch, e.done
	spInstance, spDB := "provided-"+suffix, "fruit"
	db := spannerDatabase(t, ctx, spannerAddr, project, spInstance, spDB, "CREATE TABLE Fruit (Name STRING(64) NOT NULL, N INT64) PRIMARY KEY (Name)")
	// The Go Spanner client exports built-in metrics to Google unless
	// told it talks to an emulator: on 2026-11-24 this client dialed
	// Google once a minute. Both guards.
	t.Setenv("SPANNER_EMULATOR_HOST", spannerAddr)
	t.Setenv("SPANNER_DISABLE_BUILTIN_METRICS", "true")
	sp, err := localclient.Spanner(ctx, db, spannerOpts(spannerAddr)...)
	if err != nil {
		t.Fatal(err)
	}
	defer sp.Close()
	if _, err := sp.Apply(ctx, []*spanner.Mutation{spanner.Insert("Fruit", []string{"Name", "N"}, []any{"apple", 3}),
		spanner.Insert("Fruit", []string{"Name", "N"}, []any{"kiwi", 2})}); err != nil {
		t.Fatal(err)
	}
	done(t, "Spanner_to_GCS_Text", launch(t, "Spanner_to_GCS_Text", "provided-spanner-text", map[string]string{
		"spannerProjectId": project, "spannerInstanceId": spInstance, "spannerDatabaseId": spDB, "spannerTable": "Fruit",
		"textWritePrefix": "gs://" + bucket + "/spanner/fruit"}))
	// The template writes TEXTWRITEPREFIX-SHARD.csv, each value quoted
	// (SpannerConverters.StructCsvPrinter, QuoteMode.ALL_NON_NULL), and
	// its table's schema, column name to Spanner type, as
	// TEXTWRITEPREFIXschema (exportSchema, on by default).
	if got := readPrefix(t, ctx, sc, bucket, "spanner/fruit-"); strings.Join(got, ",") != `"apple","3","kiwi","2"` {
		t.Errorf("the export holds %q; want the table's two rows as CSV", got)
	}
	if got := readPrefix(t, ctx, sc, bucket, "spanner/fruitschema"); strings.Join(got, ",") != `{"Name":"STRING(64)","N":"INT64"}` {
		t.Errorf("the export's schema file holds %q; want the table's columns and types", got)
	}
}

// read is the count of elements the job's steps named with step have
// output so far (their largest ElementCount), 0 for none.
func read(t *testing.T, ctx context.Context, c dataflowClients, project, id, step string) float64 {
	t.Helper()
	m, err := c.metrics.GetJobMetrics(ctx, &dataflowpb.GetJobMetricsRequest{ProjectId: project, Location: "us-central1", JobId: id})
	if err != nil {
		return 0
	}
	n := 0.0
	for _, u := range m.Metrics {
		if u.GetName().GetName() == "ElementCount" && strings.Contains(u.GetName().GetContext()["output_user_name"], step) &&
			u.GetScalar().GetNumberValue() > n {
			n = u.GetScalar().GetNumberValue()
		}
	}
	return n
}

// readPrefix is the lines of the bucket's objects under prefix, sorted.
func readPrefix(t *testing.T, ctx context.Context, sc *storage.Client, bucket, prefix string) []string {
	t.Helper()
	var lines []string
	it := sc.Bucket(bucket).Objects(ctx, &storage.Query{Prefix: prefix})
	for {
		a, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		r, err := sc.Bucket(bucket).Object(a.Name).NewReader(ctx)
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(r)
		_ = r.Close()
		if err != nil {
			t.Fatal(err)
		}
		for _, l := range strings.Split(string(b), "\n") {
			if l != "" {
				lines = append(lines, l)
			}
		}
	}
	sort.Strings(lines)
	return lines
}

// providedRows is a query's rows as a=b pairs of their first two columns,
// joined; "" on a failed query (the table not yet written).
func providedRows(t *testing.T, ctx context.Context, bq *bigquery.Client, sql string) string {
	t.Helper()
	it, err := bq.Query(sql).Read(ctx)
	if err != nil {
		return ""
	}
	var got []string
	for {
		var r []bigquery.Value
		err := it.Next(&r)
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return ""
		}
		got = append(got, fmt.Sprintf("%v=%v", r[0], r[1]))
	}
	return strings.Join(got, ",")
}
