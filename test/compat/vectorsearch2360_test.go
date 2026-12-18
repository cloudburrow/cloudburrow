//go:build compat

package compat

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	aiplatform "cloud.google.com/go/aiplatform/apiv1"
	"cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
	aiplatformbeta "cloud.google.com/go/aiplatform/apiv1beta1"
	betapb "cloud.google.com/go/aiplatform/apiv1beta1/aiplatformpb"
	"github.com/google/uuid"
	"github.com/linkedin/goavro/v2"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/cloudburrow/cloudburrow/internal/resource"
)

func vsIDsOf(nn *aiplatformpb.FindNeighborsResponse_NearestNeighbors) []string {
	var out []string
	for _, n := range nn.GetNeighbors() {
		out = append(out, n.GetDatapoint().GetDatapointId())
	}
	return out
}

func vsAvro(t *testing.T, records []map[string]any) string {
	t.Helper()
	schema := `{"type":"record","name":"FeatureVector","fields":[{"name":"id","type":"string"},{"name":"embedding","type":{"type":"array","items":"float"}},` +
		`{"name":"restricts","type":["null",{"type":"array","items":{"type":"record","name":"Restrict","fields":[{"name":"namespace","type":"string"},` +
		`{"name":"allow","type":["null",{"type":"array","items":"string"}]},{"name":"deny","type":["null",{"type":"array","items":"string"}]}]}}]},` +
		`{"name":"crowding_tag","type":["null","string"]}]}`
	var buf bytes.Buffer
	w, err := goavro.NewOCFWriter(goavro.OCFConfig{W: &buf, Schema: schema})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Append(records); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

func vsMetadata(t *testing.T, m map[string]any) *structpb.Value {
	t.Helper()
	v, err := structpb.NewValue(m)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// covers: google.cloud.aiplatform.v1.IndexService/CreateIndex, google.cloud.aiplatform.v1.IndexService/GetIndex, google.cloud.aiplatform.v1.IndexService/ListIndexes, google.cloud.aiplatform.v1.IndexService/UpdateIndex, google.cloud.aiplatform.v1.IndexService/DeleteIndex, google.cloud.aiplatform.v1.IndexService/UpsertDatapoints, google.cloud.aiplatform.v1.IndexService/RemoveDatapoints, google.cloud.aiplatform.v1.IndexEndpointService/CreateIndexEndpoint, google.cloud.aiplatform.v1.IndexEndpointService/GetIndexEndpoint, google.cloud.aiplatform.v1.IndexEndpointService/ListIndexEndpoints, google.cloud.aiplatform.v1.IndexEndpointService/UpdateIndexEndpoint, google.cloud.aiplatform.v1.IndexEndpointService/DeleteIndexEndpoint, google.cloud.aiplatform.v1.IndexEndpointService/DeployIndex, google.cloud.aiplatform.v1.IndexEndpointService/UndeployIndex, google.cloud.aiplatform.v1.IndexEndpointService/MutateDeployedIndex, google.cloud.aiplatform.v1.MatchService/FindNeighbors, google.cloud.aiplatform.v1.MatchService/ReadIndexDatapoints, google.cloud.aiplatform.v1beta1.MatchService/FindNeighbors, google.cloud.aiplatform.v1beta1.MatchService/ReadIndexDatapoints
//
// TestVectorSearch (#2360), with the official Go clients: a tree-AH batch
// index is built from a Cloud Storage folder of JSON, CSV and Avro files
// (one invalid record counted, not imported), deployed to a public index
// endpoint (its publicEndpointDomainName in Google's form), and searched:
// the exact nearest neighbours, a namespace allow and deny, a numeric
// restrict, crowding, a query by datapoint ID, ReadIndexDatapoints, and
// v1beta1's MatchService as the Python SDK calls it. An update with a
// delete folder removes and adds datapoints; the deployed index's
// resources and the endpoint's display name change. A streaming brute-force
// index takes UpsertDatapoints (dense, sparse, restricts) and
// RemoveDatapoints, searched at once, with a hybrid query. The documented
// refusals hold.
func TestVectorSearch(t *testing.T) {
	h := New(t)
	endpoint := runShardEndpoint(h, envRunLocalAI, EnvPrediction)
	shardEndpoint(h, "CLOUDBURROW_TEST_RUN_STORAGE", EnvStorage)
	gcs := dataformStorage(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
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
	parent := runParent(h)
	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
	bucket := "vs-" + suffix
	dataformBucket(ctx, t, gcs, h.Project(), bucket)
	dsPutObject(t, ctx, gcs, bucket, "emb/a.json", ""+
		`{"id": "red-1", "embedding": [1, 0, 0], "restricts": [{"namespace": "color", "allow": ["red"]}], "crowding_tag": "shirts"}`+"\n"+
		`{"id": "red-2", "embedding": [0.9, 0.1, 0], "restricts": [{"namespace": "color", "allow": ["red"]}], "crowding_tag": "shirts",`+
		` "numeric_restricts": [{"namespace": "price", "value_int": 30}]}`+"\n"+
		`{"id": "bad", "embedding": [1, 0]}`+"\n")
	dsPutObject(t, ctx, gcs, bucket, "emb/b.csv", "blue-1,0.8,0.2,0,color=blue,#price=5i,crowding_tag=hats\n")
	dsPutObject(t, ctx, gcs, bucket, "emb/c.avro", vsAvro(t, []map[string]any{{"id": "green-1", "embedding": []float32{0, 1, 0},
		"restricts":    goavro.Union("array", []any{map[string]any{"namespace": "color", "allow": goavro.Union("array", []any{"green"}), "deny": nil}}),
		"crowding_tag": goavro.Union("string", "socks")}}))

	// A tree-AH batch index from the folder.
	op, err := ic.CreateIndex(ctx, &aiplatformpb.CreateIndexRequest{Parent: parent, Index: &aiplatformpb.Index{
		DisplayName: "compat-vs-" + suffix, Description: "products", Labels: map[string]string{"compat": "t2360"},
		Metadata: vsMetadata(t, map[string]any{"contentsDeltaUri": "gs://" + bucket + "/emb", "config": map[string]any{
			"dimensions": 3, "approximateNeighborsCount": 10, "distanceMeasureType": "DOT_PRODUCT_DISTANCE", "shardSize": "SHARD_SIZE_SMALL",
			"algorithmConfig": map[string]any{"treeAhConfig": map[string]any{"leafNodeEmbeddingCount": 500, "leafNodesToSearchPercent": 10}}}})}})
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
	if meta, err := op.Metadata(); err != nil {
		t.Errorf("CreateIndex's metadata: %v", err)
	} else {
		var valid, invalid int64
		for _, s := range meta.GetNearestNeighborSearchOperationMetadata().GetContentValidationStats() {
			valid += s.GetValidRecordCount()
			invalid += s.GetInvalidRecordCount()
		}
		if valid != 4 || invalid != 1 {
			t.Errorf("content validation stats: %d valid, %d invalid, want 4 and 1", valid, invalid)
		}
	}
	if !strings.HasPrefix(ix.GetName(), parent+"/indexes/") || ix.GetIndexStats().GetVectorsCount() != 4 ||
		ix.GetIndexUpdateMethod() != aiplatformpb.Index_BATCH_UPDATE || ix.GetMetadataSchemaUri() == "" {
		t.Errorf("the index = %v", ix)
	}
	found := false
	for it := ic.ListIndexes(ctx, &aiplatformpb.ListIndexesRequest{Parent: parent, Filter: `labels.compat="t2360"`}); ; {
		x, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatalf("ListIndexes: %v", err)
		}
		found = found || x.GetName() == ix.GetName()
	}
	if !found {
		t.Errorf("ListIndexes does not list %s", ix.GetName())
	}
	if _, err := ic.CreateIndex(ctx, &aiplatformpb.CreateIndexRequest{Parent: parent, Index: &aiplatformpb.Index{DisplayName: "bad",
		Metadata: vsMetadata(t, map[string]any{"config": map[string]any{"dimensions": 3, "algorithmConfig": map[string]any{"treeAhConfig": map[string]any{}}}})}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("a tree-AH index without approximateNeighborsCount = %v, want InvalidArgument", err)
	}

	// A public endpoint; one both public and on a network is refused
	// (the private ones are TestVectorSearchPrivateEndpointsFromAVM's).
	for name, e := range map[string]*aiplatformpb.IndexEndpoint{
		"public and VPC": {DisplayName: "vpc", PublicEndpointEnabled: true, Network: "projects/1/global/networks/default"},
		"VPC and PSC": {DisplayName: "psc", Network: "projects/1/global/networks/default",
			PrivateServiceConnectConfig: &aiplatformpb.PrivateServiceConnectConfig{EnablePrivateServiceConnect: true}},
	} {
		if _, err := ec.CreateIndexEndpoint(ctx, &aiplatformpb.CreateIndexEndpointRequest{Parent: parent, IndexEndpoint: e}); status.Code(err) != codes.InvalidArgument {
			t.Errorf("a %s index endpoint = %v, want InvalidArgument", name, err)
		}
	}
	eop, err := ec.CreateIndexEndpoint(ctx, &aiplatformpb.CreateIndexEndpointRequest{Parent: parent, IndexEndpoint: &aiplatformpb.IndexEndpoint{
		DisplayName: "compat-vs-ep-" + suffix, PublicEndpointEnabled: true}})
	if err != nil {
		t.Fatalf("CreateIndexEndpoint: %v", err)
	}
	ep, err := eop.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateIndexEndpoint's operation: %v", err)
	}
	defer func() {
		if op, err := ec.DeleteIndexEndpoint(context.Background(), &aiplatformpb.DeleteIndexEndpointRequest{Name: ep.GetName()}); err == nil {
			_ = op.Wait(context.Background())
		}
	}()
	if d := ep.GetPublicEndpointDomainName(); !strings.HasSuffix(d, ".us-central1-"+fmt.Sprint(resource.ProjectNumber(h.Project()))+".vdb.vertexai.goog") {
		t.Errorf("publicEndpointDomainName = %q", d)
	}
	deployedID := "compat_vs_" + suffix
	dop, err := ec.DeployIndex(ctx, &aiplatformpb.DeployIndexRequest{IndexEndpoint: ep.GetName(), DeployedIndex: &aiplatformpb.DeployedIndex{
		Id: deployedID, Index: ix.GetName(), DisplayName: "products"}})
	if err != nil {
		t.Fatalf("DeployIndex: %v", err)
	}
	if _, err := dop.Wait(ctx); err != nil {
		t.Fatalf("DeployIndex's operation: %v", err)
	}
	if _, err := ec.DeployIndex(ctx, &aiplatformpb.DeployIndexRequest{IndexEndpoint: ep.GetName(), DeployedIndex: &aiplatformpb.DeployedIndex{
		Id: "9" + deployedID, Index: ix.GetName()}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("a deployed index ID starting with a digit = %v, want InvalidArgument", err)
	}
	if _, err := ic.DeleteIndex(ctx, &aiplatformpb.DeleteIndexRequest{Name: ix.GetName()}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("deleting a deployed index = %v, want FailedPrecondition", err)
	}
	got, err := ec.GetIndexEndpoint(ctx, &aiplatformpb.GetIndexEndpointRequest{Name: ep.GetName()})
	if err != nil || len(got.GetDeployedIndexes()) != 1 || got.GetDeployedIndexes()[0].GetAutomaticResources().GetMinReplicaCount() != 2 {
		t.Errorf("GetIndexEndpoint = %v %v", got, err)
	}

	find := func(q *aiplatformpb.FindNeighborsRequest_Query) []string {
		t.Helper()
		resp, err := mc.FindNeighbors(ctx, &aiplatformpb.FindNeighborsRequest{IndexEndpoint: ep.GetName(), DeployedIndexId: deployedID,
			Queries: []*aiplatformpb.FindNeighborsRequest_Query{q}})
		if err != nil {
			t.Fatalf("FindNeighbors: %v", err)
		}
		return vsIDsOf(resp.GetNearestNeighbors()[0])
	}
	query := func() *aiplatformpb.FindNeighborsRequest_Query {
		return &aiplatformpb.FindNeighborsRequest_Query{NeighborCount: 10, Datapoint: &aiplatformpb.IndexDatapoint{DatapointId: "q", FeatureVector: []float32{1, 0, 0}}}
	}
	want := func(what string, got []string, ids ...string) {
		t.Helper()
		if strings.Join(got, ",") != strings.Join(ids, ",") {
			t.Errorf("%s = %v, want %v", what, got, ids)
		}
	}
	want("nearest to [1 0 0]", find(query()), "red-1", "red-2", "blue-1", "green-1")
	q := query()
	q.Datapoint.Restricts = []*aiplatformpb.IndexDatapoint_Restriction{{Namespace: "color", AllowList: []string{"red", "green"}}}
	want("color red or green", find(q), "red-1", "red-2", "green-1")
	q = query()
	q.Datapoint.Restricts = []*aiplatformpb.IndexDatapoint_Restriction{{Namespace: "color", DenyList: []string{"red"}}}
	want("color not red", find(q), "blue-1", "green-1")
	q = query()
	q.Datapoint.NumericRestricts = []*aiplatformpb.IndexDatapoint_NumericRestriction{{Namespace: "price",
		Value: &aiplatformpb.IndexDatapoint_NumericRestriction_ValueInt{ValueInt: 10}, Op: aiplatformpb.IndexDatapoint_NumericRestriction_GREATER}}
	want("price > 10", find(q), "red-2")
	q = query()
	q.PerCrowdingAttributeNeighborCount = 1
	want("one per crowding tag", find(q), "red-1", "blue-1", "green-1")
	want("near green-1 by ID", find(&aiplatformpb.FindNeighborsRequest_Query{NeighborCount: 1, Datapoint: &aiplatformpb.IndexDatapoint{DatapointId: "green-1"}}), "green-1")
	if _, err := mc.FindNeighbors(ctx, &aiplatformpb.FindNeighborsRequest{IndexEndpoint: ep.GetName(), DeployedIndexId: deployedID,
		Queries: []*aiplatformpb.FindNeighborsRequest_Query{{Datapoint: &aiplatformpb.IndexDatapoint{FeatureVector: []float32{1, 0}}}}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("a 2-dimensional query of a 3-dimensional index = %v, want InvalidArgument", err)
	}
	full, err := mc.FindNeighbors(ctx, &aiplatformpb.FindNeighborsRequest{IndexEndpoint: ep.GetName(), DeployedIndexId: deployedID, ReturnFullDatapoint: true,
		Queries: []*aiplatformpb.FindNeighborsRequest_Query{{NeighborCount: 1, Datapoint: &aiplatformpb.IndexDatapoint{FeatureVector: []float32{0, 1, 0}}}}})
	if err != nil || len(full.GetNearestNeighbors()[0].GetNeighbors()) != 1 {
		t.Fatalf("return_full_datapoint: %v %v", full, err)
	}
	if n := full.GetNearestNeighbors()[0].GetNeighbors()[0]; n.GetDistance() != 1 || len(n.GetDatapoint().GetFeatureVector()) != 3 ||
		n.GetDatapoint().GetCrowdingTag().GetCrowdingAttribute() != "socks" {
		t.Errorf("the full datapoint = %v", n)
	}
	rd, err := mc.ReadIndexDatapoints(ctx, &aiplatformpb.ReadIndexDatapointsRequest{IndexEndpoint: ep.GetName(), DeployedIndexId: deployedID,
		Ids: []string{"blue-1", "missing"}})
	if err != nil || len(rd.GetDatapoints()) != 1 || rd.GetDatapoints()[0].GetNumericRestricts()[0].GetValueInt() != 5 {
		t.Errorf("ReadIndexDatapoints = %v %v", rd, err)
	}

	// v1beta1's MatchService, which the Python SDK queries.
	bc, err := aiplatformbeta.NewMatchClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer bc.Close()
	bresp, err := bc.FindNeighbors(ctx, &betapb.FindNeighborsRequest{IndexEndpoint: ep.GetName(), DeployedIndexId: deployedID,
		Queries: []*betapb.FindNeighborsRequest_Query{{NeighborCount: 1, Datapoint: &betapb.IndexDatapoint{FeatureVector: []float32{0.8, 0.2, 0}}}}})
	if err != nil || len(bresp.GetNearestNeighbors()) != 1 || bresp.GetNearestNeighbors()[0].GetNeighbors()[0].GetDatapoint().GetDatapointId() != "red-1" {
		t.Errorf("v1beta1 FindNeighbors = %v %v", bresp, err)
	}
	if br, err := bc.ReadIndexDatapoints(ctx, &betapb.ReadIndexDatapointsRequest{IndexEndpoint: ep.GetName(), DeployedIndexId: deployedID,
		Ids: []string{"red-1"}}); err != nil || len(br.GetDatapoints()) != 1 {
		t.Errorf("v1beta1 ReadIndexDatapoints = %v %v", br, err)
	}

	// An update: a delete folder and a new datapoint.
	dsPutObject(t, ctx, gcs, bucket, "up/new.json", `{"id": "red-3", "embedding": [2, 0, 0], "restricts": [{"namespace": "color", "allow": ["red"]}]}`+"\n")
	dsPutObject(t, ctx, gcs, bucket, "up/delete/gone.txt", "red-1\nred-2\n")
	uop, err := ic.UpdateIndex(ctx, &aiplatformpb.UpdateIndexRequest{Index: &aiplatformpb.Index{Name: ix.GetName(),
		Metadata: vsMetadata(t, map[string]any{"contentsDeltaUri": "gs://" + bucket + "/up"})}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"metadata"}}})
	if err != nil {
		t.Fatalf("UpdateIndex: %v", err)
	}
	if ix2, err := uop.Wait(ctx); err != nil || ix2.GetIndexStats().GetVectorsCount() != 3 {
		t.Fatalf("UpdateIndex's operation: %v, %d vectors (want 3)", err, ix2.GetIndexStats().GetVectorsCount())
	}
	want("after the update", find(query()), "red-3", "blue-1", "green-1")
	if _, err := ic.UpsertDatapoints(ctx, &aiplatformpb.UpsertDatapointsRequest{Index: ix.GetName(),
		Datapoints: []*aiplatformpb.IndexDatapoint{{DatapointId: "x", FeatureVector: []float32{1, 1, 1}}}}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("UpsertDatapoints on a batch index = %v, want FailedPrecondition", err)
	}
	lop, err := ic.UpdateIndex(ctx, &aiplatformpb.UpdateIndexRequest{Index: &aiplatformpb.Index{Name: ix.GetName(), DisplayName: "renamed-" + suffix},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"display_name"}}})
	if err != nil {
		t.Fatal(err)
	}
	if ix3, err := lop.Wait(ctx); err != nil || ix3.GetDisplayName() != "renamed-"+suffix {
		t.Errorf("renaming the index: %v %v", ix3.GetDisplayName(), err)
	}

	// The deployment's resources and the endpoint's name change.
	mop, err := ec.MutateDeployedIndex(ctx, &aiplatformpb.MutateDeployedIndexRequest{IndexEndpoint: ep.GetName(), DeployedIndex: &aiplatformpb.DeployedIndex{
		Id: deployedID, AutomaticResources: &aiplatformpb.AutomaticResources{MinReplicaCount: 3, MaxReplicaCount: 5}}})
	if err != nil {
		t.Fatalf("MutateDeployedIndex: %v", err)
	}
	if d, err := mop.Wait(ctx); err != nil || d.GetDeployedIndex().GetAutomaticResources().GetMaxReplicaCount() != 5 {
		t.Errorf("MutateDeployedIndex's operation: %v %v", d, err)
	}
	if e, err := ec.UpdateIndexEndpoint(ctx, &aiplatformpb.UpdateIndexEndpointRequest{IndexEndpoint: &aiplatformpb.IndexEndpoint{Name: ep.GetName(),
		DisplayName: "renamed-ep"}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"display_name"}}}); err != nil || e.GetDisplayName() != "renamed-ep" {
		t.Errorf("UpdateIndexEndpoint = %v %v", e, err)
	}
	listed := false
	for it := ec.ListIndexEndpoints(ctx, &aiplatformpb.ListIndexEndpointsRequest{Parent: parent}); ; {
		e, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatalf("ListIndexEndpoints: %v", err)
		}
		listed = listed || e.GetName() == ep.GetName()
	}
	if !listed {
		t.Errorf("ListIndexEndpoints does not list %s", ep.GetName())
	}

	// A streaming brute-force index: upserts and removals, searched at once.
	sop, err := ic.CreateIndex(ctx, &aiplatformpb.CreateIndexRequest{Parent: parent, Index: &aiplatformpb.Index{
		DisplayName: "compat-vs-stream-" + suffix, IndexUpdateMethod: aiplatformpb.Index_STREAM_UPDATE,
		Metadata: vsMetadata(t, map[string]any{"config": map[string]any{"dimensions": 2, "distanceMeasureType": "SQUARED_L2_DISTANCE",
			"algorithmConfig": map[string]any{"bruteForceConfig": map[string]any{}}}})}})
	if err != nil {
		t.Fatalf("CreateIndex (streaming): %v", err)
	}
	stream, err := sop.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if op, err := ic.DeleteIndex(context.Background(), &aiplatformpb.DeleteIndexRequest{Name: stream.GetName()}); err == nil {
			_ = op.Wait(context.Background())
		}
	}()
	streamID := "compat_stream_" + suffix
	if dop, err := ec.DeployIndex(ctx, &aiplatformpb.DeployIndexRequest{IndexEndpoint: ep.GetName(), DeployedIndex: &aiplatformpb.DeployedIndex{
		Id: streamID, Index: stream.GetName()}}); err != nil {
		t.Fatal(err)
	} else if _, err := dop.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	sparse := func(dims []int64, vals ...float32) *aiplatformpb.IndexDatapoint_SparseEmbedding {
		return &aiplatformpb.IndexDatapoint_SparseEmbedding{Dimensions: dims, Values: vals}
	}
	if _, err := ic.UpsertDatapoints(ctx, &aiplatformpb.UpsertDatapointsRequest{Index: stream.GetName(), Datapoints: []*aiplatformpb.IndexDatapoint{
		{DatapointId: "a", FeatureVector: []float32{0, 0}, SparseEmbedding: sparse([]int64{7}, 1)},
		{DatapointId: "b", FeatureVector: []float32{1, 1}, SparseEmbedding: sparse([]int64{9}, 1)},
		{DatapointId: "c", FeatureVector: []float32{5, 5}, Restricts: []*aiplatformpb.IndexDatapoint_Restriction{{Namespace: "tier", AllowList: []string{"gold"}}}},
	}}); err != nil {
		t.Fatalf("UpsertDatapoints: %v", err)
	}
	sfind := func(q *aiplatformpb.FindNeighborsRequest_Query) []string {
		t.Helper()
		resp, err := mc.FindNeighbors(ctx, &aiplatformpb.FindNeighborsRequest{IndexEndpoint: ep.GetName(), DeployedIndexId: streamID,
			Queries: []*aiplatformpb.FindNeighborsRequest_Query{q}})
		if err != nil {
			t.Fatalf("FindNeighbors (streaming): %v", err)
		}
		return vsIDsOf(resp.GetNearestNeighbors()[0])
	}
	want("nearest to [0.9 0.9] by squared L2", sfind(&aiplatformpb.FindNeighborsRequest_Query{NeighborCount: 2,
		Datapoint: &aiplatformpb.IndexDatapoint{FeatureVector: []float32{0.9, 0.9}}}), "b", "a")
	want("sparse only (rrf alpha 0)", sfind(&aiplatformpb.FindNeighborsRequest_Query{NeighborCount: 1,
		Ranking:   &aiplatformpb.FindNeighborsRequest_Query_Rrf{Rrf: &aiplatformpb.FindNeighborsRequest_Query_RRF{Alpha: 0}},
		Datapoint: &aiplatformpb.IndexDatapoint{FeatureVector: []float32{0.9, 0.9}, SparseEmbedding: sparse([]int64{7}, 1)}}), "a")
	if _, err := ic.RemoveDatapoints(ctx, &aiplatformpb.RemoveDatapointsRequest{Index: stream.GetName(), DatapointIds: []string{"b"}}); err != nil {
		t.Fatalf("RemoveDatapoints: %v", err)
	}
	want("after removing b", sfind(&aiplatformpb.FindNeighborsRequest_Query{NeighborCount: 2,
		Datapoint: &aiplatformpb.IndexDatapoint{FeatureVector: []float32{0.9, 0.9}}}), "a", "c")
	if _, err := ic.UpdateIndex(ctx, &aiplatformpb.UpdateIndexRequest{Index: &aiplatformpb.Index{Name: stream.GetName(),
		Metadata: vsMetadata(t, map[string]any{"contentsDeltaUri": "gs://" + bucket + "/up"})}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"metadata"}}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("a batch update of a streaming index = %v, want InvalidArgument", err)
	}

	// Undeploy both, then delete.
	for _, id := range []string{deployedID, streamID} {
		uop, err := ec.UndeployIndex(ctx, &aiplatformpb.UndeployIndexRequest{IndexEndpoint: ep.GetName(), DeployedIndexId: id})
		if err != nil {
			t.Fatalf("UndeployIndex %s: %v", id, err)
		}
		if _, err := uop.Wait(ctx); err != nil {
			t.Fatalf("UndeployIndex's operation: %v", err)
		}
	}
	if op, err := ic.DeleteIndex(ctx, &aiplatformpb.DeleteIndexRequest{Name: ix.GetName()}); err != nil {
		t.Errorf("DeleteIndex: %v", err)
	} else if err := op.Wait(ctx); err != nil {
		t.Errorf("DeleteIndex's operation: %v", err)
	}
	if _, err := ic.GetIndex(ctx, &aiplatformpb.GetIndexRequest{Name: ix.GetName()}); status.Code(err) != codes.NotFound {
		t.Errorf("GetIndex after delete = %v, want NotFound", err)
	}
	if op, err := ec.DeleteIndexEndpoint(ctx, &aiplatformpb.DeleteIndexEndpointRequest{Name: ep.GetName()}); err != nil {
		t.Errorf("DeleteIndexEndpoint: %v", err)
	} else if err := op.Wait(ctx); err != nil {
		t.Errorf("DeleteIndexEndpoint's operation: %v", err)
	}
}

// covers: google.cloud.aiplatform.v1.IndexService/CreateIndex, google.cloud.aiplatform.v1.IndexService/GetIndex, google.cloud.aiplatform.v1.IndexService/ListIndexes, google.cloud.aiplatform.v1.IndexService/UpdateIndex, google.cloud.aiplatform.v1.IndexService/DeleteIndex, google.cloud.aiplatform.v1.IndexService/UpsertDatapoints, google.cloud.aiplatform.v1.IndexService/RemoveDatapoints, google.cloud.aiplatform.v1.IndexEndpointService/CreateIndexEndpoint, google.cloud.aiplatform.v1.IndexEndpointService/GetIndexEndpoint, google.cloud.aiplatform.v1.IndexEndpointService/ListIndexEndpoints, google.cloud.aiplatform.v1.IndexEndpointService/DeleteIndexEndpoint, google.cloud.aiplatform.v1.IndexEndpointService/DeployIndex, google.cloud.aiplatform.v1.IndexEndpointService/UndeployIndex
//
// TestGcloudAIVectorSearch (#2360): `gcloud ai indexes create` from a
// metadata file naming a Cloud Storage folder, `list`, `describe` and
// `update` (a new folder); a streaming index's `upsert-datapoints` and
// `remove-datapoints`; `gcloud ai index-endpoints create
// --public-endpoint-enabled`, `deploy-index`, `describe`, `list`,
// `undeploy-index` and `delete`, through the configuration `cloudburrow
// gcloud-setup` writes, with egress to Google blocked.
func TestGcloudAIVectorSearch(t *testing.T) {
	h := New(t)
	// Exported as PREDICTION too, which the gcloud session's aiplatform
	// override reads (the run shard exports RUN_LOCALAI alone).
	endpoint := shardEndpoint(h, envRunLocalAI, EnvPrediction)
	shardEndpoint(h, "CLOUDBURROW_TEST_RUN_STORAGE", EnvStorage)
	gcs := dataformStorage(t, h)
	g := newGcloudSession(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
	bucket := "vs-gcloud-" + suffix
	dataformBucket(ctx, t, gcs, h.Project(), bucket)
	dsPutObject(t, ctx, gcs, bucket, "emb/a.json", `{"id": "1", "embedding": [1, 0]}`+"\n"+`{"id": "2", "embedding": [0, 1]}`+"\n")
	dsPutObject(t, ctx, gcs, bucket, "more/b.json", `{"id": "3", "embedding": [1, 1]}`+"\n")
	dir := t.TempDir()
	file := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	loc := []string{"--region", "us-central1", "--project", g.project, "--quiet"}
	run := func(args ...string) string {
		t.Helper()
		out, err := g.run(nil, append(append([]string{"ai"}, args...), loc...)...)
		if err != nil {
			t.Fatalf("gcloud ai %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return out
	}
	last := func(out string) string {
		f := strings.Fields(strings.TrimSpace(out))
		if len(f) == 0 {
			return ""
		}
		return f[len(f)-1]
	}
	meta := file("meta.json", `{"contentsDeltaUri": "gs://`+bucket+`/emb", "config": {"dimensions": 2, "approximateNeighborsCount": 5, `+
		`"distanceMeasureType": "DOT_PRODUCT_DISTANCE", "algorithmConfig": {"treeAhConfig": {"leafNodeEmbeddingCount": 500}}}}`)
	name := "gcloud-vs-" + suffix
	run("indexes", "create", "--display-name", name, "--metadata-file", meta, "--description", "from gcloud")
	id := last(run("indexes", "list", "--filter", "displayName="+name, "--format", "value(name.basename())"))
	if id == "" {
		t.Fatalf("indexes list does not list %s", name)
	}
	defer g.run(nil, append([]string{"ai", "indexes", "delete", id}, loc...)...)
	if out := run("indexes", "describe", id, "--format", "value(indexStats.vectorsCount,indexUpdateMethod)"); !strings.Contains(out, "2") || !strings.Contains(out, "BATCH_UPDATE") {
		t.Errorf("indexes describe: %s", out)
	}
	run("indexes", "update", id, "--metadata-file", file("update.json", `{"contentsDeltaUri": "gs://`+bucket+`/more"}`))
	if out := run("indexes", "describe", id, "--format", "value(indexStats.vectorsCount)"); last(out) != "3" {
		t.Errorf("after indexes update: %s", out)
	}

	// A streaming index's datapoints.
	smeta := file("stream.json", `{"config": {"dimensions": 2, "distanceMeasureType": "SQUARED_L2_DISTANCE", "algorithmConfig": {"bruteForceConfig": {}}}}`)
	sname := "gcloud-vs-stream-" + suffix
	run("indexes", "create", "--display-name", sname, "--metadata-file", smeta, "--index-update-method", "stream_update")
	sid := last(run("indexes", "list", "--filter", "displayName="+sname, "--format", "value(name.basename())"))
	if sid == "" {
		t.Fatalf("indexes list does not list %s", sname)
	}
	defer g.run(nil, append([]string{"ai", "indexes", "delete", sid}, loc...)...)
	run("indexes", "upsert-datapoints", sid, "--datapoints-from-file",
		file("dps.json", `[{"datapointId": "s1", "featureVector": [0, 0]}, {"datapointId": "s2", "featureVector": [3, 3]}]`))
	if out := run("indexes", "describe", sid, "--format", "value(indexStats.vectorsCount)"); last(out) != "2" {
		t.Errorf("after upsert-datapoints: %s", out)
	}
	run("indexes", "remove-datapoints", sid, "--datapoint-ids", "s1")
	if out := run("indexes", "describe", sid, "--format", "value(indexStats.vectorsCount)"); last(out) != "1" {
		t.Errorf("after remove-datapoints: %s", out)
	}

	// An index endpoint and a deployment.
	ename := "gcloud-vs-ep-" + suffix
	run("index-endpoints", "create", "--display-name", ename, "--public-endpoint-enabled")
	eid := last(run("index-endpoints", "list", "--filter", "displayName="+ename, "--format", "value(name.basename())"))
	if eid == "" {
		t.Fatalf("index-endpoints list does not list %s", ename)
	}
	defer g.run(nil, append([]string{"ai", "index-endpoints", "delete", eid}, loc...)...)
	deployed := "gcloud_vs_" + suffix
	run("index-endpoints", "deploy-index", eid, "--deployed-index-id", deployed, "--display-name", "gcloud deployed", "--index", id)
	if out := run("index-endpoints", "describe", eid, "--format", "value(deployedIndexes[0].id,publicEndpointDomainName)"); !strings.Contains(out, deployed) ||
		!strings.Contains(out, ".vdb.vertexai.goog") {
		t.Errorf("index-endpoints describe: %s", out)
	}
	// The deployment answers through the official client.
	mc, err := aiplatform.NewMatchClient(ctx, vertexOpts(endpoint)...)
	if err != nil {
		t.Fatal(err)
	}
	defer mc.Close()
	gparent := "projects/" + g.project + "/locations/us-central1"
	epName := gparent + "/indexEndpoints/" + eid
	resp, err := mc.FindNeighbors(ctx, &aiplatformpb.FindNeighborsRequest{IndexEndpoint: epName, DeployedIndexId: deployed,
		Queries: []*aiplatformpb.FindNeighborsRequest_Query{{NeighborCount: 1, Datapoint: &aiplatformpb.IndexDatapoint{FeatureVector: []float32{0.4, 1}}}}})
	if err != nil || vsIDsOf(resp.GetNearestNeighbors()[0])[0] != "3" {
		t.Errorf("FindNeighbors on the gcloud deployment = %v %v", resp, err)
	}
	run("index-endpoints", "undeploy-index", eid, "--deployed-index-id", deployed)
	run("index-endpoints", "delete", eid)
	run("indexes", "delete", id)
	run("indexes", "delete", sid)
	ic, err := aiplatform.NewIndexClient(ctx, vertexOpts(endpoint)...)
	if err != nil {
		t.Fatal(err)
	}
	defer ic.Close()
	if _, err := ic.GetIndex(ctx, &aiplatformpb.GetIndexRequest{Name: gparent + "/indexes/" + id}); status.Code(err) != codes.NotFound {
		t.Errorf("the index after indexes delete: %v, want NOT_FOUND", err)
	}
}

// covers: google.cloud.aiplatform.v1.IndexService/CreateIndex, google.cloud.aiplatform.v1.IndexService/GetIndex, google.cloud.aiplatform.v1.IndexService/UpdateIndex, google.cloud.aiplatform.v1.IndexService/DeleteIndex, google.cloud.aiplatform.v1.IndexEndpointService/CreateIndexEndpoint, google.cloud.aiplatform.v1.IndexEndpointService/GetIndexEndpoint, google.cloud.aiplatform.v1.IndexEndpointService/UpdateIndexEndpoint, google.cloud.aiplatform.v1.IndexEndpointService/DeleteIndexEndpoint, google.cloud.aiplatform.v1.IndexEndpointService/DeployIndex, google.cloud.aiplatform.v1.IndexEndpointService/UndeployIndex, google.cloud.aiplatform.v1.IndexEndpointService/MutateDeployedIndex
//
// TestTerraformVertexAIVectorSearch (#2360): google_vertex_ai_index (a
// tree-AH index from a Cloud Storage folder, read back too through the
// google_vertex_ai_index data source, #1578), google_vertex_ai_index_endpoint
// (public) and google_vertex_ai_index_endpoint_deployed_index apply with
// the official hashicorp/google provider through `cloudburrow terraform`,
// read back through the official clients, plan clean, change the index's
// and endpoint's labels and the deployment's replicas in place, import
// (#1578 round 10) and destroy.
func TestTerraformVertexAIVectorSearch(t *testing.T) {
	h := New(t)
	endpoint := runShardEndpoint(h, envRunLocalAI, EnvPrediction)
	shardEndpoint(h, "CLOUDBURROW_TEST_RUN_STORAGE", EnvStorage)
	gcs := dataformStorage(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	m := newTFModule(t)
	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
	bucket := "vs-tf-" + suffix
	dataformBucket(ctx, t, gcs, m.project, bucket)
	dsPutObject(t, ctx, gcs, bucket, "emb/a.json", `{"id": "1", "embedding": [1, 0]}`+"\n"+`{"id": "2", "embedding": [0, 1]}`+"\n")
	deployed := "tf_vs_" + suffix
	body := func(stage string, maxReplicas int) string {
		return fmt.Sprintf(`
resource "google_vertex_ai_index" "i" {
  project      = %[1]q
  region       = "us-central1"
  display_name = "tf-index-%[2]s"
  description  = "an index from Terraform"
  labels = {
    stage = %[3]q
  }
  index_update_method = "BATCH_UPDATE"
  metadata {
    contents_delta_uri = "gs://%[4]s/emb"
    config {
      dimensions                  = 2
      approximate_neighbors_count = 5
      shard_size                  = "SHARD_SIZE_SMALL"
      distance_measure_type       = "DOT_PRODUCT_DISTANCE"
      feature_norm_type           = "NONE"
      algorithm_config {
        tree_ah_config {
          leaf_node_embedding_count    = 500
        }
      }
    }
  }
}

resource "google_vertex_ai_index_endpoint" "e" {
  project                 = %[1]q
  region                  = "us-central1"
  display_name            = "tf-index-endpoint-%[2]s"
  public_endpoint_enabled = true
  labels = {
    stage = %[3]q
  }
}

resource "google_vertex_ai_index_endpoint_deployed_index" "d" {
  index_endpoint    = google_vertex_ai_index_endpoint.e.id
  index             = google_vertex_ai_index.i.id
  deployed_index_id = %[5]q
  display_name      = "tf deployed"
  automatic_resources {
    min_replica_count = 2
    max_replica_count = %[6]d
  }
}

data "google_vertex_ai_index" "read" {
  name   = google_vertex_ai_index.i.name
  region = "us-central1"
}

output "index" {
  value = google_vertex_ai_index.i.id
}

output "index_read" {
  value = "${data.google_vertex_ai_index.read.display_name} ${data.google_vertex_ai_index.read.labels.stage}"
}

output "endpoint" {
  value = google_vertex_ai_index_endpoint.e.id
}

output "domain" {
  value = google_vertex_ai_index_endpoint.e.public_endpoint_domain_name
}
`, m.project, suffix, stage, bucket, deployed, maxReplicas)
	}
	m.write(body("dev", 2))
	m.must("init", "-input=false", "-no-color")
	m.apply()
	ic, err := aiplatform.NewIndexClient(ctx, vertexOpts(endpoint)...)
	if err != nil {
		t.Fatal(err)
	}
	defer ic.Close()
	ec, err := aiplatform.NewIndexEndpointClient(ctx, vertexOpts(endpoint)...)
	if err != nil {
		t.Fatal(err)
	}
	defer ec.Close()
	out := func(name string) string {
		return strings.Trim(strings.TrimSpace(m.stdout("output", "-no-color", name)), `"`)
	}
	ixName, epName := strings.TrimPrefix(out("index"), "//aiplatform.googleapis.com/"), strings.TrimPrefix(out("endpoint"), "//aiplatform.googleapis.com/")
	ix, err := ic.GetIndex(ctx, &aiplatformpb.GetIndexRequest{Name: ixName})
	if err != nil || ix.GetIndexStats().GetVectorsCount() != 2 || ix.GetLabels()["stage"] != "dev" {
		t.Fatalf("the index %s: %v %v", ixName, err, ix)
	}
	ep, err := ec.GetIndexEndpoint(ctx, &aiplatformpb.GetIndexEndpointRequest{Name: epName})
	if err != nil || len(ep.GetDeployedIndexes()) != 1 || ep.GetDeployedIndexes()[0].GetId() != deployed || !ep.GetPublicEndpointEnabled() {
		t.Fatalf("the endpoint %s: %v %v", epName, err, ep)
	}
	// The data source (#1578 round 10) reads what the official client does.
	if got := out("index_read"); got != ix.GetDisplayName()+" dev" {
		t.Errorf("data.google_vertex_ai_index = %q; the API's display name %q", got, ix.GetDisplayName())
	}
	if d := out("domain"); d != ep.GetPublicEndpointDomainName() || !strings.HasSuffix(d, ".vdb.vertexai.goog") {
		t.Errorf("public_endpoint_domain_name = %q, the API's %q", d, ep.GetPublicEndpointDomainName())
	}
	m.planClean()
	m.write(body("prod", 4))
	m.apply()
	if ix, err := ic.GetIndex(ctx, &aiplatformpb.GetIndexRequest{Name: ixName}); err != nil || ix.GetLabels()["stage"] != "prod" {
		t.Errorf("the index after the label change: %v %v", err, ix.GetLabels())
	}
	if ep, err := ec.GetIndexEndpoint(ctx, &aiplatformpb.GetIndexEndpointRequest{Name: epName}); err != nil || ep.GetLabels()["stage"] != "prod" ||
		len(ep.GetDeployedIndexes()) != 1 || ep.GetDeployedIndexes()[0].GetAutomaticResources().GetMaxReplicaCount() != 4 {
		t.Errorf("the endpoint after the change: %v %v", err, ep)
	}
	m.planClean()
	// Each imports with the provider's own ImportStateVerifyIgnore lists
	// (resource_vertex_ai_index_generated_test.go, _index_endpoint_ and
	// _index_endpoint_deployed_index_, 8.12.0; #1578 round 10), and the
	// plan is clean after. The state is refreshed first: changing the
	// deployed index after the endpoint moved the endpoint's update_time.
	m.must("apply", "-refresh-only", "-auto-approve", "-input=false", "-no-color")
	m.importVerify("google_vertex_ai_index.i", ixName, "etag", "labels", "metadata.0.config.0.feature_norm_type",
		"metadata.0.contents_delta_uri", "metadata.0.is_complete_overwrite", "region", "terraform_labels", "deletion_policy")
	m.importVerify("google_vertex_ai_index_endpoint.e", epName, "etag", "labels", "public_endpoint_enabled", "region", "terraform_labels", "deletion_policy")
	m.importVerify("google_vertex_ai_index_endpoint_deployed_index.d", epName+"/deployedIndex/"+deployed, "index_endpoint", "region", "deletion_policy")
	m.apply()
	m.planClean()
	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	if _, err := ic.GetIndex(ctx, &aiplatformpb.GetIndexRequest{Name: ixName}); status.Code(err) != codes.NotFound {
		t.Errorf("the index survived destroy: %v", err)
	}
	if _, err := ec.GetIndexEndpoint(ctx, &aiplatformpb.GetIndexEndpointRequest{Name: epName}); status.Code(err) != codes.NotFound {
		t.Errorf("the endpoint survived destroy: %v", err)
	}
}

// covers: google.cloud.aiplatform.v1.IndexService/CreateIndex, google.cloud.aiplatform.v1.IndexService/GetIndex, google.cloud.aiplatform.v1.IndexService/UpdateIndex, google.cloud.aiplatform.v1.IndexService/DeleteIndex, google.cloud.aiplatform.v1.IndexService/UpsertDatapoints, google.cloud.aiplatform.v1.IndexService/RemoveDatapoints, google.cloud.aiplatform.v1.IndexEndpointService/CreateIndexEndpoint, google.cloud.aiplatform.v1.IndexEndpointService/GetIndexEndpoint, google.cloud.aiplatform.v1.IndexEndpointService/DeleteIndexEndpoint, google.cloud.aiplatform.v1.IndexEndpointService/DeployIndex, google.cloud.aiplatform.v1.IndexEndpointService/UndeployIndex, google.cloud.aiplatform.v1beta1.MatchService/FindNeighbors, google.cloud.aiplatform.v1beta1.MatchService/ReadIndexDatapoints
//
// TestPythonAIPlatformVectorSearch (#2360): the pinned Vertex AI SDK
// (testdata/aiplatformpy/vectorsearch.py) makes a MatchingEngineIndex with
// create_tree_ah_index from a Cloud Storage folder and one with
// create_brute_force_index for streaming, upserts and removes datapoints,
// update_embeddings the batch index, creates a public
// MatchingEngineIndexEndpoint, deploys both, and queries with the SDK's
// own find_neighbors (a filter, return_full_datapoint) and
// read_index_datapoints (#2364; aiplatform.init's api_endpoint sends them
// to the instance) and its v1beta1 MatchServiceClient, then undeploys and
// deletes everything.
func TestPythonAIPlatformVectorSearch(t *testing.T) {
	h := New(t)
	endpoint := runShardEndpoint(h, envRunLocalAI, EnvPrediction)
	shardEndpoint(h, "CLOUDBURROW_TEST_RUN_STORAGE", EnvStorage)
	gcs := dataformStorage(t, h)
	creds := os.Getenv("CLOUDBURROW_TEST_CREDENTIALS")
	if creds == "" {
		t.Skip("CLOUDBURROW_TEST_CREDENTIALS is not set: the SDK needs the instance's ADC fixture")
	}
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker is required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	build := exec.CommandContext(ctx, "docker", "build", "-t", aiplatformPyImage, "testdata/aiplatformpy")
	build.Dir = moduleRoot(t)
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the Python SDK fixture: %v\n%s", err, out)
	}
	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
	bucket := "vs-py-" + suffix
	dataformBucket(ctx, t, gcs, h.Project(), bucket)
	dsPutObject(t, ctx, gcs, bucket, "emb/a.json", ""+
		`{"id": "a", "embedding": [1, 0], "restricts": [{"namespace": "kind", "allow": ["x"]}]}`+"\n"+
		`{"id": "b", "embedding": [0, 1], "restricts": [{"namespace": "kind", "allow": ["y"]}]}`+"\n")
	dsPutObject(t, ctx, gcs, bucket, "more/c.json", `{"id": "c", "embedding": [0.7, 0.7], "restricts": [{"namespace": "kind", "allow": ["x"]}]}`+"\n")
	_, port, err := net.SplitHostPort(stripScheme(endpoint))
	if err != nil {
		t.Fatal(err)
	}
	network := internalNetwork(t, ctx, aiplatformPyImage, port)
	run := exec.CommandContext(ctx, "docker", "run", "--pull=never", "--rm", "--network", network,
		"-v", filepath.Join(moduleRoot(t), "testdata", "aiplatformpy", "vectorsearch.py")+":/flow/vectorsearch.py:ro",
		"-v", creds+":/creds/adc.json:ro",
		"-e", "CB_ENDPOINT=http://host.docker.internal:"+port,
		"-e", "CB_PROJECT="+h.Project(), "-e", "CB_LOCATION=us-central1",
		"-e", "CB_CREDENTIALS=/creds/adc.json", "-e", "CB_BUCKET="+bucket, "-e", "CB_SUFFIX="+suffix,
		"-e", "GOOGLE_CLOUD_UNIVERSE_DOMAIN=cloudburrow.localhost",
		aiplatformPyImage, "/flow/vectorsearch.py")
	out, combined, err := runForResult(run)
	if err != nil {
		t.Fatalf("the Vector Search flow: %v\n%s", err, combined)
	}
	var res struct {
		Index, Stream, Endpoint, Domain string
		Vectors                         int
		Nearest, Filtered, Streamed     []string
		AfterUpdate                     []string `json:"after_update"`
		Read                            []string
		Deleted                         bool
		SDKNearest                      []string  `json:"sdk_nearest"`
		SDKFiltered                     []string  `json:"sdk_filtered"`
		SDKFullVector                   []float64 `json:"sdk_full_vector"`
		SDKRead                         []string  `json:"sdk_read"`
	}
	line := ""
	for _, l := range strings.Split(string(out), "\n") {
		if s, ok := strings.CutPrefix(l, "RESULT "); ok {
			line = s
		}
	}
	if err := json.Unmarshal([]byte(line), &res); err != nil {
		t.Fatalf("the flow printed no result (%v):\n%s", err, combined)
	}
	t.Logf("Python SDK flow: %s", line)
	parent := runParent(h)
	if !strings.HasPrefix(res.Index, parent+"/indexes/") || !strings.HasPrefix(res.Endpoint, parent+"/indexEndpoints/") || res.Vectors != 2 {
		t.Errorf("index %s (%d vectors), endpoint %s", res.Index, res.Vectors, res.Endpoint)
	}
	if !strings.HasSuffix(res.Domain, ".vdb.vertexai.goog") {
		t.Errorf("public_endpoint_domain_name = %q", res.Domain)
	}
	check := func(what string, got []string, want ...string) {
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("%s = %v, want %v", what, got, want)
		}
	}
	check("nearest to [1 0]", res.Nearest, "a", "b")
	check("kind=y", res.Filtered, "b")
	check("after update_embeddings", res.AfterUpdate, "a", "c", "b")
	check("the streaming index after upsert and remove", res.Streamed, "s2")
	check("read_index_datapoints", res.Read, "a")
	check("the SDK's find_neighbors", res.SDKNearest, "a", "b")
	check("the SDK's find_neighbors with a filter", res.SDKFiltered, "b")
	check("the SDK's read_index_datapoints", res.SDKRead, "b")
	if len(res.SDKFullVector) != 2 || res.SDKFullVector[1] != 1 {
		t.Errorf("find_neighbors' return_full_datapoint vector = %v, want [0 1]", res.SDKFullVector)
	}
	if !res.Deleted {
		t.Error("the flow did not delete its resources")
	}
}
