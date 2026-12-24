//go:build compat

package compat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/bigquery"
	"cloud.google.com/go/bigtable"
	"cloud.google.com/go/dataflow/apiv1beta3/dataflowpb"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"cloud.google.com/go/storage"
	"google.golang.org/api/iterator"

	"github.com/cloudburrow/cloudburrow/internal/localclient"
)

// Google's Bigtable change streams Flex Templates (#2281), module
// v2/googlecloud-to-googlecloud. Their reader (Beam's BigtableIO
// change stream connector) reads each partition's ReadChangeStream until
// the runner checkpoints it, as Dataflow does every few seconds; its RPC
// has a 15 s deadline, so a read the runner never checkpoints fails. The
// local Flink runner checkpoints a splittable DoFn's bundle as it
// finishes (third_party/apache-beam/PROVENANCE.md), so each test also
// writes a change after the job has run well past that deadline and
// expects it to arrive.

// bigtableChangeStream is a Bigtable instance of its own with one table
// (fruit, family cf) whose change stream is enabled, and an app profile
// (changes) of single-cluster routing that allows single-row
// transactions, as the templates require ("The application profile must
// use single-cluster routing and allow single-row transactions").
type bigtableChangeStream struct {
	project, instance, table, profile string
	start                             time.Time
	client                            *bigtable.Client
}

// newBigtableChangeStream makes the instance, the table and the app
// profile, and writes two changes: apple's and kiwi's cf:color.
func newBigtableChangeStream(t *testing.T, ctx context.Context, h *Harness, project, suffix string) bigtableChangeStream {
	t.Helper()
	// The instance is the job's project's (the BigQuery emulator's one
	// project, which the job runs in).
	t.Setenv("BIGTABLE_EMULATOR_HOST", h.Endpoint(EnvBigtable))
	iac, err := bigtable.NewInstanceAdminClient(ctx, project, instanceConn(t, os.Getenv("BIGTABLE_EMULATOR_HOST")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = iac.Close() })
	cs := bigtableChangeStream{project: project, instance: "btcs-" + suffix, table: "fruit", profile: "changes"}
	cluster := cs.instance + "-c1"
	if err := iac.CreateInstance(ctx, &bigtable.InstanceConf{InstanceId: cs.instance, DisplayName: "Change streams " + suffix,
		ClusterId: cluster, Zone: "us-central1-b", NumNodes: 1}); err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}
	t.Cleanup(func() { _ = iac.DeleteInstance(context.Background(), cs.instance) })
	if _, err := iac.CreateAppProfile(ctx, bigtable.ProfileConf{InstanceID: cs.instance, ProfileID: cs.profile,
		RoutingConfig: &bigtable.SingleClusterRoutingConfig{ClusterID: cluster, AllowTransactionalWrites: true}}); err != nil {
		t.Fatalf("CreateAppProfile: %v", err)
	}
	admin, err := bigtable.NewAdminClient(ctx, project, cs.instance, instanceConn(t, os.Getenv("BIGTABLE_EMULATOR_HOST")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	if err := admin.CreateTableFromConf(ctx, &bigtable.TableConf{TableID: cs.table, ChangeStreamRetention: 24 * time.Hour,
		Families: map[string]bigtable.GCPolicy{"cf": bigtable.NoGcPolicy()}}); err != nil {
		t.Fatalf("CreateTable with a change stream: %v", err)
	}
	if cs.client, err = localclient.Bigtable(ctx, project, cs.instance, instanceConn(t, os.Getenv("BIGTABLE_EMULATOR_HOST"))); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.client.Close() })
	cs.start = time.Now().Add(-time.Second)
	cs.set(t, ctx, "apple", "red")
	cs.set(t, ctx, "kiwi", "green")
	return cs
}

// set writes row's cf:color.
func (cs bigtableChangeStream) set(t *testing.T, ctx context.Context, row, color string) {
	t.Helper()
	m := bigtable.NewMutation()
	m.Set("cf", "color", bigtable.Now(), []byte(color))
	if err := cs.client.Open(cs.table).Apply(ctx, row, m); err != nil {
		t.Fatalf("Apply(%s): %v", row, err)
	}
}

// later waits until the job has run for longer than the reader's 15 s
// RPC deadline more than twice over, then writes plum's cf:color and
// deletes kiwi's.
func (cs bigtableChangeStream) later(t *testing.T, ctx context.Context, running time.Time) {
	t.Helper()
	if d := time.Until(running.Add(40 * time.Second)); d > 0 {
		time.Sleep(d)
	}
	cs.set(t, ctx, "plum", "purple")
	m := bigtable.NewMutation()
	m.DeleteCellsInColumn("cf", "color")
	if err := cs.client.Open(cs.table).Apply(ctx, "kiwi", m); err != nil {
		t.Fatalf("Apply(kiwi delete): %v", err)
	}
}

// bigtableFirstChanges, bigtableAllChanges and bigtableSetChanges (all but
// the delete) are the changes newBigtableChangeStream and later make,
// as changeSummary spells them, sorted.
const (
	bigtableFirstChanges = "apple SET_CELL cf:color=red,kiwi SET_CELL cf:color=green"
	bigtableAllChanges   = "apple SET_CELL cf:color=red,kiwi DELETE_CELLS cf:color=,kiwi SET_CELL cf:color=green,plum SET_CELL cf:color=purple"
	bigtableSetChanges   = "apple SET_CELL cf:color=red,kiwi SET_CELL cf:color=green,plum SET_CELL cf:color=purple"
)

// params are the template parameters every Bigtable change streams
// template takes, reading cs from its start.
func (cs bigtableChangeStream) params() map[string]string {
	return map[string]string{"bigtableReadInstanceId": cs.instance, "bigtableReadTableId": cs.table,
		"bigtableReadProjectId": cs.project, "bigtableChangeStreamAppProfile": cs.profile,
		"bigtableChangeStreamStartTimestamp": cs.start.UTC().Format(time.RFC3339Nano)}
}

// changeSummary is "ROW MOD_TYPE FAMILY:COLUMN=VALUE".
func changeSummary(row, mod, family, column, value string) string {
	return fmt.Sprintf("%s %s %s:%s=%s", row, mod, family, column, value)
}

// summaries waits until got() answers want (sorted summaries, joined),
// failing with the job's messages after within.
func waitSummaries(t *testing.T, ctx context.Context, c dataflowClients, project, id, want string, within time.Duration, got func() []string) {
	t.Helper()
	var last []string
	for deadline := time.Now().Add(within); ; {
		last = got()
		sort.Strings(last)
		if strings.Join(last, ",") == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the output has %v; want %s:\n%s", last, want, jobMessages(t, ctx, c, project, id))
		}
		time.Sleep(5 * time.Second)
	}
}

// cancelOnFailure cancels job id at cleanup if the test failed, so that a
// failed test's streaming job does not keep running.
func cancelOnFailure(t *testing.T, c dataflowClients, project, id string) {
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		_, _ = c.jobs.UpdateJob(context.Background(), &dataflowpb.UpdateJobRequest{ProjectId: project, Location: "us-central1", JobId: id,
			Job: &dataflowpb.Job{RequestedState: dataflowpb.JobState_JOB_STATE_CANCELLED}})
	})
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestDataflowProvidedBigtableChangeStreamsToBigQuery (#2281): Google's
// Bigtable_Change_Streams_to_BigQuery (templates/provided/cloud-bigtable-
// change-streams-to-bigquery), launched through LaunchFlexTemplate at
// Google's path, writes each change of the table as a row of its changelog
// table in bigQueryDataset, which it creates (TABLE_changelog): row_key,
// mod_type, column_family, column and value among its columns. The job
// reads until it is drained, and a drain ends it DRAINED.
func TestDataflowProvidedBigtableChangeStreamsToBigQuery(t *testing.T) {
	h, _, c := dataflowEnv(t)
	h.Endpoint(EnvStorage)
	h.Endpoint(EnvBigtable)
	bq, project := bigqueryClient(t, h)
	sc := storageClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	defer cancel()
	suffix := fmt.Sprint(time.Now().UnixNano() % 1e6)
	bucket := fmt.Sprintf("%s-dataflow-btcsbq-%s", project, suffix)
	dataflowBucket(t, ctx, sc, project, bucket)
	ds := "provided_btcs_" + suffix
	if err := bq.Dataset(ds).Create(ctx, nil); err != nil {
		t.Fatal(err)
	}
	cs := newBigtableChangeStream(t, ctx, h, project, suffix)
	p := cs.params()
	p["bigQueryDataset"] = ds
	p["dlqDirectory"] = "gs://" + bucket + "/dlq/"
	id := launchProvidedFlex(t, ctx, c, project, "Bigtable_Change_Streams_to_BigQuery", "provided-btcs-bq-"+suffix, "gs://"+bucket+"/tmp", p)
	cancelOnFailure(t, c, project, id)
	streamingRunning(t, ctx, c, project, "Bigtable_Change_Streams_to_BigQuery", id)
	running := time.Now()
	rows := func() []string {
		it, err := bq.Query("SELECT row_key, mod_type, column_family, `column`, IFNULL(value, '') FROM `" + project + "." + ds + ".fruit_changelog`").Read(ctx)
		if err != nil {
			return nil
		}
		var out []string
		for {
			var r []bigquery.Value
			if err := it.Next(&r); errors.Is(err, iterator.Done) {
				break
			} else if err != nil {
				return nil
			}
			out = append(out, changeSummary(fmt.Sprint(r[0]), fmt.Sprint(r[1]), fmt.Sprint(r[2]), fmt.Sprint(r[3]), fmt.Sprint(r[4])))
		}
		return out
	}
	waitSummaries(t, ctx, c, project, id, bigtableFirstChanges, 5*time.Minute, rows)
	cs.later(t, ctx, running)
	waitSummaries(t, ctx, c, project, id, bigtableAllChanges, 3*time.Minute, rows)
	endJob(t, ctx, c, project, id, dataflowpb.JobState_JOB_STATE_DRAINED)
	if got := rows(); len(got) != 4 {
		t.Errorf("after the drain, the changelog table has %v; want each change once", got)
	}
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestDataflowProvidedBigtableChangeStreamsToGCS (#2281): Google's
// Bigtable_Change_Streams_to_Google_Cloud_Storage (templates/provided/
// cloud-bigtable-change-streams-to-cloud-storage) writes each change as a
// line of JSON (outputFileFormat TEXT, schemaOutputFormat CHANGELOG_ENTRY:
// rowKey, modType, columnFamily, column, value) in the windowed text files
// under gcsOutputDirectory.
func TestDataflowProvidedBigtableChangeStreamsToGCS(t *testing.T) {
	h, _, c := dataflowEnv(t)
	h.Endpoint(EnvStorage)
	h.Endpoint(EnvBigtable)
	_, project := bigqueryClient(t, h)
	sc := storageClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	defer cancel()
	suffix := fmt.Sprint(time.Now().UnixNano() % 1e6)
	bucket := fmt.Sprintf("%s-dataflow-btcsgcs-%s", project, suffix)
	dataflowBucket(t, ctx, sc, project, bucket)
	cs := newBigtableChangeStream(t, ctx, h, project, suffix)
	p := cs.params()
	p["gcsOutputDirectory"] = "gs://" + bucket + "/changes/"
	p["outputFileFormat"] = "TEXT"
	p["outputFilenamePrefix"] = "fruit-"
	p["windowDuration"] = "1m"
	p["outputShardsCount"] = "1"
	id := launchProvidedFlex(t, ctx, c, project, "Bigtable_Change_Streams_to_Google_Cloud_Storage", "provided-btcs-gcs-"+suffix, "gs://"+bucket+"/tmp", p)
	cancelOnFailure(t, c, project, id)
	streamingRunning(t, ctx, c, project, "Bigtable_Change_Streams_to_Google_Cloud_Storage", id)
	running := time.Now()
	files := func() []string {
		var out []string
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
				if l == "" {
					continue
				}
				var e struct{ RowKey, ModType, ColumnFamily, Column, Value string }
				if err := json.Unmarshal([]byte(l), &e); err != nil {
					t.Fatalf("a line %q of %s: %v", l, a.Name, err)
				}
				out = append(out, changeSummary(e.RowKey, e.ModType, e.ColumnFamily, e.Column, e.Value))
			}
		}
		return out
	}
	waitSummaries(t, ctx, c, project, id, bigtableFirstChanges, 5*time.Minute, files)
	cs.later(t, ctx, running)
	waitSummaries(t, ctx, c, project, id, bigtableAllChanges, 4*time.Minute, files)
	endJob(t, ctx, c, project, id, dataflowpb.JobState_JOB_STATE_CANCELLED)
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestGcloudDataflowProvidedBigtableChangeStreamsToPubSub (#2281): `gcloud
// dataflow flex-template run` of Google's Bigtable_Change_Streams_to_PubSub
// (templates/provided/cloud-bigtable-change-streams-to-pubsub) publishes
// each change to pubSubTopic as JSON (messageFormat and messageEncoding
// JSON): rowKey, modType, columnFamily, column and value among its fields.
// A message carries its change's value, so a DeleteCells change, which has
// none, is not published.
func TestGcloudDataflowProvidedBigtableChangeStreamsToPubSub(t *testing.T) {
	h, _, c := dataflowEnv(t)
	h.Endpoint(EnvStorage)
	h.Endpoint(EnvBigtable)
	h.Endpoint(EnvPubSub)
	_, project := bigqueryClient(t, h)
	sc := storageClient(t, h)
	ps := pubsubClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	defer cancel()
	suffix := fmt.Sprint(time.Now().UnixNano() % 1e6)
	bucket := fmt.Sprintf("%s-dataflow-btcsps-%s", project, suffix)
	dataflowBucket(t, ctx, sc, project, bucket)
	topic := "provided-btcs-" + suffix
	sub := fmt.Sprintf("projects/%s/subscriptions/provided-btcs-%s", project, suffix)
	if _, err := ps.TopicAdminClient.CreateTopic(ctx, &pubsubpb.Topic{Name: "projects/" + project + "/topics/" + topic}); err != nil {
		t.Fatal(err)
	}
	if _, err := ps.SubscriptionAdminClient.CreateSubscription(ctx, &pubsubpb.Subscription{Name: sub, Topic: "projects/" + project + "/topics/" + topic}); err != nil {
		t.Fatal(err)
	}
	cs := newBigtableChangeStream(t, ctx, h, project, suffix)
	p := cs.params()
	p["pubSubTopic"] = topic
	p["messageFormat"] = "JSON"
	p["messageEncoding"] = "JSON"
	var kv []string
	for k, v := range p {
		kv = append(kv, k+"="+v)
	}
	sort.Strings(kv)
	gc := gcloudDataflow(t, h, project)
	out, err := gc("dataflow", "flex-template", "run", "provided-btcs-ps-"+suffix, "--region=us-central1",
		"--template-file-gcs-location=gs://dataflow-templates-us-central1/latest/flex/Bigtable_Change_Streams_to_PubSub",
		"--temp-location=gs://"+bucket+"/tmp", "--parameters=^;^"+strings.Join(kv, ";"), "--format=value(job.id)")
	id := strings.TrimSpace(out)
	if err != nil || id == "" || strings.ContainsAny(id, " \n") {
		t.Fatalf("flex-template run: %v\n%s", err, out)
	}
	cancelOnFailure(t, c, project, id)
	streamingRunning(t, ctx, c, project, "Bigtable_Change_Streams_to_PubSub", id)
	running := time.Now()
	var got []string
	messages := func() []string {
		for _, m := range pullAll(t, ctx, ps, sub, 1, 3*time.Second) {
			var e struct {
				RowKey       string `json:"rowKey"`
				ModType      string `json:"modType"`
				ColumnFamily string `json:"columnFamily"`
				Column       string `json:"column"`
				Value        string `json:"value"`
			}
			if err := json.Unmarshal([]byte(m), &e); err != nil {
				t.Fatalf("a message %q: %v", m, err)
			}
			got = append(got, changeSummary(e.RowKey, e.ModType, e.ColumnFamily, e.Column, e.Value))
		}
		return append([]string(nil), got...)
	}
	waitSummaries(t, ctx, c, project, id, bigtableFirstChanges, 5*time.Minute, messages)
	cs.later(t, ctx, running)
	// A message carries its change's value (stripValues false), and a
	// DeleteCells change has none, so the template does not publish kiwi's
	// delete (PubSubUtils.mapChangeJsonStringToPubSubMessageAsJson throws
	// InvalidModException for it).
	waitSummaries(t, ctx, c, project, id, bigtableSetChanges, 3*time.Minute, messages)
	endJob(t, ctx, c, project, id, dataflowpb.JobState_JOB_STATE_CANCELLED)
}
