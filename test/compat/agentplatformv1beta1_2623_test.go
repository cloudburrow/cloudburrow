//go:build compat

package compat

import (
	"context"
	"strings"
	"testing"
	"time"

	aiplatform "cloud.google.com/go/aiplatform/apiv1"
	"cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
	aiplatformbeta "cloud.google.com/go/aiplatform/apiv1beta1"
	betapb "cloud.google.com/go/aiplatform/apiv1beta1/aiplatformpb"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// The #2402 tests' Tensorboard, Feature Store and RAG Engine, through the
// v1beta1 clients (#2623). They need what those need: the localai shard's
// endpoint (EMBEDDINGS), its BigQuery and Cloud Storage.

func apBetaFeatureMap(r *betapb.FetchFeatureValuesResponse) map[string]*betapb.FeatureValue {
	out := map[string]*betapb.FeatureValue{}
	for _, f := range r.GetKeyValues().GetFeatures() {
		out[f.GetName()] = f.GetValue()
	}
	return out
}

// apBetaRagStore names one corpus for a v1beta1 retrieval.
func apBetaRagStore(corpus string) *betapb.RetrieveContextsRequest_VertexRagStore_ {
	return &betapb.RetrieveContextsRequest_VertexRagStore_{VertexRagStore: &betapb.RetrieveContextsRequest_VertexRagStore{
		RagResources: []*betapb.RetrieveContextsRequest_VertexRagStore_RagResource{{RagCorpus: corpus}}}}
}

// covers: google.cloud.aiplatform.v1beta1.TensorboardService/BatchCreateTensorboardRuns, google.cloud.aiplatform.v1beta1.TensorboardService/BatchCreateTensorboardTimeSeries, google.cloud.aiplatform.v1beta1.TensorboardService/BatchReadTensorboardTimeSeriesData, google.cloud.aiplatform.v1beta1.TensorboardService/CreateTensorboard, google.cloud.aiplatform.v1beta1.TensorboardService/DeleteTensorboard, google.cloud.aiplatform.v1beta1.TensorboardService/DeleteTensorboardRun, google.cloud.aiplatform.v1beta1.TensorboardService/DeleteTensorboardTimeSeries, google.cloud.aiplatform.v1beta1.TensorboardService/ExportTensorboardTimeSeriesData, google.cloud.aiplatform.v1beta1.TensorboardService/GetTensorboardExperiment, google.cloud.aiplatform.v1beta1.TensorboardService/GetTensorboardRun, google.cloud.aiplatform.v1beta1.TensorboardService/GetTensorboardTimeSeries, google.cloud.aiplatform.v1beta1.TensorboardService/ListTensorboards, google.cloud.aiplatform.v1beta1.TensorboardService/ReadTensorboardSize, google.cloud.aiplatform.v1beta1.TensorboardService/ReadTensorboardUsage, google.cloud.aiplatform.v1beta1.TensorboardService/UpdateTensorboard, google.cloud.aiplatform.v1beta1.TensorboardService/UpdateTensorboardExperiment, google.cloud.aiplatform.v1beta1.TensorboardService/UpdateTensorboardRun, google.cloud.aiplatform.v1beta1.TensorboardService/UpdateTensorboardTimeSeries, google.cloud.aiplatform.v1beta1.TensorboardService/WriteTensorboardExperimentData, google.cloud.aiplatform.v1beta1.TensorboardService/WriteTensorboardRunData, google.cloud.aiplatform.v1beta1.TensorboardService/CreateTensorboardExperiment, google.cloud.aiplatform.v1beta1.TensorboardService/CreateTensorboardRun, google.cloud.aiplatform.v1beta1.TensorboardService/CreateTensorboardTimeSeries, google.cloud.aiplatform.v1beta1.TensorboardService/DeleteTensorboardExperiment, google.cloud.aiplatform.v1beta1.TensorboardService/GetTensorboard, google.cloud.aiplatform.v1beta1.TensorboardService/ListTensorboardExperiments, google.cloud.aiplatform.v1beta1.TensorboardService/ListTensorboardRuns, google.cloud.aiplatform.v1beta1.TensorboardService/ListTensorboardTimeSeries, google.cloud.aiplatform.v1beta1.TensorboardService/ReadTensorboardTimeSeriesData
//
// TestAgentPlatformTensorboardV1Beta1_2623 (#2623): TestAgentPlatformTensorboard2402's
// TensorBoard, experiment, runs, series, writes, reads, updates, refusals
// and deletes, through the official v1beta1 Go client, which gcloud's beta
// track and the v1beta1 SDKs call: v1beta1 serves what v1 serves, and its
// operations answer v1beta1's messages, which the client's Wait unpacks.
// v1beta1's ReadTensorboardBlobData, a stream, is UNIMPLEMENTED.
func TestAgentPlatformTensorboardV1Beta1_2623(t *testing.T) {
	h := New(t)
	endpoint := apEndpoint(h)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	c, err := aiplatformbeta.NewTensorboardClient(ctx, vertexOpts(endpoint)...)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	parent := runParent(h)
	suffix := apSuffix()
	op, err := c.CreateTensorboard(ctx, &betapb.CreateTensorboardRequest{Parent: parent, Tensorboard: &betapb.Tensorboard{
		DisplayName: "tb-" + suffix, Description: "compat", IsDefault: true, Labels: map[string]string{"compat": "t2623"}}})
	if err != nil {
		t.Fatalf("CreateTensorboard: %v", err)
	}
	board, err := op.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateTensorboard's operation: %v", err)
	}
	defer func() {
		if op, err := c.DeleteTensorboard(context.Background(), &betapb.DeleteTensorboardRequest{Name: board.GetName()}); err == nil {
			_ = op.Wait(context.Background())
		}
	}()
	if !strings.HasPrefix(board.GetName(), parent+"/tensorboards/") || board.GetBlobStoragePathPrefix() == "" || board.GetEtag() == "" {
		t.Errorf("the TensorBoard = %v", board)
	}
	op2, err := c.CreateTensorboard(ctx, &betapb.CreateTensorboardRequest{Parent: parent, Tensorboard: &betapb.Tensorboard{
		DisplayName: "tb2-" + suffix, IsDefault: true}})
	if err != nil {
		t.Fatal(err)
	}
	board2, err := op2.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if g, err := c.GetTensorboard(ctx, &betapb.GetTensorboardRequest{Name: board.GetName()}); err != nil || g.GetIsDefault() {
		t.Errorf("the first TensorBoard after a second default: %v %v", g.GetIsDefault(), err)
	}
	var listed []string
	for it := c.ListTensorboards(ctx, &betapb.ListTensorboardsRequest{Parent: parent, Filter: `display_name="tb-` + suffix + `"`}); ; {
		b, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatalf("ListTensorboards: %v", err)
		}
		listed = append(listed, b.GetName())
	}
	if len(listed) != 1 || listed[0] != board.GetName() {
		t.Errorf("ListTensorboards with a filter = %v", listed)
	}
	if dop, err := c.DeleteTensorboard(ctx, &betapb.DeleteTensorboardRequest{Name: board2.GetName()}); err != nil || dop.Wait(ctx) != nil {
		t.Errorf("DeleteTensorboard: %v", err)
	}
	uop, err := c.UpdateTensorboard(ctx, &betapb.UpdateTensorboardRequest{Tensorboard: &betapb.Tensorboard{Name: board.GetName(),
		Description: "updated"}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"description"}}})
	if err != nil {
		t.Fatalf("UpdateTensorboard: %v", err)
	}
	if b, err := uop.Wait(ctx); err != nil || b.GetDescription() != "updated" || b.GetDisplayName() != "tb-"+suffix {
		t.Errorf("UpdateTensorboard: %v %v", b, err)
	}

	if _, err := c.CreateTensorboardExperiment(ctx, &betapb.CreateTensorboardExperimentRequest{Parent: board.GetName(), TensorboardExperimentId: "Bad_ID"}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("an experiment ID out of its pattern: %v, want INVALID_ARGUMENT", err)
	}
	exp, err := c.CreateTensorboardExperiment(ctx, &betapb.CreateTensorboardExperimentRequest{Parent: board.GetName(), TensorboardExperimentId: "exp-1",
		TensorboardExperiment: &betapb.TensorboardExperiment{DisplayName: "Experiment one", Source: "compat"}})
	if err != nil {
		t.Fatalf("CreateTensorboardExperiment: %v", err)
	}
	if e, err := c.UpdateTensorboardExperiment(ctx, &betapb.UpdateTensorboardExperimentRequest{TensorboardExperiment: &betapb.TensorboardExperiment{
		Name: exp.GetName(), Description: "first"}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"description"}}}); err != nil || e.GetDescription() != "first" {
		t.Errorf("UpdateTensorboardExperiment: %v %v", e, err)
	}
	if e, err := c.GetTensorboardExperiment(ctx, &betapb.GetTensorboardExperimentRequest{Name: exp.GetName()}); err != nil || e.GetSource() != "compat" {
		t.Errorf("GetTensorboardExperiment: %v %v", e, err)
	}
	if l, err := c.ListTensorboardExperiments(ctx, &betapb.ListTensorboardExperimentsRequest{Parent: board.GetName()}).Next(); err != nil || l.GetName() != exp.GetName() {
		t.Errorf("ListTensorboardExperiments: %v %v", l, err)
	}
	runA, err := c.CreateTensorboardRun(ctx, &betapb.CreateTensorboardRunRequest{Parent: exp.GetName(), TensorboardRunId: "run-a",
		TensorboardRun: &betapb.TensorboardRun{DisplayName: "a"}})
	if err != nil {
		t.Fatalf("CreateTensorboardRun: %v", err)
	}
	batch, err := c.BatchCreateTensorboardRuns(ctx, &betapb.BatchCreateTensorboardRunsRequest{Parent: exp.GetName(), Requests: []*betapb.CreateTensorboardRunRequest{
		{Parent: exp.GetName(), TensorboardRunId: "run-b", TensorboardRun: &betapb.TensorboardRun{DisplayName: "b"}},
		{Parent: exp.GetName(), TensorboardRunId: "run-c", TensorboardRun: &betapb.TensorboardRun{DisplayName: "c"}}}})
	if err != nil || len(batch.GetTensorboardRuns()) != 2 {
		t.Fatalf("BatchCreateTensorboardRuns: %v %v", batch, err)
	}
	if _, err := c.CreateTensorboardRun(ctx, &betapb.CreateTensorboardRunRequest{Parent: exp.GetName(), TensorboardRunId: "run-d",
		TensorboardRun: &betapb.TensorboardRun{DisplayName: "a"}}); status.Code(err) != codes.AlreadyExists {
		t.Errorf("a run with a taken display name: %v, want ALREADY_EXISTS", err)
	}
	if r, err := c.UpdateTensorboardRun(ctx, &betapb.UpdateTensorboardRunRequest{TensorboardRun: &betapb.TensorboardRun{Name: batch.GetTensorboardRuns()[1].GetName(),
		DisplayName: "c2"}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"display_name"}}}); err != nil || r.GetDisplayName() != "c2" {
		t.Errorf("UpdateTensorboardRun: %v %v", r, err)
	}
	var runs []string
	for it := c.ListTensorboardRuns(ctx, &betapb.ListTensorboardRunsRequest{Parent: exp.GetName(), OrderBy: "display_name desc"}); ; {
		r, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatalf("ListTensorboardRuns: %v", err)
		}
		runs = append(runs, r.GetDisplayName())
	}
	if strings.Join(runs, ",") != "c2,b,a" {
		t.Errorf("ListTensorboardRuns by display_name desc = %v", runs)
	}

	loss, err := c.CreateTensorboardTimeSeries(ctx, &betapb.CreateTensorboardTimeSeriesRequest{Parent: runA.GetName(), TensorboardTimeSeries: &betapb.TensorboardTimeSeries{
		DisplayName: "loss", ValueType: betapb.TensorboardTimeSeries_SCALAR, PluginName: "scalars"}})
	if err != nil {
		t.Fatalf("CreateTensorboardTimeSeries: %v", err)
	}
	more, err := c.BatchCreateTensorboardTimeSeries(ctx, &betapb.BatchCreateTensorboardTimeSeriesRequest{Parent: exp.GetName(),
		Requests: []*betapb.CreateTensorboardTimeSeriesRequest{
			{Parent: runA.GetName(), TensorboardTimeSeries: &betapb.TensorboardTimeSeries{DisplayName: "weights", ValueType: betapb.TensorboardTimeSeries_TENSOR}},
			{Parent: runA.GetName(), TensorboardTimeSeries: &betapb.TensorboardTimeSeries{DisplayName: "images", ValueType: betapb.TensorboardTimeSeries_BLOB_SEQUENCE}},
			{Parent: batch.GetTensorboardRuns()[0].GetName(), TensorboardTimeSeries: &betapb.TensorboardTimeSeries{DisplayName: "loss", ValueType: betapb.TensorboardTimeSeries_SCALAR}}}})
	if err != nil || len(more.GetTensorboardTimeSeries()) != 3 {
		t.Fatalf("BatchCreateTensorboardTimeSeries: %v %v", more, err)
	}
	weights, images, lossB := more.GetTensorboardTimeSeries()[0], more.GetTensorboardTimeSeries()[1], more.GetTensorboardTimeSeries()[2]
	last := func(name string) string { return name[strings.LastIndex(name, "/")+1:] }
	var points []*betapb.TimeSeriesDataPoint
	for i := int64(1); i <= 20; i++ {
		points = append(points, &betapb.TimeSeriesDataPoint{Step: i, WallTime: timestamppb.New(time.Unix(1_700_000_000+i, 0)),
			Value: &betapb.TimeSeriesDataPoint_Scalar{Scalar: &betapb.Scalar{Value: 1 / float64(i)}}})
	}
	if _, err := c.WriteTensorboardRunData(ctx, &betapb.WriteTensorboardRunDataRequest{TensorboardRun: runA.GetName(), TimeSeriesData: []*betapb.TimeSeriesData{
		{TensorboardTimeSeriesId: last(loss.GetName()), ValueType: betapb.TensorboardTimeSeries_SCALAR, Values: points},
		{TensorboardTimeSeriesId: last(weights.GetName()), ValueType: betapb.TensorboardTimeSeries_TENSOR, Values: []*betapb.TimeSeriesDataPoint{
			{Step: 1, Value: &betapb.TimeSeriesDataPoint_Tensor{Tensor: &betapb.TensorboardTensor{Value: []byte("tensor-bytes"), VersionNumber: 1}}}}},
		{TensorboardTimeSeriesId: last(images.GetName()), ValueType: betapb.TensorboardTimeSeries_BLOB_SEQUENCE, Values: []*betapb.TimeSeriesDataPoint{
			{Step: 1, Value: &betapb.TimeSeriesDataPoint_Blobs{Blobs: &betapb.TensorboardBlobSequence{Values: []*betapb.TensorboardBlob{
				{Id: "img-1", Data: []byte("PNGDATA")}, {Id: "img-2", Data: []byte("MOREDATA")}}}}}}}}}); err != nil {
		t.Fatalf("WriteTensorboardRunData: %v", err)
	}
	// A repeated step overwrites; the experiment's write reaches a second run.
	if _, err := c.WriteTensorboardExperimentData(ctx, &betapb.WriteTensorboardExperimentDataRequest{TensorboardExperiment: exp.GetName(),
		WriteRunDataRequests: []*betapb.WriteTensorboardRunDataRequest{
			{TensorboardRun: runA.GetName(), TimeSeriesData: []*betapb.TimeSeriesData{{TensorboardTimeSeriesId: last(loss.GetName()),
				ValueType: betapb.TensorboardTimeSeries_SCALAR, Values: []*betapb.TimeSeriesDataPoint{{Step: 20,
					Value: &betapb.TimeSeriesDataPoint_Scalar{Scalar: &betapb.Scalar{Value: 0.001}}}}}}},
			{TensorboardRun: batch.GetTensorboardRuns()[0].GetName(), TimeSeriesData: []*betapb.TimeSeriesData{{TensorboardTimeSeriesId: last(lossB.GetName()),
				ValueType: betapb.TensorboardTimeSeries_SCALAR, Values: []*betapb.TimeSeriesDataPoint{{Step: 1,
					Value: &betapb.TimeSeriesDataPoint_Scalar{Scalar: &betapb.Scalar{Value: 2}}}}}}}}}); err != nil {
		t.Fatalf("WriteTensorboardExperimentData: %v", err)
	}
	if _, err := c.WriteTensorboardRunData(ctx, &betapb.WriteTensorboardRunDataRequest{TensorboardRun: runA.GetName(), TimeSeriesData: []*betapb.TimeSeriesData{
		{TensorboardTimeSeriesId: last(loss.GetName()), ValueType: betapb.TensorboardTimeSeries_SCALAR, Values: []*betapb.TimeSeriesDataPoint{{Step: 1,
			Value: &betapb.TimeSeriesDataPoint_Tensor{Tensor: &betapb.TensorboardTensor{Value: []byte("x")}}}}}}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("a tensor written to a scalar series: %v, want INVALID_ARGUMENT", err)
	}
	all, err := c.ReadTensorboardTimeSeriesData(ctx, &betapb.ReadTensorboardTimeSeriesDataRequest{TensorboardTimeSeries: loss.GetName()})
	if err != nil {
		t.Fatalf("ReadTensorboardTimeSeriesData: %v", err)
	}
	vals := all.GetTimeSeriesData().GetValues()
	if len(vals) != 20 || vals[19].GetStep() != 20 || vals[19].GetScalar().GetValue() != 0.001 || vals[0].GetWallTime().AsTime().Unix() != 1_700_000_001 {
		t.Errorf("every point: %d values, last %v", len(vals), vals[len(vals)-1])
	}
	if few, err := c.ReadTensorboardTimeSeriesData(ctx, &betapb.ReadTensorboardTimeSeriesDataRequest{TensorboardTimeSeries: loss.GetName(), MaxDataPoints: 5}); err != nil ||
		len(few.GetTimeSeriesData().GetValues()) != 5 {
		t.Errorf("max_data_points 5: %v %v", few, err)
	}
	if _, err := c.ReadTensorboardTimeSeriesData(ctx, &betapb.ReadTensorboardTimeSeriesDataRequest{TensorboardTimeSeries: loss.GetName(), MaxDataPoints: 10001}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("max_data_points 10001: %v, want INVALID_ARGUMENT", err)
	}
	br, err := c.BatchReadTensorboardTimeSeriesData(ctx, &betapb.BatchReadTensorboardTimeSeriesDataRequest{Tensorboard: board.GetName(),
		TimeSeries: []string{loss.GetName(), lossB.GetName()}})
	if err != nil || len(br.GetTimeSeriesData()) != 2 || len(br.GetTimeSeriesData()[1].GetValues()) != 1 {
		t.Errorf("BatchReadTensorboardTimeSeriesData: %v %v", br, err)
	}
	var steps []int64
	for it := c.ExportTensorboardTimeSeriesData(ctx, &betapb.ExportTensorboardTimeSeriesDataRequest{TensorboardTimeSeries: loss.GetName(),
		Filter: "step >= 15", OrderBy: "step desc", PageSize: 2}); ; {
		p, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatalf("ExportTensorboardTimeSeriesData: %v", err)
		}
		steps = append(steps, p.GetStep())
	}
	if len(steps) != 6 || steps[0] != 20 || steps[5] != 15 {
		t.Errorf("Export of step >= 15 by step desc, two a page = %v", steps)
	}
	if got, err := c.ReadTensorboardTimeSeriesData(ctx, &betapb.ReadTensorboardTimeSeriesDataRequest{TensorboardTimeSeries: weights.GetName()}); err != nil ||
		string(got.GetTimeSeriesData().GetValues()[0].GetTensor().GetValue()) != "tensor-bytes" {
		t.Errorf("the tensor series: %v %v", got, err)
	}
	// v1beta1's ReadTensorboardBlobData, a server stream, is not bridged:
	// it answers UNIMPLEMENTED (v1's serves the blobs).
	if stream, err := c.ReadTensorboardBlobData(ctx, &betapb.ReadTensorboardBlobDataRequest{TimeSeries: images.GetName(), BlobIds: []string{"img-1"}}); err == nil {
		if _, err := stream.Recv(); status.Code(err) != codes.Unimplemented {
			t.Errorf("v1beta1 ReadTensorboardBlobData: %v, want UNIMPLEMENTED", err)
		}
	} else if status.Code(err) != codes.Unimplemented {
		t.Errorf("v1beta1 ReadTensorboardBlobData: %v, want UNIMPLEMENTED", err)
	}
	g, err := c.GetTensorboardTimeSeries(ctx, &betapb.GetTensorboardTimeSeriesRequest{Name: loss.GetName()})
	if err != nil || g.GetMetadata().GetMaxStep() != 20 || g.GetMetadata().GetMaxWallTime() == nil {
		t.Errorf("the series' metadata: %v %v", g.GetMetadata(), err)
	}
	if g, err := c.GetTensorboardTimeSeries(ctx, &betapb.GetTensorboardTimeSeriesRequest{Name: images.GetName()}); err != nil || g.GetMetadata().GetMaxBlobSequenceLength() != 2 {
		t.Errorf("the blob series' max_blob_sequence_length: %v %v", g.GetMetadata(), err)
	}
	if u, err := c.UpdateTensorboardTimeSeries(ctx, &betapb.UpdateTensorboardTimeSeriesRequest{TensorboardTimeSeries: &betapb.TensorboardTimeSeries{
		Name: loss.GetName(), Description: "training loss"}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"description"}}}); err != nil || u.GetDescription() != "training loss" {
		t.Errorf("UpdateTensorboardTimeSeries: %v %v", u, err)
	}
	var series []string
	for it := c.ListTensorboardTimeSeries(ctx, &betapb.ListTensorboardTimeSeriesRequest{Parent: runA.GetName(), OrderBy: "display_name"}); ; {
		s, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatalf("ListTensorboardTimeSeries: %v", err)
		}
		series = append(series, s.GetDisplayName())
	}
	if strings.Join(series, ",") != "images,loss,weights" {
		t.Errorf("ListTensorboardTimeSeries = %v", series)
	}
	if b, err := c.GetTensorboard(ctx, &betapb.GetTensorboardRequest{Name: board.GetName()}); err != nil || b.GetRunCount() != 3 {
		t.Errorf("run_count = %d (%v), want 3", b.GetRunCount(), err)
	}
	if sz, err := c.ReadTensorboardSize(ctx, &betapb.ReadTensorboardSizeRequest{Tensorboard: board.GetName()}); err != nil || sz.GetStorageSizeByte() <= 0 {
		t.Errorf("ReadTensorboardSize: %v %v", sz, err)
	}
	if _, err := c.ReadTensorboardUsage(ctx, &betapb.ReadTensorboardUsageRequest{Tensorboard: board.GetName()}); err != nil {
		t.Errorf("ReadTensorboardUsage: %v", err)
	}

	// Deletes: a series, a run, the experiment, the board with what is left.
	if op, err := c.DeleteTensorboardTimeSeries(ctx, &betapb.DeleteTensorboardTimeSeriesRequest{Name: weights.GetName()}); err != nil || op.Wait(ctx) != nil {
		t.Errorf("DeleteTensorboardTimeSeries: %v", err)
	}
	if op, err := c.DeleteTensorboardRun(ctx, &betapb.DeleteTensorboardRunRequest{Name: batch.GetTensorboardRuns()[1].GetName()}); err != nil || op.Wait(ctx) != nil {
		t.Errorf("DeleteTensorboardRun: %v", err)
	}
	if op, err := c.DeleteTensorboardExperiment(ctx, &betapb.DeleteTensorboardExperimentRequest{Name: exp.GetName()}); err != nil || op.Wait(ctx) != nil {
		t.Errorf("DeleteTensorboardExperiment: %v", err)
	}
	if _, err := c.GetTensorboardRun(ctx, &betapb.GetTensorboardRunRequest{Name: runA.GetName()}); status.Code(err) != codes.NotFound {
		t.Errorf("a run of a deleted experiment: %v, want NOT_FOUND", err)
	}
	if op, err := c.DeleteTensorboard(ctx, &betapb.DeleteTensorboardRequest{Name: board.GetName()}); err != nil || op.Wait(ctx) != nil {
		t.Errorf("DeleteTensorboard: %v", err)
	}
	if _, err := c.GetTensorboard(ctx, &betapb.GetTensorboardRequest{Name: board.GetName()}); status.Code(err) != codes.NotFound {
		t.Errorf("a deleted TensorBoard: %v, want NOT_FOUND", err)
	}
}

// covers: google.cloud.aiplatform.v1beta1.FeatureOnlineStoreAdminService/CreateFeatureOnlineStore, google.cloud.aiplatform.v1beta1.FeatureOnlineStoreAdminService/CreateFeatureView, google.cloud.aiplatform.v1beta1.FeatureOnlineStoreAdminService/DeleteFeatureOnlineStore, google.cloud.aiplatform.v1beta1.FeatureOnlineStoreAdminService/DeleteFeatureView, google.cloud.aiplatform.v1beta1.FeatureOnlineStoreAdminService/GetFeatureOnlineStore, google.cloud.aiplatform.v1beta1.FeatureOnlineStoreAdminService/GetFeatureView, google.cloud.aiplatform.v1beta1.FeatureOnlineStoreAdminService/GetFeatureViewSync, google.cloud.aiplatform.v1beta1.FeatureOnlineStoreAdminService/ListFeatureOnlineStores, google.cloud.aiplatform.v1beta1.FeatureOnlineStoreAdminService/ListFeatureViewSyncs, google.cloud.aiplatform.v1beta1.FeatureOnlineStoreAdminService/ListFeatureViews, google.cloud.aiplatform.v1beta1.FeatureOnlineStoreAdminService/SyncFeatureView, google.cloud.aiplatform.v1beta1.FeatureOnlineStoreAdminService/UpdateFeatureOnlineStore, google.cloud.aiplatform.v1beta1.FeatureOnlineStoreAdminService/UpdateFeatureView, google.cloud.aiplatform.v1beta1.FeatureOnlineStoreService/SearchNearestEntities, google.cloud.aiplatform.v1beta1.FeatureRegistryService/BatchCreateFeatures, google.cloud.aiplatform.v1beta1.FeatureRegistryService/CreateFeature, google.cloud.aiplatform.v1beta1.FeatureRegistryService/CreateFeatureGroup, google.cloud.aiplatform.v1beta1.FeatureRegistryService/DeleteFeature, google.cloud.aiplatform.v1beta1.FeatureRegistryService/DeleteFeatureGroup, google.cloud.aiplatform.v1beta1.FeatureRegistryService/GetFeature, google.cloud.aiplatform.v1beta1.FeatureRegistryService/GetFeatureGroup, google.cloud.aiplatform.v1beta1.FeatureRegistryService/ListFeatureGroups, google.cloud.aiplatform.v1beta1.FeatureRegistryService/ListFeatures, google.cloud.aiplatform.v1beta1.FeatureRegistryService/UpdateFeature, google.cloud.aiplatform.v1beta1.FeatureRegistryService/UpdateFeatureGroup, google.cloud.aiplatform.v1beta1.FeatureOnlineStoreService/FetchFeatureValues
//
// TestAgentPlatformFeatureStoreV1Beta1_2623 (#2623): TestAgentPlatformFeatureStore2402
// through the official v1beta1 Go clients: a feature group on a BigQuery
// table and its features, Optimized and Bigtable online stores, a feature
// registry view with an embedding index synced at creation and a BigQuery
// view synced on demand, its syncs, fetches and nearest-neighbour search
// with a filter, updates with masks, the documented refusals (an ID's
// pattern, deleting without force), and deletes.
func TestAgentPlatformFeatureStoreV1Beta1_2623(t *testing.T) {
	h := New(t)
	endpoint := apEndpoint(h)
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()
	bq, bqProject := bigqueryClient(t, h)
	opts := vertexOpts(endpoint)
	reg, err := aiplatformbeta.NewFeatureRegistryClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	admin, err := aiplatformbeta.NewFeatureOnlineStoreAdminClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	online, err := aiplatformbeta.NewFeatureOnlineStoreClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer online.Close()
	parent := runParent(h)
	suffix := apSuffix()
	dataset := "fs_" + suffix
	apUsersTable(ctx, t, bq, dataset)
	table := "bq://" + bqProject + "." + dataset + ".users"

	if _, err := reg.CreateFeatureGroup(ctx, &betapb.CreateFeatureGroupRequest{Parent: parent, FeatureGroupId: "1bad",
		FeatureGroup: &betapb.FeatureGroup{}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("a feature group ID out of its pattern: %v, want INVALID_ARGUMENT", err)
	}
	group := "users_" + suffix
	gop, err := reg.CreateFeatureGroup(ctx, &betapb.CreateFeatureGroupRequest{Parent: parent, FeatureGroupId: group,
		FeatureGroup: &betapb.FeatureGroup{Description: "users", Labels: map[string]string{"compat": "t2623"},
			Source: &betapb.FeatureGroup_BigQuery_{BigQuery: &betapb.FeatureGroup_BigQuery{
				BigQuerySource: &betapb.BigQuerySource{InputUri: table}, EntityIdColumns: []string{"entity_id"}}}}})
	if err != nil {
		t.Fatalf("CreateFeatureGroup: %v", err)
	}
	fg, err := gop.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateFeatureGroup's operation: %v", err)
	}
	defer func() {
		if op, err := reg.DeleteFeatureGroup(context.Background(), &betapb.DeleteFeatureGroupRequest{Name: fg.GetName(), Force: true}); err == nil {
			_ = op.Wait(context.Background())
		}
	}()
	fop, err := reg.CreateFeature(ctx, &betapb.CreateFeatureRequest{Parent: fg.GetName(), FeatureId: "age", Feature: &betapb.Feature{Description: "years"}})
	if err != nil {
		t.Fatalf("CreateFeature: %v", err)
	}
	if f, err := fop.Wait(ctx); err != nil || f.GetVersionColumnName() != "age" {
		t.Errorf("CreateFeature: %v %v", f, err)
	}
	bop, err := reg.BatchCreateFeatures(ctx, &betapb.BatchCreateFeaturesRequest{Parent: fg.GetName(), Requests: []*betapb.CreateFeatureRequest{
		{FeatureId: "score", Feature: &betapb.Feature{}}, {FeatureId: "emb", Feature: &betapb.Feature{}},
		{FeatureId: "home", Feature: &betapb.Feature{VersionColumnName: "country"}}}})
	if err != nil {
		t.Fatalf("BatchCreateFeatures: %v", err)
	}
	if r, err := bop.Wait(ctx); err != nil || len(r.GetFeatures()) != 3 {
		t.Fatalf("BatchCreateFeatures' operation: %v %v", r, err)
	}
	var feats []string
	for it := reg.ListFeatures(ctx, &betapb.ListFeaturesRequest{Parent: fg.GetName(), OrderBy: "feature_id"}); ; {
		f, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatalf("ListFeatures: %v", err)
		}
		feats = append(feats, f.GetName()[strings.LastIndex(f.GetName(), "/")+1:])
	}
	if len(feats) != 4 {
		t.Errorf("ListFeatures = %v", feats)
	}
	uf, err := reg.UpdateFeature(ctx, &betapb.UpdateFeatureRequest{Feature: &betapb.Feature{Name: fg.GetName() + "/features/score",
		Description: "a score"}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"description"}}})
	if err != nil {
		t.Fatalf("UpdateFeature: %v", err)
	}
	if f, err := uf.Wait(ctx); err != nil || f.GetDescription() != "a score" {
		t.Errorf("UpdateFeature: %v %v", f, err)
	}
	if f, err := reg.GetFeature(ctx, &betapb.GetFeatureRequest{Name: fg.GetName() + "/features/home"}); err != nil || f.GetVersionColumnName() != "country" {
		t.Errorf("GetFeature: %v %v", f, err)
	}
	ug, err := reg.UpdateFeatureGroup(ctx, &betapb.UpdateFeatureGroupRequest{FeatureGroup: &betapb.FeatureGroup{Name: fg.GetName(),
		Labels: map[string]string{"compat": "t2623", "stage": "dev"}}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"labels"}}})
	if err != nil {
		t.Fatalf("UpdateFeatureGroup: %v", err)
	}
	if g, err := ug.Wait(ctx); err != nil || g.GetLabels()["stage"] != "dev" {
		t.Errorf("UpdateFeatureGroup: %v %v", g, err)
	}
	if g, err := reg.ListFeatureGroups(ctx, &betapb.ListFeatureGroupsRequest{Parent: parent, Filter: "labels.stage=dev"}).Next(); err != nil || g.GetName() != fg.GetName() {
		t.Errorf("ListFeatureGroups by label: %v %v", g, err)
	}
	if g, err := reg.GetFeatureGroup(ctx, &betapb.GetFeatureGroupRequest{Name: fg.GetName()}); err != nil || g.GetBigQuery().GetBigQuerySource().GetInputUri() != table {
		t.Errorf("GetFeatureGroup: %v %v", g, err)
	}
	if _, err := reg.DeleteFeatureGroup(ctx, &betapb.DeleteFeatureGroupRequest{Name: fg.GetName()}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("deleting a group with features without force: %v, want FAILED_PRECONDITION", err)
	}

	store := "opt_" + suffix
	sop, err := admin.CreateFeatureOnlineStore(ctx, &betapb.CreateFeatureOnlineStoreRequest{Parent: parent, FeatureOnlineStoreId: store,
		FeatureOnlineStore: &betapb.FeatureOnlineStore{StorageType: &betapb.FeatureOnlineStore_Optimized_{Optimized: &betapb.FeatureOnlineStore_Optimized{}}}})
	if err != nil {
		t.Fatalf("CreateFeatureOnlineStore: %v", err)
	}
	fos, err := sop.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateFeatureOnlineStore's operation: %v", err)
	}
	defer func() {
		if op, err := admin.DeleteFeatureOnlineStore(context.Background(), &betapb.DeleteFeatureOnlineStoreRequest{Name: fos.GetName(), Force: true}); err == nil {
			_ = op.Wait(context.Background())
		}
	}()
	if !strings.HasSuffix(fos.GetDedicatedServingEndpoint().GetPublicEndpointDomainName(), ".us-central1-"+h.Project()+".featurestore.vertexai.goog") ||
		fos.GetState() != betapb.FeatureOnlineStore_STABLE {
		t.Errorf("the Optimized store = %v", fos)
	}
	if g, err := admin.GetFeatureOnlineStore(ctx, &betapb.GetFeatureOnlineStoreRequest{Name: fos.GetName()}); err != nil || g.GetOptimized() == nil || g.GetName() != fos.GetName() {
		t.Errorf("GetFeatureOnlineStore: %v %v", g, err)
	}
	btop, err := admin.CreateFeatureOnlineStore(ctx, &betapb.CreateFeatureOnlineStoreRequest{Parent: parent, FeatureOnlineStoreId: "bt_" + suffix,
		FeatureOnlineStore: &betapb.FeatureOnlineStore{StorageType: &betapb.FeatureOnlineStore_Bigtable_{Bigtable: &betapb.FeatureOnlineStore_Bigtable{
			AutoScaling: &betapb.FeatureOnlineStore_Bigtable_AutoScaling{MinNodeCount: 1, MaxNodeCount: 2, CpuUtilizationTarget: 60}}}}})
	if err != nil {
		t.Fatalf("CreateFeatureOnlineStore (Bigtable): %v", err)
	}
	bt, err := btop.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	upd, err := admin.UpdateFeatureOnlineStore(ctx, &betapb.UpdateFeatureOnlineStoreRequest{FeatureOnlineStore: &betapb.FeatureOnlineStore{Name: bt.GetName(),
		StorageType: &betapb.FeatureOnlineStore_Bigtable_{Bigtable: &betapb.FeatureOnlineStore_Bigtable{
			AutoScaling: &betapb.FeatureOnlineStore_Bigtable_AutoScaling{MinNodeCount: 1, MaxNodeCount: 4}}}},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"bigtable.auto_scaling.max_node_count"}}})
	if err != nil {
		t.Fatalf("UpdateFeatureOnlineStore: %v", err)
	}
	if s, err := upd.Wait(ctx); err != nil || s.GetBigtable().GetAutoScaling().GetMaxNodeCount() != 4 || s.GetBigtable().GetAutoScaling().GetCpuUtilizationTarget() != 60 {
		t.Errorf("UpdateFeatureOnlineStore: %v %v", s, err)
	}
	var stores []string
	for it := admin.ListFeatureOnlineStores(ctx, &betapb.ListFeatureOnlineStoresRequest{Parent: parent}); ; {
		s, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatalf("ListFeatureOnlineStores: %v", err)
		}
		stores = append(stores, s.GetName())
	}
	if !strings.Contains(strings.Join(stores, ","), fos.GetName()) || !strings.Contains(strings.Join(stores, ","), bt.GetName()) {
		t.Errorf("ListFeatureOnlineStores = %v", stores)
	}
	if op, err := admin.DeleteFeatureOnlineStore(ctx, &betapb.DeleteFeatureOnlineStoreRequest{Name: bt.GetName()}); err != nil || op.Wait(ctx) != nil {
		t.Errorf("DeleteFeatureOnlineStore (empty): %v", err)
	}

	// A view of the group's features, with an embedding index, synced at
	// its creation.
	vop, err := admin.CreateFeatureView(ctx, &betapb.CreateFeatureViewRequest{Parent: fos.GetName(), FeatureViewId: "users_view", RunSyncImmediately: true,
		FeatureView: &betapb.FeatureView{Source: &betapb.FeatureView_FeatureRegistrySource_{FeatureRegistrySource: &betapb.FeatureView_FeatureRegistrySource{
			FeatureGroups: []*betapb.FeatureView_FeatureRegistrySource_FeatureGroup{{FeatureGroupId: group, FeatureIds: []string{"age", "score", "emb", "home"}}}}},
			SyncConfig: &betapb.FeatureView_SyncConfig{Cron: "0 3 * * *"},
			IndexConfig: &betapb.FeatureView_IndexConfig{EmbeddingColumn: "emb", FilterColumns: []string{"home"},
				DistanceMeasureType: betapb.FeatureView_IndexConfig_DOT_PRODUCT_DISTANCE}}})
	if err != nil {
		t.Fatalf("CreateFeatureView: %v", err)
	}
	view, err := vop.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateFeatureView's operation: %v", err)
	}
	waitSync := func(view string, n int) *betapb.FeatureViewSync {
		t.Helper()
		for deadline := time.Now().Add(2 * time.Minute); time.Now().Before(deadline); time.Sleep(time.Second) {
			var syncs []*betapb.FeatureViewSync
			for it := admin.ListFeatureViewSyncs(ctx, &betapb.ListFeatureViewSyncsRequest{Parent: view, OrderBy: "create_time desc"}); ; {
				s, err := it.Next()
				if err == iterator.Done {
					break
				}
				if err != nil {
					t.Fatalf("ListFeatureViewSyncs: %v", err)
				}
				syncs = append(syncs, s)
			}
			if len(syncs) >= n && syncs[0].GetFinalStatus() != nil {
				return syncs[0]
			}
		}
		t.Fatalf("%s's sync %d did not finish", view, n)
		return nil
	}
	sy := waitSync(view.GetName(), 1)
	if sy.GetFinalStatus().GetCode() != 0 || sy.GetSyncSummary().GetRowSynced() != 3 {
		t.Fatalf("the first sync = %v", sy)
	}
	if g, err := admin.GetFeatureViewSync(ctx, &betapb.GetFeatureViewSyncRequest{Name: sy.GetName()}); err != nil || g.GetRunTime() == nil {
		t.Errorf("GetFeatureViewSync: %v %v", g, err)
	}
	got, err := online.FetchFeatureValues(ctx, &betapb.FetchFeatureValuesRequest{FeatureView: view.GetName(),
		DataKey: &betapb.FeatureViewDataKey{KeyOneof: &betapb.FeatureViewDataKey_Key{Key: "alice"}}})
	if err != nil {
		t.Fatalf("FetchFeatureValues: %v", err)
	}
	vals := apBetaFeatureMap(got)
	if vals["age"].GetInt64Value() != 31 || vals["score"].GetDoubleValue() != 0.7 || vals["home"].GetStringValue() != "us" ||
		len(vals["emb"].GetDoubleArrayValue().GetValues()) != 2 {
		t.Errorf("alice's latest values = %v", vals)
	}
	ps, err := online.FetchFeatureValues(ctx, &betapb.FetchFeatureValuesRequest{FeatureView: view.GetName(), DataFormat: betapb.FeatureViewDataFormat_PROTO_STRUCT,
		DataKey: &betapb.FeatureViewDataKey{KeyOneof: &betapb.FeatureViewDataKey_Key{Key: "bob"}}})
	if err != nil || ps.GetProtoStruct().GetFields()["age"].GetNumberValue() != 40 {
		t.Errorf("PROTO_STRUCT: %v %v", ps, err)
	}
	if _, err := online.FetchFeatureValues(ctx, &betapb.FetchFeatureValuesRequest{FeatureView: view.GetName(),
		DataKey: &betapb.FeatureViewDataKey{KeyOneof: &betapb.FeatureViewDataKey_Key{Key: "dave"}}}); status.Code(err) != codes.NotFound {
		t.Errorf("a key not synced: %v, want NOT_FOUND", err)
	}
	near := func(filter []*betapb.NearestNeighborQuery_StringFilter) []string {
		t.Helper()
		r, err := online.SearchNearestEntities(ctx, &betapb.SearchNearestEntitiesRequest{FeatureView: view.GetName(), ReturnFullEntity: true,
			Query: &betapb.NearestNeighborQuery{Instance: &betapb.NearestNeighborQuery_Embedding_{Embedding: &betapb.NearestNeighborQuery_Embedding{
				Value: []float32{1, 0}}}, NeighborCount: 2, StringFilters: filter}})
		if err != nil {
			t.Fatalf("SearchNearestEntities: %v", err)
		}
		var ids []string
		for _, n := range r.GetNearestNeighbors().GetNeighbors() {
			ids = append(ids, n.GetEntityId())
		}
		return ids
	}
	if ids := near(nil); strings.Join(ids, ",") != "alice,carol" {
		t.Errorf("nearest to [1 0] = %v, want alice, carol", ids)
	}
	if ids := near([]*betapb.NearestNeighborQuery_StringFilter{{Name: "home", AllowTokens: []string{"fr"}}}); strings.Join(ids, ",") != "carol,bob" {
		t.Errorf("nearest in fr = %v, want carol, bob", ids)
	}

	// A view on a BigQuery table directly, synced on demand.
	bvop, err := admin.CreateFeatureView(ctx, &betapb.CreateFeatureViewRequest{Parent: fos.GetName(), FeatureViewId: "bq_view",
		FeatureView: &betapb.FeatureView{Source: &betapb.FeatureView_BigQuerySource_{BigQuerySource: &betapb.FeatureView_BigQuerySource{
			Uri: table, EntityIdColumns: []string{"entity_id"}}}}})
	if err != nil {
		t.Fatalf("CreateFeatureView (BigQuery): %v", err)
	}
	bview, err := bvop.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.SyncFeatureView(ctx, &betapb.SyncFeatureViewRequest{FeatureView: bview.GetName()}); err != nil {
		t.Fatalf("SyncFeatureView: %v", err)
	}
	if sy := waitSync(bview.GetName(), 1); sy.GetFinalStatus().GetCode() != 0 || sy.GetSyncSummary().GetRowSynced() != 3 {
		t.Errorf("the BigQuery view's sync = %v", sy)
	}
	if r, err := online.FetchFeatureValues(ctx, &betapb.FetchFeatureValuesRequest{FeatureView: bview.GetName(),
		DataKey: &betapb.FeatureViewDataKey{KeyOneof: &betapb.FeatureViewDataKey_Key{Key: "carol"}}}); err != nil || apBetaFeatureMap(r)["country"].GetStringValue() != "fr" {
		t.Errorf("the BigQuery view's carol: %v %v", r, err)
	}
	uv, err := admin.UpdateFeatureView(ctx, &betapb.UpdateFeatureViewRequest{FeatureView: &betapb.FeatureView{Name: bview.GetName(),
		Labels: map[string]string{"stage": "dev"}}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"labels"}}})
	if err != nil {
		t.Fatalf("UpdateFeatureView: %v", err)
	}
	if v, err := uv.Wait(ctx); err != nil || v.GetLabels()["stage"] != "dev" {
		t.Errorf("UpdateFeatureView: %v %v", v, err)
	}
	if v, err := admin.GetFeatureView(ctx, &betapb.GetFeatureViewRequest{Name: view.GetName()}); err != nil || v.GetSyncConfig().GetCron() != "0 3 * * *" {
		t.Errorf("GetFeatureView: %v %v", v, err)
	}
	var views []string
	for it := admin.ListFeatureViews(ctx, &betapb.ListFeatureViewsRequest{Parent: fos.GetName()}); ; {
		v, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatalf("ListFeatureViews: %v", err)
		}
		views = append(views, v.GetName()[strings.LastIndex(v.GetName(), "/")+1:])
	}
	if strings.Join(views, ",") != "bq_view,users_view" {
		t.Errorf("ListFeatureViews = %v", views)
	}

	if _, err := admin.DeleteFeatureOnlineStore(ctx, &betapb.DeleteFeatureOnlineStoreRequest{Name: fos.GetName()}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("deleting a store with views without force: %v, want FAILED_PRECONDITION", err)
	}
	if op, err := admin.DeleteFeatureView(ctx, &betapb.DeleteFeatureViewRequest{Name: bview.GetName()}); err != nil || op.Wait(ctx) != nil {
		t.Errorf("DeleteFeatureView: %v", err)
	}
	if op, err := reg.DeleteFeature(ctx, &betapb.DeleteFeatureRequest{Name: fg.GetName() + "/features/home"}); err != nil || op.Wait(ctx) != nil {
		t.Errorf("DeleteFeature: %v", err)
	}
	if op, err := admin.DeleteFeatureOnlineStore(ctx, &betapb.DeleteFeatureOnlineStoreRequest{Name: fos.GetName(), Force: true}); err != nil || op.Wait(ctx) != nil {
		t.Errorf("DeleteFeatureOnlineStore with force: %v", err)
	}
	if op, err := reg.DeleteFeatureGroup(ctx, &betapb.DeleteFeatureGroupRequest{Name: fg.GetName(), Force: true}); err != nil || op.Wait(ctx) != nil {
		t.Errorf("DeleteFeatureGroup with force: %v", err)
	}
	if _, err := reg.GetFeatureGroup(ctx, &betapb.GetFeatureGroupRequest{Name: fg.GetName()}); status.Code(err) != codes.NotFound {
		t.Errorf("a deleted feature group: %v, want NOT_FOUND", err)
	}
}

// covers: google.cloud.aiplatform.v1beta1.VertexRagDataService/CreateRagCorpus, google.cloud.aiplatform.v1beta1.VertexRagDataService/DeleteRagCorpus, google.cloud.aiplatform.v1beta1.VertexRagDataService/DeleteRagFile, google.cloud.aiplatform.v1beta1.VertexRagDataService/GetRagCorpus, google.cloud.aiplatform.v1beta1.VertexRagDataService/GetRagEngineConfig, google.cloud.aiplatform.v1beta1.VertexRagDataService/GetRagFile, google.cloud.aiplatform.v1beta1.VertexRagDataService/ImportRagFiles, google.cloud.aiplatform.v1beta1.VertexRagDataService/ListRagCorpora, google.cloud.aiplatform.v1beta1.VertexRagDataService/ListRagFiles, google.cloud.aiplatform.v1beta1.VertexRagDataService/UpdateRagCorpus, google.cloud.aiplatform.v1beta1.VertexRagDataService/UpdateRagEngineConfig, google.cloud.aiplatform.v1beta1.VertexRagDataService/UploadRagFile, google.cloud.aiplatform.v1beta1.VertexRagService/AugmentPrompt, google.cloud.aiplatform.v1beta1.VertexRagService/RetrieveContexts
//
// TestAgentPlatformRAGEngineV1Beta1_2623 (#2623): TestAgentPlatformRAGEngine2402
// through the official v1beta1 Go clients and the v1beta1 multipart upload:
// a corpus on the RagManagedDb with the instance's local embedding model
// imports a Cloud Storage folder (the PDF failed), re-imports skip unchanged
// files, an upload; RetrieveContexts and AugmentPrompt; a corpus on a
// Vector Search index of the instance's (made with the v1 clients, as
// v1beta1's IndexService is not served); the RAG Engine config's tiers;
// UploadRagFile over gRPC is refused, naming the multipart upload.
func TestAgentPlatformRAGEngineV1Beta1_2623(t *testing.T) {
	h := New(t)
	endpoint := apEndpoint(h)
	runShardEndpoint(h, "CLOUDBURROW_TEST_RUN_STORAGE", EnvStorage)
	gcs := storageClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	opts := vertexOpts(endpoint)
	data, err := aiplatformbeta.NewVertexRagDataClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer data.Close()
	rag, err := aiplatformbeta.NewVertexRagClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer rag.Close()
	parent := runParent(h)
	suffix := apSuffix()
	bucket := "rag-" + suffix
	dataformBucket(ctx, t, gcs, h.Project(), bucket)
	dsPutObject(t, ctx, gcs, bucket, "docs/cats.txt", "Cats are small furry animals that purr and like to sleep in warm sunny places.")
	dsPutObject(t, ctx, gcs, bucket, "docs/ships.md", "# Ships\n\nContainer ships carry cargo in steel boxes across the ocean between ports.")
	dsPutObject(t, ctx, gcs, bucket, "docs/volcano.html", "<html><body><p>Volcanoes erupt molten lava and clouds of ash.</p></body></html>")
	dsPutObject(t, ctx, gcs, bucket, "docs/scan.pdf", "%PDF-1.4\n%binary")
	model := parent + "/publishers/google/models/" + embeddingModel
	modelConfig := &betapb.RagEmbeddingModelConfig{ModelConfig: &betapb.RagEmbeddingModelConfig_VertexPredictionEndpoint_{
		VertexPredictionEndpoint: &betapb.RagEmbeddingModelConfig_VertexPredictionEndpoint{Endpoint: model}}}

	cop, err := data.CreateRagCorpus(ctx, &betapb.CreateRagCorpusRequest{Parent: parent, RagCorpus: &betapb.RagCorpus{
		DisplayName: "docs-" + suffix, Description: "compat", BackendConfig: &betapb.RagCorpus_VectorDbConfig{VectorDbConfig: &betapb.RagVectorDbConfig{
			RagEmbeddingModelConfig: modelConfig, VectorDb: &betapb.RagVectorDbConfig_RagManagedDb_{RagManagedDb: &betapb.RagVectorDbConfig_RagManagedDb{}}}}}})
	if err != nil {
		t.Fatalf("CreateRagCorpus: %v", err)
	}
	corpus, err := cop.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateRagCorpus's operation: %v", err)
	}
	defer func() {
		if op, err := data.DeleteRagCorpus(context.Background(), &betapb.DeleteRagCorpusRequest{Name: corpus.GetName(), Force: true}); err == nil {
			_ = op.Wait(context.Background())
		}
	}()
	if corpus.GetCorpusStatus().GetState() != betapb.CorpusStatus_ACTIVE {
		t.Errorf("the corpus's status = %v", corpus.GetCorpusStatus())
	}
	iop, err := data.ImportRagFiles(ctx, &betapb.ImportRagFilesRequest{Parent: corpus.GetName(), ImportRagFilesConfig: &betapb.ImportRagFilesConfig{
		ImportSource: &betapb.ImportRagFilesConfig_GcsSource{GcsSource: &betapb.GcsSource{Uris: []string{"gs://" + bucket + "/docs/"}}},
		RagFileTransformationConfig: &betapb.RagFileTransformationConfig{RagFileChunkingConfig: &betapb.RagFileChunkingConfig{
			ChunkingConfig: &betapb.RagFileChunkingConfig_FixedLengthChunking_{FixedLengthChunking: &betapb.RagFileChunkingConfig_FixedLengthChunking{
				ChunkSize: 128, ChunkOverlap: 16}}}}}})
	if err != nil {
		t.Fatalf("ImportRagFiles: %v", err)
	}
	imported, err := iop.Wait(ctx)
	if err != nil {
		t.Fatalf("ImportRagFiles' operation: %v", err)
	}
	if imported.GetImportedRagFilesCount() != 3 || imported.GetFailedRagFilesCount() != 1 {
		t.Errorf("the import = %v, want 3 imported and the PDF failed", imported)
	}
	again, err := data.ImportRagFiles(ctx, &betapb.ImportRagFilesRequest{Parent: corpus.GetName(), ImportRagFilesConfig: &betapb.ImportRagFilesConfig{
		ImportSource: &betapb.ImportRagFilesConfig_GcsSource{GcsSource: &betapb.GcsSource{Uris: []string{"gs://" + bucket + "/docs/*.txt"}}}}})
	if err != nil {
		t.Fatal(err)
	}
	if r, err := again.Wait(ctx); err != nil || r.GetSkippedRagFilesCount() != 1 || r.GetImportedRagFilesCount() != 0 {
		t.Errorf("re-importing an unchanged file: %v %v", r, err)
	}
	if code, body := apUploadAt(t, endpoint, "v1beta1", corpus.GetName(), "glaciers.txt", "Glaciers are slow rivers of ice that carve valleys in mountains."); code != 200 ||
		!strings.Contains(body, `"ragFile"`) {
		t.Fatalf("the multipart upload: %d %s", code, body)
	}
	// Over gRPC the request carries no file: the client libraries upload
	// through the multipart endpoint, and the RPC is refused naming it.
	if _, err := data.UploadRagFile(ctx, &betapb.UploadRagFileRequest{Parent: corpus.GetName(), RagFile: &betapb.RagFile{DisplayName: "x.txt"},
		UploadRagFileConfig: &betapb.UploadRagFileConfig{}}); status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "ragFiles:upload") {
		t.Errorf("UploadRagFile over gRPC: %v, want INVALID_ARGUMENT naming the multipart upload", err)
	}
	var files []*betapb.RagFile
	for it := data.ListRagFiles(ctx, &betapb.ListRagFilesRequest{Parent: corpus.GetName()}); ; {
		f, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatalf("ListRagFiles: %v", err)
		}
		files = append(files, f)
	}
	if len(files) != 4 {
		t.Errorf("ListRagFiles: %d files, want 4", len(files))
	}
	for _, f := range files {
		if g, err := data.GetRagFile(ctx, &betapb.GetRagFileRequest{Name: f.GetName()}); err != nil || g.GetFileStatus().GetState() != betapb.FileStatus_ACTIVE {
			t.Errorf("GetRagFile %s: %v %v", f.GetDisplayName(), g.GetFileStatus(), err)
		}
	}
	retrieve := func(c *aiplatformbeta.VertexRagClient, corpus, q string, k int32) []*betapb.RagContexts_Context {
		t.Helper()
		r, err := c.RetrieveContexts(ctx, &betapb.RetrieveContextsRequest{Parent: parent, DataSource: apBetaRagStore(corpus),
			Query: &betapb.RagQuery{Query: &betapb.RagQuery_Text{Text: q}, RagRetrievalConfig: &betapb.RagRetrievalConfig{TopK: k}}})
		if err != nil {
			t.Fatalf("RetrieveContexts %q: %v", q, err)
		}
		return r.GetContexts().GetContexts()
	}
	if got := retrieve(rag, corpus.GetName(), "Which animals purr?", 1); len(got) != 1 || got[0].GetSourceUri() != "gs://"+bucket+"/docs/cats.txt" {
		t.Errorf("the passage about purring = %v", got)
	}
	if got := retrieve(rag, corpus.GetName(), "How does cargo cross the sea?", 2); len(got) != 2 || !strings.Contains(got[0].GetText(), "Container ships") {
		t.Errorf("the passage about cargo = %v", got)
	}
	if got := retrieve(rag, corpus.GetName(), "What carves valleys?", 1); len(got) != 1 || got[0].GetSourceDisplayName() != "glaciers.txt" {
		t.Errorf("the uploaded file's passage = %v", got)
	}
	tight := 0.0001
	if r, err := rag.RetrieveContexts(ctx, &betapb.RetrieveContextsRequest{Parent: parent, DataSource: apBetaRagStore(corpus.GetName()),
		Query: &betapb.RagQuery{Query: &betapb.RagQuery_Text{Text: "volcanoes"}, RagRetrievalConfig: &betapb.RagRetrievalConfig{
			Filter: &betapb.RagRetrievalConfig_Filter{VectorDbThreshold: &betapb.RagRetrievalConfig_Filter_VectorDistanceThreshold{VectorDistanceThreshold: tight}}}}}); err != nil ||
		len(r.GetContexts().GetContexts()) != 0 {
		t.Errorf("a vector distance threshold no passage meets: %v %v", r, err)
	}
	ap, err := rag.AugmentPrompt(ctx, &betapb.AugmentPromptRequest{Parent: parent,
		DataSource: &betapb.AugmentPromptRequest_VertexRagStore{VertexRagStore: &betapb.VertexRagStore{
			RagResources: []*betapb.VertexRagStore_RagResource{{RagCorpus: corpus.GetName()}}, RagRetrievalConfig: &betapb.RagRetrievalConfig{TopK: 1}}},
		Contents: []*betapb.Content{{Role: "user", Parts: []*betapb.Part{{Data: &betapb.Part_Text{Text: "What do volcanoes erupt?"}}}}}})
	if err != nil {
		t.Fatalf("AugmentPrompt: %v", err)
	}
	if len(ap.GetFacts()) != 1 || !strings.Contains(ap.GetFacts()[0].GetSummary(), "lava") || len(ap.GetAugmentedPrompt()) == 0 {
		t.Errorf("AugmentPrompt = %v", ap)
	}
	uop, err := data.UpdateRagCorpus(ctx, &betapb.UpdateRagCorpusRequest{RagCorpus: &betapb.RagCorpus{Name: corpus.GetName(),
		DisplayName: "docs2-" + suffix, Description: "renamed"}})
	if err != nil {
		t.Fatalf("UpdateRagCorpus: %v", err)
	}
	if c, err := uop.Wait(ctx); err != nil || c.GetDisplayName() != "docs2-"+suffix {
		t.Errorf("UpdateRagCorpus: %v %v", c, err)
	}
	if c, err := data.GetRagCorpus(ctx, &betapb.GetRagCorpusRequest{Name: corpus.GetName()}); err != nil || c.GetDescription() != "renamed" ||
		c.GetVectorDbConfig().GetRagEmbeddingModelConfig().GetVertexPredictionEndpoint().GetEndpoint() != model {
		t.Errorf("GetRagCorpus: %v %v", c, err)
	}
	var corpora []string
	for it := data.ListRagCorpora(ctx, &betapb.ListRagCorporaRequest{Parent: parent}); ; {
		c, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatalf("ListRagCorpora: %v", err)
		}
		corpora = append(corpora, c.GetName())
	}
	if !strings.Contains(strings.Join(corpora, ","), corpus.GetName()) {
		t.Errorf("ListRagCorpora = %v", corpora)
	}
	if op, err := data.DeleteRagFile(ctx, &betapb.DeleteRagFileRequest{Name: files[0].GetName()}); err != nil || op.Wait(ctx) != nil {
		t.Errorf("DeleteRagFile: %v", err)
	}
	if _, err := data.DeleteRagCorpus(ctx, &betapb.DeleteRagCorpusRequest{Name: corpus.GetName()}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("deleting a corpus with files without force: %v, want FAILED_PRECONDITION", err)
	}

	// Google's default embedding model is not substituted.
	dop, err := data.CreateRagCorpus(ctx, &betapb.CreateRagCorpusRequest{Parent: parent, RagCorpus: &betapb.RagCorpus{DisplayName: "default-" + suffix}})
	if err != nil {
		t.Fatalf("CreateRagCorpus with the default model: %v", err)
	}
	def, err := dop.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rag.RetrieveContexts(ctx, &betapb.RetrieveContextsRequest{Parent: parent, DataSource: apBetaRagStore(def.GetName()),
		Query: &betapb.RagQuery{Query: &betapb.RagQuery_Text{Text: "x"}}}); status.Code(err) != codes.NotFound {
		t.Errorf("retrieving with text-embedding-005: %v, want NOT_FOUND", err)
	}
	if op, err := data.DeleteRagCorpus(ctx, &betapb.DeleteRagCorpusRequest{Name: def.GetName()}); err != nil || op.Wait(ctx) != nil {
		t.Errorf("DeleteRagCorpus: %v", err)
	}

	// A corpus whose vectors live in a Vector Search index of the instance's.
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
	xop, err := ic.CreateIndex(ctx, &aiplatformpb.CreateIndexRequest{Parent: parent, Index: &aiplatformpb.Index{DisplayName: "rag-index-" + suffix,
		IndexUpdateMethod: aiplatformpb.Index_STREAM_UPDATE, Metadata: vsMetadata(t, map[string]any{"config": map[string]any{"dimensions": 768,
			"distanceMeasureType": "DOT_PRODUCT_DISTANCE", "algorithmConfig": map[string]any{"bruteForceConfig": map[string]any{}}}})}})
	if err != nil {
		t.Fatalf("CreateIndex: %v", err)
	}
	ix, err := xop.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if op, err := ic.DeleteIndex(context.Background(), &aiplatformpb.DeleteIndexRequest{Name: ix.GetName()}); err == nil {
			_ = op.Wait(context.Background())
		}
	}()
	eop, err := ec.CreateIndexEndpoint(ctx, &aiplatformpb.CreateIndexEndpointRequest{Parent: parent, IndexEndpoint: &aiplatformpb.IndexEndpoint{
		DisplayName: "rag-endpoint-" + suffix, PublicEndpointEnabled: true}})
	if err != nil {
		t.Fatal(err)
	}
	ep, err := eop.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	deployed := "rag_" + suffix
	defer func() {
		if op, err := ec.UndeployIndex(context.Background(), &aiplatformpb.UndeployIndexRequest{IndexEndpoint: ep.GetName(), DeployedIndexId: deployed}); err == nil {
			_, _ = op.Wait(context.Background())
		}
		if op, err := ec.DeleteIndexEndpoint(context.Background(), &aiplatformpb.DeleteIndexEndpointRequest{Name: ep.GetName()}); err == nil {
			_ = op.Wait(context.Background())
		}
	}()
	dpop, err := ec.DeployIndex(ctx, &aiplatformpb.DeployIndexRequest{IndexEndpoint: ep.GetName(), DeployedIndex: &aiplatformpb.DeployedIndex{Id: deployed, Index: ix.GetName()}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dpop.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	vop, err := data.CreateRagCorpus(ctx, &betapb.CreateRagCorpusRequest{Parent: parent, RagCorpus: &betapb.RagCorpus{
		DisplayName: "vs-" + suffix, BackendConfig: &betapb.RagCorpus_VectorDbConfig{VectorDbConfig: &betapb.RagVectorDbConfig{
			RagEmbeddingModelConfig: modelConfig, VectorDb: &betapb.RagVectorDbConfig_VertexVectorSearch_{VertexVectorSearch: &betapb.RagVectorDbConfig_VertexVectorSearch{
				Index: ix.GetName(), IndexEndpoint: ep.GetName()}}}}}})
	if err != nil {
		t.Fatalf("CreateRagCorpus on Vector Search: %v", err)
	}
	vcorpus, err := vop.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if op, err := data.DeleteRagCorpus(context.Background(), &betapb.DeleteRagCorpusRequest{Name: vcorpus.GetName(), Force: true}); err == nil {
			_ = op.Wait(context.Background())
		}
	}()
	viop, err := data.ImportRagFiles(ctx, &betapb.ImportRagFilesRequest{Parent: vcorpus.GetName(), ImportRagFilesConfig: &betapb.ImportRagFilesConfig{
		ImportSource: &betapb.ImportRagFilesConfig_GcsSource{GcsSource: &betapb.GcsSource{Uris: []string{
			"gs://" + bucket + "/docs/cats.txt", "gs://" + bucket + "/docs/ships.md"}}}}})
	if err != nil {
		t.Fatal(err)
	}
	if r, err := viop.Wait(ctx); err != nil || r.GetImportedRagFilesCount() != 2 {
		t.Fatalf("the Vector Search corpus's import: %v %v", r, err)
	}
	if x, err := ic.GetIndex(ctx, &aiplatformpb.GetIndexRequest{Name: ix.GetName()}); err != nil || x.GetIndexStats().GetVectorsCount() < 2 {
		t.Errorf("the index after the import: %v %v", x.GetIndexStats(), err)
	}
	if got := retrieve(rag, vcorpus.GetName(), "Which animals purr?", 1); len(got) != 1 || got[0].GetSourceUri() != "gs://"+bucket+"/docs/cats.txt" {
		t.Errorf("retrieval through Vector Search = %v", got)
	}

	// The RAG Engine config, in a region of its own.
	cfgName := "projects/" + h.Project() + "/locations/europe-west4/ragEngineConfig"
	if c, err := data.GetRagEngineConfig(ctx, &betapb.GetRagEngineConfigRequest{Name: cfgName}); err != nil || c.GetRagManagedDbConfig().GetBasic() == nil {
		t.Errorf("the default RAG Engine config: %v %v", c, err)
	}
	setTier := func(c *betapb.RagManagedDbConfig) {
		t.Helper()
		op, err := data.UpdateRagEngineConfig(ctx, &betapb.UpdateRagEngineConfigRequest{RagEngineConfig: &betapb.RagEngineConfig{Name: cfgName, RagManagedDbConfig: c}})
		if err != nil {
			t.Fatalf("UpdateRagEngineConfig: %v", err)
		}
		if _, err := op.Wait(ctx); err != nil {
			t.Fatalf("UpdateRagEngineConfig's operation: %v", err)
		}
	}
	setTier(&betapb.RagManagedDbConfig{Tier: &betapb.RagManagedDbConfig_Scaled_{Scaled: &betapb.RagManagedDbConfig_Scaled{}}})
	if c, err := data.GetRagEngineConfig(ctx, &betapb.GetRagEngineConfigRequest{Name: cfgName}); err != nil || c.GetRagManagedDbConfig().GetScaled() == nil {
		t.Errorf("the config after Scaled: %v %v", c, err)
	}
	setTier(&betapb.RagManagedDbConfig{Tier: &betapb.RagManagedDbConfig_Basic_{Basic: &betapb.RagManagedDbConfig_Basic{}}})
}
