package vertexai

import (
	"bytes"
	"context"
	"encoding/json"
	"hash/fnv"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/cloudburrow/cloudburrow/internal/embedding"
	"github.com/cloudburrow/cloudburrow/internal/localai"
)

// wordEmbedder embeds a text as its hashed bag of words, so texts sharing
// words are near.
type wordEmbedder struct{}

func (wordEmbedder) Model() string { return localai.EmbeddingGemmaONNXID }
func (wordEmbedder) Close() error  { return nil }
func (wordEmbedder) Embed(_ context.Context, in []embedding.Input, _ int, _ bool) ([]embedding.Output, error) {
	out := make([]embedding.Output, len(in))
	for i, x := range in {
		v := make([]float32, 64)
		for _, w := range strings.Fields(strings.ToLower(x.Content)) {
			h := fnv.New32a()
			_, _ = h.Write([]byte(strings.Trim(w, ".,?!")))
			v[h.Sum32()%64]++
		}
		out[i] = embedding.Output{Values: v}
	}
	return out, nil
}

// apRunner is a pipeline runner with Cloud Storage and one BigQuery table.
type apRunner struct {
	fakePipelineRunner
	schema string
	rows   string
}

func (r *apRunner) BigQueryREST(_ context.Context, method, path string, _ []byte) (int, []byte, error) {
	if strings.HasSuffix(path, "/data") || strings.Contains(path, "/data?") {
		return 200, []byte(`{"rows":` + r.rows + `}`), nil
	}
	return 200, []byte(`{"schema":` + r.schema + `}`), nil
}

func apWait[T any](t *testing.T, what string, f func() (T, bool)) T {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if v, ok := f(); ok {
			return v
		}
	}
	t.Fatalf("timed out waiting for %s", what)
	var zero T
	return zero
}

func TestTensorboard2402(t *testing.T) {
	s := NewServer(nil)
	s.SetAgentPlatformState(filepath.Join(t.TempDir(), "ap.json"))
	tb := &tensorboardService{s: s}
	ctx := context.Background()
	parent := "projects/p/locations/us-central1"
	op, err := tb.CreateTensorboard(ctx, &aiplatformpb.CreateTensorboardRequest{Parent: parent, Tensorboard: &aiplatformpb.Tensorboard{DisplayName: "tb", IsDefault: true}})
	if err != nil || !op.GetDone() {
		t.Fatalf("CreateTensorboard: %v %v", op, err)
	}
	board := &aiplatformpb.Tensorboard{}
	_ = op.GetResponse().UnmarshalTo(board)
	op2, _ := tb.CreateTensorboard(ctx, &aiplatformpb.CreateTensorboardRequest{Parent: parent, Tensorboard: &aiplatformpb.Tensorboard{DisplayName: "tb2", IsDefault: true}})
	if g, _ := tb.GetTensorboard(ctx, &aiplatformpb.GetTensorboardRequest{Name: board.GetName()}); g.GetIsDefault() {
		t.Error("the first tensorboard is still the default after a second default one")
	}
	_ = op2
	if _, err := tb.CreateTensorboardExperiment(ctx, &aiplatformpb.CreateTensorboardExperimentRequest{Parent: board.GetName(), TensorboardExperimentId: "Bad_ID"}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("a bad experiment ID: %v", err)
	}
	exp, err := tb.CreateTensorboardExperiment(ctx, &aiplatformpb.CreateTensorboardExperimentRequest{Parent: board.GetName(), TensorboardExperimentId: "exp-1",
		TensorboardExperiment: &aiplatformpb.TensorboardExperiment{DisplayName: "Experiment"}})
	if err != nil {
		t.Fatal(err)
	}
	runs, err := tb.BatchCreateTensorboardRuns(ctx, &aiplatformpb.BatchCreateTensorboardRunsRequest{Parent: exp.GetName(), Requests: []*aiplatformpb.CreateTensorboardRunRequest{
		{TensorboardRunId: "run-a", TensorboardRun: &aiplatformpb.TensorboardRun{DisplayName: "a"}},
		{TensorboardRunId: "run-b", TensorboardRun: &aiplatformpb.TensorboardRun{DisplayName: "b"}}}})
	if err != nil || len(runs.GetTensorboardRuns()) != 2 {
		t.Fatalf("BatchCreateTensorboardRuns: %v %v", runs, err)
	}
	if _, err := tb.CreateTensorboardRun(ctx, &aiplatformpb.CreateTensorboardRunRequest{Parent: exp.GetName(), TensorboardRunId: "run-c",
		TensorboardRun: &aiplatformpb.TensorboardRun{DisplayName: "a"}}); status.Code(err) != codes.AlreadyExists {
		t.Errorf("a duplicate run display name: %v", err)
	}
	run := runs.GetTensorboardRuns()[0].GetName()
	ts, err := tb.BatchCreateTensorboardTimeSeries(ctx, &aiplatformpb.BatchCreateTensorboardTimeSeriesRequest{Parent: exp.GetName(),
		Requests: []*aiplatformpb.CreateTensorboardTimeSeriesRequest{{Parent: run, TensorboardTimeSeries: &aiplatformpb.TensorboardTimeSeries{
			DisplayName: "loss", ValueType: aiplatformpb.TensorboardTimeSeries_SCALAR, PluginName: "scalars"}}}})
	if err != nil {
		t.Fatal(err)
	}
	series := ts.GetTensorboardTimeSeries()[0]
	var vals []*aiplatformpb.TimeSeriesDataPoint
	for i := int64(1); i <= 5; i++ {
		vals = append(vals, &aiplatformpb.TimeSeriesDataPoint{Step: i, Value: &aiplatformpb.TimeSeriesDataPoint_Scalar{Scalar: &aiplatformpb.Scalar{Value: 1 / float64(i)}}})
	}
	if _, err := tb.WriteTensorboardRunData(ctx, &aiplatformpb.WriteTensorboardRunDataRequest{TensorboardRun: run, TimeSeriesData: []*aiplatformpb.TimeSeriesData{
		{TensorboardTimeSeriesId: apID(series.GetName()), ValueType: aiplatformpb.TensorboardTimeSeries_SCALAR, Values: vals}}}); err != nil {
		t.Fatal(err)
	}
	// A repeated step overwrites.
	if _, err := tb.WriteTensorboardExperimentData(ctx, &aiplatformpb.WriteTensorboardExperimentDataRequest{TensorboardExperiment: exp.GetName(),
		WriteRunDataRequests: []*aiplatformpb.WriteTensorboardRunDataRequest{{TensorboardRun: run, TimeSeriesData: []*aiplatformpb.TimeSeriesData{
			{TensorboardTimeSeriesId: apID(series.GetName()), Values: []*aiplatformpb.TimeSeriesDataPoint{{Step: 5,
				Value: &aiplatformpb.TimeSeriesDataPoint_Scalar{Scalar: &aiplatformpb.Scalar{Value: 0.01}}}}}}}}}); err != nil {
		t.Fatal(err)
	}
	got, err := tb.ReadTensorboardTimeSeriesData(ctx, &aiplatformpb.ReadTensorboardTimeSeriesDataRequest{TensorboardTimeSeries: series.GetName()})
	if err != nil || len(got.GetTimeSeriesData().GetValues()) != 5 || got.GetTimeSeriesData().GetValues()[4].GetScalar().GetValue() != 0.01 {
		t.Fatalf("ReadTensorboardTimeSeriesData: %v %v", got, err)
	}
	few, _ := tb.ReadTensorboardTimeSeriesData(ctx, &aiplatformpb.ReadTensorboardTimeSeriesDataRequest{TensorboardTimeSeries: series.GetName(), MaxDataPoints: 2})
	if len(few.GetTimeSeriesData().GetValues()) != 2 {
		t.Errorf("max_data_points 2 read %d points", len(few.GetTimeSeriesData().GetValues()))
	}
	if _, err := tb.ReadTensorboardTimeSeriesData(ctx, &aiplatformpb.ReadTensorboardTimeSeriesDataRequest{TensorboardTimeSeries: series.GetName(), MaxDataPoints: 10001}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("max_data_points 10001: %v", err)
	}
	exp2, err := tb.ExportTensorboardTimeSeriesData(ctx, &aiplatformpb.ExportTensorboardTimeSeriesDataRequest{TensorboardTimeSeries: series.GetName(),
		Filter: "step >= 3", OrderBy: "step desc", PageSize: 2})
	if err != nil || len(exp2.GetTimeSeriesDataPoints()) != 2 || exp2.GetTimeSeriesDataPoints()[0].GetStep() != 5 || exp2.GetNextPageToken() == "" {
		t.Fatalf("Export: %v %v", exp2, err)
	}
	g, _ := tb.GetTensorboardTimeSeries(ctx, &aiplatformpb.GetTensorboardTimeSeriesRequest{Name: series.GetName()})
	if g.GetMetadata().GetMaxStep() != 5 {
		t.Errorf("metadata.max_step = %d", g.GetMetadata().GetMaxStep())
	}
	if _, err := tb.WriteTensorboardRunData(ctx, &aiplatformpb.WriteTensorboardRunDataRequest{TensorboardRun: run, TimeSeriesData: []*aiplatformpb.TimeSeriesData{
		{TensorboardTimeSeriesId: apID(series.GetName()), Values: []*aiplatformpb.TimeSeriesDataPoint{{Step: 1,
			Value: &aiplatformpb.TimeSeriesDataPoint_Tensor{Tensor: &aiplatformpb.TensorboardTensor{Value: []byte("x")}}}}}}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("a tensor into a scalar series: %v", err)
	}
	if b, _ := tb.GetTensorboard(ctx, &aiplatformpb.GetTensorboardRequest{Name: board.GetName()}); b.GetRunCount() != 2 {
		t.Errorf("run_count = %d", b.GetRunCount())
	}
	sz, _ := tb.ReadTensorboardSize(ctx, &aiplatformpb.ReadTensorboardSizeRequest{Tensorboard: board.GetName()})
	if sz.GetStorageSizeByte() == 0 {
		t.Error("ReadTensorboardSize = 0")
	}
	if _, err := tb.UpdateTensorboardRun(ctx, &aiplatformpb.UpdateTensorboardRunRequest{TensorboardRun: &aiplatformpb.TensorboardRun{Name: run, DisplayName: "renamed"},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"display_name"}}}); err != nil {
		t.Error(err)
	}

	// The REST surface, v1 and the v1beta1 bridge.
	for _, v := range []string{"v1", "v1beta1"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/"+v+"/"+exp.GetName()+"/runs?orderBy=display_name", nil)
		req.Host = "localhost"
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"displayName":"b"`) {
			t.Errorf("GET %s runs: %d %s", v, rec.Code, rec.Body.String())
		}
	}

	// The state survives a restart; delete cascades.
	s2 := NewServer(nil)
	s2.SetAgentPlatformState(filepath.Join(filepath.Dir(s.ap.file), "ap.json"))
	tb2 := &tensorboardService{s: s2}
	if d, err := tb2.ReadTensorboardTimeSeriesData(ctx, &aiplatformpb.ReadTensorboardTimeSeriesDataRequest{TensorboardTimeSeries: series.GetName()}); err != nil || len(d.GetTimeSeriesData().GetValues()) != 5 {
		t.Errorf("after a restart: %v %v", d, err)
	}
	if _, err := tb2.DeleteTensorboard(ctx, &aiplatformpb.DeleteTensorboardRequest{Name: board.GetName()}); err != nil {
		t.Fatal(err)
	}
	if _, err := tb2.GetTensorboardRun(ctx, &aiplatformpb.GetTensorboardRunRequest{Name: run}); status.Code(err) != codes.NotFound {
		t.Errorf("a run of a deleted tensorboard: %v", err)
	}
}

func TestFeatureStore2402(t *testing.T) {
	s := NewServer(nil)
	s.SetAgentPlatformState(filepath.Join(t.TempDir(), "ap.json"))
	r := &apRunner{schema: `{"fields":[{"name":"entity_id","type":"STRING"},{"name":"age","type":"INTEGER"},{"name":"score","type":"FLOAT"},` +
		`{"name":"emb","type":"FLOAT","mode":"REPEATED"},{"name":"feature_timestamp","type":"TIMESTAMP"}]}`,
		rows: `[{"f":[{"v":"alice"},{"v":"30"},{"v":"0.5"},{"v":[{"v":"1"},{"v":"0"}]},{"v":"1.0E9"}]},` +
			`{"f":[{"v":"alice"},{"v":"31"},{"v":"0.7"},{"v":[{"v":"1"},{"v":"0"}]},{"v":"2.0E9"}]},` +
			`{"f":[{"v":"bob"},{"v":"40"},{"v":"0.1"},{"v":[{"v":"0"},{"v":"1"}]},{"v":"1.0E9"}]}]`}
	s.SetPipelineRunner(r)
	defer s.stopScheduler()
	ctx := context.Background()
	reg := &featureRegistryService{s: s}
	admin := &featureOnlineAdminService{s: s}
	online := &featureOnlineService{s: s}
	parent := "projects/p/locations/us-central1"
	if _, err := reg.CreateFeatureGroup(ctx, &aiplatformpb.CreateFeatureGroupRequest{Parent: parent, FeatureGroupId: "1users",
		FeatureGroup: &aiplatformpb.FeatureGroup{}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("a bad feature group ID: %v", err)
	}
	if _, err := reg.CreateFeatureGroup(ctx, &aiplatformpb.CreateFeatureGroupRequest{Parent: parent, FeatureGroupId: "users",
		FeatureGroup: &aiplatformpb.FeatureGroup{Source: &aiplatformpb.FeatureGroup_BigQuery_{BigQuery: &aiplatformpb.FeatureGroup_BigQuery{
			BigQuerySource: &aiplatformpb.BigQuerySource{InputUri: "bq://p.ds.users"}}}}}); err != nil {
		t.Fatal(err)
	}
	g := parent + "/featureGroups/users"
	if _, err := reg.BatchCreateFeatures(ctx, &aiplatformpb.BatchCreateFeaturesRequest{Parent: g, Requests: []*aiplatformpb.CreateFeatureRequest{
		{FeatureId: "age", Feature: &aiplatformpb.Feature{}}, {FeatureId: "score", Feature: &aiplatformpb.Feature{}},
		{FeatureId: "emb", Feature: &aiplatformpb.Feature{}}}}); err != nil {
		t.Fatal(err)
	}
	// ListFeatures orders by feature_id, as its reference documents.
	if l, err := reg.ListFeatures(ctx, &aiplatformpb.ListFeaturesRequest{Parent: g, OrderBy: "feature_id desc"}); err != nil ||
		len(l.GetFeatures()) != 3 || !strings.HasSuffix(l.GetFeatures()[0].GetName(), "/score") {
		t.Errorf("ListFeatures order_by feature_id desc: %v %v", l.GetFeatures(), err)
	}
	if f, _ := reg.GetFeature(ctx, &aiplatformpb.GetFeatureRequest{Name: g + "/features/age"}); f.GetVersionColumnName() != "age" {
		t.Errorf("version_column_name = %q", f.GetVersionColumnName())
	}
	if _, err := reg.DeleteFeatureGroup(ctx, &aiplatformpb.DeleteFeatureGroupRequest{Name: g}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("deleting a group with features without force: %v", err)
	}
	if _, err := admin.CreateFeatureOnlineStore(ctx, &aiplatformpb.CreateFeatureOnlineStoreRequest{Parent: parent, FeatureOnlineStoreId: "opt",
		FeatureOnlineStore: &aiplatformpb.FeatureOnlineStore{StorageType: &aiplatformpb.FeatureOnlineStore_Optimized_{Optimized: &aiplatformpb.FeatureOnlineStore_Optimized{}}}}); err != nil {
		t.Fatal(err)
	}
	store := parent + "/featureOnlineStores/opt"
	if fos, _ := admin.GetFeatureOnlineStore(ctx, &aiplatformpb.GetFeatureOnlineStoreRequest{Name: store}); !strings.HasSuffix(fos.GetDedicatedServingEndpoint().GetPublicEndpointDomainName(), ".featurestore.vertexai.goog") ||
		fos.GetState() != aiplatformpb.FeatureOnlineStore_STABLE {
		t.Errorf("online store = %v", fos)
	}
	if _, err := admin.CreateFeatureView(ctx, &aiplatformpb.CreateFeatureViewRequest{Parent: store, FeatureViewId: "users_view", RunSyncImmediately: true,
		FeatureView: &aiplatformpb.FeatureView{Source: &aiplatformpb.FeatureView_FeatureRegistrySource_{FeatureRegistrySource: &aiplatformpb.FeatureView_FeatureRegistrySource{
			FeatureGroups: []*aiplatformpb.FeatureView_FeatureRegistrySource_FeatureGroup{{FeatureGroupId: "users", FeatureIds: []string{"age", "score", "emb"}}}}},
			IndexConfig: &aiplatformpb.FeatureView_IndexConfig{EmbeddingColumn: "emb", DistanceMeasureType: aiplatformpb.FeatureView_IndexConfig_DOT_PRODUCT_DISTANCE}}}); err != nil {
		t.Fatal(err)
	}
	view := store + "/featureViews/users_view"
	syncs := apWait(t, "the sync", func() (*aiplatformpb.ListFeatureViewSyncsResponse, bool) {
		l, _ := admin.ListFeatureViewSyncs(ctx, &aiplatformpb.ListFeatureViewSyncsRequest{Parent: view})
		return l, len(l.GetFeatureViewSyncs()) == 1 && l.GetFeatureViewSyncs()[0].GetFinalStatus() != nil
	})
	if sy := syncs.GetFeatureViewSyncs()[0]; sy.GetFinalStatus().GetCode() != 0 || sy.GetSyncSummary().GetRowSynced() != 2 {
		t.Fatalf("sync = %v", sy)
	}
	got, err := online.FetchFeatureValues(ctx, &aiplatformpb.FetchFeatureValuesRequest{FeatureView: view, DataKey: &aiplatformpb.FeatureViewDataKey{
		KeyOneof: &aiplatformpb.FeatureViewDataKey_Key{Key: "alice"}}})
	if err != nil {
		t.Fatal(err)
	}
	vals := map[string]*aiplatformpb.FeatureValue{}
	for _, f := range got.GetKeyValues().GetFeatures() {
		vals[f.GetName()] = f.GetValue()
	}
	if vals["age"].GetInt64Value() != 31 || vals["score"].GetDoubleValue() != 0.7 {
		t.Errorf("alice's latest values = %v", vals)
	}
	ps, _ := online.FetchFeatureValues(ctx, &aiplatformpb.FetchFeatureValuesRequest{FeatureView: view, DataFormat: aiplatformpb.FeatureViewDataFormat_PROTO_STRUCT,
		DataKey: &aiplatformpb.FeatureViewDataKey{KeyOneof: &aiplatformpb.FeatureViewDataKey_Key{Key: "bob"}}})
	if ps.GetProtoStruct().GetFields()["age"].GetNumberValue() != 40 {
		t.Errorf("PROTO_STRUCT = %v", ps)
	}
	if _, err := online.FetchFeatureValues(ctx, &aiplatformpb.FetchFeatureValuesRequest{FeatureView: view, DataKey: &aiplatformpb.FeatureViewDataKey{
		KeyOneof: &aiplatformpb.FeatureViewDataKey_Key{Key: "carol"}}}); status.Code(err) != codes.NotFound {
		t.Errorf("a missing key: %v", err)
	}
	nn, err := online.SearchNearestEntities(ctx, &aiplatformpb.SearchNearestEntitiesRequest{FeatureView: view, Query: &aiplatformpb.NearestNeighborQuery{
		Instance: &aiplatformpb.NearestNeighborQuery_Embedding_{Embedding: &aiplatformpb.NearestNeighborQuery_Embedding{Value: []float32{0, 1}}}, NeighborCount: 1}})
	if err != nil || len(nn.GetNearestNeighbors().GetNeighbors()) != 1 || nn.GetNearestNeighbors().GetNeighbors()[0].GetEntityId() != "bob" {
		t.Errorf("SearchNearestEntities: %v %v", nn, err)
	}
	if _, err := admin.DeleteFeatureOnlineStore(ctx, &aiplatformpb.DeleteFeatureOnlineStoreRequest{Name: store}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("deleting a store with views without force: %v", err)
	}
	if _, err := admin.DeleteFeatureOnlineStore(ctx, &aiplatformpb.DeleteFeatureOnlineStoreRequest{Name: store, Force: true}); err != nil {
		t.Error(err)
	}
	s.waitAgentPlatform()
}

func TestRAGEngine2402(t *testing.T) {
	s := NewServer(nil)
	s.SetAgentPlatformState(filepath.Join(t.TempDir(), "ap.json"))
	s.SetEmbedder(wordEmbedder{}, nil)
	r := &apRunner{}
	r.objects = map[string][]byte{
		"docs/corpus/cats.txt":  []byte("Cats are small furry animals that purr and like to sleep in the sun."),
		"docs/corpus/ships.md":  []byte("Container ships carry cargo across the ocean between ports."),
		"docs/corpus/page.html": []byte("<html><body><p>Volcanoes erupt lava and ash.</p></body></html>"),
		"docs/corpus/doc.pdf":   []byte("%PDF-1.4"),
	}
	s.SetPipelineRunner(r)
	defer s.stopScheduler()
	ctx := context.Background()
	data := &ragDataService{s: s}
	rag := &ragService{s: s}
	parent := "projects/p/locations/us-central1"
	model := parent + "/publishers/google/models/" + localai.EmbeddingGemmaONNXID
	op, err := data.CreateRagCorpus(ctx, &aiplatformpb.CreateRagCorpusRequest{Parent: parent, RagCorpus: &aiplatformpb.RagCorpus{DisplayName: "docs",
		BackendConfig: &aiplatformpb.RagCorpus_VectorDbConfig{VectorDbConfig: &aiplatformpb.RagVectorDbConfig{RagEmbeddingModelConfig: &aiplatformpb.RagEmbeddingModelConfig{
			ModelConfig: &aiplatformpb.RagEmbeddingModelConfig_VertexPredictionEndpoint_{VertexPredictionEndpoint: &aiplatformpb.RagEmbeddingModelConfig_VertexPredictionEndpoint{Endpoint: model}}}}}}})
	if err != nil {
		t.Fatal(err)
	}
	corpus := &aiplatformpb.RagCorpus{}
	_ = op.GetResponse().UnmarshalTo(corpus)
	imp, err := data.ImportRagFiles(ctx, &aiplatformpb.ImportRagFilesRequest{Parent: corpus.GetName(), ImportRagFilesConfig: &aiplatformpb.ImportRagFilesConfig{
		ImportSource: &aiplatformpb.ImportRagFilesConfig_GcsSource{GcsSource: &aiplatformpb.GcsSource{Uris: []string{"gs://docs/corpus/"}}},
		RagFileTransformationConfig: &aiplatformpb.RagFileTransformationConfig{RagFileChunkingConfig: &aiplatformpb.RagFileChunkingConfig{
			ChunkingConfig: &aiplatformpb.RagFileChunkingConfig_FixedLengthChunking_{FixedLengthChunking: &aiplatformpb.RagFileChunkingConfig_FixedLengthChunking{ChunkSize: 8, ChunkOverlap: 2}}}}}})
	if err != nil {
		t.Fatal(err)
	}
	done := apWait(t, "the import", func() (*aiplatformpb.ImportRagFilesResponse, bool) {
		o, _ := s.opView(imp.GetName())
		resp := &aiplatformpb.ImportRagFilesResponse{}
		if o.GetDone() {
			_ = o.GetResponse().UnmarshalTo(resp)
		}
		return resp, o.GetDone()
	})
	if done.GetImportedRagFilesCount() != 3 || done.GetFailedRagFilesCount() != 1 {
		t.Fatalf("import = %v", done)
	}
	got, err := rag.RetrieveContexts(ctx, &aiplatformpb.RetrieveContextsRequest{Parent: parent, Query: &aiplatformpb.RagQuery{
		Query: &aiplatformpb.RagQuery_Text{Text: "which animals purr?"}, RagRetrievalConfig: &aiplatformpb.RagRetrievalConfig{TopK: 1}},
		DataSource: &aiplatformpb.RetrieveContextsRequest_VertexRagStore_{VertexRagStore: &aiplatformpb.RetrieveContextsRequest_VertexRagStore{
			RagResources: []*aiplatformpb.RetrieveContextsRequest_VertexRagStore_RagResource{{RagCorpus: corpus.GetName()}}}}})
	if err != nil || len(got.GetContexts().GetContexts()) != 1 || got.GetContexts().GetContexts()[0].GetSourceUri() != "gs://docs/corpus/cats.txt" {
		t.Fatalf("RetrieveContexts: %v %v", got, err)
	}
	// Re-importing unchanged files skips them.
	imp2, _ := data.ImportRagFiles(ctx, &aiplatformpb.ImportRagFilesRequest{Parent: corpus.GetName(), ImportRagFilesConfig: &aiplatformpb.ImportRagFilesConfig{
		ImportSource: &aiplatformpb.ImportRagFilesConfig_GcsSource{GcsSource: &aiplatformpb.GcsSource{Uris: []string{"gs://docs/corpus/*.txt"}}},
		// The default parser, as the Python SDK sends it with every import.
		RagFileParsingConfig: &aiplatformpb.RagFileParsingConfig{}}})
	if _, err := data.ImportRagFiles(ctx, &aiplatformpb.ImportRagFilesRequest{Parent: corpus.GetName(), ImportRagFilesConfig: &aiplatformpb.ImportRagFilesConfig{
		ImportSource: &aiplatformpb.ImportRagFilesConfig_GcsSource{GcsSource: &aiplatformpb.GcsSource{Uris: []string{"gs://docs/corpus/*.txt"}}},
		RagFileParsingConfig: &aiplatformpb.RagFileParsingConfig{Parser: &aiplatformpb.RagFileParsingConfig_LlmParser_{
			LlmParser: &aiplatformpb.RagFileParsingConfig_LlmParser{ModelName: "gemini"}}}}}); status.Code(err) != codes.Unimplemented {
		t.Errorf("an import with the LLM parser: %v, want UNIMPLEMENTED", err)
	}
	done2 := apWait(t, "the second import", func() (*aiplatformpb.ImportRagFilesResponse, bool) {
		o, _ := s.opView(imp2.GetName())
		resp := &aiplatformpb.ImportRagFilesResponse{}
		if o.GetDone() {
			_ = o.GetResponse().UnmarshalTo(resp)
		}
		return resp, o.GetDone()
	})
	if done2.GetSkippedRagFilesCount() != 1 {
		t.Errorf("re-import = %v", done2)
	}

	// A multipart upload.
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	mp, _ := mw.CreateFormField("metadata")
	_ = json.NewEncoder(mp).Encode(map[string]any{"ragFile": map[string]any{"displayName": "notes.txt"}})
	fp, _ := mw.CreateFormFile("file", "notes.txt")
	_, _ = fp.Write([]byte("Glaciers are slow rivers of ice."))
	_ = mw.Close()
	req := httptest.NewRequest(http.MethodPost, "/upload/v1/"+corpus.GetName()+"/ragFiles:upload", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Host = "localhost"
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"ragFile"`) {
		t.Fatalf("upload: %d %s", rec.Code, rec.Body.String())
	}
	files, _ := data.ListRagFiles(ctx, &aiplatformpb.ListRagFilesRequest{Parent: corpus.GetName()})
	if len(files.GetRagFiles()) != 4 {
		t.Errorf("%d files", len(files.GetRagFiles()))
	}
	if _, err := data.DeleteRagCorpus(ctx, &aiplatformpb.DeleteRagCorpusRequest{Name: corpus.GetName()}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("deleting a corpus with files without force: %v", err)
	}
	// Unprovisioning deletes every corpus.
	if _, err := data.UpdateRagEngineConfig(ctx, &aiplatformpb.UpdateRagEngineConfigRequest{RagEngineConfig: &aiplatformpb.RagEngineConfig{
		Name: parent + "/ragEngineConfig", RagManagedDbConfig: &aiplatformpb.RagManagedDbConfig{Tier: &aiplatformpb.RagManagedDbConfig_Unprovisioned_{
			Unprovisioned: &aiplatformpb.RagManagedDbConfig_Unprovisioned{}}}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := data.GetRagCorpus(ctx, &aiplatformpb.GetRagCorpusRequest{Name: corpus.GetName()}); status.Code(err) != codes.NotFound {
		t.Errorf("a corpus after unprovisioning: %v", err)
	}
	if _, err := data.CreateRagCorpus(ctx, &aiplatformpb.CreateRagCorpusRequest{Parent: parent, RagCorpus: &aiplatformpb.RagCorpus{DisplayName: "x"}}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("a corpus while unprovisioned: %v", err)
	}
	// The default model is not substituted.
	_, _ = data.UpdateRagEngineConfig(ctx, &aiplatformpb.UpdateRagEngineConfigRequest{RagEngineConfig: &aiplatformpb.RagEngineConfig{
		Name: parent + "/ragEngineConfig", RagManagedDbConfig: &aiplatformpb.RagManagedDbConfig{Tier: &aiplatformpb.RagManagedDbConfig_Basic_{Basic: &aiplatformpb.RagManagedDbConfig_Basic{}}}}})
	op3, err := data.CreateRagCorpus(ctx, &aiplatformpb.CreateRagCorpusRequest{Parent: parent, RagCorpus: &aiplatformpb.RagCorpus{DisplayName: "default"}})
	if err != nil {
		t.Fatal(err)
	}
	c3 := &aiplatformpb.RagCorpus{}
	_ = op3.GetResponse().UnmarshalTo(c3)
	if _, err := rag.RetrieveContexts(ctx, &aiplatformpb.RetrieveContextsRequest{Parent: parent, Query: &aiplatformpb.RagQuery{Query: &aiplatformpb.RagQuery_Text{Text: "x"}},
		DataSource: &aiplatformpb.RetrieveContextsRequest_VertexRagStore_{VertexRagStore: &aiplatformpb.RetrieveContextsRequest_VertexRagStore{
			RagResources: []*aiplatformpb.RetrieveContextsRequest_VertexRagStore_RagResource{{RagCorpus: c3.GetName()}}}}}); status.Code(err) != codes.NotFound ||
		!strings.Contains(err.Error(), "No substitution") {
		t.Errorf("text-embedding-005: %v", err)
	}
	s.waitAgentPlatform()
}

// The Python SDK's upload_file sends the metadata part as str() of a dict.
func TestRagUploadPythonLiteral2402(t *testing.T) {
	in := `{'rag_file': {'display_name': "it's.txt", 'description': 'a\'b'}, 'upload_rag_file_config': {'rag_file_transformation_config': ` +
		`{'rag_file_chunking_config': {'fixed_length_chunking': {'chunk_size': 64, 'chunk_overlap': 8}}}}, 'x': [True, False, None]}`
	j, ok := pythonLiteralJSON([]byte(in))
	if !ok {
		t.Fatalf("not converted: %s", j)
	}
	var m map[string]any
	if err := json.Unmarshal(j, &m); err != nil {
		t.Fatal(err)
	}
	f := m["rag_file"].(map[string]any)
	if f["display_name"] != "it's.txt" || f["description"] != "a'b" || len(m["x"].([]any)) != 3 || m["x"].([]any)[0] != true {
		t.Errorf("converted = %s", j)
	}
	if _, ok := pythonLiteralJSON([]byte(`{'open`)); ok {
		t.Error("an unterminated string converted")
	}
}
