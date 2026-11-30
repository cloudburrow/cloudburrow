//go:build compat

package compat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/dataflow/apiv1beta3/dataflowpb"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"cloud.google.com/go/storage"
	"google.golang.org/api/iterator"

	"github.com/cloudburrow/cloudburrow/internal/localclient"
)

// spannerChangeStream is a Spanner database with a change stream on its
// one table (Fruit), a metadata database beside it, and the changes the
// test made: two inserts and an update, between start (Spanner's time
// once the stream exists) and end (a second past the last commit).
type spannerChangeStream struct {
	project, instance, database, metadata, stream string
	start, end                                    time.Time
}

// newSpannerChangeStream makes the databases and the change stream and
// writes the changes, each in its own transaction.
func newSpannerChangeStream(t *testing.T, ctx context.Context, h *Harness, project, suffix string) spannerChangeStream {
	t.Helper()
	addr := h.Endpoint(EnvSpanner)
	t.Setenv("SPANNER_EMULATOR_HOST", addr)
	t.Setenv("SPANNER_DISABLE_BUILTIN_METRICS", "true")
	cs := spannerChangeStream{project: project, instance: "provcs-" + suffix, database: "orchard", metadata: "orchardmeta", stream: "FruitStream"}
	db := spannerDatabase(t, ctx, addr, project, cs.instance, cs.database,
		"CREATE TABLE Fruit (Name STRING(64) NOT NULL, N INT64) PRIMARY KEY (Name)")
	spannerDDL(t, ctx, addr, db, "CREATE CHANGE STREAM FruitStream FOR Fruit")
	spannerEmptyDatabase(t, ctx, addr, project, cs.instance, cs.metadata)
	sp, err := localclient.Spanner(ctx, db, spannerOpts(addr)...)
	if err != nil {
		t.Fatal(err)
	}
	defer sp.Close()
	// The read starts at Spanner's own time, after the change stream was
	// made: a start before it is OUT_OF_RANGE ("Specified start_timestamp
	// is too far in the past"), as on Google.
	if err := sp.Single().Query(ctx, spanner.Statement{SQL: "SELECT CURRENT_TIMESTAMP()"}).Do(func(r *spanner.Row) error {
		return r.Columns(&cs.start)
	}); err != nil {
		t.Fatal(err)
	}
	var last time.Time
	for _, m := range []*spanner.Mutation{
		spanner.Insert("Fruit", []string{"Name", "N"}, []any{"apple", 3}),
		spanner.Insert("Fruit", []string{"Name", "N"}, []any{"kiwi", 2}),
		spanner.Update("Fruit", []string{"Name", "N"}, []any{"apple", 5})} {
		if last, err = sp.Apply(ctx, []*spanner.Mutation{m}); err != nil {
			t.Fatal(err)
		}
	}
	cs.end = last.Add(time.Second)
	return cs
}

// params are the template parameters every Spanner change streams
// template takes, reading cs from its start to its end.
func (cs spannerChangeStream) params() map[string]string {
	return map[string]string{"spannerInstanceId": cs.instance, "spannerDatabase": cs.database,
		"spannerMetadataInstanceId": cs.instance, "spannerMetadataDatabase": cs.metadata, "spannerChangeStreamName": cs.stream,
		"startTimestamp": cs.start.UTC().Format(time.RFC3339Nano), "endTimestamp": cs.end.UTC().Format(time.RFC3339Nano)}
}

// spannerDDL applies statements to db.
func spannerDDL(t *testing.T, ctx context.Context, addr, db string, statements ...string) {
	t.Helper()
	admin, err := database.NewDatabaseAdminClient(ctx, spannerOpts(addr)...)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	op, err := admin.UpdateDatabaseDdl(ctx, &databasepb.UpdateDatabaseDdlRequest{Database: db, Statements: statements})
	if err != nil {
		t.Fatalf("UpdateDatabaseDdl: %v", err)
	}
	if err := op.Wait(ctx); err != nil {
		t.Fatalf("UpdateDatabaseDdl: %v", err)
	}
}

// launchProvidedFlex launches the Google-provided Flex Template name from
// Google's path through LaunchFlexTemplate, and answers its job's ID.
func launchProvidedFlex(t *testing.T, ctx context.Context, c dataflowClients, project, name, job, temp string, p map[string]string) string {
	t.Helper()
	resp, err := c.flex.LaunchFlexTemplate(ctx, &dataflowpb.LaunchFlexTemplateRequest{ProjectId: project, Location: "us-central1",
		LaunchParameter: &dataflowpb.LaunchFlexTemplateParameter{JobName: job,
			Template:    &dataflowpb.LaunchFlexTemplateParameter_ContainerSpecGcsPath{ContainerSpecGcsPath: "gs://dataflow-templates-us-central1/latest/flex/" + name},
			Parameters:  p,
			Environment: &dataflowpb.FlexTemplateRuntimeEnvironment{TempLocation: temp}}})
	if err != nil {
		t.Fatalf("LaunchFlexTemplate(%s): %v", name, err)
	}
	return resp.GetJob().GetId()
}

// streamingDone waits for a streaming job whose source ends (a change
// stream read to its endTimestamp) to finish: DONE, as on Google once
// every partition has reached the end.
func streamingDone(t *testing.T, ctx context.Context, c dataflowClients, project, name, id string) {
	t.Helper()
	j := waitDataflowJob(t, ctx, c, project, id, dataflowpb.JobState_JOB_STATE_DONE, dataflowpb.JobState_JOB_STATE_FAILED, dataflowpb.JobState_JOB_STATE_CANCELLED)
	if j.CurrentState != dataflowpb.JobState_JOB_STATE_DONE || j.Type != dataflowpb.JobType_JOB_TYPE_STREAMING {
		t.Fatalf("%s's job is %s %s:\n%s", name, j.CurrentState, j.Type, jobMessages(t, ctx, c, project, id))
	}
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestDataflowProvidedSpannerChangeStreamsToGCS (#2256): Google's
// Spanner_Change_Streams_to_Google_Cloud_Storage (templates/provided/
// cloud-spanner-change-streams-to-cloud-storage), launched through
// LaunchFlexTemplate at Google's path, reads a change stream from its
// startTimestamp to its endTimestamp and writes each data change record
// as a line of JSON in the windowed text files under gcsOutputDirectory;
// the job ends DONE when the read reaches the end.
func TestDataflowProvidedSpannerChangeStreamsToGCS(t *testing.T) {
	h, _, c := dataflowEnv(t)
	h.Endpoint(EnvStorage)
	h.Endpoint(EnvBigQuery)
	_, project := bigqueryClient(t, h)
	sc := storageClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	suffix := fmt.Sprint(time.Now().UnixNano() % 1e6)
	bucket := fmt.Sprintf("%s-dataflow-spcsgcs-%s", project, suffix)
	dataflowBucket(t, ctx, sc, project, bucket)
	cs := newSpannerChangeStream(t, ctx, h, project, suffix)
	p := cs.params()
	p["gcsOutputDirectory"] = "gs://" + bucket + "/changes/"
	p["outputFileFormat"] = "TEXT"
	p["outputFilenamePrefix"] = "fruit-"
	p["windowDuration"] = "1m"
	p["numShards"] = "1"
	id := launchProvidedFlex(t, ctx, c, project, "Spanner_Change_Streams_to_Google_Cloud_Storage", "provided-spcs-gcs-"+suffix, "gs://"+bucket+"/tmp", p)
	streamingDone(t, ctx, c, project, "Spanner_Change_Streams_to_Google_Cloud_Storage", id)
	var got []string
	it := sc.Bucket(bucket).Objects(ctx, &storage.Query{Prefix: "changes/"})
	for {
		a, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(a.Name, "fruit-") {
			t.Errorf("the output has %s; want files prefixed fruit-", a.Name)
		}
		for _, l := range strings.Split(strings.TrimSpace(string(objectBytes(t, ctx, sc, bucket, a.Name))), "\n") {
			if l != "" {
				got = append(got, changeRecordSummary(t, l))
			}
		}
	}
	sort.Strings(got)
	if want := "Fruit INSERT apple,Fruit INSERT kiwi,Fruit UPDATE apple"; strings.Join(got, ",") != want {
		t.Errorf("the files hold the changes %v; want %s", got, want)
	}
}

// changeRecordSummary is a data change record's table, mod type and its
// one mod's key (Name), from its JSON (Beam's DataChangeRecord, as the
// templates write it).
func changeRecordSummary(t *testing.T, line string) string {
	t.Helper()
	var r struct {
		TableName string `json:"tableName"`
		ModType   string `json:"modType"`
		Mods      []struct {
			KeysJSON string `json:"keysJson"`
		} `json:"mods"`
	}
	if err := json.Unmarshal([]byte(line), &r); err != nil || len(r.Mods) != 1 {
		t.Fatalf("a change record %q: %v; want JSON with one mod", line, err)
	}
	var keys struct{ Name string }
	if err := json.Unmarshal([]byte(r.Mods[0].KeysJSON), &keys); err != nil {
		t.Fatalf("a change record's keys %q: %v", r.Mods[0].KeysJSON, err)
	}
	return r.TableName + " " + r.ModType + " " + keys.Name
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestDataflowProvidedSpannerChangeStreamsToBigQuery (#2256): Google's
// Spanner_Change_Streams_to_BigQuery (templates/provided/cloud-spanner-
// change-streams-to-bigquery) writes each change of a tracked table as a
// row of its changelog table in bigQueryDataset, which it creates
// ({_metadata_spanner_table_name}_changelog, by default): the row's
// columns, and the change's metadata columns.
func TestDataflowProvidedSpannerChangeStreamsToBigQuery(t *testing.T) {
	h, _, c := dataflowEnv(t)
	h.Endpoint(EnvStorage)
	h.Endpoint(EnvBigQuery)
	bq, project := bigqueryClient(t, h)
	sc := storageClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	suffix := fmt.Sprint(time.Now().UnixNano() % 1e6)
	bucket := fmt.Sprintf("%s-dataflow-spcsbq-%s", project, suffix)
	dataflowBucket(t, ctx, sc, project, bucket)
	ds := "provided_spcs_" + suffix
	if err := bq.Dataset(ds).Create(ctx, nil); err != nil {
		t.Fatal(err)
	}
	cs := newSpannerChangeStream(t, ctx, h, project, suffix)
	p := cs.params()
	p["bigQueryDataset"] = ds
	p["deadLetterQueueDirectory"] = "gs://" + bucket + "/dlq/"
	id := launchProvidedFlex(t, ctx, c, project, "Spanner_Change_Streams_to_BigQuery", "provided-spcs-bq-"+suffix, "gs://"+bucket+"/tmp", p)
	// The job reads to endTimestamp, but its dead-letter queue's
	// reconsumer (FileBasedDeadLetterQueueReconsumer, an unbounded
	// GenerateSequence) polls deadLetterQueueDirectory for as long as it
	// runs, so it runs until it is drained or cancelled, as on Google. A
	// drain ends it DRAINED (#2282): the sequence's restriction is
	// truncated, the in-flight work finishes.
	streamingRunning(t, ctx, c, project, "Spanner_Change_Streams_to_BigQuery", id)
	sql := "SELECT Name, CONCAT(_metadata_spanner_mod_type, ' ', CAST(N AS STRING), ' ', _metadata_spanner_table_name) FROM `" +
		project + "." + ds + ".Fruit_changelog` ORDER BY Name, _metadata_spanner_commit_timestamp"
	want := "apple=INSERT 3 Fruit,apple=UPDATE 5 Fruit,kiwi=INSERT 2 Fruit"
	for deadline := time.Now().Add(6 * time.Minute); ; {
		time.Sleep(10 * time.Second)
		got := providedRows(t, ctx, bq, sql)
		if got == want {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the changelog table has %q; want %q:\n%s", got, want, jobMessages(t, ctx, c, project, id))
		}
	}
	endJob(t, ctx, c, project, id, dataflowpb.JobState_JOB_STATE_DRAINED)
	// Still every change, once each, after the drain.
	if got := providedRows(t, ctx, bq, sql); got != want {
		t.Errorf("after the drain, the changelog table has %q; want %q", got, want)
	}
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestGcloudDataflowProvidedSpannerChangeStreamsToPubSub (#2256): `gcloud
// dataflow flex-template run` of Google's Spanner_Change_Streams_to_PubSub
// (templates/provided/cloud-spanner-change-streams-to-pubsub) publishes
// each data change record, as JSON, to pubsubTopic.
func TestGcloudDataflowProvidedSpannerChangeStreamsToPubSub(t *testing.T) {
	h, _, c := dataflowEnv(t)
	h.Endpoint(EnvStorage)
	h.Endpoint(EnvBigQuery)
	h.Endpoint(EnvPubSub)
	_, project := bigqueryClient(t, h)
	sc := storageClient(t, h)
	ps := pubsubClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	suffix := fmt.Sprint(time.Now().UnixNano() % 1e6)
	bucket := fmt.Sprintf("%s-dataflow-spcsps-%s", project, suffix)
	dataflowBucket(t, ctx, sc, project, bucket)
	topic := "provided-spcs-" + suffix
	sub := fmt.Sprintf("projects/%s/subscriptions/provided-spcs-%s", project, suffix)
	if _, err := ps.TopicAdminClient.CreateTopic(ctx, &pubsubpb.Topic{Name: "projects/" + project + "/topics/" + topic}); err != nil {
		t.Fatal(err)
	}
	if _, err := ps.SubscriptionAdminClient.CreateSubscription(ctx, &pubsubpb.Subscription{Name: sub, Topic: "projects/" + project + "/topics/" + topic}); err != nil {
		t.Fatal(err)
	}
	cs := newSpannerChangeStream(t, ctx, h, project, suffix)
	p := cs.params()
	p["pubsubTopic"] = topic
	p["outputDataFormat"] = "JSON"
	var kv []string
	for k, v := range p {
		kv = append(kv, k+"="+v)
	}
	sort.Strings(kv)
	gc := gcloudDataflow(t, h, project)
	out, err := gc("dataflow", "flex-template", "run", "provided-spcs-ps-"+suffix, "--region=us-central1",
		"--template-file-gcs-location=gs://dataflow-templates-us-central1/latest/flex/Spanner_Change_Streams_to_PubSub",
		"--temp-location=gs://"+bucket+"/tmp", "--parameters=^;^"+strings.Join(kv, ";"), "--format=value(job.id)")
	id := strings.TrimSpace(out)
	if err != nil || id == "" || strings.ContainsAny(id, " \n") {
		t.Fatalf("flex-template run: %v\n%s", err, out)
	}
	streamingDone(t, ctx, c, project, "Spanner_Change_Streams_to_PubSub", id)
	msgs := pullAll(t, ctx, ps, sub, 3, time.Minute)
	var got []string
	for _, m := range msgs {
		got = append(got, changeRecordSummary(t, m))
	}
	sort.Strings(got)
	if want := "Fruit INSERT apple,Fruit INSERT kiwi,Fruit UPDATE apple"; strings.Join(got, ",") != want {
		t.Errorf("the topic has the changes %v; want %s", got, want)
	}
}

// streamingRunning waits for a streaming job to run.
func streamingRunning(t *testing.T, ctx context.Context, c dataflowClients, project, name, id string) {
	t.Helper()
	j := waitDataflowJob(t, ctx, c, project, id, dataflowpb.JobState_JOB_STATE_RUNNING, dataflowpb.JobState_JOB_STATE_FAILED)
	if j.CurrentState != dataflowpb.JobState_JOB_STATE_RUNNING || j.Type != dataflowpb.JobType_JOB_TYPE_STREAMING {
		t.Fatalf("%s's job is %s %s:\n%s", name, j.CurrentState, j.Type, jobMessages(t, ctx, c, project, id))
	}
}

// endJob cancels or drains a running job and waits for it to reach that
// state.
func endJob(t *testing.T, ctx context.Context, c dataflowClients, project, id string, state dataflowpb.JobState) {
	t.Helper()
	if _, err := c.jobs.UpdateJob(ctx, &dataflowpb.UpdateJobRequest{ProjectId: project, Location: "us-central1", JobId: id,
		Job: &dataflowpb.Job{RequestedState: state}}); err != nil {
		t.Fatalf("UpdateJob(%s): %v", state, err)
	}
	if j := waitDataflowJob(t, ctx, c, project, id, state, dataflowpb.JobState_JOB_STATE_FAILED, dataflowpb.JobState_JOB_STATE_CANCELLED); j.CurrentState != state {
		t.Fatalf("the job ended %s:\n%s", j.CurrentState, jobMessages(t, ctx, c, project, id))
	}
}
