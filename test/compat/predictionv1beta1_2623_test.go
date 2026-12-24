//go:build compat

package compat

import (
	"context"
	"errors"
	"io"
	"math"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
	aiplatformbeta "cloud.google.com/go/aiplatform/apiv1beta1"
	betapb "cloud.google.com/go/aiplatform/apiv1beta1/aiplatformpb"
	"google.golang.org/api/option"
	"google.golang.org/genproto/googleapis/api/httpbody"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/cloudburrow/cloudburrow/internal/prediction"
)

// covers: google.cloud.aiplatform.v1beta1.PredictionService/RawPredict, google.cloud.aiplatform.v1beta1.PredictionService/Explain, google.cloud.aiplatform.v1beta1.PredictionService/DirectPredict, google.cloud.aiplatform.v1beta1.PredictionService/ServerStreamingPredict, google.cloud.aiplatform.v1beta1.PredictionService/StreamingPredict, google.cloud.aiplatform.v1beta1.PredictionService/StreamDirectPredict, google.cloud.aiplatform.v1beta1.PredictionService/StreamRawPredict, google.cloud.aiplatform.v1beta1.PredictionService/DirectRawPredict, google.cloud.aiplatform.v1beta1.PredictionService/StreamDirectRawPredict, google.cloud.aiplatform.v1beta1.PredictionService/StreamingRawPredict
//
// TestV1Beta1PredictionClientOnCustomContainers2623 (#2623): the official
// v1beta1 PredictionClient, on two models deployed through the official
// Cloud Run SDK: the doubler predictor (TestPredictionClientReachesACustomEndpoint's)
// and agnhost's gRPC health server (TestPredictionClientReachesAModelsGRPCServer's).
// RawPredict and StreamRawPredict relay the body; Explain answers Sampled
// Shapley attributions with an override and FAILED_PRECONDITION without a
// spec; the tensor methods (DirectPredict, ServerStreamingPredict and the
// bidirectional StreamingPredict and StreamDirectPredict) send the inputs as
// instances and answer the predictions as tensors, as v1's client gets
// them; DirectRawPredict, StreamDirectRawPredict and StreamingRawPredict
// call the model's gRPC method; and the documented refusals come back
// (a malformed method_name, a model with no grpcPorts).
func TestV1Beta1PredictionClientOnCustomContainers2623(t *testing.T) {
	h := New(t)
	scaleShardEndpoint(h, envScaleRun, EnvRun) // the scale shard only (#1821)
	v1 := predictionClientAt(t, h, EnvPrediction)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	pc, err := aiplatformbeta.NewPredictionClient(ctx, option.WithEndpoint(h.Endpoint(EnvPrediction)), option.WithoutAuthentication(), instanceGRPC(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatalf("v1beta1 NewPredictionClient: %v", err)
	}
	defer pc.Close()
	c := runClient(t, h)
	buildPredictor(t)
	id := "compat-beta-predictor"
	deployPredictor(t, c, h, id, prediction.Routes{Port: 8080, Health: "/healthz", Predict: "/v1/predict"}, nil)
	endpoint := runParent(h) + "/endpoints/" + id

	raw, err := pc.RawPredict(ctx, &betapb.RawPredictRequest{Endpoint: endpoint,
		HttpBody: &httpbody.HttpBody{ContentType: "application/json", Data: []byte(`{"instances":[5]}`)}})
	if err != nil {
		t.Fatalf("RawPredict: %v", err)
	}
	if !strings.Contains(string(raw.GetData()), `"predictions":[10]`) {
		t.Errorf("RawPredict = %s", raw.GetData())
	}
	srp, err := pc.StreamRawPredict(ctx, &betapb.StreamRawPredictRequest{Endpoint: endpoint,
		HttpBody: &httpbody.HttpBody{ContentType: "application/json", Data: []byte(`{"instances":[6]}`)}})
	if err != nil {
		t.Fatalf("StreamRawPredict: %v", err)
	}
	var streamed strings.Builder
	for {
		b, err := srp.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("StreamRawPredict's stream: %v", err)
		}
		streamed.Write(b.GetData())
	}
	if !strings.Contains(streamed.String(), `"predictions":[12]`) {
		t.Errorf("StreamRawPredict = %s", streamed.String())
	}

	three, _ := structpb.NewValue(3)
	if _, err := pc.Explain(ctx, &betapb.ExplainRequest{Endpoint: endpoint, Instances: []*structpb.Value{three}}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("Explain with no explanation spec: %v, want FAILED_PRECONDITION", err)
	}
	ex, err := pc.Explain(ctx, &betapb.ExplainRequest{Endpoint: endpoint, Instances: []*structpb.Value{three},
		ExplanationSpecOverride: &betapb.ExplanationSpecOverride{
			Parameters: &betapb.ExplanationParameters{Method: &betapb.ExplanationParameters_SampledShapleyAttribution{
				SampledShapleyAttribution: &betapb.SampledShapleyAttribution{PathCount: 5}}},
			Metadata: &betapb.ExplanationMetadataOverride{Inputs: map[string]*betapb.ExplanationMetadataOverride_InputMetadataOverride{"x": {}}}}})
	if err != nil {
		t.Fatalf("Explain: %v", err)
	}
	if len(ex.GetExplanations()) != 1 || len(ex.GetExplanations()[0].GetAttributions()) != 1 || ex.GetDeployedModelId() != "doubler-v1" ||
		len(ex.GetPredictions()) != 1 || ex.GetPredictions()[0].GetNumberValue() != 6 {
		t.Fatalf("Explain = %v", ex)
	}
	if a := ex.GetExplanations()[0].GetAttributions()[0]; a.GetInstanceOutputValue() != 6 ||
		math.Abs(a.GetFeatureAttributions().GetStructValue().GetFields()["x"].GetNumberValue()-6) > 1e-9 {
		t.Errorf("attribution = %v, want x: 6 from 0 to 6", a)
	}

	// The tensor methods: 2 and 3.5 as DOUBLE scalars are the instances
	// [2, 3.5]; the predictions 4 and 7 come back as DOUBLE scalars.
	inputs := []*betapb.Tensor{{Dtype: betapb.Tensor_DOUBLE, DoubleVal: []float64{2}}, {Dtype: betapb.Tensor_DOUBLE, DoubleVal: []float64{3.5}}}
	doubled := func(what string, out []*betapb.Tensor) {
		t.Helper()
		if len(out) != 2 || len(out[0].GetDoubleVal()) != 1 || out[0].GetDoubleVal()[0] != 4 || len(out[1].GetDoubleVal()) != 1 || out[1].GetDoubleVal()[0] != 7 {
			t.Errorf("%s outputs = %v, want 4 and 7", what, out)
		}
	}
	dp, err := pc.DirectPredict(ctx, &betapb.DirectPredictRequest{Endpoint: endpoint, Inputs: inputs})
	if err != nil {
		t.Fatalf("DirectPredict: %v", err)
	}
	doubled("DirectPredict", dp.GetOutputs())
	v1dp, err := v1.DirectPredict(ctx, &aiplatformpb.DirectPredictRequest{Endpoint: endpoint, Inputs: []*aiplatformpb.Tensor{
		{Dtype: aiplatformpb.Tensor_DOUBLE, DoubleVal: []float64{2}}, {Dtype: aiplatformpb.Tensor_DOUBLE, DoubleVal: []float64{3.5}}}})
	if err != nil || len(v1dp.GetOutputs()) != len(dp.GetOutputs()) {
		t.Errorf("v1 DirectPredict = %v, %v; v1beta1 answered %v", v1dp, err, dp)
	}
	if _, err := pc.DirectPredict(ctx, &betapb.DirectPredictRequest{Endpoint: endpoint, Inputs: []*betapb.Tensor{{TensorVal: []byte{1}}}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("DirectPredict with tensor_val: %v, want INVALID_ARGUMENT", err)
	}
	ssp, err := pc.ServerStreamingPredict(ctx, &betapb.StreamingPredictRequest{Endpoint: endpoint, Inputs: inputs})
	if err != nil {
		t.Fatalf("ServerStreamingPredict: %v", err)
	}
	var msgs []*betapb.StreamingPredictResponse
	for {
		m, err := ssp.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("ServerStreamingPredict's stream: %v", err)
		}
		msgs = append(msgs, m)
	}
	if len(msgs) != 1 {
		t.Fatalf("ServerStreamingPredict sent %d messages, want 1: %v", len(msgs), msgs)
	}
	doubled("ServerStreamingPredict", msgs[0].GetOutputs())

	sp, err := pc.StreamingPredict(ctx)
	if err != nil {
		t.Fatalf("StreamingPredict: %v", err)
	}
	// The endpoint is named on the first request alone, as Vertex allows.
	if err := sp.Send(&betapb.StreamingPredictRequest{Endpoint: endpoint, Inputs: inputs}); err != nil {
		t.Fatal(err)
	}
	if err := sp.Send(&betapb.StreamingPredictRequest{Inputs: []*betapb.Tensor{{Dtype: betapb.Tensor_INT64, Int64Val: []int64{10}}}}); err != nil {
		t.Fatal(err)
	}
	_ = sp.CloseSend()
	first, err := sp.Recv()
	if err != nil {
		t.Fatalf("StreamingPredict Recv: %v", err)
	}
	doubled("StreamingPredict", first.GetOutputs())
	if second, err := sp.Recv(); err != nil || len(second.GetOutputs()) != 1 || second.GetOutputs()[0].GetDoubleVal()[0] != 20 {
		t.Errorf("StreamingPredict's second answer = %v, %v; want 20", second, err)
	}
	if _, err := sp.Recv(); !errors.Is(err, io.EOF) {
		t.Errorf("StreamingPredict after the answers: %v, want EOF", err)
	}
	sdp, err := pc.StreamDirectPredict(ctx)
	if err != nil {
		t.Fatalf("StreamDirectPredict: %v", err)
	}
	if err := sdp.Send(&betapb.StreamDirectPredictRequest{Endpoint: endpoint, Inputs: inputs}); err != nil {
		t.Fatal(err)
	}
	_ = sdp.CloseSend()
	if r, err := sdp.Recv(); err != nil {
		t.Errorf("StreamDirectPredict Recv: %v", err)
	} else {
		doubled("StreamDirectPredict", r.GetOutputs())
	}
	if _, err := sdp.Recv(); !errors.Is(err, io.EOF) {
		t.Errorf("StreamDirectPredict after the answer: %v, want EOF", err)
	}

	// The doubler declares no grpcPorts: DirectRawPredict has no gRPC
	// server to call.
	if _, err := pc.DirectRawPredict(ctx, &betapb.DirectRawPredictRequest{Endpoint: endpoint, MethodName: "/m.S/Predict"}); status.Code(err) != codes.FailedPrecondition ||
		!strings.Contains(err.Error(), "grpcPorts") {
		t.Errorf("DirectRawPredict on a model with no grpcPorts: %v, want FAILED_PRECONDITION naming grpcPorts", err)
	}

	// agnhost's gRPC health server, as a model whose grpcPorts are 8080.
	gid := "compat-beta-grpc-model"
	deployGRPCModel(t, ctx, c, h, gid)
	gendpoint := runParent(h) + "/endpoints/" + gid
	const check = "/grpc.health.v1.Health/Check"
	input, err := proto.Marshal(&healthpb.HealthCheckRequest{})
	if err != nil {
		t.Fatal(err)
	}
	serving := func(what string, out []byte) {
		t.Helper()
		var resp healthpb.HealthCheckResponse
		if err := proto.Unmarshal(out, &resp); err != nil || resp.GetStatus() != healthpb.HealthCheckResponse_SERVING {
			t.Errorf("%s output %x = %v, %v; want SERVING", what, out, &resp, err)
		}
	}
	var direct *betapb.DirectRawPredictResponse
	for deadline := time.Now().Add(2 * time.Minute); time.Now().Before(deadline); time.Sleep(2 * time.Second) {
		cctx, ccancel := context.WithTimeout(ctx, 20*time.Second)
		direct, err = pc.DirectRawPredict(cctx, &betapb.DirectRawPredictRequest{Endpoint: gendpoint, MethodName: check, Input: input})
		ccancel()
		if err == nil {
			break
		}
	}
	if err != nil {
		t.Fatalf("DirectRawPredict: %v", err)
	}
	serving("DirectRawPredict", direct.GetOutput())
	if _, err := pc.DirectRawPredict(ctx, &betapb.DirectRawPredictRequest{Endpoint: gendpoint, MethodName: "Check", Input: input}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("a malformed method_name: %v, want INVALID_ARGUMENT", err)
	}
	if _, err := pc.DirectRawPredict(ctx, &betapb.DirectRawPredictRequest{Endpoint: gendpoint, MethodName: "/grpc.health.v1.Health/NotAMethod", Input: input}); status.Code(err) != codes.Unimplemented {
		t.Errorf("a method the container does not serve: %v, want its UNIMPLEMENTED", err)
	}
	sd, err := pc.StreamDirectRawPredict(ctx)
	if err != nil {
		t.Fatalf("StreamDirectRawPredict: %v", err)
	}
	if err := sd.Send(&betapb.StreamDirectRawPredictRequest{Endpoint: gendpoint, MethodName: check, Input: input}); err != nil {
		t.Fatal(err)
	}
	_ = sd.CloseSend()
	if got, err := sd.Recv(); err != nil {
		t.Errorf("StreamDirectRawPredict Recv: %v", err)
	} else {
		serving("StreamDirectRawPredict", got.GetOutput())
	}
	if _, err := sd.Recv(); !errors.Is(err, io.EOF) {
		t.Errorf("StreamDirectRawPredict after the answer: %v, want EOF", err)
	}
	sr, err := pc.StreamingRawPredict(ctx)
	if err != nil {
		t.Fatalf("StreamingRawPredict: %v", err)
	}
	if err := sr.Send(&betapb.StreamingRawPredictRequest{Endpoint: gendpoint, MethodName: check, Input: input}); err != nil {
		t.Fatal(err)
	}
	_ = sr.CloseSend()
	if got, err := sr.Recv(); err != nil {
		t.Errorf("StreamingRawPredict Recv: %v", err)
	} else {
		serving("StreamingRawPredict", got.GetOutput())
	}
	if _, err := sr.Recv(); !errors.Is(err, io.EOF) {
		t.Errorf("StreamingRawPredict after the answer: %v, want EOF", err)
	}
}

// covers: google.cloud.aiplatform.v1beta1.PredictionService/EmbedContent
//
// TestEmbedContentThroughTheV1Beta1PredictionClient2623 (#2623): the
// official v1beta1 PredictionClient's EmbedContent, over gRPC, with the
// local embedding model: the vector equals v1's for the same text and task
// type, output_dimensionality gives the renormalised Matryoshka prefix, task
// types change the vector, and what the model cannot do (a size it was not
// trained for, a non-text part) is INVALID_ARGUMENT naming the field, as
// v1's is (TestEmbedContentThroughThePredictionClient).
func TestEmbedContentThroughTheV1Beta1PredictionClient2623(t *testing.T) {
	h := New(t)
	addr := h.Endpoint(EnvEmbeddings)
	v1 := predictionClientAt(t, h, EnvEmbeddings)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	pc, err := aiplatformbeta.NewPredictionClient(ctx, option.WithEndpoint(addr), option.WithoutAuthentication(), instanceGRPC(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatalf("v1beta1 NewPredictionClient: %v", err)
	}
	defer pc.Close()
	name := "projects/" + h.Project() + "/locations/us-central1/publishers/google/models/" + embeddingModel
	const text = "The quick brown fox jumps over the lazy dog."
	content := &betapb.Content{Role: "user", Parts: []*betapb.Part{{Data: &betapb.Part_Text{Text: text}}}}
	embed := func(task betapb.EmbedContentRequest_EmbeddingTaskType, dim int32) []float32 {
		t.Helper()
		req := &betapb.EmbedContentRequest{Model: proto.String(name), Content: content, TaskType: &task}
		if dim > 0 {
			req.OutputDimensionality = &dim
		}
		resp, err := pc.EmbedContent(ctx, req)
		if err != nil {
			t.Fatalf("v1beta1 EmbedContent (%v, dim %d): %v", task, dim, err)
		}
		if resp.GetUsageMetadata().GetPromptTokenCount() <= 0 {
			t.Errorf("usage metadata %v, want a positive prompt token count", resp.GetUsageMetadata())
		}
		return resp.GetEmbedding().GetValues()
	}
	full := embed(betapb.EmbedContentRequest_RETRIEVAL_QUERY, 0)
	if len(full) != 768 || math.Abs(norm(full)-1) > 1e-3 {
		t.Fatalf("full vector: %d values, norm %.6f", len(full), norm(full))
	}
	task := aiplatformpb.EmbedContentRequest_RETRIEVAL_QUERY
	v1resp, err := v1.EmbedContent(ctx, &aiplatformpb.EmbedContentRequest{Model: proto.String(name),
		Content: &aiplatformpb.Content{Role: "user", Parts: []*aiplatformpb.Part{{Data: &aiplatformpb.Part_Text{Text: text}}}}, TaskType: &task})
	if err != nil {
		t.Fatalf("v1 EmbedContent: %v", err)
	}
	if c := cosine(full, v1resp.GetEmbedding().GetValues()); c < 0.9999 {
		t.Errorf("v1beta1 and v1 EmbedContent disagree for the same input (cosine %.6f)", c)
	}
	if v := embed(betapb.EmbedContentRequest_RETRIEVAL_QUERY, 256); len(v) != 256 || cosine(v, full[:256]) < 0.9999 {
		t.Errorf("output_dimensionality 256: %d values, not the renormalised prefix", len(v))
	}
	if c := cosine(full, embed(betapb.EmbedContentRequest_RETRIEVAL_DOCUMENT, 0)); c > 0.9999 {
		t.Errorf("RETRIEVAL_QUERY and RETRIEVAL_DOCUMENT gave the same vector (cosine %.6f)", c)
	}
	refused := map[string]*betapb.EmbedContentRequest{
		"output_dimensionality": {Model: proto.String(name), Content: content, OutputDimensionality: proto.Int32(300)},
		"content.parts[0]": {Model: proto.String(name), Content: &betapb.Content{Parts: []*betapb.Part{{
			Data: &betapb.Part_InlineData{InlineData: &betapb.Blob{MimeType: "image/png", Data: []byte{0}}}}}}},
	}
	for field, req := range refused {
		if _, err := pc.EmbedContent(ctx, req); status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), field) {
			t.Errorf("%s: %v, want INVALID_ARGUMENT naming it", field, err)
		}
	}
}
