//go:build compat

package compat

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	aiplatform "cloud.google.com/go/aiplatform/apiv1"
	"cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
	"cloud.google.com/go/bigtable"
	"cloud.google.com/go/dataflow/apiv1beta3/dataflowpb"

	"github.com/cloudburrow/cloudburrow/internal/localclient"
)

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate, google.cloud.aiplatform.v1.IndexService/UpsertDatapoints, google.cloud.aiplatform.v1.IndexService/RemoveDatapoints
//
// TestDataflowProvidedBigtableChangeStreamsToVectorSearch (#2569): Google's
// Bigtable_Change_Streams_to_Vector_Search Flex Template (module
// v2/googlecloud-to-googlecloud, templates/provided/bigtable-change-streams-
// to-vector-search), launched through LaunchFlexTemplate at Google's path,
// reads a Bigtable table's change stream and writes each row's change into
// an Agent Platform Vector Search STREAM_UPDATE index of the instance. The
// index is named as the template wants it, by project number
// (projects/NUMBER/locations/us-central1/indexes/ID); the workers'
// IndexServiceClient dials us-central1-aiplatform.googleapis.com:443, which
// the job's relay answers with the instance's Agent Platform endpoint.
// Each row's cf:embedding (big-endian float32s, embeddingByteSize 4) is
// the datapoint's vector, cf:color an allow restrict (color), cf:price an
// int numeric restrict (price, a big-endian int32) and cf:tag its crowding
// tag; a deleted row (a DeleteFamily of cf in the change stream) is
// removed from the index. The datapoints are read back with the official
// Go client (ReadIndexDatapoints of the index deployed to a public
// endpoint).
func TestDataflowProvidedBigtableChangeStreamsToVectorSearch(t *testing.T) {
	h, _, c := dataflowEnv(t)
	h.Endpoint(EnvStorage)
	h.Endpoint(EnvBigtable)
	endpoint := runShardEndpoint(h, envRunLocalAI, EnvPrediction)
	_, project := bigqueryClient(t, h)
	sc := storageClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	defer cancel()
	suffix := fmt.Sprint(time.Now().UnixNano() % 1e6)
	bucket := fmt.Sprintf("%s-dataflow-btvs-%s", project, suffix)
	dataflowBucket(t, ctx, sc, project, bucket)

	// The STREAM_UPDATE index, deployed to a public endpoint.
	opts := vertexOpts(endpoint)
	ic, err := aiplatform.NewIndexClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer ic.Close()
	ec, err := aiplatform.NewIndexEndpointClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer ec.Close()
	mc, err := aiplatform.NewMatchClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer mc.Close()
	parent := "projects/" + project + "/locations/us-central1"
	op, err := ic.CreateIndex(ctx, &aiplatformpb.CreateIndexRequest{Parent: parent, Index: &aiplatformpb.Index{
		DisplayName: "btvs-" + suffix, IndexUpdateMethod: aiplatformpb.Index_STREAM_UPDATE,
		Metadata: vsMetadata(t, map[string]any{"config": map[string]any{"dimensions": 3, "distanceMeasureType": "SQUARED_L2_DISTANCE",
			"algorithmConfig": map[string]any{"bruteForceConfig": map[string]any{}}}})}})
	if err != nil {
		t.Fatalf("CreateIndex: %v", err)
	}
	ix, err := op.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateIndex's operation: %v", err)
	}
	defer func() {
		if op, err := ic.DeleteIndex(context.Background(), &aiplatformpb.DeleteIndexRequest{Name: ix.GetName()}); err == nil {
			_ = op.Wait(context.Background())
		}
	}()
	eop, err := ec.CreateIndexEndpoint(ctx, &aiplatformpb.CreateIndexEndpointRequest{Parent: parent, IndexEndpoint: &aiplatformpb.IndexEndpoint{
		DisplayName: "btvs-ep-" + suffix, PublicEndpointEnabled: true}})
	if err != nil {
		t.Fatalf("CreateIndexEndpoint: %v", err)
	}
	ep, err := eop.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateIndexEndpoint's operation: %v", err)
	}
	deployed := "btvs_" + suffix
	defer func() {
		if op, err := ec.UndeployIndex(context.Background(), &aiplatformpb.UndeployIndexRequest{IndexEndpoint: ep.GetName(), DeployedIndexId: deployed}); err == nil {
			_, _ = op.Wait(context.Background())
		}
		if op, err := ec.DeleteIndexEndpoint(context.Background(), &aiplatformpb.DeleteIndexEndpointRequest{Name: ep.GetName()}); err == nil {
			_ = op.Wait(context.Background())
		}
	}()
	dop, err := ec.DeployIndex(ctx, &aiplatformpb.DeployIndexRequest{IndexEndpoint: ep.GetName(),
		DeployedIndex: &aiplatformpb.DeployedIndex{Id: deployed, Index: ix.GetName()}})
	if err != nil {
		t.Fatalf("DeployIndex: %v", err)
	}
	if _, err := dop.Wait(ctx); err != nil {
		t.Fatalf("DeployIndex's operation: %v", err)
	}
	_, indexID, _ := strings.Cut(ix.GetName(), "/indexes/")
	indexByNumber := fmt.Sprintf("projects/%s/locations/us-central1/indexes/%s", projectNumber(t, h, project), indexID)

	// The table, its change stream and the app profile the template wants.
	bt := newVectorChangeStream(t, ctx, h, project, suffix)
	bt.put(t, ctx, "apple", []float32{1, 0, 0}, "red", 3, "fruit")
	bt.put(t, ctx, "kiwi", []float32{0, 1, 0}, "green", 2, "fruit")

	id := launchProvidedFlex(t, ctx, c, project, "Bigtable_Change_Streams_to_Vector_Search", "provided-btvs-"+suffix, "gs://"+bucket+"/tmp",
		map[string]string{"bigtableReadInstanceId": bt.instance, "bigtableReadTableId": bt.table, "bigtableReadProjectId": project,
			"bigtableChangeStreamAppProfile": bt.profile, "bigtableChangeStreamStartTimestamp": bt.start.UTC().Format(time.RFC3339Nano),
			"embeddingColumn": "cf:embedding", "embeddingByteSize": "4", "crowdingTagColumn": "cf:tag",
			"allowRestrictsMappings": "cf:color->color", "intNumericRestrictsMappings": "cf:price->price",
			"upsertMaxBatchSize": "10", "upsertMaxBufferDuration": "5s", "deleteMaxBatchSize": "10", "deleteMaxBufferDuration": "5s",
			"vectorSearchIndex": indexByNumber, "dlqDirectory": "gs://" + bucket + "/dlq/"})
	cancelOnFailure(t, c, project, id)
	streamingRunning(t, ctx, c, project, "Bigtable_Change_Streams_to_Vector_Search", id)
	running := time.Now()

	points := func() []string {
		resp, err := mc.ReadIndexDatapoints(ctx, &aiplatformpb.ReadIndexDatapointsRequest{IndexEndpoint: ep.GetName(), DeployedIndexId: deployed,
			Ids: []string{"apple", "kiwi", "plum"}})
		if err != nil {
			return []string{err.Error()}
		}
		var out []string
		for _, dp := range resp.GetDatapoints() {
			out = append(out, datapointSummary(dp))
		}
		return out
	}
	const (
		apple = "apple [1 0 0] color=red price=3 tag=fruit"
		kiwi  = "kiwi [0 1 0] color=green price=2 tag=fruit"
		plum  = "plum [0 0 1] color=purple price=5 tag=stone"
	)
	waitSummaries(t, ctx, c, project, id, apple+","+kiwi, 5*time.Minute, points)

	// Past the change stream reader's 15 s deadline twice over: plum is
	// written and kiwi's row deleted, which the change stream carries as a
	// DeleteFamily of each family; one of the embedding column's family
	// removes the datapoint. (A DeleteCells of the embedding column alone
	// does not: the template compares FAMILY + ":" + the qualifier's
	// ByteString.toString(), "<ByteString@... contents=...>", with
	// embeddingColumn, which never matches, on Google as here:
	// ChangeStreamMutationToDatapointOperationFn at 2026-11-18-00_RC00.)
	if d := time.Until(running.Add(40 * time.Second)); d > 0 {
		time.Sleep(d)
	}
	bt.put(t, ctx, "plum", []float32{0, 0, 1}, "purple", 5, "stone")
	m := bigtable.NewMutation()
	m.DeleteRow()
	if err := bt.client.Open(bt.table).Apply(ctx, "kiwi", m); err != nil {
		t.Fatalf("Apply(kiwi delete): %v", err)
	}
	waitSummaries(t, ctx, c, project, id, apple+","+plum, 3*time.Minute, points)
	endJob(t, ctx, c, project, id, dataflowpb.JobState_JOB_STATE_CANCELLED)
}

// datapointSummary is "ID [VECTOR] color=ALLOW price=INT tag=CROWDING".
func datapointSummary(dp *aiplatformpb.IndexDatapoint) string {
	var colors, prices []string
	for _, r := range dp.GetRestricts() {
		if r.GetNamespace() == "color" {
			colors = append(colors, r.GetAllowList()...)
		}
	}
	for _, r := range dp.GetNumericRestricts() {
		if r.GetNamespace() == "price" {
			prices = append(prices, fmt.Sprint(r.GetValueInt()))
		}
	}
	sort.Strings(colors)
	return fmt.Sprintf("%s %v color=%s price=%s tag=%s", dp.GetDatapointId(), dp.GetFeatureVector(), strings.Join(colors, "|"),
		strings.Join(prices, "|"), dp.GetCrowdingTag().GetCrowdingAttribute())
}

// vectorChangeStream is a Bigtable instance of its own with a table
// (items, family cf) whose change stream is enabled, and an app profile
// (changes) of single-cluster routing allowing single-row transactions,
// as the template requires.
type vectorChangeStream struct {
	instance, table, profile string
	start                    time.Time
	client                   *bigtable.Client
}

func newVectorChangeStream(t *testing.T, ctx context.Context, h *Harness, project, suffix string) vectorChangeStream {
	t.Helper()
	t.Setenv("BIGTABLE_EMULATOR_HOST", h.Endpoint(EnvBigtable))
	iac, err := bigtable.NewInstanceAdminClient(ctx, project, instanceConn(t, os.Getenv("BIGTABLE_EMULATOR_HOST")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = iac.Close() })
	vs := vectorChangeStream{instance: "btvs-" + suffix, table: "items", profile: "changes"}
	cluster := vs.instance + "-c1"
	if err := iac.CreateInstance(ctx, &bigtable.InstanceConf{InstanceId: vs.instance, DisplayName: "Vector changes " + suffix,
		ClusterId: cluster, Zone: "us-central1-b", NumNodes: 1}); err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}
	t.Cleanup(func() { _ = iac.DeleteInstance(context.Background(), vs.instance) })
	if _, err := iac.CreateAppProfile(ctx, bigtable.ProfileConf{InstanceID: vs.instance, ProfileID: vs.profile,
		RoutingConfig: &bigtable.SingleClusterRoutingConfig{ClusterID: cluster, AllowTransactionalWrites: true}}); err != nil {
		t.Fatalf("CreateAppProfile: %v", err)
	}
	admin, err := bigtable.NewAdminClient(ctx, project, vs.instance, instanceConn(t, os.Getenv("BIGTABLE_EMULATOR_HOST")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	if err := admin.CreateTableFromConf(ctx, &bigtable.TableConf{TableID: vs.table, ChangeStreamRetention: 24 * time.Hour,
		Families: map[string]bigtable.GCPolicy{"cf": bigtable.NoGcPolicy()}}); err != nil {
		t.Fatalf("CreateTable with a change stream: %v", err)
	}
	if vs.client, err = localclient.Bigtable(ctx, project, vs.instance, instanceConn(t, os.Getenv("BIGTABLE_EMULATOR_HOST"))); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = vs.client.Close() })
	vs.start = time.Now().Add(-time.Second)
	return vs
}

// put writes row's embedding, color, price and crowding tag in one
// mutation: the template makes one datapoint of each change.
func (vs vectorChangeStream) put(t *testing.T, ctx context.Context, row string, vec []float32, color string, price int32, tag string) {
	t.Helper()
	emb := make([]byte, 4*len(vec))
	for i, f := range vec {
		binary.BigEndian.PutUint32(emb[4*i:], math.Float32bits(f))
	}
	p := make([]byte, 4)
	binary.BigEndian.PutUint32(p, uint32(price))
	ts := bigtable.Now()
	m := bigtable.NewMutation()
	m.Set("cf", "embedding", ts, emb)
	m.Set("cf", "color", ts, []byte(color))
	m.Set("cf", "price", ts, p)
	m.Set("cf", "tag", ts, []byte(tag))
	if err := vs.client.Open(vs.table).Apply(ctx, row, m); err != nil {
		t.Fatalf("Apply(%s): %v", row, err)
	}
}
