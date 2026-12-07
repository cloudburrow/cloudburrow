//go:build compat

package compat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"
	"time"

	aiplatform "cloud.google.com/go/aiplatform/apiv1"
	"cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
	aiplatformbeta "cloud.google.com/go/aiplatform/apiv1beta1"
	betapb "cloud.google.com/go/aiplatform/apiv1beta1/aiplatformpb"
	"cloud.google.com/go/bigquery"
	"github.com/google/uuid"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// apEndpoint is the Agent Platform endpoint the #2402 tests use: the one
// that serves the local embedding model (the localai shard's), exported as
// PREDICTION too for the gcloud session and Terraform's override. They run
// only where EMBEDDINGS is set, so in the localai shard alone.
func apEndpoint(h *Harness) string {
	h.t.Helper()
	addr := h.Endpoint(EnvEmbeddings)
	h.t.Setenv(EnvPrediction, addr)
	return addr
}

func apSuffix() string { return strings.ReplaceAll(uuid.NewString(), "-", "")[:8] }

// covers: google.cloud.aiplatform.v1.TensorboardService/CreateTensorboard, google.cloud.aiplatform.v1.TensorboardService/GetTensorboard, google.cloud.aiplatform.v1.TensorboardService/ListTensorboards, google.cloud.aiplatform.v1.TensorboardService/UpdateTensorboard, google.cloud.aiplatform.v1.TensorboardService/DeleteTensorboard, google.cloud.aiplatform.v1.TensorboardService/ReadTensorboardUsage, google.cloud.aiplatform.v1.TensorboardService/ReadTensorboardSize, google.cloud.aiplatform.v1.TensorboardService/CreateTensorboardExperiment, google.cloud.aiplatform.v1.TensorboardService/GetTensorboardExperiment, google.cloud.aiplatform.v1.TensorboardService/ListTensorboardExperiments, google.cloud.aiplatform.v1.TensorboardService/UpdateTensorboardExperiment, google.cloud.aiplatform.v1.TensorboardService/DeleteTensorboardExperiment, google.cloud.aiplatform.v1.TensorboardService/WriteTensorboardExperimentData, google.cloud.aiplatform.v1.TensorboardService/CreateTensorboardRun, google.cloud.aiplatform.v1.TensorboardService/BatchCreateTensorboardRuns, google.cloud.aiplatform.v1.TensorboardService/GetTensorboardRun, google.cloud.aiplatform.v1.TensorboardService/ListTensorboardRuns, google.cloud.aiplatform.v1.TensorboardService/UpdateTensorboardRun, google.cloud.aiplatform.v1.TensorboardService/DeleteTensorboardRun, google.cloud.aiplatform.v1.TensorboardService/WriteTensorboardRunData, google.cloud.aiplatform.v1.TensorboardService/CreateTensorboardTimeSeries, google.cloud.aiplatform.v1.TensorboardService/BatchCreateTensorboardTimeSeries, google.cloud.aiplatform.v1.TensorboardService/GetTensorboardTimeSeries, google.cloud.aiplatform.v1.TensorboardService/ListTensorboardTimeSeries, google.cloud.aiplatform.v1.TensorboardService/UpdateTensorboardTimeSeries, google.cloud.aiplatform.v1.TensorboardService/DeleteTensorboardTimeSeries, google.cloud.aiplatform.v1.TensorboardService/ReadTensorboardTimeSeriesData, google.cloud.aiplatform.v1.TensorboardService/BatchReadTensorboardTimeSeriesData, google.cloud.aiplatform.v1.TensorboardService/ExportTensorboardTimeSeriesData, google.cloud.aiplatform.v1.TensorboardService/ReadTensorboardBlobData, google.cloud.aiplatform.v1beta1.TensorboardService/GetTensorboard, google.cloud.aiplatform.v1beta1.TensorboardService/ListTensorboardRuns
//
// TestAgentPlatformTensorboard2402 (#2402), with the official Go clients: a
// TensorBoard (the region's default, which a second default takes over),
// an experiment, runs made one and in a batch, scalar, tensor and blob
// sequence time series; WriteTensorboardRunData and
// WriteTensorboardExperimentData (a repeated step overwrites), the reads:
// every point, a max_data_points sample, BatchRead, Export's filter, order
// and pages, and a blob's bytes streamed by ReadTensorboardBlobData; the
// series' metadata, the board's run_count, size and usage; updates with
// masks; the documented refusals (an ID's pattern, a duplicate display
// name, a value of the wrong type, max_data_points over 10,000); the
// v1beta1 client; and deletes, a board's cascading.
func TestAgentPlatformTensorboard2402(t *testing.T) {
	h := New(t)
	endpoint := apEndpoint(h)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	c, err := aiplatform.NewTensorboardClient(ctx, vertexOpts(endpoint)...)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	parent := runParent(h)
	suffix := apSuffix()
	op, err := c.CreateTensorboard(ctx, &aiplatformpb.CreateTensorboardRequest{Parent: parent, Tensorboard: &aiplatformpb.Tensorboard{
		DisplayName: "tb-" + suffix, Description: "compat", IsDefault: true, Labels: map[string]string{"compat": "t2402"}}})
	if err != nil {
		t.Fatalf("CreateTensorboard: %v", err)
	}
	board, err := op.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateTensorboard's operation: %v", err)
	}
	defer func() {
		if op, err := c.DeleteTensorboard(context.Background(), &aiplatformpb.DeleteTensorboardRequest{Name: board.GetName()}); err == nil {
			_ = op.Wait(context.Background())
		}
	}()
	if !strings.HasPrefix(board.GetName(), parent+"/tensorboards/") || board.GetBlobStoragePathPrefix() == "" || board.GetEtag() == "" {
		t.Errorf("the TensorBoard = %v", board)
	}
	op2, err := c.CreateTensorboard(ctx, &aiplatformpb.CreateTensorboardRequest{Parent: parent, Tensorboard: &aiplatformpb.Tensorboard{
		DisplayName: "tb2-" + suffix, IsDefault: true}})
	if err != nil {
		t.Fatal(err)
	}
	board2, err := op2.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if g, err := c.GetTensorboard(ctx, &aiplatformpb.GetTensorboardRequest{Name: board.GetName()}); err != nil || g.GetIsDefault() {
		t.Errorf("the first TensorBoard after a second default: %v %v", g.GetIsDefault(), err)
	}
	var listed []string
	for it := c.ListTensorboards(ctx, &aiplatformpb.ListTensorboardsRequest{Parent: parent, Filter: `display_name="tb-` + suffix + `"`}); ; {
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
	if dop, err := c.DeleteTensorboard(ctx, &aiplatformpb.DeleteTensorboardRequest{Name: board2.GetName()}); err != nil || dop.Wait(ctx) != nil {
		t.Errorf("DeleteTensorboard: %v", err)
	}
	uop, err := c.UpdateTensorboard(ctx, &aiplatformpb.UpdateTensorboardRequest{Tensorboard: &aiplatformpb.Tensorboard{Name: board.GetName(),
		Description: "updated"}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"description"}}})
	if err != nil {
		t.Fatalf("UpdateTensorboard: %v", err)
	}
	if b, err := uop.Wait(ctx); err != nil || b.GetDescription() != "updated" || b.GetDisplayName() != "tb-"+suffix {
		t.Errorf("UpdateTensorboard: %v %v", b, err)
	}

	if _, err := c.CreateTensorboardExperiment(ctx, &aiplatformpb.CreateTensorboardExperimentRequest{Parent: board.GetName(), TensorboardExperimentId: "Bad_ID"}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("an experiment ID out of its pattern: %v, want INVALID_ARGUMENT", err)
	}
	exp, err := c.CreateTensorboardExperiment(ctx, &aiplatformpb.CreateTensorboardExperimentRequest{Parent: board.GetName(), TensorboardExperimentId: "exp-1",
		TensorboardExperiment: &aiplatformpb.TensorboardExperiment{DisplayName: "Experiment one", Source: "compat"}})
	if err != nil {
		t.Fatalf("CreateTensorboardExperiment: %v", err)
	}
	if e, err := c.UpdateTensorboardExperiment(ctx, &aiplatformpb.UpdateTensorboardExperimentRequest{TensorboardExperiment: &aiplatformpb.TensorboardExperiment{
		Name: exp.GetName(), Description: "first"}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"description"}}}); err != nil || e.GetDescription() != "first" {
		t.Errorf("UpdateTensorboardExperiment: %v %v", e, err)
	}
	if e, err := c.GetTensorboardExperiment(ctx, &aiplatformpb.GetTensorboardExperimentRequest{Name: exp.GetName()}); err != nil || e.GetSource() != "compat" {
		t.Errorf("GetTensorboardExperiment: %v %v", e, err)
	}
	if l, err := c.ListTensorboardExperiments(ctx, &aiplatformpb.ListTensorboardExperimentsRequest{Parent: board.GetName()}).Next(); err != nil || l.GetName() != exp.GetName() {
		t.Errorf("ListTensorboardExperiments: %v %v", l, err)
	}
	runA, err := c.CreateTensorboardRun(ctx, &aiplatformpb.CreateTensorboardRunRequest{Parent: exp.GetName(), TensorboardRunId: "run-a",
		TensorboardRun: &aiplatformpb.TensorboardRun{DisplayName: "a"}})
	if err != nil {
		t.Fatalf("CreateTensorboardRun: %v", err)
	}
	batch, err := c.BatchCreateTensorboardRuns(ctx, &aiplatformpb.BatchCreateTensorboardRunsRequest{Parent: exp.GetName(), Requests: []*aiplatformpb.CreateTensorboardRunRequest{
		{Parent: exp.GetName(), TensorboardRunId: "run-b", TensorboardRun: &aiplatformpb.TensorboardRun{DisplayName: "b"}},
		{Parent: exp.GetName(), TensorboardRunId: "run-c", TensorboardRun: &aiplatformpb.TensorboardRun{DisplayName: "c"}}}})
	if err != nil || len(batch.GetTensorboardRuns()) != 2 {
		t.Fatalf("BatchCreateTensorboardRuns: %v %v", batch, err)
	}
	if _, err := c.CreateTensorboardRun(ctx, &aiplatformpb.CreateTensorboardRunRequest{Parent: exp.GetName(), TensorboardRunId: "run-d",
		TensorboardRun: &aiplatformpb.TensorboardRun{DisplayName: "a"}}); status.Code(err) != codes.AlreadyExists {
		t.Errorf("a run with a taken display name: %v, want ALREADY_EXISTS", err)
	}
	if r, err := c.UpdateTensorboardRun(ctx, &aiplatformpb.UpdateTensorboardRunRequest{TensorboardRun: &aiplatformpb.TensorboardRun{Name: batch.GetTensorboardRuns()[1].GetName(),
		DisplayName: "c2"}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"display_name"}}}); err != nil || r.GetDisplayName() != "c2" {
		t.Errorf("UpdateTensorboardRun: %v %v", r, err)
	}
	var runs []string
	for it := c.ListTensorboardRuns(ctx, &aiplatformpb.ListTensorboardRunsRequest{Parent: exp.GetName(), OrderBy: "display_name desc"}); ; {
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

	loss, err := c.CreateTensorboardTimeSeries(ctx, &aiplatformpb.CreateTensorboardTimeSeriesRequest{Parent: runA.GetName(), TensorboardTimeSeries: &aiplatformpb.TensorboardTimeSeries{
		DisplayName: "loss", ValueType: aiplatformpb.TensorboardTimeSeries_SCALAR, PluginName: "scalars"}})
	if err != nil {
		t.Fatalf("CreateTensorboardTimeSeries: %v", err)
	}
	more, err := c.BatchCreateTensorboardTimeSeries(ctx, &aiplatformpb.BatchCreateTensorboardTimeSeriesRequest{Parent: exp.GetName(),
		Requests: []*aiplatformpb.CreateTensorboardTimeSeriesRequest{
			{Parent: runA.GetName(), TensorboardTimeSeries: &aiplatformpb.TensorboardTimeSeries{DisplayName: "weights", ValueType: aiplatformpb.TensorboardTimeSeries_TENSOR}},
			{Parent: runA.GetName(), TensorboardTimeSeries: &aiplatformpb.TensorboardTimeSeries{DisplayName: "images", ValueType: aiplatformpb.TensorboardTimeSeries_BLOB_SEQUENCE}},
			{Parent: batch.GetTensorboardRuns()[0].GetName(), TensorboardTimeSeries: &aiplatformpb.TensorboardTimeSeries{DisplayName: "loss", ValueType: aiplatformpb.TensorboardTimeSeries_SCALAR}}}})
	if err != nil || len(more.GetTensorboardTimeSeries()) != 3 {
		t.Fatalf("BatchCreateTensorboardTimeSeries: %v %v", more, err)
	}
	weights, images, lossB := more.GetTensorboardTimeSeries()[0], more.GetTensorboardTimeSeries()[1], more.GetTensorboardTimeSeries()[2]
	last := func(name string) string { return name[strings.LastIndex(name, "/")+1:] }
	var points []*aiplatformpb.TimeSeriesDataPoint
	for i := int64(1); i <= 20; i++ {
		points = append(points, &aiplatformpb.TimeSeriesDataPoint{Step: i, WallTime: timestamppb.New(time.Unix(1_700_000_000+i, 0)),
			Value: &aiplatformpb.TimeSeriesDataPoint_Scalar{Scalar: &aiplatformpb.Scalar{Value: 1 / float64(i)}}})
	}
	if _, err := c.WriteTensorboardRunData(ctx, &aiplatformpb.WriteTensorboardRunDataRequest{TensorboardRun: runA.GetName(), TimeSeriesData: []*aiplatformpb.TimeSeriesData{
		{TensorboardTimeSeriesId: last(loss.GetName()), ValueType: aiplatformpb.TensorboardTimeSeries_SCALAR, Values: points},
		{TensorboardTimeSeriesId: last(weights.GetName()), ValueType: aiplatformpb.TensorboardTimeSeries_TENSOR, Values: []*aiplatformpb.TimeSeriesDataPoint{
			{Step: 1, Value: &aiplatformpb.TimeSeriesDataPoint_Tensor{Tensor: &aiplatformpb.TensorboardTensor{Value: []byte("tensor-bytes"), VersionNumber: 1}}}}},
		{TensorboardTimeSeriesId: last(images.GetName()), ValueType: aiplatformpb.TensorboardTimeSeries_BLOB_SEQUENCE, Values: []*aiplatformpb.TimeSeriesDataPoint{
			{Step: 1, Value: &aiplatformpb.TimeSeriesDataPoint_Blobs{Blobs: &aiplatformpb.TensorboardBlobSequence{Values: []*aiplatformpb.TensorboardBlob{
				{Id: "img-1", Data: []byte("PNGDATA")}, {Id: "img-2", Data: []byte("MOREDATA")}}}}}}}}}); err != nil {
		t.Fatalf("WriteTensorboardRunData: %v", err)
	}
	// A repeated step overwrites; the experiment's write reaches a second run.
	if _, err := c.WriteTensorboardExperimentData(ctx, &aiplatformpb.WriteTensorboardExperimentDataRequest{TensorboardExperiment: exp.GetName(),
		WriteRunDataRequests: []*aiplatformpb.WriteTensorboardRunDataRequest{
			{TensorboardRun: runA.GetName(), TimeSeriesData: []*aiplatformpb.TimeSeriesData{{TensorboardTimeSeriesId: last(loss.GetName()),
				ValueType: aiplatformpb.TensorboardTimeSeries_SCALAR, Values: []*aiplatformpb.TimeSeriesDataPoint{{Step: 20,
					Value: &aiplatformpb.TimeSeriesDataPoint_Scalar{Scalar: &aiplatformpb.Scalar{Value: 0.001}}}}}}},
			{TensorboardRun: batch.GetTensorboardRuns()[0].GetName(), TimeSeriesData: []*aiplatformpb.TimeSeriesData{{TensorboardTimeSeriesId: last(lossB.GetName()),
				ValueType: aiplatformpb.TensorboardTimeSeries_SCALAR, Values: []*aiplatformpb.TimeSeriesDataPoint{{Step: 1,
					Value: &aiplatformpb.TimeSeriesDataPoint_Scalar{Scalar: &aiplatformpb.Scalar{Value: 2}}}}}}}}}); err != nil {
		t.Fatalf("WriteTensorboardExperimentData: %v", err)
	}
	if _, err := c.WriteTensorboardRunData(ctx, &aiplatformpb.WriteTensorboardRunDataRequest{TensorboardRun: runA.GetName(), TimeSeriesData: []*aiplatformpb.TimeSeriesData{
		{TensorboardTimeSeriesId: last(loss.GetName()), ValueType: aiplatformpb.TensorboardTimeSeries_SCALAR, Values: []*aiplatformpb.TimeSeriesDataPoint{{Step: 1,
			Value: &aiplatformpb.TimeSeriesDataPoint_Tensor{Tensor: &aiplatformpb.TensorboardTensor{Value: []byte("x")}}}}}}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("a tensor written to a scalar series: %v, want INVALID_ARGUMENT", err)
	}
	all, err := c.ReadTensorboardTimeSeriesData(ctx, &aiplatformpb.ReadTensorboardTimeSeriesDataRequest{TensorboardTimeSeries: loss.GetName()})
	if err != nil {
		t.Fatalf("ReadTensorboardTimeSeriesData: %v", err)
	}
	vals := all.GetTimeSeriesData().GetValues()
	if len(vals) != 20 || vals[19].GetStep() != 20 || vals[19].GetScalar().GetValue() != 0.001 || vals[0].GetWallTime().AsTime().Unix() != 1_700_000_001 {
		t.Errorf("every point: %d values, last %v", len(vals), vals[len(vals)-1])
	}
	if few, err := c.ReadTensorboardTimeSeriesData(ctx, &aiplatformpb.ReadTensorboardTimeSeriesDataRequest{TensorboardTimeSeries: loss.GetName(), MaxDataPoints: 5}); err != nil ||
		len(few.GetTimeSeriesData().GetValues()) != 5 {
		t.Errorf("max_data_points 5: %v %v", few, err)
	}
	if _, err := c.ReadTensorboardTimeSeriesData(ctx, &aiplatformpb.ReadTensorboardTimeSeriesDataRequest{TensorboardTimeSeries: loss.GetName(), MaxDataPoints: 10001}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("max_data_points 10001: %v, want INVALID_ARGUMENT", err)
	}
	br, err := c.BatchReadTensorboardTimeSeriesData(ctx, &aiplatformpb.BatchReadTensorboardTimeSeriesDataRequest{Tensorboard: board.GetName(),
		TimeSeries: []string{loss.GetName(), lossB.GetName()}})
	if err != nil || len(br.GetTimeSeriesData()) != 2 || len(br.GetTimeSeriesData()[1].GetValues()) != 1 {
		t.Errorf("BatchReadTensorboardTimeSeriesData: %v %v", br, err)
	}
	var steps []int64
	for it := c.ExportTensorboardTimeSeriesData(ctx, &aiplatformpb.ExportTensorboardTimeSeriesDataRequest{TensorboardTimeSeries: loss.GetName(),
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
	if got, err := c.ReadTensorboardTimeSeriesData(ctx, &aiplatformpb.ReadTensorboardTimeSeriesDataRequest{TensorboardTimeSeries: weights.GetName()}); err != nil ||
		string(got.GetTimeSeriesData().GetValues()[0].GetTensor().GetValue()) != "tensor-bytes" {
		t.Errorf("the tensor series: %v %v", got, err)
	}
	stream, err := c.ReadTensorboardBlobData(ctx, &aiplatformpb.ReadTensorboardBlobDataRequest{TimeSeries: images.GetName(), BlobIds: []string{"img-2", "img-1"}})
	if err != nil {
		t.Fatalf("ReadTensorboardBlobData: %v", err)
	}
	var blobs []string
	for {
		r, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("ReadTensorboardBlobData's stream: %v", err)
		}
		for _, b := range r.GetBlobs() {
			blobs = append(blobs, b.GetId()+"="+string(b.GetData()))
		}
	}
	if strings.Join(blobs, ",") != "img-2=MOREDATA,img-1=PNGDATA" {
		t.Errorf("ReadTensorboardBlobData = %v", blobs)
	}
	g, err := c.GetTensorboardTimeSeries(ctx, &aiplatformpb.GetTensorboardTimeSeriesRequest{Name: loss.GetName()})
	if err != nil || g.GetMetadata().GetMaxStep() != 20 || g.GetMetadata().GetMaxWallTime() == nil {
		t.Errorf("the series' metadata: %v %v", g.GetMetadata(), err)
	}
	if g, err := c.GetTensorboardTimeSeries(ctx, &aiplatformpb.GetTensorboardTimeSeriesRequest{Name: images.GetName()}); err != nil || g.GetMetadata().GetMaxBlobSequenceLength() != 2 {
		t.Errorf("the blob series' max_blob_sequence_length: %v %v", g.GetMetadata(), err)
	}
	if u, err := c.UpdateTensorboardTimeSeries(ctx, &aiplatformpb.UpdateTensorboardTimeSeriesRequest{TensorboardTimeSeries: &aiplatformpb.TensorboardTimeSeries{
		Name: loss.GetName(), Description: "training loss"}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"description"}}}); err != nil || u.GetDescription() != "training loss" {
		t.Errorf("UpdateTensorboardTimeSeries: %v %v", u, err)
	}
	var series []string
	for it := c.ListTensorboardTimeSeries(ctx, &aiplatformpb.ListTensorboardTimeSeriesRequest{Parent: runA.GetName(), OrderBy: "display_name"}); ; {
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
	if b, err := c.GetTensorboard(ctx, &aiplatformpb.GetTensorboardRequest{Name: board.GetName()}); err != nil || b.GetRunCount() != 3 {
		t.Errorf("run_count = %d (%v), want 3", b.GetRunCount(), err)
	}
	if sz, err := c.ReadTensorboardSize(ctx, &aiplatformpb.ReadTensorboardSizeRequest{Tensorboard: board.GetName()}); err != nil || sz.GetStorageSizeByte() <= 0 {
		t.Errorf("ReadTensorboardSize: %v %v", sz, err)
	}
	if _, err := c.ReadTensorboardUsage(ctx, &aiplatformpb.ReadTensorboardUsageRequest{Tensorboard: board.GetName()}); err != nil {
		t.Errorf("ReadTensorboardUsage: %v", err)
	}

	// v1beta1, as gcloud's beta track calls it.
	bc, err := aiplatformbeta.NewTensorboardClient(ctx, vertexOpts(endpoint)...)
	if err != nil {
		t.Fatal(err)
	}
	defer bc.Close()
	if b, err := bc.GetTensorboard(ctx, &betapb.GetTensorboardRequest{Name: board.GetName()}); err != nil || b.GetDescription() != "updated" {
		t.Errorf("v1beta1 GetTensorboard: %v %v", b, err)
	}
	if r, err := bc.ListTensorboardRuns(ctx, &betapb.ListTensorboardRunsRequest{Parent: exp.GetName(), Filter: `display_name="b"`}).Next(); err != nil || r.GetDisplayName() != "b" {
		t.Errorf("v1beta1 ListTensorboardRuns: %v %v", r, err)
	}

	// Deletes: a series, a run, the experiment, the board with what is left.
	if op, err := c.DeleteTensorboardTimeSeries(ctx, &aiplatformpb.DeleteTensorboardTimeSeriesRequest{Name: weights.GetName()}); err != nil || op.Wait(ctx) != nil {
		t.Errorf("DeleteTensorboardTimeSeries: %v", err)
	}
	if op, err := c.DeleteTensorboardRun(ctx, &aiplatformpb.DeleteTensorboardRunRequest{Name: batch.GetTensorboardRuns()[1].GetName()}); err != nil || op.Wait(ctx) != nil {
		t.Errorf("DeleteTensorboardRun: %v", err)
	}
	if op, err := c.DeleteTensorboardExperiment(ctx, &aiplatformpb.DeleteTensorboardExperimentRequest{Name: exp.GetName()}); err != nil || op.Wait(ctx) != nil {
		t.Errorf("DeleteTensorboardExperiment: %v", err)
	}
	if _, err := c.GetTensorboardRun(ctx, &aiplatformpb.GetTensorboardRunRequest{Name: runA.GetName()}); status.Code(err) != codes.NotFound {
		t.Errorf("a run of a deleted experiment: %v, want NOT_FOUND", err)
	}
	if op, err := c.DeleteTensorboard(ctx, &aiplatformpb.DeleteTensorboardRequest{Name: board.GetName()}); err != nil || op.Wait(ctx) != nil {
		t.Errorf("DeleteTensorboard: %v", err)
	}
	if _, err := c.GetTensorboard(ctx, &aiplatformpb.GetTensorboardRequest{Name: board.GetName()}); status.Code(err) != codes.NotFound {
		t.Errorf("a deleted TensorBoard: %v, want NOT_FOUND", err)
	}
}

// apUsersTable makes a BigQuery table of users' features: two rows of
// alice's (the later one current), one of bob's and one of carol's.
func apUsersTable(ctx context.Context, t *testing.T, bq *bigquery.Client, dataset string) {
	t.Helper()
	ds := bq.Dataset(dataset)
	if err := ds.Create(ctx, nil); err != nil {
		t.Fatalf("create dataset %s: %v", dataset, err)
	}
	t.Cleanup(func() { _ = ds.DeleteWithContents(context.Background()) })
	q := bq.Query(`CREATE TABLE ` + dataset + `.users AS
SELECT 'alice' AS entity_id, 30 AS age, 0.5 AS score, [1.0, 0.0] AS emb, 'us' AS country, TIMESTAMP '2026-01-01 00:00:00+00' AS feature_timestamp
UNION ALL SELECT 'alice', 31, 0.7, [1.0, 0.0], 'us', TIMESTAMP '2026-02-01 00:00:00+00'
UNION ALL SELECT 'bob', 40, 0.1, [0.0, 1.0], 'fr', TIMESTAMP '2026-01-01 00:00:00+00'
UNION ALL SELECT 'carol', 25, 0.9, [0.6, 0.8], 'fr', TIMESTAMP '2026-01-01 00:00:00+00'`)
	job, err := q.Run(ctx)
	if err != nil {
		t.Fatalf("create the users table: %v", err)
	}
	if st, err := job.Wait(ctx); err != nil || st.Err() != nil {
		t.Fatalf("create the users table: %v %v", err, st)
	}
}

func apFeatureMap(r *aiplatformpb.FetchFeatureValuesResponse) map[string]*aiplatformpb.FeatureValue {
	out := map[string]*aiplatformpb.FeatureValue{}
	for _, f := range r.GetKeyValues().GetFeatures() {
		out[f.GetName()] = f.GetValue()
	}
	return out
}

// covers: google.cloud.aiplatform.v1.FeatureRegistryService/CreateFeatureGroup, google.cloud.aiplatform.v1.FeatureRegistryService/GetFeatureGroup, google.cloud.aiplatform.v1.FeatureRegistryService/ListFeatureGroups, google.cloud.aiplatform.v1.FeatureRegistryService/UpdateFeatureGroup, google.cloud.aiplatform.v1.FeatureRegistryService/DeleteFeatureGroup, google.cloud.aiplatform.v1.FeatureRegistryService/CreateFeature, google.cloud.aiplatform.v1.FeatureRegistryService/BatchCreateFeatures, google.cloud.aiplatform.v1.FeatureRegistryService/GetFeature, google.cloud.aiplatform.v1.FeatureRegistryService/ListFeatures, google.cloud.aiplatform.v1.FeatureRegistryService/UpdateFeature, google.cloud.aiplatform.v1.FeatureRegistryService/DeleteFeature, google.cloud.aiplatform.v1.FeatureOnlineStoreAdminService/CreateFeatureOnlineStore, google.cloud.aiplatform.v1.FeatureOnlineStoreAdminService/GetFeatureOnlineStore, google.cloud.aiplatform.v1.FeatureOnlineStoreAdminService/ListFeatureOnlineStores, google.cloud.aiplatform.v1.FeatureOnlineStoreAdminService/UpdateFeatureOnlineStore, google.cloud.aiplatform.v1.FeatureOnlineStoreAdminService/DeleteFeatureOnlineStore, google.cloud.aiplatform.v1.FeatureOnlineStoreAdminService/CreateFeatureView, google.cloud.aiplatform.v1.FeatureOnlineStoreAdminService/GetFeatureView, google.cloud.aiplatform.v1.FeatureOnlineStoreAdminService/ListFeatureViews, google.cloud.aiplatform.v1.FeatureOnlineStoreAdminService/UpdateFeatureView, google.cloud.aiplatform.v1.FeatureOnlineStoreAdminService/DeleteFeatureView, google.cloud.aiplatform.v1.FeatureOnlineStoreAdminService/SyncFeatureView, google.cloud.aiplatform.v1.FeatureOnlineStoreAdminService/GetFeatureViewSync, google.cloud.aiplatform.v1.FeatureOnlineStoreAdminService/ListFeatureViewSyncs, google.cloud.aiplatform.v1.FeatureOnlineStoreService/FetchFeatureValues, google.cloud.aiplatform.v1.FeatureOnlineStoreService/SearchNearestEntities, google.cloud.aiplatform.v1beta1.FeatureOnlineStoreService/FetchFeatureValues
//
// TestAgentPlatformFeatureStore2402 (#2402), with the official Go clients
// and a table in the instance's BigQuery: a feature group on the table and
// its features (one made alone, the rest in a batch, a version column
// named), an Optimized online store (its dedicated public endpoint domain
// in Google's form) and a Bigtable one, a feature view of the group's
// features with an embedding index, synced at its creation, and one on a
// BigQuery query's table synced on demand: FetchFeatureValues answers each
// entity's latest row as key-values and as a proto struct, a missing key
// NOT_FOUND; SearchNearestEntities finds the nearest embedding, with a
// string filter; the syncs list with their summaries. Updates take masks;
// deleting a group or a store with children needs force; v1beta1's
// FeatureOnlineStoreServiceClient answers too.
func TestAgentPlatformFeatureStore2402(t *testing.T) {
	h := New(t)
	endpoint := apEndpoint(h)
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()
	bq, bqProject := bigqueryClient(t, h)
	opts := vertexOpts(endpoint)
	reg, err := aiplatform.NewFeatureRegistryClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	admin, err := aiplatform.NewFeatureOnlineStoreAdminClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	online, err := aiplatform.NewFeatureOnlineStoreClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer online.Close()
	parent := runParent(h)
	suffix := apSuffix()
	dataset := "fs_" + suffix
	apUsersTable(ctx, t, bq, dataset)
	table := "bq://" + bqProject + "." + dataset + ".users"

	if _, err := reg.CreateFeatureGroup(ctx, &aiplatformpb.CreateFeatureGroupRequest{Parent: parent, FeatureGroupId: "1bad",
		FeatureGroup: &aiplatformpb.FeatureGroup{}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("a feature group ID out of its pattern: %v, want INVALID_ARGUMENT", err)
	}
	group := "users_" + suffix
	gop, err := reg.CreateFeatureGroup(ctx, &aiplatformpb.CreateFeatureGroupRequest{Parent: parent, FeatureGroupId: group,
		FeatureGroup: &aiplatformpb.FeatureGroup{Description: "users", Labels: map[string]string{"compat": "t2402"},
			Source: &aiplatformpb.FeatureGroup_BigQuery_{BigQuery: &aiplatformpb.FeatureGroup_BigQuery{
				BigQuerySource: &aiplatformpb.BigQuerySource{InputUri: table}, EntityIdColumns: []string{"entity_id"}}}}})
	if err != nil {
		t.Fatalf("CreateFeatureGroup: %v", err)
	}
	fg, err := gop.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateFeatureGroup's operation: %v", err)
	}
	defer func() {
		if op, err := reg.DeleteFeatureGroup(context.Background(), &aiplatformpb.DeleteFeatureGroupRequest{Name: fg.GetName(), Force: true}); err == nil {
			_ = op.Wait(context.Background())
		}
	}()
	fop, err := reg.CreateFeature(ctx, &aiplatformpb.CreateFeatureRequest{Parent: fg.GetName(), FeatureId: "age", Feature: &aiplatformpb.Feature{Description: "years"}})
	if err != nil {
		t.Fatalf("CreateFeature: %v", err)
	}
	if f, err := fop.Wait(ctx); err != nil || f.GetVersionColumnName() != "age" {
		t.Errorf("CreateFeature: %v %v", f, err)
	}
	bop, err := reg.BatchCreateFeatures(ctx, &aiplatformpb.BatchCreateFeaturesRequest{Parent: fg.GetName(), Requests: []*aiplatformpb.CreateFeatureRequest{
		{FeatureId: "score", Feature: &aiplatformpb.Feature{}}, {FeatureId: "emb", Feature: &aiplatformpb.Feature{}},
		{FeatureId: "home", Feature: &aiplatformpb.Feature{VersionColumnName: "country"}}}})
	if err != nil {
		t.Fatalf("BatchCreateFeatures: %v", err)
	}
	if r, err := bop.Wait(ctx); err != nil || len(r.GetFeatures()) != 3 {
		t.Fatalf("BatchCreateFeatures' operation: %v %v", r, err)
	}
	var feats []string
	for it := reg.ListFeatures(ctx, &aiplatformpb.ListFeaturesRequest{Parent: fg.GetName(), OrderBy: "feature_id"}); ; {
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
	uf, err := reg.UpdateFeature(ctx, &aiplatformpb.UpdateFeatureRequest{Feature: &aiplatformpb.Feature{Name: fg.GetName() + "/features/score",
		Description: "a score"}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"description"}}})
	if err != nil {
		t.Fatalf("UpdateFeature: %v", err)
	}
	if f, err := uf.Wait(ctx); err != nil || f.GetDescription() != "a score" {
		t.Errorf("UpdateFeature: %v %v", f, err)
	}
	if f, err := reg.GetFeature(ctx, &aiplatformpb.GetFeatureRequest{Name: fg.GetName() + "/features/home"}); err != nil || f.GetVersionColumnName() != "country" {
		t.Errorf("GetFeature: %v %v", f, err)
	}
	ug, err := reg.UpdateFeatureGroup(ctx, &aiplatformpb.UpdateFeatureGroupRequest{FeatureGroup: &aiplatformpb.FeatureGroup{Name: fg.GetName(),
		Labels: map[string]string{"compat": "t2402", "stage": "dev"}}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"labels"}}})
	if err != nil {
		t.Fatalf("UpdateFeatureGroup: %v", err)
	}
	if g, err := ug.Wait(ctx); err != nil || g.GetLabels()["stage"] != "dev" {
		t.Errorf("UpdateFeatureGroup: %v %v", g, err)
	}
	if g, err := reg.ListFeatureGroups(ctx, &aiplatformpb.ListFeatureGroupsRequest{Parent: parent, Filter: "labels.stage=dev"}).Next(); err != nil || g.GetName() != fg.GetName() {
		t.Errorf("ListFeatureGroups by label: %v %v", g, err)
	}
	if g, err := reg.GetFeatureGroup(ctx, &aiplatformpb.GetFeatureGroupRequest{Name: fg.GetName()}); err != nil || g.GetBigQuery().GetBigQuerySource().GetInputUri() != table {
		t.Errorf("GetFeatureGroup: %v %v", g, err)
	}
	if _, err := reg.DeleteFeatureGroup(ctx, &aiplatformpb.DeleteFeatureGroupRequest{Name: fg.GetName()}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("deleting a group with features without force: %v, want FAILED_PRECONDITION", err)
	}

	store := "opt_" + suffix
	sop, err := admin.CreateFeatureOnlineStore(ctx, &aiplatformpb.CreateFeatureOnlineStoreRequest{Parent: parent, FeatureOnlineStoreId: store,
		FeatureOnlineStore: &aiplatformpb.FeatureOnlineStore{StorageType: &aiplatformpb.FeatureOnlineStore_Optimized_{Optimized: &aiplatformpb.FeatureOnlineStore_Optimized{}}}})
	if err != nil {
		t.Fatalf("CreateFeatureOnlineStore: %v", err)
	}
	fos, err := sop.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateFeatureOnlineStore's operation: %v", err)
	}
	defer func() {
		if op, err := admin.DeleteFeatureOnlineStore(context.Background(), &aiplatformpb.DeleteFeatureOnlineStoreRequest{Name: fos.GetName(), Force: true}); err == nil {
			_ = op.Wait(context.Background())
		}
	}()
	if !strings.HasSuffix(fos.GetDedicatedServingEndpoint().GetPublicEndpointDomainName(), ".us-central1-"+h.Project()+".featurestore.vertexai.goog") ||
		fos.GetState() != aiplatformpb.FeatureOnlineStore_STABLE {
		t.Errorf("the Optimized store = %v", fos)
	}
	btop, err := admin.CreateFeatureOnlineStore(ctx, &aiplatformpb.CreateFeatureOnlineStoreRequest{Parent: parent, FeatureOnlineStoreId: "bt_" + suffix,
		FeatureOnlineStore: &aiplatformpb.FeatureOnlineStore{StorageType: &aiplatformpb.FeatureOnlineStore_Bigtable_{Bigtable: &aiplatformpb.FeatureOnlineStore_Bigtable{
			AutoScaling: &aiplatformpb.FeatureOnlineStore_Bigtable_AutoScaling{MinNodeCount: 1, MaxNodeCount: 2, CpuUtilizationTarget: 60}}}}})
	if err != nil {
		t.Fatalf("CreateFeatureOnlineStore (Bigtable): %v", err)
	}
	bt, err := btop.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	upd, err := admin.UpdateFeatureOnlineStore(ctx, &aiplatformpb.UpdateFeatureOnlineStoreRequest{FeatureOnlineStore: &aiplatformpb.FeatureOnlineStore{Name: bt.GetName(),
		StorageType: &aiplatformpb.FeatureOnlineStore_Bigtable_{Bigtable: &aiplatformpb.FeatureOnlineStore_Bigtable{
			AutoScaling: &aiplatformpb.FeatureOnlineStore_Bigtable_AutoScaling{MinNodeCount: 1, MaxNodeCount: 4}}}},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"bigtable.auto_scaling.max_node_count"}}})
	if err != nil {
		t.Fatalf("UpdateFeatureOnlineStore: %v", err)
	}
	if s, err := upd.Wait(ctx); err != nil || s.GetBigtable().GetAutoScaling().GetMaxNodeCount() != 4 || s.GetBigtable().GetAutoScaling().GetCpuUtilizationTarget() != 60 {
		t.Errorf("UpdateFeatureOnlineStore: %v %v", s, err)
	}
	var stores []string
	for it := admin.ListFeatureOnlineStores(ctx, &aiplatformpb.ListFeatureOnlineStoresRequest{Parent: parent}); ; {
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
	if op, err := admin.DeleteFeatureOnlineStore(ctx, &aiplatformpb.DeleteFeatureOnlineStoreRequest{Name: bt.GetName()}); err != nil || op.Wait(ctx) != nil {
		t.Errorf("DeleteFeatureOnlineStore (empty): %v", err)
	}

	// A view of the group's features, with an embedding index, synced at
	// its creation.
	vop, err := admin.CreateFeatureView(ctx, &aiplatformpb.CreateFeatureViewRequest{Parent: fos.GetName(), FeatureViewId: "users_view", RunSyncImmediately: true,
		FeatureView: &aiplatformpb.FeatureView{Source: &aiplatformpb.FeatureView_FeatureRegistrySource_{FeatureRegistrySource: &aiplatformpb.FeatureView_FeatureRegistrySource{
			FeatureGroups: []*aiplatformpb.FeatureView_FeatureRegistrySource_FeatureGroup{{FeatureGroupId: group, FeatureIds: []string{"age", "score", "emb", "home"}}}}},
			SyncConfig: &aiplatformpb.FeatureView_SyncConfig{Cron: "0 3 * * *"},
			IndexConfig: &aiplatformpb.FeatureView_IndexConfig{EmbeddingColumn: "emb", FilterColumns: []string{"home"},
				DistanceMeasureType: aiplatformpb.FeatureView_IndexConfig_DOT_PRODUCT_DISTANCE}}})
	if err != nil {
		t.Fatalf("CreateFeatureView: %v", err)
	}
	view, err := vop.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateFeatureView's operation: %v", err)
	}
	waitSync := func(view string, n int) *aiplatformpb.FeatureViewSync {
		t.Helper()
		for deadline := time.Now().Add(2 * time.Minute); time.Now().Before(deadline); time.Sleep(time.Second) {
			var syncs []*aiplatformpb.FeatureViewSync
			for it := admin.ListFeatureViewSyncs(ctx, &aiplatformpb.ListFeatureViewSyncsRequest{Parent: view, OrderBy: "create_time desc"}); ; {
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
	if g, err := admin.GetFeatureViewSync(ctx, &aiplatformpb.GetFeatureViewSyncRequest{Name: sy.GetName()}); err != nil || g.GetRunTime() == nil {
		t.Errorf("GetFeatureViewSync: %v %v", g, err)
	}
	got, err := online.FetchFeatureValues(ctx, &aiplatformpb.FetchFeatureValuesRequest{FeatureView: view.GetName(),
		DataKey: &aiplatformpb.FeatureViewDataKey{KeyOneof: &aiplatformpb.FeatureViewDataKey_Key{Key: "alice"}}})
	if err != nil {
		t.Fatalf("FetchFeatureValues: %v", err)
	}
	vals := apFeatureMap(got)
	if vals["age"].GetInt64Value() != 31 || vals["score"].GetDoubleValue() != 0.7 || vals["home"].GetStringValue() != "us" ||
		len(vals["emb"].GetDoubleArrayValue().GetValues()) != 2 {
		t.Errorf("alice's latest values = %v", vals)
	}
	ps, err := online.FetchFeatureValues(ctx, &aiplatformpb.FetchFeatureValuesRequest{FeatureView: view.GetName(), DataFormat: aiplatformpb.FeatureViewDataFormat_PROTO_STRUCT,
		DataKey: &aiplatformpb.FeatureViewDataKey{KeyOneof: &aiplatformpb.FeatureViewDataKey_Key{Key: "bob"}}})
	if err != nil || ps.GetProtoStruct().GetFields()["age"].GetNumberValue() != 40 {
		t.Errorf("PROTO_STRUCT: %v %v", ps, err)
	}
	if _, err := online.FetchFeatureValues(ctx, &aiplatformpb.FetchFeatureValuesRequest{FeatureView: view.GetName(),
		DataKey: &aiplatformpb.FeatureViewDataKey{KeyOneof: &aiplatformpb.FeatureViewDataKey_Key{Key: "dave"}}}); status.Code(err) != codes.NotFound {
		t.Errorf("a key not synced: %v, want NOT_FOUND", err)
	}
	near := func(filter []*aiplatformpb.NearestNeighborQuery_StringFilter) []string {
		t.Helper()
		r, err := online.SearchNearestEntities(ctx, &aiplatformpb.SearchNearestEntitiesRequest{FeatureView: view.GetName(), ReturnFullEntity: true,
			Query: &aiplatformpb.NearestNeighborQuery{Instance: &aiplatformpb.NearestNeighborQuery_Embedding_{Embedding: &aiplatformpb.NearestNeighborQuery_Embedding{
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
	if ids := near([]*aiplatformpb.NearestNeighborQuery_StringFilter{{Name: "home", AllowTokens: []string{"fr"}}}); strings.Join(ids, ",") != "carol,bob" {
		t.Errorf("nearest in fr = %v, want carol, bob", ids)
	}

	// A view on a BigQuery table directly, synced on demand.
	bvop, err := admin.CreateFeatureView(ctx, &aiplatformpb.CreateFeatureViewRequest{Parent: fos.GetName(), FeatureViewId: "bq_view",
		FeatureView: &aiplatformpb.FeatureView{Source: &aiplatformpb.FeatureView_BigQuerySource_{BigQuerySource: &aiplatformpb.FeatureView_BigQuerySource{
			Uri: table, EntityIdColumns: []string{"entity_id"}}}}})
	if err != nil {
		t.Fatalf("CreateFeatureView (BigQuery): %v", err)
	}
	bview, err := bvop.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.SyncFeatureView(ctx, &aiplatformpb.SyncFeatureViewRequest{FeatureView: bview.GetName()}); err != nil {
		t.Fatalf("SyncFeatureView: %v", err)
	}
	if sy := waitSync(bview.GetName(), 1); sy.GetFinalStatus().GetCode() != 0 || sy.GetSyncSummary().GetRowSynced() != 3 {
		t.Errorf("the BigQuery view's sync = %v", sy)
	}
	if r, err := online.FetchFeatureValues(ctx, &aiplatformpb.FetchFeatureValuesRequest{FeatureView: bview.GetName(),
		DataKey: &aiplatformpb.FeatureViewDataKey{KeyOneof: &aiplatformpb.FeatureViewDataKey_Key{Key: "carol"}}}); err != nil || apFeatureMap(r)["country"].GetStringValue() != "fr" {
		t.Errorf("the BigQuery view's carol: %v %v", r, err)
	}
	uv, err := admin.UpdateFeatureView(ctx, &aiplatformpb.UpdateFeatureViewRequest{FeatureView: &aiplatformpb.FeatureView{Name: bview.GetName(),
		Labels: map[string]string{"stage": "dev"}}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"labels"}}})
	if err != nil {
		t.Fatalf("UpdateFeatureView: %v", err)
	}
	if v, err := uv.Wait(ctx); err != nil || v.GetLabels()["stage"] != "dev" {
		t.Errorf("UpdateFeatureView: %v %v", v, err)
	}
	if v, err := admin.GetFeatureView(ctx, &aiplatformpb.GetFeatureViewRequest{Name: view.GetName()}); err != nil || v.GetSyncConfig().GetCron() != "0 3 * * *" {
		t.Errorf("GetFeatureView: %v %v", v, err)
	}
	var views []string
	for it := admin.ListFeatureViews(ctx, &aiplatformpb.ListFeatureViewsRequest{Parent: fos.GetName()}); ; {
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

	// v1beta1's online serving, through the official v1beta1 client.
	bc, err := aiplatformbeta.NewFeatureOnlineStoreClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer bc.Close()
	if r, err := bc.FetchFeatureValues(ctx, &betapb.FetchFeatureValuesRequest{FeatureView: view.GetName(),
		DataKey: &betapb.FeatureViewDataKey{KeyOneof: &betapb.FeatureViewDataKey_Key{Key: "bob"}}}); err != nil || len(r.GetKeyValues().GetFeatures()) == 0 {
		t.Errorf("v1beta1 FetchFeatureValues: %v %v", r, err)
	}

	if _, err := admin.DeleteFeatureOnlineStore(ctx, &aiplatformpb.DeleteFeatureOnlineStoreRequest{Name: fos.GetName()}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("deleting a store with views without force: %v, want FAILED_PRECONDITION", err)
	}
	if op, err := admin.DeleteFeatureView(ctx, &aiplatformpb.DeleteFeatureViewRequest{Name: bview.GetName()}); err != nil || op.Wait(ctx) != nil {
		t.Errorf("DeleteFeatureView: %v", err)
	}
	if op, err := reg.DeleteFeature(ctx, &aiplatformpb.DeleteFeatureRequest{Name: fg.GetName() + "/features/home"}); err != nil || op.Wait(ctx) != nil {
		t.Errorf("DeleteFeature: %v", err)
	}
	if op, err := admin.DeleteFeatureOnlineStore(ctx, &aiplatformpb.DeleteFeatureOnlineStoreRequest{Name: fos.GetName(), Force: true}); err != nil || op.Wait(ctx) != nil {
		t.Errorf("DeleteFeatureOnlineStore with force: %v", err)
	}
	if op, err := reg.DeleteFeatureGroup(ctx, &aiplatformpb.DeleteFeatureGroupRequest{Name: fg.GetName(), Force: true}); err != nil || op.Wait(ctx) != nil {
		t.Errorf("DeleteFeatureGroup with force: %v", err)
	}
	if _, err := reg.GetFeatureGroup(ctx, &aiplatformpb.GetFeatureGroupRequest{Name: fg.GetName()}); status.Code(err) != codes.NotFound {
		t.Errorf("a deleted feature group: %v, want NOT_FOUND", err)
	}
}

// apRagStore names one corpus for a retrieval.
func apRagStore(corpus string) *aiplatformpb.RetrieveContextsRequest_VertexRagStore_ {
	return &aiplatformpb.RetrieveContextsRequest_VertexRagStore_{VertexRagStore: &aiplatformpb.RetrieveContextsRequest_VertexRagStore{
		RagResources: []*aiplatformpb.RetrieveContextsRequest_VertexRagStore_RagResource{{RagCorpus: corpus}}}}
}

// apUpload posts one file to a corpus as the client libraries' multipart
// upload does.
func apUpload(t *testing.T, endpoint, corpus, name, body string) (int, string) {
	t.Helper()
	return apUploadAt(t, endpoint, "v1", corpus, name, body)
}

// apUploadAt is apUpload to the API version's upload path (v1, v1beta1).
func apUploadAt(t *testing.T, endpoint, version, corpus, name, body string) (int, string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	mp, _ := mw.CreateFormField("metadata")
	_ = json.NewEncoder(mp).Encode(map[string]any{"ragFile": map[string]any{"displayName": name},
		"uploadRagFileConfig": map[string]any{"ragFileTransformationConfig": map[string]any{"ragFileChunkingConfig": map[string]any{
			"fixedLengthChunking": map[string]any{"chunkSize": 64, "chunkOverlap": 8}}}}})
	fp, _ := mw.CreateFormFile("file", name)
	_, _ = fp.Write([]byte(body))
	_ = mw.Close()
	req, err := http.NewRequest(http.MethodPost, "http://"+stripScheme(endpoint)+"/upload/"+version+"/"+corpus+"/ragFiles:upload", &buf)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("upload: %v", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// covers: google.cloud.aiplatform.v1.VertexRagDataService/CreateRagCorpus, google.cloud.aiplatform.v1.VertexRagDataService/GetRagCorpus, google.cloud.aiplatform.v1.VertexRagDataService/ListRagCorpora, google.cloud.aiplatform.v1.VertexRagDataService/UpdateRagCorpus, google.cloud.aiplatform.v1.VertexRagDataService/DeleteRagCorpus, google.cloud.aiplatform.v1.VertexRagDataService/ImportRagFiles, google.cloud.aiplatform.v1.VertexRagDataService/UploadRagFile, google.cloud.aiplatform.v1.VertexRagDataService/GetRagFile, google.cloud.aiplatform.v1.VertexRagDataService/ListRagFiles, google.cloud.aiplatform.v1.VertexRagDataService/DeleteRagFile, google.cloud.aiplatform.v1.VertexRagDataService/GetRagEngineConfig, google.cloud.aiplatform.v1.VertexRagDataService/UpdateRagEngineConfig, google.cloud.aiplatform.v1.VertexRagService/RetrieveContexts, google.cloud.aiplatform.v1.VertexRagService/AugmentPrompt, google.cloud.aiplatform.v1beta1.VertexRagService/RetrieveContexts
//
// TestAgentPlatformRAGEngine2402 (#2402), with the official Go clients, the
// instance's Cloud Storage and its local embedding model (EmbeddingGemma's
// community ONNX conversion, named as the corpus's embedding model; Google's
// default text-embedding-005 is not substituted): a corpus on the
// RagManagedDb imports a Cloud Storage folder (text, Markdown and HTML
// imported, a PDF failed and counted), a second import of unchanged files
// skips them, a file is uploaded as the client libraries' multipart upload
// sends it; RetrieveContexts finds the passage a question is about (top_k,
// a distance threshold, the v1beta1 client), AugmentPrompt adds it to a
// prompt. A second corpus keeps its vectors in a Vector Search streaming
// index deployed to an endpoint of the instance's, and retrieves through
// it. The RAG Engine config reads Basic and moves to Scaled and back, in a
// region of its own (Unprovisioned deletes the region's corpora).
func TestAgentPlatformRAGEngine2402(t *testing.T) {
	h := New(t)
	endpoint := apEndpoint(h)
	runShardEndpoint(h, "CLOUDBURROW_TEST_RUN_STORAGE", EnvStorage)
	gcs := storageClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	opts := vertexOpts(endpoint)
	data, err := aiplatform.NewVertexRagDataClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer data.Close()
	rag, err := aiplatform.NewVertexRagClient(ctx, opts...)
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
	modelConfig := &aiplatformpb.RagEmbeddingModelConfig{ModelConfig: &aiplatformpb.RagEmbeddingModelConfig_VertexPredictionEndpoint_{
		VertexPredictionEndpoint: &aiplatformpb.RagEmbeddingModelConfig_VertexPredictionEndpoint{Endpoint: model}}}

	cop, err := data.CreateRagCorpus(ctx, &aiplatformpb.CreateRagCorpusRequest{Parent: parent, RagCorpus: &aiplatformpb.RagCorpus{
		DisplayName: "docs-" + suffix, Description: "compat", BackendConfig: &aiplatformpb.RagCorpus_VectorDbConfig{VectorDbConfig: &aiplatformpb.RagVectorDbConfig{
			RagEmbeddingModelConfig: modelConfig, VectorDb: &aiplatformpb.RagVectorDbConfig_RagManagedDb_{RagManagedDb: &aiplatformpb.RagVectorDbConfig_RagManagedDb{}}}}}})
	if err != nil {
		t.Fatalf("CreateRagCorpus: %v", err)
	}
	corpus, err := cop.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateRagCorpus's operation: %v", err)
	}
	defer func() {
		if op, err := data.DeleteRagCorpus(context.Background(), &aiplatformpb.DeleteRagCorpusRequest{Name: corpus.GetName(), Force: true}); err == nil {
			_ = op.Wait(context.Background())
		}
	}()
	if corpus.GetCorpusStatus().GetState() != aiplatformpb.CorpusStatus_ACTIVE {
		t.Errorf("the corpus's status = %v", corpus.GetCorpusStatus())
	}
	iop, err := data.ImportRagFiles(ctx, &aiplatformpb.ImportRagFilesRequest{Parent: corpus.GetName(), ImportRagFilesConfig: &aiplatformpb.ImportRagFilesConfig{
		ImportSource: &aiplatformpb.ImportRagFilesConfig_GcsSource{GcsSource: &aiplatformpb.GcsSource{Uris: []string{"gs://" + bucket + "/docs/"}}},
		RagFileTransformationConfig: &aiplatformpb.RagFileTransformationConfig{RagFileChunkingConfig: &aiplatformpb.RagFileChunkingConfig{
			ChunkingConfig: &aiplatformpb.RagFileChunkingConfig_FixedLengthChunking_{FixedLengthChunking: &aiplatformpb.RagFileChunkingConfig_FixedLengthChunking{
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
	again, err := data.ImportRagFiles(ctx, &aiplatformpb.ImportRagFilesRequest{Parent: corpus.GetName(), ImportRagFilesConfig: &aiplatformpb.ImportRagFilesConfig{
		ImportSource: &aiplatformpb.ImportRagFilesConfig_GcsSource{GcsSource: &aiplatformpb.GcsSource{Uris: []string{"gs://" + bucket + "/docs/*.txt"}}}}})
	if err != nil {
		t.Fatal(err)
	}
	if r, err := again.Wait(ctx); err != nil || r.GetSkippedRagFilesCount() != 1 || r.GetImportedRagFilesCount() != 0 {
		t.Errorf("re-importing an unchanged file: %v %v", r, err)
	}
	if code, body := apUpload(t, endpoint, corpus.GetName(), "glaciers.txt", "Glaciers are slow rivers of ice that carve valleys in mountains."); code != 200 ||
		!strings.Contains(body, `"ragFile"`) {
		t.Fatalf("the multipart upload: %d %s", code, body)
	}
	var files []*aiplatformpb.RagFile
	for it := data.ListRagFiles(ctx, &aiplatformpb.ListRagFilesRequest{Parent: corpus.GetName()}); ; {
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
		if g, err := data.GetRagFile(ctx, &aiplatformpb.GetRagFileRequest{Name: f.GetName()}); err != nil || g.GetFileStatus().GetState() != aiplatformpb.FileStatus_ACTIVE {
			t.Errorf("GetRagFile %s: %v %v", f.GetDisplayName(), g.GetFileStatus(), err)
		}
	}
	retrieve := func(c *aiplatform.VertexRagClient, corpus, q string, k int32) []*aiplatformpb.RagContexts_Context {
		t.Helper()
		r, err := c.RetrieveContexts(ctx, &aiplatformpb.RetrieveContextsRequest{Parent: parent, DataSource: apRagStore(corpus),
			Query: &aiplatformpb.RagQuery{Query: &aiplatformpb.RagQuery_Text{Text: q}, RagRetrievalConfig: &aiplatformpb.RagRetrievalConfig{TopK: k}}})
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
	if r, err := rag.RetrieveContexts(ctx, &aiplatformpb.RetrieveContextsRequest{Parent: parent, DataSource: apRagStore(corpus.GetName()),
		Query: &aiplatformpb.RagQuery{Query: &aiplatformpb.RagQuery_Text{Text: "volcanoes"}, RagRetrievalConfig: &aiplatformpb.RagRetrievalConfig{
			Filter: &aiplatformpb.RagRetrievalConfig_Filter{VectorDbThreshold: &aiplatformpb.RagRetrievalConfig_Filter_VectorDistanceThreshold{VectorDistanceThreshold: tight}}}}}); err != nil ||
		len(r.GetContexts().GetContexts()) != 0 {
		t.Errorf("a vector distance threshold no passage meets: %v %v", r, err)
	}
	ap, err := rag.AugmentPrompt(ctx, &aiplatformpb.AugmentPromptRequest{Parent: parent,
		DataSource: &aiplatformpb.AugmentPromptRequest_VertexRagStore{VertexRagStore: &aiplatformpb.VertexRagStore{
			RagResources: []*aiplatformpb.VertexRagStore_RagResource{{RagCorpus: corpus.GetName()}}, RagRetrievalConfig: &aiplatformpb.RagRetrievalConfig{TopK: 1}}},
		Contents: []*aiplatformpb.Content{{Role: "user", Parts: []*aiplatformpb.Part{{Data: &aiplatformpb.Part_Text{Text: "What do volcanoes erupt?"}}}}}})
	if err != nil {
		t.Fatalf("AugmentPrompt: %v", err)
	}
	if len(ap.GetFacts()) != 1 || !strings.Contains(ap.GetFacts()[0].GetSummary(), "lava") || len(ap.GetAugmentedPrompt()) == 0 {
		t.Errorf("AugmentPrompt = %v", ap)
	}
	bc, err := aiplatformbeta.NewVertexRagClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer bc.Close()
	if r, err := bc.RetrieveContexts(ctx, &betapb.RetrieveContextsRequest{Parent: parent,
		DataSource: &betapb.RetrieveContextsRequest_VertexRagStore_{VertexRagStore: &betapb.RetrieveContextsRequest_VertexRagStore{
			RagResources: []*betapb.RetrieveContextsRequest_VertexRagStore_RagResource{{RagCorpus: corpus.GetName()}}}},
		Query: &betapb.RagQuery{Query: &betapb.RagQuery_Text{Text: "Which animals purr?"}, RagRetrievalConfig: &betapb.RagRetrievalConfig{TopK: 1}}}); err != nil ||
		len(r.GetContexts().GetContexts()) != 1 || !strings.Contains(r.GetContexts().GetContexts()[0].GetText(), "purr") {
		t.Errorf("v1beta1 RetrieveContexts: %v %v", r, err)
	}
	uop, err := data.UpdateRagCorpus(ctx, &aiplatformpb.UpdateRagCorpusRequest{RagCorpus: &aiplatformpb.RagCorpus{Name: corpus.GetName(),
		DisplayName: "docs2-" + suffix, Description: "renamed"}})
	if err != nil {
		t.Fatalf("UpdateRagCorpus: %v", err)
	}
	if c, err := uop.Wait(ctx); err != nil || c.GetDisplayName() != "docs2-"+suffix {
		t.Errorf("UpdateRagCorpus: %v %v", c, err)
	}
	if c, err := data.GetRagCorpus(ctx, &aiplatformpb.GetRagCorpusRequest{Name: corpus.GetName()}); err != nil || c.GetDescription() != "renamed" ||
		c.GetVectorDbConfig().GetRagEmbeddingModelConfig().GetVertexPredictionEndpoint().GetEndpoint() != model {
		t.Errorf("GetRagCorpus: %v %v", c, err)
	}
	var corpora []string
	for it := data.ListRagCorpora(ctx, &aiplatformpb.ListRagCorporaRequest{Parent: parent}); ; {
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
	if op, err := data.DeleteRagFile(ctx, &aiplatformpb.DeleteRagFileRequest{Name: files[0].GetName()}); err != nil || op.Wait(ctx) != nil {
		t.Errorf("DeleteRagFile: %v", err)
	}
	if _, err := data.DeleteRagCorpus(ctx, &aiplatformpb.DeleteRagCorpusRequest{Name: corpus.GetName()}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("deleting a corpus with files without force: %v, want FAILED_PRECONDITION", err)
	}

	// Google's default embedding model is not substituted.
	dop, err := data.CreateRagCorpus(ctx, &aiplatformpb.CreateRagCorpusRequest{Parent: parent, RagCorpus: &aiplatformpb.RagCorpus{DisplayName: "default-" + suffix}})
	if err != nil {
		t.Fatalf("CreateRagCorpus with the default model: %v", err)
	}
	def, err := dop.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rag.RetrieveContexts(ctx, &aiplatformpb.RetrieveContextsRequest{Parent: parent, DataSource: apRagStore(def.GetName()),
		Query: &aiplatformpb.RagQuery{Query: &aiplatformpb.RagQuery_Text{Text: "x"}}}); status.Code(err) != codes.NotFound {
		t.Errorf("retrieving with text-embedding-005: %v, want NOT_FOUND", err)
	}
	if op, err := data.DeleteRagCorpus(ctx, &aiplatformpb.DeleteRagCorpusRequest{Name: def.GetName()}); err != nil || op.Wait(ctx) != nil {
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
	vop, err := data.CreateRagCorpus(ctx, &aiplatformpb.CreateRagCorpusRequest{Parent: parent, RagCorpus: &aiplatformpb.RagCorpus{
		DisplayName: "vs-" + suffix, BackendConfig: &aiplatformpb.RagCorpus_VectorDbConfig{VectorDbConfig: &aiplatformpb.RagVectorDbConfig{
			RagEmbeddingModelConfig: modelConfig, VectorDb: &aiplatformpb.RagVectorDbConfig_VertexVectorSearch_{VertexVectorSearch: &aiplatformpb.RagVectorDbConfig_VertexVectorSearch{
				Index: ix.GetName(), IndexEndpoint: ep.GetName()}}}}}})
	if err != nil {
		t.Fatalf("CreateRagCorpus on Vector Search: %v", err)
	}
	vcorpus, err := vop.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if op, err := data.DeleteRagCorpus(context.Background(), &aiplatformpb.DeleteRagCorpusRequest{Name: vcorpus.GetName(), Force: true}); err == nil {
			_ = op.Wait(context.Background())
		}
	}()
	viop, err := data.ImportRagFiles(ctx, &aiplatformpb.ImportRagFilesRequest{Parent: vcorpus.GetName(), ImportRagFilesConfig: &aiplatformpb.ImportRagFilesConfig{
		ImportSource: &aiplatformpb.ImportRagFilesConfig_GcsSource{GcsSource: &aiplatformpb.GcsSource{Uris: []string{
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
	if c, err := data.GetRagEngineConfig(ctx, &aiplatformpb.GetRagEngineConfigRequest{Name: cfgName}); err != nil || c.GetRagManagedDbConfig().GetBasic() == nil {
		t.Errorf("the default RAG Engine config: %v %v", c, err)
	}
	setTier := func(c *aiplatformpb.RagManagedDbConfig) {
		t.Helper()
		op, err := data.UpdateRagEngineConfig(ctx, &aiplatformpb.UpdateRagEngineConfigRequest{RagEngineConfig: &aiplatformpb.RagEngineConfig{Name: cfgName, RagManagedDbConfig: c}})
		if err != nil {
			t.Fatalf("UpdateRagEngineConfig: %v", err)
		}
		if _, err := op.Wait(ctx); err != nil {
			t.Fatalf("UpdateRagEngineConfig's operation: %v", err)
		}
	}
	setTier(&aiplatformpb.RagManagedDbConfig{Tier: &aiplatformpb.RagManagedDbConfig_Scaled_{Scaled: &aiplatformpb.RagManagedDbConfig_Scaled{}}})
	if c, err := data.GetRagEngineConfig(ctx, &aiplatformpb.GetRagEngineConfigRequest{Name: cfgName}); err != nil || c.GetRagManagedDbConfig().GetScaled() == nil {
		t.Errorf("the config after Scaled: %v %v", c, err)
	}
	setTier(&aiplatformpb.RagManagedDbConfig{Tier: &aiplatformpb.RagManagedDbConfig_Basic_{Basic: &aiplatformpb.RagManagedDbConfig_Basic{}}})
}
