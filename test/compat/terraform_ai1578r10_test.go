//go:build compat

package compat

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	aiplatform "cloud.google.com/go/aiplatform/apiv1"
	"cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// Agent Platform's resources in hashicorp/google 8.12.0 (the pin) that the
// instance serves and no Terraform test had applied (#1578, round 10):
// datasets and training pipelines. Each applies through `cloudburrow
// terraform` with egress blocked, reads back with the official Go client,
// plans clean, updates where the provider can, imports with the provider's
// own ImportStateVerifyIgnore list where it has an importer, and destroys.
// The rest of the google_vertex_ai_* resources are either verified
// elsewhere (endpoints, indexes, index endpoints and their deployed
// indexes, custom jobs, pipeline jobs) or name APIs the instance does not
// serve, each with its dated reason in docs/gaps.md.

// waitTrainingPipeline waits for a training pipeline to end.
func waitTrainingPipeline(ctx context.Context, t *testing.T, c *aiplatform.PipelineClient, name string) *aiplatformpb.TrainingPipeline {
	t.Helper()
	for {
		tp, err := c.GetTrainingPipeline(ctx, &aiplatformpb.GetTrainingPipelineRequest{Name: name})
		if err != nil {
			t.Fatalf("GetTrainingPipeline: %v", err)
		}
		switch tp.GetState() {
		case aiplatformpb.PipelineState_PIPELINE_STATE_SUCCEEDED, aiplatformpb.PipelineState_PIPELINE_STATE_FAILED, aiplatformpb.PipelineState_PIPELINE_STATE_CANCELLED:
			return tp
		}
		select {
		case <-ctx.Done():
			t.Fatalf("%s did not end: %v", name, tp.GetState())
		case <-time.After(time.Second):
		}
	}
}

// TestTerraformAgentPlatformDatasetAndTrainingPipeline (#1578): an image
// dataset (google_vertex_ai_dataset) and a custom training pipeline
// (google_vertex_ai_training_pipeline) whose container writes its model
// to AIP_MODEL_DIR and which uploads it to the Model Registry
// (model_to_upload). The official DatasetService, PipelineService and
// ModelService clients read them back; the plan is clean once the pipeline
// has SUCCEEDED; the dataset's display name and labels change in place,
// and new labels replace the pipeline (the provider's effective_labels is
// ForceNew, its Update a no-op: the pipeline is immutable); the pipeline
// imports with the provider's ignore list (google_vertex_ai_dataset has no
// importer in 8.12.0); destroy deletes both. The uploaded models are the
// pipeline's output, not Terraform's, and stay, as on Google.
// covers: google.cloud.aiplatform.v1.DatasetService/CreateDataset, google.cloud.aiplatform.v1.DatasetService/GetDataset, google.cloud.aiplatform.v1.DatasetService/UpdateDataset, google.cloud.aiplatform.v1.DatasetService/DeleteDataset, google.cloud.aiplatform.v1.PipelineService/CreateTrainingPipeline, google.cloud.aiplatform.v1.PipelineService/GetTrainingPipeline, google.cloud.aiplatform.v1.PipelineService/DeleteTrainingPipeline
func TestTerraformAgentPlatformDatasetAndTrainingPipeline(t *testing.T) {
	h := New(t)
	endpoint := runShardEndpoint(h, envRunLocalAI, EnvPrediction)
	gcs := dataformStorage(t, h)
	image := pipelineImage(t) // skips without the task image on the host
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	t.Cleanup(cancel)
	opts := vertexOpts(endpoint)
	dc, err := aiplatform.NewDatasetClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dc.Close() })
	mc, err := aiplatform.NewModelClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mc.Close() })
	pc := pipelineClient(t, h, endpoint, "")
	m := newTFModule(t)
	p := m.project
	parent := "projects/" + p + "/locations/us-central1"
	id := tfID("tftp", 12)
	t.Cleanup(func() {
		for _, team := range []string{"one", "two"} {
			if op, err := mc.DeleteModel(context.Background(), &aiplatformpb.DeleteModelRequest{Name: parent + "/models/" + id + "-" + team}); err == nil {
				_ = op.Wait(context.Background())
			}
		}
	})
	module := func(team string) string {
		return fmt.Sprintf(`
resource "google_storage_bucket" "b" {
  name                        = "%[1]s-out"
  location                    = "US-CENTRAL1"
  force_destroy               = true
  uniform_bucket_level_access = true
}
resource "google_vertex_ai_dataset" "d" {
  display_name        = "%[1]s %[2]s"
  metadata_schema_uri = "gs://google-cloud-aiplatform/schema/dataset/metadata/image_1.0.0.yaml"
  region              = "us-central1"
  labels = {
    team = %[2]q
  }
}
resource "google_vertex_ai_training_pipeline" "tp" {
  display_name             = "%[1]s pipeline"
  model_id                 = "%[1]s-%[2]s"
  region                   = "us-central1"
  training_task_definition = "gs://google-cloud-aiplatform/schema/trainingjob/definition/custom_task_1.0.0.yaml"
  training_task_inputs = jsonencode({
    baseOutputDirectory = {
      outputUriPrefix = "gs://${google_storage_bucket.b.name}/%[2]s"
    }
    workerPoolSpecs = [
      {
        machineSpec = {
          machineType = "n1-standard-4"
        }
        replicaCount = "1"
        containerSpec = {
          imageUri = %[3]q
          command  = ["sh", "-c", "d=/gcs/$${AIP_MODEL_DIR#gs://}; mkdir -p \"$d\" && printf trained > \"$d/model.txt\""]
        }
      }
    ]
  })
  model_to_upload {
    display_name = "%[1]s model"
    description  = "trained by Terraform"
    container_spec {
      image_uri     = %[3]q
      predict_route = "/predict"
      health_route  = "/health"
      ports {
        container_port = 8080
      }
    }
  }
  labels = {
    team = %[2]q
  }
}
output "dataset" { value = google_vertex_ai_dataset.d.name }
output "pipeline" { value = google_vertex_ai_training_pipeline.tp.name }
`, id, team, image)
	}
	// check reads the dataset, waits for the pipeline Terraform made to
	// end and reads it and its model; it returns their names.
	check := func(team string) (string, string) {
		t.Helper()
		outs := m.tfOutputs()
		ds := tfOutputString(outs, "dataset")
		if !strings.HasPrefix(ds, "projects/") {
			ds = parent + "/datasets/" + ds
		}
		d, err := dc.GetDataset(ctx, &aiplatformpb.GetDatasetRequest{Name: ds})
		if err != nil || d.GetDisplayName() != id+" "+team || d.GetLabels()["team"] != team ||
			d.GetMetadataSchemaUri() != "gs://google-cloud-aiplatform/schema/dataset/metadata/image_1.0.0.yaml" {
			t.Fatalf("the dataset Terraform made = %v, %v", d, err)
		}
		tpName := tfOutputString(outs, "pipeline")
		if !strings.HasPrefix(tpName, "projects/") {
			tpName = parent + "/trainingPipelines/" + tpName
		}
		tp := waitTrainingPipeline(ctx, t, pc, tpName)
		if tp.GetState() != aiplatformpb.PipelineState_PIPELINE_STATE_SUCCEEDED || tp.GetLabels()["team"] != team || tp.GetDisplayName() != id+" pipeline" {
			t.Fatalf("the training pipeline Terraform made = %v %v, labels %v", tp.GetState(), tp.GetError(), tp.GetLabels())
		}
		model := parent + "/models/" + id + "-" + team
		if tp.GetModelToUpload().GetName() != model || tp.GetModelToUpload().GetVersionId() != "1" {
			t.Errorf("model_to_upload = %s@%s; want %s@1", tp.GetModelToUpload().GetName(), tp.GetModelToUpload().GetVersionId(), model)
		}
		mo, err := mc.GetModel(ctx, &aiplatformpb.GetModelRequest{Name: model})
		if err != nil || mo.GetDisplayName() != id+" model" || mo.GetArtifactUri() != "gs://"+id+"-out/"+team+"/model" ||
			mo.GetContainerSpec().GetPredictRoute() != "/predict" {
			t.Errorf("the uploaded model = %v, %v", mo, err)
		}
		if got := readGCSURI(ctx, t, gcs, "gs://"+id+"-out/"+team+"/model/model.txt"); got != "trained" {
			t.Errorf("the job's model.txt = %q", got)
		}
		return ds, tpName
	}
	m.write(module("one"))
	m.must("init", "-input=false", "-no-color")
	m.apply()
	ds, first := check("one")
	m.planClean()

	// The dataset's display name and labels update in place; new labels
	// replace the pipeline, which is immutable (the provider's
	// effective_labels ForceNew, resource_vertex_ai_training_pipeline.go,
	// 8.12.0), as they do against Google.
	m.write(module("two"))
	if out := m.must("apply", "-auto-approve", "-input=false", "-no-color"); !strings.Contains(out, "1 added, 1 changed, 1 destroyed") {
		t.Errorf("new labels did not update the dataset and replace the pipeline:\n%s", lastLines(out, 40))
	}
	ds2, tpName := check("two")
	if ds2 != ds {
		t.Errorf("the dataset was replaced: %s, then %s", ds, ds2)
	}
	if _, err := pc.GetTrainingPipeline(ctx, &aiplatformpb.GetTrainingPipelineRequest{Name: first}); status.Code(err) != codes.NotFound {
		t.Errorf("the replaced training pipeline: %v; want NOT_FOUND", err)
	}
	m.planClean()

	// The state apply wrote holds the pipeline as it was when created
	// (running, no model yet): refresh it to the ended pipeline before
	// comparing an import with it.
	m.must("apply", "-refresh-only", "-auto-approve", "-input=false", "-no-color")
	m.importVerify("google_vertex_ai_training_pipeline.tp", tpName,
		"end_time", "error", "labels", "model_id", "model_to_upload.0.description", "model_to_upload.0.explanation_spec",
		"model_to_upload.0.version_aliases", "model_to_upload.0.version_description", "parent_model", "region", "start_time",
		"state", "terraform_labels", "training_task_metadata", "update_time", "deletion_policy")
	m.apply()
	m.planClean()

	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	if _, err := dc.GetDataset(ctx, &aiplatformpb.GetDatasetRequest{Name: ds}); status.Code(err) != codes.NotFound {
		t.Errorf("the dataset after destroy: %v; want NOT_FOUND", err)
	}
	if _, err := pc.GetTrainingPipeline(ctx, &aiplatformpb.GetTrainingPipelineRequest{Name: tpName}); status.Code(err) != codes.NotFound {
		t.Errorf("the training pipeline after destroy: %v; want NOT_FOUND", err)
	}
}

// TestTerraformAgentPlatformModelGardenDeployment (#1578):
// google_vertex_ai_endpoint_with_model_garden_deployment deploys the small
// public sentence-transformers model of
// TestModelGardenDeploysAHubModelOnTheCluster from Hugging Face (Text
// Embeddings Inference on the instance's cluster); the official
// EndpointService and ModelService clients read the endpoint, its one
// deployed model and the model; the plan is clean; destroy undeploys it
// and deletes the endpoint. The resource has no importer in 8.12.0, and
// its one in-place update (the deployment's replica counts, through
// MutateDeployedModel) is refused 501, a Model Garden deployment running
// one replica (docs/gaps.md). Model Garden's model stays, as on Google.
// covers: google.cloud.aiplatform.v1.ModelGardenService/Deploy, google.cloud.aiplatform.v1.EndpointService/GetEndpoint, google.cloud.aiplatform.v1.EndpointService/MutateDeployedModel, google.cloud.aiplatform.v1.EndpointService/UndeployModel, google.cloud.aiplatform.v1.EndpointService/DeleteEndpoint
func TestTerraformAgentPlatformModelGardenDeployment(t *testing.T) {
	h := New(t)
	if h.Endpoint(EnvLocalAI) == "" {
		t.Skipf("%s is not set: the local AI endpoint, which serves Model Garden, is not running", EnvLocalAI)
	}
	opts := gardenOpts(h, EnvLocalAI)
	// The deploy pulls TEI's image and the model's weights inside the pod.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	t.Cleanup(cancel)
	ec, err := aiplatform.NewEndpointClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ec.Close() })
	mc, err := aiplatform.NewModelClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mc.Close() })
	m := newTFModule(t)
	id := tfID("tfmg", 12)
	m.write(fmt.Sprintf(`
resource "google_vertex_ai_endpoint_with_model_garden_deployment" "d" {
  location              = "us-central1"
  hugging_face_model_id = %[1]q
  model_config {
    model_display_name = "%[2]s-model"
  }
  endpoint_config {
    endpoint_display_name = "%[2]s-endpoint"
  }
  timeouts {
    create = "20m"
  }
}
output "endpoint" { value = google_vertex_ai_endpoint_with_model_garden_deployment.d.endpoint }
output "deployed" { value = google_vertex_ai_endpoint_with_model_garden_deployment.d.deployed_model_id }
`, hfClusterModel, id))
	m.must("init", "-input=false", "-no-color")
	m.apply()
	outs := m.tfOutputs()
	endpoint := tfOutputString(outs, "endpoint")
	if !strings.HasPrefix(endpoint, "projects/") {
		endpoint = "projects/" + m.project + "/locations/us-central1/endpoints/" + endpoint
	}
	var model string
	t.Cleanup(func() {
		if model != "" {
			if op, err := mc.DeleteModel(context.Background(), &aiplatformpb.DeleteModelRequest{Name: model}); err == nil {
				_ = op.Wait(context.Background())
			}
		}
	})
	e, err := ec.GetEndpoint(ctx, &aiplatformpb.GetEndpointRequest{Name: endpoint})
	if err != nil || e.GetDisplayName() != id+"-endpoint" || len(e.GetDeployedModels()) != 1 ||
		e.GetDeployedModels()[0].GetId() != tfOutputString(outs, "deployed") {
		t.Fatalf("the endpoint Terraform made = %v, %v", e, err)
	}
	model = e.GetDeployedModels()[0].GetModel()
	if mo, err := mc.GetModel(ctx, &aiplatformpb.GetModelRequest{Name: model}); err != nil || mo.GetDisplayName() != id+"-model" {
		t.Errorf("the deployed model = %v, %v", mo, err)
	}
	m.planClean()
	// The provider's update of the replica counts: refused, naming why,
	// where it was NOT_FOUND.
	_, err = ec.MutateDeployedModel(ctx, &aiplatformpb.MutateDeployedModelRequest{Endpoint: endpoint,
		DeployedModel: &aiplatformpb.DeployedModel{Id: e.GetDeployedModels()[0].GetId(),
			PredictionResources: &aiplatformpb.DeployedModel_DedicatedResources{DedicatedResources: &aiplatformpb.DedicatedResources{MinReplicaCount: 1, MaxReplicaCount: 2}}},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"dedicated_resources.max_replica_count"}}})
	if status.Code(err) != codes.Unimplemented || !strings.Contains(err.Error(), "Model Garden deployment") {
		t.Errorf("MutateDeployedModel of a Model Garden deployment = %v; want UNIMPLEMENTED naming why", err)
	}
	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	if _, err := ec.GetEndpoint(ctx, &aiplatformpb.GetEndpointRequest{Name: endpoint}); status.Code(err) != codes.NotFound {
		t.Errorf("the endpoint after destroy: %v; want NOT_FOUND", err)
	}
}
