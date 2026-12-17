//go:build compat

package compat

import (
	"context"
	"strings"
	"testing"
	"time"

	aiplatform "cloud.google.com/go/aiplatform/apiv1"
	"cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/structpb"
)

// covers: google.cloud.aiplatform.v1.EndpointService/UpdateEndpointLongRunning
//
// TestVertexAIUpdateEndpointLongRunning2623 (#2623), with the official Go
// client: an endpoint's inference timeout (client_connection_config) is
// changed by UpdateEndpointLongRunning, whose operation the client waits
// on and whose response is the endpoint, as Google documents ("Modifications
// to the inference timeout setting after endpoint creation can be performed
// using the EndpointService.UpdateEndpointLongRunning method. The
// EndpointService.UpdateEndpoint method does not support this
// modification", create-public-endpoint, read 2026-12-06); the request
// changes that field alone ("all the other fields' update will be
// blocked"), and the timeout is at most one hour.
func TestVertexAIUpdateEndpointLongRunning2623(t *testing.T) {
	h := New(t)
	scaleShardEndpoint(h, envScaleRun, EnvRun)
	_, ec, _ := modelRegistryClients(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	parent := runParent(h)
	timeout := func(d time.Duration) *aiplatformpb.ClientConnectionConfig {
		return &aiplatformpb.ClientConnectionConfig{InferenceTimeout: durationpb.New(d)}
	}
	if _, err := ec.CreateEndpoint(ctx, &aiplatformpb.CreateEndpointRequest{Parent: parent, Endpoint: &aiplatformpb.Endpoint{
		DisplayName: "too-long", ClientConnectionConfig: timeout(time.Hour + time.Second)}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("CreateEndpoint with a timeout over one hour = %v, want INVALID_ARGUMENT", err)
	}
	cop, err := ec.CreateEndpoint(ctx, &aiplatformpb.CreateEndpointRequest{Parent: parent, Endpoint: &aiplatformpb.Endpoint{
		DisplayName: "compat-lro-2623", Labels: map[string]string{"compat": "t2623"}, ClientConnectionConfig: timeout(1800 * time.Second)}})
	if err != nil {
		t.Fatalf("CreateEndpoint: %v", err)
	}
	ep, err := cop.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateEndpoint operation: %v", err)
	}
	t.Cleanup(func() {
		if op, err := ec.DeleteEndpoint(context.Background(), &aiplatformpb.DeleteEndpointRequest{Name: ep.GetName()}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	if got := ep.GetClientConnectionConfig().GetInferenceTimeout().AsDuration(); got != 1800*time.Second {
		t.Errorf("created inference_timeout = %v, want 30m", got)
	}

	if _, err := ec.UpdateEndpoint(ctx, &aiplatformpb.UpdateEndpointRequest{Endpoint: &aiplatformpb.Endpoint{Name: ep.GetName(),
		ClientConnectionConfig: timeout(time.Minute)}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"client_connection_config"}}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("UpdateEndpoint of client_connection_config = %v, want INVALID_ARGUMENT", err)
	}
	if _, err := ec.UpdateEndpointLongRunning(ctx, &aiplatformpb.UpdateEndpointLongRunningRequest{Endpoint: &aiplatformpb.Endpoint{Name: ep.GetName(),
		DisplayName: "renamed", ClientConnectionConfig: timeout(time.Minute)}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("UpdateEndpointLongRunning changing display_name = %v, want INVALID_ARGUMENT", err)
	}
	if _, err := ec.UpdateEndpointLongRunning(ctx, &aiplatformpb.UpdateEndpointLongRunningRequest{Endpoint: &aiplatformpb.Endpoint{Name: ep.GetName(),
		ClientConnectionConfig: timeout(2 * time.Hour)}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("UpdateEndpointLongRunning to two hours = %v, want INVALID_ARGUMENT", err)
	}

	// The read-modify-write a client does: the endpoint as read, its
	// timeout changed.
	cur, err := ec.GetEndpoint(ctx, &aiplatformpb.GetEndpointRequest{Name: ep.GetName()})
	if err != nil {
		t.Fatal(err)
	}
	cur.ClientConnectionConfig = timeout(3600 * time.Second)
	op, err := ec.UpdateEndpointLongRunning(ctx, &aiplatformpb.UpdateEndpointLongRunningRequest{Endpoint: cur})
	if err != nil {
		t.Fatalf("UpdateEndpointLongRunning: %v", err)
	}
	updated, err := op.Wait(ctx)
	if err != nil {
		t.Fatalf("UpdateEndpointLongRunning operation: %v", err)
	}
	if md, err := op.Metadata(); err != nil || md.GetGenericMetadata().GetCreateTime() == nil {
		t.Errorf("operation metadata = %v, %v", md, err)
	}
	if updated.GetName() != ep.GetName() || updated.GetClientConnectionConfig().GetInferenceTimeout().AsDuration() != time.Hour ||
		updated.GetDisplayName() != "compat-lro-2623" || updated.GetLabels()["compat"] != "t2623" {
		t.Errorf("the operation's endpoint = %v", updated)
	}
	got, err := ec.GetEndpoint(ctx, &aiplatformpb.GetEndpointRequest{Name: ep.GetName()})
	if err != nil || got.GetClientConnectionConfig().GetInferenceTimeout().AsDuration() != time.Hour || got.GetEtag() == ep.GetEtag() {
		t.Errorf("GetEndpoint after the update = %v, %v", got, err)
	}
	if _, err := ec.UpdateEndpointLongRunning(ctx, &aiplatformpb.UpdateEndpointLongRunningRequest{Endpoint: &aiplatformpb.Endpoint{
		Name: parent + "/endpoints/nosuch2623", ClientConnectionConfig: timeout(time.Minute)}}); status.Code(err) != codes.NotFound {
		t.Errorf("UpdateEndpointLongRunning of a missing endpoint = %v, want NOT_FOUND", err)
	}
}

// covers: google.cloud.aiplatform.v1.PipelineService/CancelTrainingPipeline, google.cloud.aiplatform.v1.JobService/CancelBatchPredictionJob
//
// TestVertexAICancelTrainingPipelineAndBatchPrediction2623 (#2623), with
// the official Go clients: a custom training pipeline whose job sleeps is
// cancelled while it runs, and ends CANCELLED with an error of code 1
// (Code.CANCELLED), as Google documents for CancelTrainingPipeline, its
// backing CustomJob cancelled too; a batch prediction job whose model's
// container never becomes ready is cancelled before it finishes and ends
// CANCELLED, not deleted. Cancelling either again, once it has ended, is
// FAILED_PRECONDITION, and a missing one NOT_FOUND.
func TestVertexAICancelTrainingPipelineAndBatchPrediction2623(t *testing.T) {
	h := New(t)
	endpoint := runShardEndpoint(h, envRunLocalAI, EnvPrediction)
	scaleShardEndpoint(h, envScaleRun, EnvRun)
	shardEndpoint(h, "CLOUDBURROW_TEST_RUN_STORAGE", EnvStorage)
	gcs := dataformStorage(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	trainer := pushTrainer(t, ctx, h)
	opts := vertexOpts(endpoint)
	jc, err := aiplatform.NewJobClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer jc.Close()
	pc, err := aiplatform.NewPipelineClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	mc, err := aiplatform.NewModelClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer mc.Close()
	parent := runParent(h)
	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
	bucket := "vx-cancel-" + suffix
	dataformBucket(ctx, t, gcs, h.Project(), bucket)

	if err := pc.CancelTrainingPipeline(ctx, &aiplatformpb.CancelTrainingPipelineRequest{Name: parent + "/trainingPipelines/1"}); status.Code(err) != codes.NotFound {
		t.Errorf("CancelTrainingPipeline of a missing pipeline = %v, want NOT_FOUND", err)
	}
	if err := jc.CancelBatchPredictionJob(ctx, &aiplatformpb.CancelBatchPredictionJobRequest{Name: parent + "/batchPredictionJobs/1"}); status.Code(err) != codes.NotFound {
		t.Errorf("CancelBatchPredictionJob of a missing job = %v, want NOT_FOUND", err)
	}

	// A training pipeline cancelled while its job runs.
	inputs, _ := structpb.NewValue(map[string]any{
		"baseOutputDirectory": map[string]any{"outputUriPrefix": "gs://" + bucket + "/tp"},
		"workerPoolSpecs": []any{map[string]any{"machineSpec": map[string]any{"machineType": "n1-standard-4"}, "replicaCount": "1",
			"containerSpec": map[string]any{"imageUri": trainer, "command": []any{"sh", "-c", "sleep 600"}}}}})
	tp, err := pc.CreateTrainingPipeline(ctx, &aiplatformpb.CreateTrainingPipelineRequest{Parent: parent, TrainingPipeline: &aiplatformpb.TrainingPipeline{
		DisplayName: "compat-cancel-" + suffix, TrainingTaskDefinition: "gs://google-cloud-aiplatform/schema/trainingjob/definition/custom_task_1.0.0.yaml",
		TrainingTaskInputs: inputs}})
	if err != nil {
		t.Fatalf("CreateTrainingPipeline: %v", err)
	}
	var gotTP *aiplatformpb.TrainingPipeline
	for {
		gotTP, err = pc.GetTrainingPipeline(ctx, &aiplatformpb.GetTrainingPipelineRequest{Name: tp.GetName()})
		if err != nil {
			t.Fatal(err)
		}
		if gotTP.GetState() == aiplatformpb.PipelineState_PIPELINE_STATE_RUNNING {
			break
		}
		if s := gotTP.GetState(); s == aiplatformpb.PipelineState_PIPELINE_STATE_FAILED || s == aiplatformpb.PipelineState_PIPELINE_STATE_SUCCEEDED {
			t.Fatalf("the pipeline ended %v before it was cancelled: %v", s, gotTP.GetError())
		}
		if ctx.Err() != nil {
			t.Fatal("the pipeline never ran")
		}
		time.Sleep(time.Second)
	}
	if err := pc.CancelTrainingPipeline(ctx, &aiplatformpb.CancelTrainingPipelineRequest{Name: tp.GetName()}); err != nil {
		t.Fatalf("CancelTrainingPipeline: %v", err)
	}
	// The cancel lands whatever the run was doing, loading the job's image
	// included (#3088): two minutes, well inside the package's deadline, so
	// a pipeline that stays CANCELLING fails here, by name.
	cancelled := time.Now().Add(2 * time.Minute)
	for {
		gotTP, err = pc.GetTrainingPipeline(ctx, &aiplatformpb.GetTrainingPipelineRequest{Name: tp.GetName()})
		if err != nil {
			t.Fatal(err)
		}
		s := gotTP.GetState()
		if s == aiplatformpb.PipelineState_PIPELINE_STATE_CANCELLED || s == aiplatformpb.PipelineState_PIPELINE_STATE_FAILED || s == aiplatformpb.PipelineState_PIPELINE_STATE_SUCCEEDED {
			break
		}
		if ctx.Err() != nil || time.Now().After(cancelled) {
			t.Fatalf("the cancelled pipeline did not end within 2 minutes: %v", s)
		}
		time.Sleep(time.Second)
	}
	if gotTP.GetState() != aiplatformpb.PipelineState_PIPELINE_STATE_CANCELLED || gotTP.GetError().GetCode() != 1 || gotTP.GetEndTime() == nil {
		t.Errorf("the cancelled pipeline = %v %v (end %v)", gotTP.GetState(), gotTP.GetError(), gotTP.GetEndTime())
	}
	if job := gotTP.GetTrainingTaskMetadata().GetStructValue().GetFields()["backingCustomJob"].GetStringValue(); job != "" {
		cj, err := jc.GetCustomJob(ctx, &aiplatformpb.GetCustomJobRequest{Name: job})
		if err != nil || cj.GetState() != aiplatformpb.JobState_JOB_STATE_CANCELLED {
			t.Errorf("the backing custom job = %v, %v", cj.GetState(), err)
		}
	} else {
		t.Errorf("training_task_metadata names no backing custom job: %v", gotTP.GetTrainingTaskMetadata())
	}
	if err := pc.CancelTrainingPipeline(ctx, &aiplatformpb.CancelTrainingPipelineRequest{Name: tp.GetName()}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("CancelTrainingPipeline of a cancelled pipeline = %v, want FAILED_PRECONDITION", err)
	}
	if op, err := pc.DeleteTrainingPipeline(ctx, &aiplatformpb.DeleteTrainingPipelineRequest{Name: tp.GetName()}); err != nil {
		t.Errorf("DeleteTrainingPipeline: %v", err)
	} else if err := op.Wait(ctx); err != nil {
		t.Errorf("DeleteTrainingPipeline operation: %v", err)
	}

	// A batch prediction job cancelled before it ends: its model's server
	// never answers its health route.
	modelID := "compat-stuck-" + suffix
	up, err := mc.UploadModel(ctx, &aiplatformpb.UploadModelRequest{Parent: parent, ModelId: modelID, Model: &aiplatformpb.Model{
		DisplayName: "compat-stuck", ContainerSpec: &aiplatformpb.ModelContainerSpec{ImageUri: trainer, Command: []string{"sh", "-c", "sleep 600"},
			PredictRoute: "/predict", HealthRoute: "/health", Ports: []*aiplatformpb.Port{{ContainerPort: 7080}}}}})
	if err != nil {
		t.Fatalf("UploadModel: %v", err)
	}
	if _, err := up.Wait(ctx); err != nil {
		t.Fatalf("UploadModel operation: %v", err)
	}
	defer func() {
		if op, err := mc.DeleteModel(context.Background(), &aiplatformpb.DeleteModelRequest{Name: parent + "/models/" + modelID}); err == nil {
			_ = op.Wait(context.Background())
		}
	}()
	w := gcs.Bucket(bucket).Object("in/instances.jsonl").NewWriter(ctx)
	_, _ = w.Write([]byte("1\n2\n"))
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	bp, err := jc.CreateBatchPredictionJob(ctx, &aiplatformpb.CreateBatchPredictionJobRequest{Parent: parent, BatchPredictionJob: &aiplatformpb.BatchPredictionJob{
		DisplayName: "compat-cancel-bp-" + suffix, Model: parent + "/models/" + modelID,
		InputConfig: &aiplatformpb.BatchPredictionJob_InputConfig{InstancesFormat: "jsonl",
			Source: &aiplatformpb.BatchPredictionJob_InputConfig_GcsSource{GcsSource: &aiplatformpb.GcsSource{Uris: []string{"gs://" + bucket + "/in/*.jsonl"}}}},
		OutputConfig: &aiplatformpb.BatchPredictionJob_OutputConfig{PredictionsFormat: "jsonl",
			Destination: &aiplatformpb.BatchPredictionJob_OutputConfig_GcsDestination{GcsDestination: &aiplatformpb.GcsDestination{OutputUriPrefix: "gs://" + bucket + "/out"}}}}})
	if err != nil {
		t.Fatalf("CreateBatchPredictionJob: %v", err)
	}
	var gotBP *aiplatformpb.BatchPredictionJob
	for {
		gotBP, err = jc.GetBatchPredictionJob(ctx, &aiplatformpb.GetBatchPredictionJobRequest{Name: bp.GetName()})
		if err != nil {
			t.Fatal(err)
		}
		if s := gotBP.GetState(); s == aiplatformpb.JobState_JOB_STATE_PENDING || s == aiplatformpb.JobState_JOB_STATE_RUNNING {
			break
		}
		if s := gotBP.GetState(); s != aiplatformpb.JobState_JOB_STATE_QUEUED {
			t.Fatalf("the batch job is %v before it was cancelled: %v", s, gotBP.GetError())
		}
		time.Sleep(500 * time.Millisecond)
	}
	time.Sleep(3 * time.Second) // let its container start
	if err := jc.CancelBatchPredictionJob(ctx, &aiplatformpb.CancelBatchPredictionJobRequest{Name: bp.GetName()}); err != nil {
		t.Fatalf("CancelBatchPredictionJob: %v", err)
	}
	state := waitTrainJob(t, ctx, func() (aiplatformpb.JobState, error) {
		gotBP, err = jc.GetBatchPredictionJob(ctx, &aiplatformpb.GetBatchPredictionJobRequest{Name: bp.GetName()})
		return gotBP.GetState(), err
	})
	if state != aiplatformpb.JobState_JOB_STATE_CANCELLED || gotBP.GetError().GetCode() != 1 || gotBP.GetEndTime() == nil {
		t.Errorf("the cancelled batch job = %v %v (end %v)", state, gotBP.GetError(), gotBP.GetEndTime())
	}
	if err := jc.CancelBatchPredictionJob(ctx, &aiplatformpb.CancelBatchPredictionJobRequest{Name: bp.GetName()}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("CancelBatchPredictionJob of a cancelled job = %v, want FAILED_PRECONDITION", err)
	}
	op, err := jc.DeleteBatchPredictionJob(ctx, &aiplatformpb.DeleteBatchPredictionJobRequest{Name: bp.GetName()})
	if err != nil {
		t.Fatalf("DeleteBatchPredictionJob of the cancelled job: %v", err)
	}
	if err := op.Wait(ctx); err != nil {
		t.Errorf("DeleteBatchPredictionJob operation: %v", err)
	}
}
