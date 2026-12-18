//go:build compat

package compat

import (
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
	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protojson"
)

// covers: google.cloud.aiplatform.v1.PipelineService/CreatePipelineJob, google.cloud.aiplatform.v1.PipelineService/GetPipelineJob, google.cloud.aiplatform.v1.JobService/GetBatchPredictionJob, google.cloud.aiplatform.v1.ModelService/UploadModel
//
// TestPythonGCPCBatchPredictionLabels (#2387): Google's Python SDKs, pinned
// (testdata/gcpcpy: google-cloud-pipeline-components 2.23.0, kfp,
// google-cloud-aiplatform 1.x), as Google's guides use them
// (testdata/gcpcpy/batchlabels.py): a pipeline of two GCPC
// ModelBatchPredictOp tasks of a Model Registry model (the model server
// fixture, uploaded with the Go client and imported as a google.VertexModel)
// SUCCEEDS, each task's gcp_resources naming its BatchPredictionJob, which
// the Go client reads SUCCEEDED with the 3 instances predicted. Each job
// carries the run's vertex-ai-pipelines-run-billing-id label, as GCPC's
// launcher adds it (insert_system_labels_into_payload): beside the labels
// argument's team=compat, and, where the labels argument sets that key
// itself, with the user's value (attach_system_labels keeps it). The SDK
// runs on an internal Docker network whose only route is a relay to the
// instance's Agent Platform port. The scale shard's, as the model server
// fixture is (TestVertexAICustomTraining).
func TestPythonGCPCBatchPredictionLabels(t *testing.T) {
	h := New(t)
	endpoint := runShardEndpoint(h, envRunLocalAI, EnvPrediction)
	scaleShardEndpoint(h, envScaleRun, EnvRun)
	shardEndpoint(h, "CLOUDBURROW_TEST_RUN_STORAGE", EnvStorage)
	gcs := dataformStorage(t, h)
	creds := os.Getenv("CLOUDBURROW_TEST_CREDENTIALS")
	if creds == "" {
		t.Skip("CLOUDBURROW_TEST_CREDENTIALS is not set: the SDK needs the instance's ADC fixture")
	}
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker is required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	buildModelServer(t, ctx)
	server := pushModelServer(t, ctx, h)
	build := exec.CommandContext(ctx, "docker", "build", "-t", gcpcPyImage, "testdata/gcpcpy")
	build.Dir = moduleRoot(t)
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the GCPC fixture: %v\n%s", err, out)
	}
	project := h.Project()
	parent := runParent(h)
	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
	bucket := "gcpc-bp-" + suffix
	dataformBucket(ctx, t, gcs, project, bucket)
	for name, body := range map[string]string{"model/model.json": `{"weight":2,"bias":1}`, "in/instances.jsonl": "1\n2\n3\n"} {
		w := gcs.Bucket(bucket).Object(name).NewWriter(ctx)
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("write gs://%s/%s: %v", bucket, name, err)
		}
	}

	// The model the pipeline imports, uploaded with the Go client.
	opts := vertexOpts(endpoint)
	mc, err := aiplatform.NewModelClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer mc.Close()
	modelID := "gcpc-bp-" + suffix
	up, err := mc.UploadModel(ctx, &aiplatformpb.UploadModelRequest{Parent: parent, ModelId: modelID, Model: &aiplatformpb.Model{
		DisplayName: "gcpc-bp", ArtifactUri: "gs://" + bucket + "/model",
		ContainerSpec: &aiplatformpb.ModelContainerSpec{ImageUri: server, PredictRoute: "/v1/models/linear:predict",
			HealthRoute: "/v1/models/linear", Ports: []*aiplatformpb.Port{{ContainerPort: 7080}}}}})
	if err != nil {
		t.Fatalf("UploadModel: %v", err)
	}
	if _, err := up.Wait(ctx); err != nil {
		t.Fatalf("UploadModel operation: %v", err)
	}
	model := parent + "/models/" + modelID
	t.Cleanup(func() {
		if op, err := mc.DeleteModel(context.Background(), &aiplatformpb.DeleteModelRequest{Name: model}); err == nil {
			_ = op.Wait(context.Background())
		}
	})

	_, port, err := net.SplitHostPort(stripScheme(endpoint))
	if err != nil {
		t.Fatal(err)
	}
	network := internalNetwork(t, ctx, gcpcPyImage, port)
	run := exec.CommandContext(ctx, "docker", "run", "--pull=never", "--rm", "--network", network,
		"-v", filepath.Join(moduleRoot(t), "testdata", "gcpcpy", "batchlabels.py")+":/flow/batchlabels.py:ro",
		"-v", creds+":/creds/adc.json:ro",
		"-e", "CB_ENDPOINT=http://host.docker.internal:"+port,
		"-e", "CB_PROJECT="+project, "-e", "CB_LOCATION=us-central1",
		"-e", "CB_CREDENTIALS=/creds/adc.json",
		"-e", "CB_PIPELINE_ROOT=gs://"+bucket+"/root", "-e", "CB_STAGING=gs://"+bucket+"/staging",
		"-e", "CB_MODEL="+model, "-e", "CB_SOURCE=gs://"+bucket+"/in/instances.jsonl", "-e", "CB_DEST=gs://"+bucket+"/out",
		"-e", "GOOGLE_CLOUD_UNIVERSE_DOMAIN=cloudburrow.localhost",
		gcpcPyImage, "/flow/batchlabels.py")
	out, combined, err := runForResult(run)
	if err != nil {
		t.Fatalf("the batch prediction flow: %v\n%s", err, combined)
	}
	var res struct{ Run json.RawMessage }
	line := ""
	for _, l := range strings.Split(string(out), "\n") {
		if s, ok := strings.CutPrefix(l, "RESULT "); ok {
			line = s
		}
	}
	if err := json.Unmarshal([]byte(line), &res); err != nil {
		t.Fatalf("the flow printed no result (%v):\n%s", err, combined)
	}
	pj := &aiplatformpb.PipelineJob{}
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(res.Run, pj); err != nil {
		t.Fatalf("the run: %v", err)
	}
	if pj.GetState() != aiplatformpb.PipelineState_PIPELINE_STATE_SUCCEEDED {
		t.Fatalf("the ModelBatchPredictOp run = %v %v\n%s", pj.GetState(), pj.GetError(), combined)
	}
	billing := pj.GetLabels()[gcpcBillingLabel]
	if len(billing) != 19 || strings.Trim(billing, "0123456789") != "" {
		t.Fatalf("the run's labels = %v, want a 19-digit %s", pj.GetLabels(), gcpcBillingLabel)
	}

	jc, err := aiplatform.NewJobClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer jc.Close()
	prefix := "https://us-central1-aiplatform.googleapis.com/v1/" + parent + "/batchPredictionJobs/"
	for task, want := range map[string]map[string]string{
		"batch-predict":             {gcpcBillingLabel: billing, "team": "compat"},
		"batch-predict-own-billing": {gcpcBillingLabel: "user-set"},
	} {
		r := gcpcResources(t, gcpcTask(t, pj, task))
		if len(r) != 1 || r[0].ResourceType != "BatchPredictionJob" || !strings.HasPrefix(r[0].ResourceURI, prefix) {
			t.Errorf("%s's gcp_resources = %v, want one BatchPredictionJob under %s", task, r, prefix)
			continue
		}
		bp, err := jc.GetBatchPredictionJob(ctx, &aiplatformpb.GetBatchPredictionJobRequest{Name: gcpcVertexName(r[0].ResourceURI)})
		if err != nil {
			t.Errorf("GetBatchPredictionJob of %s: %v", task, err)
			continue
		}
		if bp.GetState() != aiplatformpb.JobState_JOB_STATE_SUCCEEDED || bp.GetModel() != model || bp.GetCompletionStats().GetSuccessfulCount() != 3 {
			t.Errorf("%s's job = %v %v, model %s, %v", task, bp.GetState(), bp.GetError(), bp.GetModel(), bp.GetCompletionStats())
		}
		if fmt.Sprint(bp.GetLabels()) != fmt.Sprint(want) {
			t.Errorf("%s's BatchPredictionJob labels = %v, want %v", task, bp.GetLabels(), want)
		}
	}
}
