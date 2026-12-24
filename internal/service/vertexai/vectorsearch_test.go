package vertexai

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"github.com/linkedin/goavro/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/cloudburrow/cloudburrow/internal/apiauth/apiauthtest"
	"github.com/cloudburrow/cloudburrow/internal/resource"
)

// memObjects is an in-memory Cloud Storage.
type memObjects struct {
	mu sync.Mutex
	m  map[string][]byte // bucket/object
}

func (o *memObjects) put(name string, b []byte) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.m == nil {
		o.m = map[string][]byte{}
	}
	o.m[name] = b
}

func (o *memObjects) ReadObject(_ context.Context, bucket, object string, _ int64) ([]byte, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	b, ok := o.m[bucket+"/"+object]
	if !ok {
		return nil, status.Error(codes.NotFound, "no object")
	}
	return b, nil
}

func (o *memObjects) ListObjects(_ context.Context, bucket, prefix string) ([]string, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	var out []string
	for k := range o.m {
		if b, n, _ := strings.Cut(k, "/"); b == bucket && strings.HasPrefix(n, prefix) {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out, nil
}

const vsParentName = "projects/p1/locations/us-central1"

func vsMeta(t *testing.T, delta string, cfg map[string]any) *structpb.Value {
	t.Helper()
	m := map[string]any{"config": cfg}
	if delta != "" {
		m["contentsDeltaUri"] = delta
	}
	v, err := structpb.NewValue(m)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func bruteCfg(dims int, measure string) map[string]any {
	return map[string]any{"dimensions": dims, "distanceMeasureType": measure, "algorithmConfig": map[string]any{"bruteForceConfig": map[string]any{}}}
}

func treeCfg(dims int) map[string]any {
	return map[string]any{"dimensions": dims, "approximateNeighborsCount": 10, "shardSize": "SHARD_SIZE_SMALL",
		"algorithmConfig": map[string]any{"treeAhConfig": map[string]any{"leafNodeEmbeddingCount": 500, "leafNodesToSearchPercent": 7}}}
}

// vsWait waits for a Vector Search operation and returns it.
func vsWait(t *testing.T, s *Server, op *longrunningpb.Operation) *longrunningpb.Operation {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s.waitVectorSearch(ctx)
	out, err := (&operations{s: s}).GetOperation(ctx, &longrunningpb.GetOperationRequest{Name: op.GetName()})
	if err != nil {
		t.Fatal(err)
	}
	if !out.GetDone() {
		t.Fatalf("operation %s is not done", op.GetName())
	}
	return out
}

func opIndex(t *testing.T, op *longrunningpb.Operation) *aiplatformpb.Index {
	t.Helper()
	if op.GetError() != nil {
		t.Fatalf("operation failed: %v", op.GetError())
	}
	ix := &aiplatformpb.Index{}
	if err := op.GetResponse().UnmarshalTo(ix); err != nil {
		t.Fatal(err)
	}
	return ix
}

func newVSServer(t *testing.T) (*Server, *memObjects, *indexService, *indexEndpointService, *matchService) {
	s := NewServer(nil)
	objs := &memObjects{}
	s.SetVectorSearch(objs, filepath.Join(t.TempDir(), "vectorsearch.json"))
	return s, objs, &indexService{s: s}, &indexEndpointService{s: s}, &matchService{s: s}
}

func publicEndpoint(t *testing.T, s *Server, es *indexEndpointService) *aiplatformpb.IndexEndpoint {
	t.Helper()
	op, err := es.CreateIndexEndpoint(context.Background(), &aiplatformpb.CreateIndexEndpointRequest{Parent: vsParentName,
		IndexEndpoint: &aiplatformpb.IndexEndpoint{DisplayName: "public", PublicEndpointEnabled: true}})
	if err != nil {
		t.Fatal(err)
	}
	op = vsWait(t, s, op)
	e := &aiplatformpb.IndexEndpoint{}
	if err := op.GetResponse().UnmarshalTo(e); err != nil {
		t.Fatal(err)
	}
	return e
}

// A batch index built from JSON, CSV and Avro files, deployed and queried;
// an update with a delete directory and a complete overwrite; and the
// refusals around deployment.
func TestVectorSearchBatchIndexLifecycle(t *testing.T) {
	ctx := context.Background()
	s, objs, is, es, ms := newVSServer(t)
	objs.put("b/emb/a.json", []byte(`{"id": "1", "embedding": [1, 0], "restricts": [{"namespace": "color", "allow": ["red"]}], "crowding_tag": "x"}
{"id": "2", "embedding": [0, 1], "numeric_restricts": [{"namespace": "price", "value_int": 20}]}

{"id": "bad", "embedding": [1, 2, 3]}
`))
	objs.put("b/emb/b.csv", []byte("3,0.9,0.1,color=blue,color=!kids,#price=5i,crowding_tag=x\n"))
	schema := `{"type":"record","name":"FeatureVector","fields":[{"name":"id","type":"string"},{"name":"embedding","type":{"type":"array","items":"float"}},` +
		`{"name":"restricts","type":["null",{"type":"array","items":{"type":"record","name":"Restrict","fields":[{"name":"namespace","type":"string"},` +
		`{"name":"allow","type":["null",{"type":"array","items":"string"}]},{"name":"deny","type":["null",{"type":"array","items":"string"}]}]}}]}]}`
	var buf bytes.Buffer
	w, err := goavro.NewOCFWriter(goavro.OCFConfig{W: &buf, Schema: schema})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Append([]map[string]any{{"id": "4", "embedding": []float32{0.5, 0.5},
		"restricts": goavro.Union("array", []any{map[string]any{"namespace": "color", "allow": goavro.Union("array", []any{"red"}), "deny": nil}})}}); err != nil {
		t.Fatal(err)
	}
	objs.put("b/emb/c.avro", buf.Bytes())

	op, err := is.CreateIndex(ctx, &aiplatformpb.CreateIndexRequest{Parent: vsParentName, Index: &aiplatformpb.Index{DisplayName: "docs",
		Metadata: vsMeta(t, "gs://b/emb", treeCfg(2))}})
	if err != nil {
		t.Fatal(err)
	}
	op = vsWait(t, s, op)
	ix := opIndex(t, op)
	meta := &aiplatformpb.CreateIndexOperationMetadata{}
	_ = op.GetMetadata().UnmarshalTo(meta)
	var valid, invalid int64
	for _, st := range meta.GetNearestNeighborSearchOperationMetadata().GetContentValidationStats() {
		valid += st.GetValidRecordCount()
		invalid += st.GetInvalidRecordCount()
	}
	if valid != 4 || invalid != 1 {
		t.Errorf("content validation: %d valid, %d invalid; want 4 and 1: %v", valid, invalid, meta)
	}
	if ix.GetIndexStats().GetVectorsCount() != 4 || ix.GetIndexUpdateMethod() != aiplatformpb.Index_BATCH_UPDATE || ix.GetMetadataSchemaUri() != vsMetadataSchema {
		t.Errorf("created index: %v", ix)
	}

	e := publicEndpoint(t, s, es)
	if !strings.HasSuffix(e.GetPublicEndpointDomainName(), ".vdb.vertexai.goog") || !strings.Contains(e.GetPublicEndpointDomainName(), ".us-central1-") {
		t.Errorf("publicEndpointDomainName = %q", e.GetPublicEndpointDomainName())
	}
	if _, err := ms.FindNeighbors(ctx, &aiplatformpb.FindNeighborsRequest{IndexEndpoint: e.GetName(), DeployedIndexId: "d1"}); status.Code(err) != codes.NotFound {
		t.Errorf("FindNeighbors before deploy: %v", err)
	}
	if _, err := es.DeployIndex(ctx, &aiplatformpb.DeployIndexRequest{IndexEndpoint: e.GetName(),
		DeployedIndex: &aiplatformpb.DeployedIndex{Id: "1bad", Index: ix.GetName()}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("a deployed index ID starting with a digit: %v", err)
	}
	dop, err := es.DeployIndex(ctx, &aiplatformpb.DeployIndexRequest{IndexEndpoint: e.GetName(),
		DeployedIndex: &aiplatformpb.DeployedIndex{Id: "d1", Index: ix.GetName()}})
	if err != nil {
		t.Fatal(err)
	}
	dop = vsWait(t, s, dop)
	dr := &aiplatformpb.DeployIndexResponse{}
	_ = dop.GetResponse().UnmarshalTo(dr)
	if ar := dr.GetDeployedIndex().GetAutomaticResources(); ar.GetMinReplicaCount() != 2 || ar.GetMaxReplicaCount() != 2 {
		t.Errorf("default automatic resources: %v", ar)
	}
	e2 := publicEndpoint(t, s, es)
	if _, err := es.DeployIndex(ctx, &aiplatformpb.DeployIndexRequest{IndexEndpoint: e2.GetName(),
		DeployedIndex: &aiplatformpb.DeployedIndex{Id: "d1", Index: ix.GetName()}}); status.Code(err) != codes.AlreadyExists {
		t.Errorf("the same deployed index ID on another endpoint of the project: %v", err)
	}
	if _, err := is.DeleteIndex(ctx, &aiplatformpb.DeleteIndexRequest{Name: ix.GetName()}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("deleting a deployed index: %v", err)
	}
	if _, err := es.DeleteIndexEndpoint(ctx, &aiplatformpb.DeleteIndexEndpointRequest{Name: e.GetName()}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("deleting an endpoint with a deployed index: %v", err)
	}
	got, _ := is.GetIndex(ctx, &aiplatformpb.GetIndexRequest{Name: ix.GetName()})
	if len(got.GetDeployedIndexes()) != 1 || got.GetDeployedIndexes()[0].GetDeployedIndexId() != "d1" {
		t.Errorf("index.deployed_indexes = %v", got.GetDeployedIndexes())
	}

	find := func(q *aiplatformpb.FindNeighborsRequest_Query) []string {
		t.Helper()
		resp, err := ms.FindNeighbors(ctx, &aiplatformpb.FindNeighborsRequest{IndexEndpoint: e.GetName(), DeployedIndexId: "d1",
			Queries: []*aiplatformpb.FindNeighborsRequest_Query{q}})
		if err != nil {
			t.Fatal(err)
		}
		return vsIDs(resp.GetNearestNeighbors()[0].GetNeighbors())
	}
	q := func(v ...float32) *aiplatformpb.FindNeighborsRequest_Query {
		return &aiplatformpb.FindNeighborsRequest_Query{NeighborCount: 10, Datapoint: &aiplatformpb.IndexDatapoint{DatapointId: "q", FeatureVector: v}}
	}
	if got := find(q(1, 0)); !sameIDs(got, "1", "3", "4", "2") {
		t.Errorf("dot product from [1 0]: %v", got)
	}
	red := q(1, 0)
	red.Datapoint.Restricts = []*aiplatformpb.IndexDatapoint_Restriction{restrict("color", []string{"red"})}
	if got := find(red); !sameIDs(got, "1", "4") {
		t.Errorf("color=red: %v", got)
	}
	kids := q(1, 0)
	kids.Datapoint.Restricts = []*aiplatformpb.IndexDatapoint_Restriction{restrict("color", []string{"blue", "kids"})}
	if got := find(kids); len(got) != 0 {
		t.Errorf("a query allowing the token datapoint 3 denies: %v", got)
	}
	cheap := q(1, 0)
	cheap.Datapoint.NumericRestricts = []*aiplatformpb.IndexDatapoint_NumericRestriction{numeric("price", 10, aiplatformpb.IndexDatapoint_NumericRestriction_LESS)}
	if got := find(cheap); !sameIDs(got, "3") {
		t.Errorf("price < 10: %v", got)
	}
	crowded := q(1, 0)
	crowded.PerCrowdingAttributeNeighborCount = 1
	// 4 and 2 have no crowding tag: they share the empty attribute.
	if got := find(crowded); !sameIDs(got, "1", "4") {
		t.Errorf("one per crowding tag: %v", got)
	}
	byID := &aiplatformpb.FindNeighborsRequest_Query{NeighborCount: 1, Datapoint: &aiplatformpb.IndexDatapoint{DatapointId: "2"}}
	if got := find(byID); !sameIDs(got, "2") {
		t.Errorf("a query by datapoint ID: %v", got)
	}
	rd, err := ms.ReadIndexDatapoints(ctx, &aiplatformpb.ReadIndexDatapointsRequest{IndexEndpoint: e.GetName(), DeployedIndexId: "d1", Ids: []string{"3", "missing"}})
	if err != nil || len(rd.GetDatapoints()) != 1 || rd.GetDatapoints()[0].GetNumericRestricts()[0].GetValueInt() != 5 {
		t.Errorf("ReadIndexDatapoints: %v %v", rd, err)
	}
	if _, err := is.UpsertDatapoints(ctx, &aiplatformpb.UpsertDatapointsRequest{Index: ix.GetName(),
		Datapoints: []*aiplatformpb.IndexDatapoint{vsDP("9", 1, 1)}}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("UpsertDatapoints on a batch index: %v", err)
	}

	// An incremental update with a delete directory, then a complete
	// overwrite.
	objs.put("b/up/x.json", []byte(`{"id": "5", "embedding": [-1, -1]}`+"\n"))
	objs.put("b/up/delete/ids.txt", []byte("1\n2\n"))
	uop, err := is.UpdateIndex(ctx, &aiplatformpb.UpdateIndexRequest{Index: &aiplatformpb.Index{Name: ix.GetName(),
		Metadata: vsMeta(t, "gs://b/up", nil)}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"metadata"}}})
	if err != nil {
		t.Fatal(err)
	}
	if ix := opIndex(t, vsWait(t, s, uop)); ix.GetIndexStats().GetVectorsCount() != 3 {
		t.Errorf("after the delta: %d vectors, want 3 (3, 4, 5)", ix.GetIndexStats().GetVectorsCount())
	}
	if got := find(q(1, 0)); !sameIDs(got, "3", "4", "5") {
		t.Errorf("after the delta: %v", got)
	}
	objs.put("b/all/x.json", []byte(`{"id": "6", "embedding": [2, 2]}`+"\n"))
	md := vsMeta(t, "gs://b/all", nil)
	md.GetStructValue().Fields["isCompleteOverwrite"] = structpb.NewBoolValue(true)
	uop, err = is.UpdateIndex(ctx, &aiplatformpb.UpdateIndexRequest{Index: &aiplatformpb.Index{Name: ix.GetName(), Metadata: md},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"metadata"}}})
	if err != nil {
		t.Fatal(err)
	}
	vsWait(t, s, uop)
	if got := find(q(1, 0)); !sameIDs(got, "6") {
		t.Errorf("after the complete overwrite: %v", got)
	}
	if _, err := is.UpdateIndex(ctx, &aiplatformpb.UpdateIndexRequest{Index: &aiplatformpb.Index{Name: ix.GetName(), DisplayName: "x", Metadata: md},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"metadata", "display_name"}}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("contents and display_name in one update: %v", err)
	}
	objs.put("b/sub/nested/x.json", []byte(`{"id": "7", "embedding": [2, 2]}`+"\n"))
	uop, _ = is.UpdateIndex(ctx, &aiplatformpb.UpdateIndexRequest{Index: &aiplatformpb.Index{Name: ix.GetName(), Metadata: vsMeta(t, "gs://b/sub", nil)},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"metadata"}}})
	if op := vsWait(t, s, uop); op.GetError().GetCode() != int32(codes.InvalidArgument) {
		t.Errorf("a subdirectory other than delete: %v", op.GetError())
	}

	// Undeploy, then delete both.
	if _, err := es.UndeployIndex(ctx, &aiplatformpb.UndeployIndexRequest{IndexEndpoint: e.GetName(), DeployedIndexId: "nope"}); status.Code(err) != codes.NotFound {
		t.Errorf("undeploying an unknown deployed index: %v", err)
	}
	if _, err := es.UndeployIndex(ctx, &aiplatformpb.UndeployIndexRequest{IndexEndpoint: e.GetName(), DeployedIndexId: "d1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := is.DeleteIndex(ctx, &aiplatformpb.DeleteIndexRequest{Name: ix.GetName()}); err != nil {
		t.Errorf("deleting the undeployed index: %v", err)
	}
	if _, err := es.DeleteIndexEndpoint(ctx, &aiplatformpb.DeleteIndexEndpointRequest{Name: e.GetName()}); err != nil {
		t.Errorf("deleting the empty endpoint: %v", err)
	}
}

// A STREAM_UPDATE index: upserts and removals are visible to its
// deployment at once, all_restricts replaces restricts alone, and a batch
// update is refused; the state survives a restart.
func TestVectorSearchStreamIndex(t *testing.T) {
	ctx := context.Background()
	s, _, is, es, ms := newVSServer(t)
	op, err := is.CreateIndex(ctx, &aiplatformpb.CreateIndexRequest{Parent: vsParentName, Index: &aiplatformpb.Index{DisplayName: "stream",
		IndexUpdateMethod: aiplatformpb.Index_STREAM_UPDATE, Metadata: vsMeta(t, "", bruteCfg(3, vsSquaredL2))}})
	if err != nil {
		t.Fatal(err)
	}
	ix := opIndex(t, vsWait(t, s, op))
	e := publicEndpoint(t, s, es)
	if _, err := es.DeployIndex(ctx, &aiplatformpb.DeployIndexRequest{IndexEndpoint: e.GetName(),
		DeployedIndex: &aiplatformpb.DeployedIndex{Id: "live", Index: ix.GetName()}}); err != nil {
		t.Fatal(err)
	}
	up := func(dps ...*aiplatformpb.IndexDatapoint) error {
		_, err := is.UpsertDatapoints(ctx, &aiplatformpb.UpsertDatapointsRequest{Index: ix.GetName(), Datapoints: dps})
		return err
	}
	if err := up(vsDP("a", 0, 0, 0), vsDP("b", 1, 1, 1), vsDP("c", 5, 5, 5)); err != nil {
		t.Fatal(err)
	}
	if err := up(vsDP("d", 1, 1)); status.Code(err) != codes.InvalidArgument {
		t.Errorf("a 2-dimensional datapoint in a 3-dimensional index: %v", err)
	}
	find := func() []string {
		resp, err := ms.FindNeighbors(ctx, &aiplatformpb.FindNeighborsRequest{IndexEndpoint: e.GetName(), DeployedIndexId: "live",
			Queries: []*aiplatformpb.FindNeighborsRequest_Query{{NeighborCount: 2, Datapoint: &aiplatformpb.IndexDatapoint{FeatureVector: []float32{0.9, 0.9, 0.9},
				Restricts: []*aiplatformpb.IndexDatapoint_Restriction{restrict("tier", nil, "gold")}}}}})
		if err != nil {
			t.Fatal(err)
		}
		return vsIDs(resp.GetNearestNeighbors()[0].GetNeighbors())
	}
	if got := find(); !sameIDs(got, "b", "a") {
		t.Errorf("after the upsert: %v", got)
	}
	gold := vsDP("b")
	gold.Restricts = []*aiplatformpb.IndexDatapoint_Restriction{restrict("tier", []string{"gold"})}
	if _, err := is.UpsertDatapoints(ctx, &aiplatformpb.UpsertDatapointsRequest{Index: ix.GetName(), Datapoints: []*aiplatformpb.IndexDatapoint{gold},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"all_restricts"}}}); err != nil {
		t.Fatal(err)
	}
	if got := find(); !sameIDs(got, "a", "c") {
		t.Errorf("after b's restricts became tier=gold: %v", got)
	}
	if _, err := is.RemoveDatapoints(ctx, &aiplatformpb.RemoveDatapointsRequest{Index: ix.GetName(), DatapointIds: []string{"a"}}); err != nil {
		t.Fatal(err)
	}
	if got := find(); !sameIDs(got, "c") {
		t.Errorf("after removing a: %v", got)
	}
	if _, err := is.UpdateIndex(ctx, &aiplatformpb.UpdateIndexRequest{Index: &aiplatformpb.Index{Name: ix.GetName(), Metadata: vsMeta(t, "gs://b/x", nil)},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"metadata"}}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("a batch update of a stream index: %v", err)
	}

	// Restart: the state file brings everything back.
	s2 := NewServer(nil)
	s2.SetVectorSearch(nil, s.vectors().file)
	resp, err := (&matchService{s: s2}).ReadIndexDatapoints(ctx, &aiplatformpb.ReadIndexDatapointsRequest{IndexEndpoint: e.GetName(),
		DeployedIndexId: "live", Ids: []string{"b", "c"}})
	if err != nil || len(resp.GetDatapoints()) != 2 || resp.GetDatapoints()[0].GetRestricts()[0].GetAllowList()[0] != "gold" {
		t.Errorf("after a restart: %v %v", resp, err)
	}
}

func TestVectorSearchRefusals(t *testing.T) {
	ctx := context.Background()
	s, _, is, es, _ := newVSServer(t)
	_ = s
	for name, tc := range map[string]struct {
		meta map[string]any
		want codes.Code
	}{
		"no dimensions":        {map[string]any{"algorithmConfig": map[string]any{"bruteForceConfig": map[string]any{}}}, codes.InvalidArgument},
		"no algorithm":         {map[string]any{"dimensions": 3}, codes.InvalidArgument},
		"tree-AH, no approx":   {map[string]any{"dimensions": 3, "algorithmConfig": map[string]any{"treeAhConfig": map[string]any{}}}, codes.InvalidArgument},
		"bad measure":          {map[string]any{"dimensions": 3, "distanceMeasureType": "HAMMING", "algorithmConfig": map[string]any{"bruteForceConfig": map[string]any{}}}, codes.InvalidArgument},
		"leaf percent too big": {map[string]any{"dimensions": 3, "approximateNeighborsCount": 5, "algorithmConfig": map[string]any{"treeAhConfig": map[string]any{"leafNodesToSearchPercent": 101}}}, codes.InvalidArgument},
	} {
		_, err := is.CreateIndex(ctx, &aiplatformpb.CreateIndexRequest{Parent: vsParentName, Index: &aiplatformpb.Index{DisplayName: "x", Metadata: vsMeta(t, "", tc.meta)}})
		if status.Code(err) != tc.want {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}
	if _, err := is.CreateIndex(ctx, &aiplatformpb.CreateIndexRequest{Parent: vsParentName, Index: &aiplatformpb.Index{Metadata: vsMeta(t, "", bruteCfg(2, ""))}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("no display name: %v", err)
	}
	for name, ie := range map[string]*aiplatformpb.IndexEndpoint{
		"no access":         {DisplayName: "n"},
		"bad network":       {DisplayName: "n", Network: "default"},
		"network and PSC":   {DisplayName: "n", Network: "projects/1/global/networks/default", EnablePrivateServiceConnect: true},
		"allowlist, no PSC": {DisplayName: "n", PrivateServiceConnectConfig: &aiplatformpb.PrivateServiceConnectConfig{ProjectAllowlist: []string{"p1"}}},
	} {
		if _, err := es.CreateIndexEndpoint(ctx, &aiplatformpb.CreateIndexEndpointRequest{Parent: vsParentName, IndexEndpoint: ie}); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: %v, want INVALID_ARGUMENT", name, err)
		}
	}
	if _, err := es.CreateIndexEndpoint(ctx, &aiplatformpb.CreateIndexEndpointRequest{Parent: vsParentName,
		IndexEndpoint: &aiplatformpb.IndexEndpoint{DisplayName: "both", PublicEndpointEnabled: true, Network: "projects/1/global/networks/default"}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("public and network: %v", err)
	}
	if _, err := is.GetIndex(ctx, &aiplatformpb.GetIndexRequest{Name: vsParentName + "/indexes/404"}); status.Code(err) != codes.NotFound {
		t.Errorf("an unknown index: %v", err)
	}
	// No Cloud Storage: a contentsDeltaUri is refused.
	s3 := NewServer(nil)
	if _, err := (&indexService{s: s3}).CreateIndex(ctx, &aiplatformpb.CreateIndexRequest{Parent: vsParentName,
		Index: &aiplatformpb.Index{DisplayName: "x", Metadata: vsMeta(t, "gs://b/x", bruteCfg(2, ""))}}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("contentsDeltaUri without Cloud Storage: %v", err)
	}
}

// The REST surface: create through the transcoder, the operation under
// the index, and :findNeighbors under v1 and v1beta1.
func TestVectorSearchREST(t *testing.T) {
	s, _, is, es, _ := newVSServer(t)
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	do := func(method, path, body string) (int, map[string]any) {
		t.Helper()
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		resp, err := apiauthtest.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		return resp.StatusCode, m
	}
	code, op := do("POST", "/v1/"+vsParentName+"/indexes", `{"displayName": "rest", "indexUpdateMethod": "STREAM_UPDATE",
		"metadata": {"config": {"dimensions": 2, "distanceMeasureType": "DOT_PRODUCT_DISTANCE", "algorithmConfig": {"bruteForceConfig": {}}}}}`)
	if code != 200 || !strings.Contains(op["name"].(string), "/indexes/") {
		t.Fatalf("create = %d %v", code, op)
	}
	s.waitVectorSearch(context.Background())
	code, got := do("GET", "/v1/"+op["name"].(string), "")
	if code != 200 || got["done"] != true {
		t.Fatalf("the operation = %d %v", code, got)
	}
	ixName := got["response"].(map[string]any)["name"].(string)
	if _, err := is.UpsertDatapoints(context.Background(), &aiplatformpb.UpsertDatapointsRequest{Index: ixName,
		Datapoints: []*aiplatformpb.IndexDatapoint{vsDP("x", 1, 0), vsDP("y", 0, 1)}}); err != nil {
		t.Fatal(err)
	}
	e := publicEndpoint(t, s, es)
	if code, got := do("POST", "/v1/"+e.GetName()+":deployIndex", `{"deployedIndex": {"id": "rest_d", "index": "`+ixName+`"}}`); code != 200 {
		t.Fatalf("deployIndex = %d %v", code, got)
	}
	for _, v := range []string{"v1", "v1beta1"} {
		code, got := do("POST", "/"+v+"/"+e.GetName()+":findNeighbors",
			`{"deployedIndexId": "rest_d", "queries": [{"neighborCount": 1, "datapoint": {"datapointId": "q", "featureVector": [0, 2]}}]}`)
		nn, _ := got["nearestNeighbors"].([]any)
		if code != 200 || len(nn) != 1 || !strings.Contains(toJSON(nn), `"datapointId":"y"`) || !strings.Contains(toJSON(nn), `"distance":2`) {
			t.Errorf("%s findNeighbors = %d %v", v, code, got)
		}
	}
	if code, got := do("POST", "/v1/"+e.GetName()+":readIndexDatapoints", `{"deployedIndexId": "rest_d", "ids": ["x"]}`); code != 200 ||
		!strings.Contains(toJSON(got), `"featureVector":[1,0]`) {
		t.Errorf("readIndexDatapoints = %d %v", code, got)
	}
	if code, _ := do("GET", "/v1/"+vsParentName+"/indexEndpoints", ""); code != 200 {
		t.Errorf("list endpoints = %d", code)
	}
}

func toJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestVectorSearchCSVRecords(t *testing.T) {
	dp, err := csvRecord(strings.Split("6,7,-8.1,40:0.1,901:-0.2f,1111:0.5,crowding_tag=test,color=red,color=blue,color=!purple,#ratio=0.1f,#n=3i,#d=2.5d", ","))
	if err != nil {
		t.Fatal(err)
	}
	if dp.GetDatapointId() != "6" || len(dp.GetFeatureVector()) != 2 || len(dp.GetSparseEmbedding().GetDimensions()) != 3 ||
		dp.GetCrowdingTag().GetCrowdingAttribute() != "test" || len(dp.GetRestricts()) != 1 ||
		strings.Join(dp.GetRestricts()[0].GetAllowList(), ",") != "red,blue" || dp.GetRestricts()[0].GetDenyList()[0] != "purple" ||
		len(dp.GetNumericRestricts()) != 3 || dp.GetNumericRestricts()[1].GetValueInt() != 3 {
		t.Errorf("parsed %v", dp)
	}
	for _, bad := range []string{"1,2,3:1,4", "1,#n=3", "1,2,#n=1i,#n=2i", "1,x"} {
		if _, err := csvRecord(strings.Split(bad, ",")); err == nil {
			t.Errorf("%q: accepted", bad)
		}
	}
}

func TestVectorSearchJSONRecordErrors(t *testing.T) {
	var errs []*vsRecordError
	parseVSJSON([]byte(`{"id": "1", "embedding": [1], "numeric_restricts": [{"namespace": "n", "value_int": 1, "op": "LESS"}]}
{"embedding": [1]}
not json
{"id": "2", "embedding": [1], "numeric_restricts": [{"namespace": "n", "value_int": 1.5}]}
{"id": "3", "sparse_embedding": {"values": [1], "dimensions": [1, 2]}}
`), func(_ *aiplatformpb.IndexDatapoint, _ string, e *vsRecordError) {
		if e != nil {
			errs = append(errs, e)
		}
	})
	want := []recErr{errOp, errID, errJSON, errNumeric, errSparse}
	if len(errs) != len(want) {
		t.Fatalf("errors %v", errs)
	}
	for i, e := range errs {
		if e.typ != want[i] {
			t.Errorf("record %d: %v (%s), want %v", i, e.typ, e.msg, want[i])
		}
	}
}

// An index is named by its project's number as well as its ID (#2569):
// Google's Bigtable_Change_Streams_to_Vector_Search template upserts and
// removes datapoints of projects/NUMBER/locations/REGION/indexes/ID, and
// the index is deleted by that name too. Another project's number, or
// another location, finds nothing.
func TestVectorSearchIndexByProjectNumber2569(t *testing.T) {
	ctx := context.Background()
	s, _, is, es, ms := newVSServer(t)
	op, err := is.CreateIndex(ctx, &aiplatformpb.CreateIndexRequest{Parent: vsParentName, Index: &aiplatformpb.Index{DisplayName: "stream",
		IndexUpdateMethod: aiplatformpb.Index_STREAM_UPDATE, Metadata: vsMeta(t, "", bruteCfg(3, vsSquaredL2))}})
	if err != nil {
		t.Fatal(err)
	}
	ix := opIndex(t, vsWait(t, s, op))
	project, location, id, err := parseChild("name", "indexes", ix.GetName())
	if err != nil {
		t.Fatal(err)
	}
	byNumber := fmt.Sprintf("projects/%d/locations/%s/indexes/%s", resource.ProjectNumber(project), location, id)
	e := publicEndpoint(t, s, es)
	if _, err := es.DeployIndex(ctx, &aiplatformpb.DeployIndexRequest{IndexEndpoint: e.GetName(),
		DeployedIndex: &aiplatformpb.DeployedIndex{Id: "live", Index: byNumber}}); err != nil {
		t.Fatalf("DeployIndex by number: %v", err)
	}
	if _, err := is.UpsertDatapoints(ctx, &aiplatformpb.UpsertDatapointsRequest{Index: byNumber,
		Datapoints: []*aiplatformpb.IndexDatapoint{vsDP("a", 0, 0, 0), vsDP("b", 1, 1, 1)}}); err != nil {
		t.Fatalf("UpsertDatapoints by number: %v", err)
	}
	if _, err := is.RemoveDatapoints(ctx, &aiplatformpb.RemoveDatapointsRequest{Index: byNumber, DatapointIds: []string{"a"}}); err != nil {
		t.Fatalf("RemoveDatapoints by number: %v", err)
	}
	resp, err := ms.ReadIndexDatapoints(ctx, &aiplatformpb.ReadIndexDatapointsRequest{IndexEndpoint: e.GetName(), DeployedIndexId: "live", Ids: []string{"a", "b"}})
	if err != nil || len(resp.GetDatapoints()) != 1 || resp.GetDatapoints()[0].GetDatapointId() != "b" {
		t.Errorf("the deployed index holds %v (%v); want b alone", resp.GetDatapoints(), err)
	}
	got, err := is.GetIndex(ctx, &aiplatformpb.GetIndexRequest{Name: byNumber})
	if err != nil || got.GetName() != ix.GetName() || len(got.GetDeployedIndexes()) != 1 {
		t.Errorf("GetIndex by number = %v, %v", got, err)
	}
	for _, other := range []string{
		fmt.Sprintf("projects/%d/locations/%s/indexes/%s", resource.ProjectNumber(project)+1, location, id),
		fmt.Sprintf("projects/%d/locations/europe-west4/indexes/%s", resource.ProjectNumber(project), id),
	} {
		if _, err := is.UpsertDatapoints(ctx, &aiplatformpb.UpsertDatapointsRequest{Index: other,
			Datapoints: []*aiplatformpb.IndexDatapoint{vsDP("c", 1, 1, 1)}}); status.Code(err) != codes.NotFound {
			t.Errorf("UpsertDatapoints of %s = %v, want NotFound", other, err)
		}
	}
	if _, err := es.UndeployIndex(ctx, &aiplatformpb.UndeployIndexRequest{IndexEndpoint: e.GetName(), DeployedIndexId: "live"}); err != nil {
		t.Fatal(err)
	}
	dop, err := is.DeleteIndex(ctx, &aiplatformpb.DeleteIndexRequest{Name: byNumber})
	if err != nil {
		t.Fatalf("DeleteIndex by number: %v", err)
	}
	vsWait(t, s, dop)
	if _, err := is.GetIndex(ctx, &aiplatformpb.GetIndexRequest{Name: ix.GetName()}); status.Code(err) != codes.NotFound {
		t.Errorf("GetIndex after the delete by number = %v, want NotFound", err)
	}
}
