//go:build compat

package compat

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	aiplatform "cloud.google.com/go/aiplatform/apiv1"
	"cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
	dfpb "cloud.google.com/go/dataform/apiv1/dataformpb"
	"cloud.google.com/go/iam/apiv1/iampb"
	run "cloud.google.com/go/run/apiv2"
	runpb "cloud.google.com/go/run/apiv2/runpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
)

// The served resources outside Compute Engine that no Terraform test had
// applied (#1578, round 9): Dataform's folders, team folders, location
// config, release and workflow configs and repository IAM, Cloud Run's
// standalone instances and their IAM, and Agent Platform's custom jobs
// and pipeline jobs. Each applies with hashicorp/google (the pin) through
// `cloudburrow terraform` with egress blocked, reads back with the official
// Go client, plans clean, updates in place where the provider can, imports
// with the provider's own ImportStateVerifyIgnore lists and destroys.

// TestTerraformDataformFoldersAndConfigs (#1578): a team folder
// (google_dataform_team_folder) with a folder in it (google_dataform_folder),
// the location's config (google_dataform_config) with a Cloud KMS default
// key, a repository with a release config
// (google_dataform_repository_release_config) and a workflow config of it
// (google_dataform_repository_workflow_config). The official client reads
// each; the plan is clean; the folders' names, the config's key (removed),
// the release config's schedule and variables and the workflow config's
// schedule and tags change in place; each imports; destroy removes them
// (the config, which Google keeps, is only forgotten).
// covers: google.cloud.dataform.v1.Dataform/CreateTeamFolder, google.cloud.dataform.v1.Dataform/GetTeamFolder, google.cloud.dataform.v1.Dataform/UpdateTeamFolder, google.cloud.dataform.v1.Dataform/DeleteTeamFolder, google.cloud.dataform.v1.Dataform/CreateFolder, google.cloud.dataform.v1.Dataform/GetFolder, google.cloud.dataform.v1.Dataform/UpdateFolder, google.cloud.dataform.v1.Dataform/DeleteFolder, google.cloud.dataform.v1.Dataform/GetConfig, google.cloud.dataform.v1.Dataform/UpdateConfig, google.cloud.dataform.v1.Dataform/CreateReleaseConfig, google.cloud.dataform.v1.Dataform/GetReleaseConfig, google.cloud.dataform.v1.Dataform/UpdateReleaseConfig, google.cloud.dataform.v1.Dataform/DeleteReleaseConfig, google.cloud.dataform.v1.Dataform/CreateWorkflowConfig, google.cloud.dataform.v1.Dataform/GetWorkflowConfig, google.cloud.dataform.v1.Dataform/UpdateWorkflowConfig, google.cloud.dataform.v1.Dataform/DeleteWorkflowConfig
func TestTerraformDataformFoldersAndConfigs(t *testing.T) {
	h := New(t)
	c := dataformClients(t, h)["grpc"]     // skips without CLOUDBURROW_TEST_DATAFORM
	runShardEndpoint(h, envRunKMS, EnvKMS) // skips without Cloud KMS
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	t.Cleanup(cancel)
	m := newTFModule(t)
	p := m.project
	const region = "us-central1"
	loc := "projects/" + p + "/locations/" + region
	id := tfID("tfdf", 12)
	t.Cleanup(func() {
		// The config outlives the module, as Google's does: leave it without
		// a key for the tests after this one.
		_, _ = c.UpdateConfig(context.Background(), &dfpb.UpdateConfigRequest{Config: &dfpb.Config{Name: loc + "/config"}})
	})
	module := func(name, key, cron, tag string) string {
		return fmt.Sprintf(`
resource "google_kms_key_ring" "k" {
  name     = "%[1]s-ring"
  location = %[2]q
}
resource "google_kms_crypto_key" "k" {
  name     = "df"
  key_ring = google_kms_key_ring.k.id
}
resource "google_dataform_team_folder" "tf" {
  region       = %[2]q
  display_name = "%[3]s team"
}
resource "google_dataform_folder" "f" {
  region            = %[2]q
  display_name      = "%[3]s folder"
  containing_folder = google_dataform_team_folder.tf.name
}
resource "google_dataform_config" "c" {
  region               = %[2]q
  default_kms_key_name = %[4]s
}
resource "google_dataform_repository" "r" {
  region       = %[2]q
  name         = "%[1]s-repo"
  display_name = "Terraform repository"
  # The config's default key is the repository's when none is given
  # (docs/dataform/docs/cmek), and the provider's kms_key_name is not
  # Computed: without it, every plan would remove the key it reads.
  kms_key_name = google_kms_crypto_key.k.id
  depends_on   = [google_dataform_config.c]
}
resource "google_dataform_repository_release_config" "rc" {
  region        = %[2]q
  repository    = google_dataform_repository.r.name
  name          = "%[1]s-release"
  git_commitish = "main"
  cron_schedule = %[5]q
  time_zone     = "America/New_York"
  code_compilation_config {
    default_database = %[7]q
    default_schema   = "tf"
    assertion_schema = "tf_assertions"
    vars = {
      stage = %[6]q
    }
  }
}
resource "google_dataform_repository_workflow_config" "wc" {
  region         = %[2]q
  repository     = google_dataform_repository.r.name
  name           = "%[1]s-workflow"
  release_config = google_dataform_repository_release_config.rc.id
  cron_schedule  = %[5]q
  time_zone      = "America/New_York"
  invocation_config {
    included_tags                    = [%[6]q]
    transitive_dependencies_included = true
  }
}
output "folder" { value = google_dataform_folder.f.name }
output "team_folder" { value = google_dataform_team_folder.tf.name }
output "key" { value = google_kms_crypto_key.k.id }
`, id, region, name, key, cron, tag, p)
	}
	m.write(module("One", "google_kms_crypto_key.k.id", "0 7 * * *", "daily"))
	m.must("init", "-input=false", "-no-color")
	m.apply()
	outs := m.tfOutputs()
	folder, team, key := tfOutputString(outs, "folder"), tfOutputString(outs, "team_folder"), tfOutputString(outs, "key")
	repo := loc + "/repositories/" + id + "-repo"

	read := func(name, key, cron, tag string) {
		t.Helper()
		tf, err := c.GetTeamFolder(ctx, &dfpb.GetTeamFolderRequest{Name: team})
		if err != nil || tf.GetDisplayName() != name+" team" {
			t.Errorf("team folder = %v, %v; want %q", tf, err, name+" team")
		}
		f, err := c.GetFolder(ctx, &dfpb.GetFolderRequest{Name: folder})
		if err != nil || f.GetDisplayName() != name+" folder" || f.GetContainingFolder() != team {
			t.Errorf("folder = %v, %v; want %q in %s", f, err, name+" folder", team)
		}
		cfg, err := c.GetConfig(ctx, &dfpb.GetConfigRequest{Name: loc + "/config"})
		if err != nil || cfg.GetDefaultKmsKeyName() != key {
			t.Errorf("config = %v, %v; want default key %q", cfg, err, key)
		}
		rc, err := c.GetReleaseConfig(ctx, &dfpb.GetReleaseConfigRequest{Name: repo + "/releaseConfigs/" + id + "-release"})
		if err != nil || rc.GetGitCommitish() != "main" || rc.GetCronSchedule() != cron || rc.GetTimeZone() != "America/New_York" ||
			rc.GetCodeCompilationConfig().GetVars()["stage"] != tag || rc.GetCodeCompilationConfig().GetDefaultSchema() != "tf" {
			t.Errorf("release config = %v, %v; want %q, stage %s", rc, err, cron, tag)
		}
		wc, err := c.GetWorkflowConfig(ctx, &dfpb.GetWorkflowConfigRequest{Name: repo + "/workflowConfigs/" + id + "-workflow"})
		if err != nil || wc.GetReleaseConfig() != repo+"/releaseConfigs/"+id+"-release" || wc.GetCronSchedule() != cron ||
			strings.Join(wc.GetInvocationConfig().GetIncludedTags(), ",") != tag || !wc.GetInvocationConfig().GetTransitiveDependenciesIncluded() {
			t.Errorf("workflow config = %v, %v; want %q, tag %s", wc, err, cron, tag)
		}
	}
	read("One", key, "0 7 * * *", "daily")
	m.planClean()

	m.write(module("Two", `""`, "0 9 * * 1", "weekly"))
	if out := m.must("apply", "-auto-approve", "-input=false", "-no-color"); !tfInPlaceOnly(out) {
		t.Errorf("the folders', config's and release and workflow configs' change was not in place:\n%s", lastLines(out, 40))
	}
	read("Two", "", "0 9 * * 1", "weekly")
	m.planClean()

	m.importVerify("google_dataform_team_folder.tf", team, "region")
	m.importVerify("google_dataform_folder.f", folder, "region")
	m.importVerify("google_dataform_config.c", loc+"/config", "region")
	m.importVerify("google_dataform_repository_release_config.rc", repo+"/releaseConfigs/"+id+"-release", "region", "repository")
	m.importVerify("google_dataform_repository_workflow_config.wc", repo+"/workflowConfigs/"+id+"-workflow", "region", "repository")
	m.apply()
	m.planClean()

	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	if _, err := c.GetFolder(ctx, &dfpb.GetFolderRequest{Name: folder}); status.Code(err) != codes.NotFound {
		t.Errorf("the folder after destroy: %v; want NOT_FOUND", err)
	}
	if _, err := c.GetTeamFolder(ctx, &dfpb.GetTeamFolderRequest{Name: team}); status.Code(err) != codes.NotFound {
		t.Errorf("the team folder after destroy: %v; want NOT_FOUND", err)
	}
	if _, err := c.GetRepository(ctx, &dfpb.GetRepositoryRequest{Name: repo}); status.Code(err) != codes.NotFound {
		t.Errorf("the repository after destroy: %v; want NOT_FOUND", err)
	}
}

// TestTerraformDataformRepositoryIAM (#1578):
// google_dataform_repository_iam_member, _binding and _policy and the
// google_dataform_repository_iam_policy data source on a repository the
// module makes, through runTFIAMPhases, each policy read back with the
// official client's GetIamPolicy.
// covers: google.cloud.dataform.v1.Dataform/GetIamPolicy, google.cloud.dataform.v1.Dataform/SetIamPolicy
func TestTerraformDataformRepositoryIAM(t *testing.T) {
	h := New(t)
	c := dataformClients(t, h)["grpc"] // skips without CLOUDBURROW_TEST_DATAFORM
	m := newTFModule(t)
	p := m.project
	id := tfID("tfdfiam", 12)
	name := "projects/" + p + "/locations/us-central1/repositories/" + id
	base := fmt.Sprintf(`
resource "google_dataform_repository" "r" {
  project = %[1]q
  region  = "us-central1"
  name    = %[2]q
}
`, p, id)
	targets := []tfIAMTarget{{kind: "google_dataform_repository", label: "r", policyData: true,
		ref: map[string]string{"project": fmt.Sprintf("%q", p), "region": `"us-central1"`, "repository": "google_dataform_repository.r.name"},
		read: func() map[string][]string {
			t.Helper()
			pol, err := c.GetIamPolicy(h.Context(), &iampb.GetIamPolicyRequest{Resource: name})
			if err != nil {
				t.Fatalf("GetIamPolicy: %v", err)
			}
			out := map[string][]string{}
			for _, b := range pol.GetBindings() {
				out[b.GetRole()] = b.GetMembers()
			}
			return out
		}}}
	runTFIAMPhases(t, m, base, [2]string{"roles/dataform.viewer", "roles/dataform.editor"}, targets)
	if _, err := c.GetRepository(h.Context(), &dfpb.GetRepositoryRequest{Name: name}); status.Code(err) != codes.NotFound {
		t.Errorf("the repository after destroy: %v; want NOT_FOUND", err)
	}
}

// TestTerraformRunInstance (#1578): a Cloud Run standalone instance
// (google_cloud_run_v2_instance) of the sample container, read back with
// the official InstancesClient (ready, with a URL); the plan is clean; its
// labels and an environment variable change in place (UpdateInstance);
// it imports with the provider's ignore list; destroy deletes it.
// covers: google.cloud.run.v2.Instances/CreateInstance, google.cloud.run.v2.Instances/GetInstance, google.cloud.run.v2.Instances/UpdateInstance, google.cloud.run.v2.Instances/DeleteInstance
func TestTerraformRunInstance(t *testing.T) {
	h := New(t)
	_ = runClient(t, h) // skips without CLOUDBURROW_TEST_RUN
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	t.Cleanup(cancel)
	c, err := run.NewInstancesClient(ctx, runClientOptions(h)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	m := newTFModule(t)
	// Knative names are the IDs, shared across projects: the test's suffix.
	id := "tfinst-" + strings.TrimPrefix(h.Project(), "cb-test-")
	if len(id) > 40 {
		id = id[:40]
	}
	name := runParent(h) + "/instances/" + id
	module := func(team, target string) string {
		return fmt.Sprintf(`
resource "google_cloud_run_v2_instance" "i" {
  project  = %[1]q
  name     = %[2]q
  location = "us-central1"
  labels = {
    team = %[3]q
  }
  containers {
    image = %[5]q
    env {
      name  = "TARGET"
      value = %[4]q
    }
  }
}
`, h.Project(), id, team, target, sampleImage)
	}
	m.write(module("one", "first"))
	m.must("init", "-input=false", "-no-color")
	m.apply()
	read := func(team, target string) {
		t.Helper()
		in, err := c.GetInstance(ctx, &runpb.GetInstanceRequest{Name: name})
		env := ""
		if len(in.GetContainers()) == 1 {
			for _, e := range in.GetContainers()[0].GetEnv() {
				if e.GetName() == "TARGET" {
					env = e.GetValue()
				}
			}
		}
		if err != nil || in.GetLabels()["team"] != team || env != target || len(in.GetUrls()) != 1 ||
			in.GetTerminalCondition().GetState() != runpb.Condition_CONDITION_SUCCEEDED {
			t.Errorf("instance = %v, %v; want ready, team %s, TARGET %s", in, err, team, target)
		}
	}
	read("one", "first")
	m.planClean()

	m.write(module("two", "second"))
	if out := m.must("apply", "-auto-approve", "-input=false", "-no-color"); !tfInPlaceOnly(out) {
		t.Errorf("the instance's labels and environment did not change in place:\n%s", lastLines(out, 40))
	}
	read("two", "second")
	m.planClean()

	m.importVerify("google_cloud_run_v2_instance.i", name, "annotations", "conditions", "labels", "location", "name", "terraform_labels")
	m.apply()
	m.planClean()

	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	if _, err := c.GetInstance(ctx, &runpb.GetInstanceRequest{Name: name}); status.Code(err) != codes.NotFound {
		t.Errorf("GetInstance after destroy: %v; want NOT_FOUND", err)
	}
}

// TestTerraformRunInstanceIAM (#1578): google_cloud_run_v2_instance_iam_*
// and the google_cloud_run_v2_instance_iam_policy data source on an
// instance the module makes, through runTFIAMPhases, read back with the
// official InstancesClient's GetIamPolicy.
// covers: google.cloud.run.v2.Instances/GetIamPolicy, google.cloud.run.v2.Instances/SetIamPolicy
func TestTerraformRunInstanceIAM(t *testing.T) {
	h := New(t)
	_ = runClient(t, h) // skips without CLOUDBURROW_TEST_RUN
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	t.Cleanup(cancel)
	c, err := run.NewInstancesClient(ctx, runClientOptions(h)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	m := newTFModule(t)
	id := "tfinstiam-" + strings.TrimPrefix(h.Project(), "cb-test-")
	if len(id) > 40 {
		id = id[:40]
	}
	name := runParent(h) + "/instances/" + id
	base := fmt.Sprintf(`
resource "google_cloud_run_v2_instance" "i" {
  project  = %[1]q
  name     = %[2]q
  location = "us-central1"
  containers {
    image = %[3]q
  }
}
`, h.Project(), id, sampleImage)
	targets := []tfIAMTarget{{kind: "google_cloud_run_v2_instance", label: "i", policyData: true,
		ref: map[string]string{"project": "google_cloud_run_v2_instance.i.project", "location": "google_cloud_run_v2_instance.i.location", "name": "google_cloud_run_v2_instance.i.name"},
		read: func() map[string][]string {
			t.Helper()
			pol, err := c.GetIamPolicy(ctx, &iampb.GetIamPolicyRequest{Resource: name})
			if err != nil {
				t.Fatalf("GetIamPolicy: %v", err)
			}
			out := map[string][]string{}
			for _, b := range pol.GetBindings() {
				out[b.GetRole()] = b.GetMembers()
			}
			return out
		}}}
	runTFIAMPhases(t, m, base, [2]string{"roles/run.invoker", "roles/run.developer"}, targets)
	if _, err := c.GetInstance(ctx, &runpb.GetInstanceRequest{Name: name}); status.Code(err) != codes.NotFound {
		t.Errorf("GetInstance after destroy: %v; want NOT_FOUND", err)
	}
}

// TestTerraformAgentPlatformCustomJobAndPipeline (#1578): Agent Platform's
// google_vertex_ai_custom_job (a container that writes to its base output
// directory) and google_vertex_ai_pipeline_job (the two-task KFP pipeline
// of TestVertexAIPipelineJobs) with a Cloud Storage bucket for their
// output. The official JobService and PipelineService clients read each
// until it SUCCEEDS; the plan is clean after it ends; new labels replace
// both (the jobs are immutable, the provider's effective_labels ForceNew),
// the replaced custom job deleted; each imports with the provider's
// ignore lists; destroy deletes both runs.
// covers: google.cloud.aiplatform.v1.JobService/CreateCustomJob, google.cloud.aiplatform.v1.JobService/GetCustomJob, google.cloud.aiplatform.v1.JobService/DeleteCustomJob, google.cloud.aiplatform.v1.PipelineService/CreatePipelineJob, google.cloud.aiplatform.v1.PipelineService/GetPipelineJob, google.cloud.aiplatform.v1.PipelineService/DeletePipelineJob
func TestTerraformAgentPlatformCustomJobAndPipeline(t *testing.T) {
	h := New(t)
	endpoint := runShardEndpoint(h, envRunLocalAI, EnvPrediction)
	gcs := dataformStorage(t, h)
	image := pipelineImage(t) // skips without the task image on the host
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	t.Cleanup(cancel)
	jc, err := aiplatform.NewJobClient(ctx, vertexOpts(endpoint)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = jc.Close() })
	pc := pipelineClient(t, h, endpoint, "")
	m := newTFModule(t)
	p := m.project
	id := tfID("tfap", 12)
	spec, err := protojson.Marshal(pipelineSpec2173(t, image))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(m.dir, "pipeline.json"), spec, 0o644); err != nil {
		t.Fatal(err)
	}
	module := func(team string) string {
		return fmt.Sprintf(`
resource "google_storage_bucket" "b" {
  name                        = "%[1]s-out"
  location                    = "US-CENTRAL1"
  force_destroy               = true
  uniform_bucket_level_access = true
}
resource "google_vertex_ai_custom_job" "j" {
  display_name = "%[1]s job"
  region       = "us-central1"
  labels = {
    team = %[2]q
  }
  job_spec {
    worker_pool_specs {
      replica_count = 1
      machine_spec {
        machine_type = "n1-standard-4"
      }
      container_spec {
        image_uri = %[3]q
        command   = ["sh", "-c", "d=/gcs/$${AIP_MODEL_DIR#gs://}; mkdir -p \"$d\" && printf trained > \"$d/model.txt\""]
      }
    }
    base_output_directory {
      output_uri_prefix = "gs://${google_storage_bucket.b.name}/job"
    }
  }
}
resource "google_vertex_ai_pipeline_job" "pl" {
  display_name    = "%[1]s pipeline"
  region          = "us-central1"
  pipeline_job_id = "%[1]s-run"
  pipeline_spec   = file("${path.module}/pipeline.json")
  labels = {
    team = %[2]q
  }
  runtime_config {
    gcs_output_directory = "gs://${google_storage_bucket.b.name}/runs"
    parameter_values = {
      greeting = "hi"
    }
  }
}
output "job" { value = google_vertex_ai_custom_job.j.name }
`, id, team, image)
	}
	plRun := "projects/" + p + "/locations/us-central1/pipelineJobs/" + id + "-run"
	// check waits for both runs Terraform made to end, reads them and
	// returns the custom job's name.
	check := func(team string) string {
		t.Helper()
		job := tfOutputString(m.tfOutputs(), "job")
		if !strings.HasPrefix(job, "projects/") {
			job = "projects/" + p + "/locations/us-central1/customJobs/" + job
		}
		state := waitTrainJob(t, ctx, func() (aiplatformpb.JobState, error) {
			j, err := jc.GetCustomJob(ctx, &aiplatformpb.GetCustomJobRequest{Name: job})
			return j.GetState(), err
		})
		if state != aiplatformpb.JobState_JOB_STATE_SUCCEEDED {
			t.Fatalf("the custom job Terraform made = %v", state)
		}
		j, _ := jc.GetCustomJob(ctx, &aiplatformpb.GetCustomJobRequest{Name: job})
		if j.GetDisplayName() != id+" job" || j.GetLabels()["team"] != team {
			t.Errorf("custom job = %v; want team %s", j, team)
		}
		if got := readGCSURI(ctx, t, gcs, "gs://"+id+"-out/job/model/model.txt"); got != "trained" {
			t.Errorf("the job's model.txt = %q", got)
		}
		done := waitPipelineJob(ctx, t, pc, plRun)
		if done.GetState() != aiplatformpb.PipelineState_PIPELINE_STATE_SUCCEEDED || done.GetLabels()["team"] != team ||
			done.GetRuntimeConfig().GetGcsOutputDirectory() != "gs://"+id+"-out/runs" {
			t.Fatalf("the pipeline run Terraform made = %v %v, labels %v", done.GetState(), done.GetError(), done.GetLabels())
		}
		return job
	}
	m.write(module("one"))
	m.must("init", "-input=false", "-no-color")
	m.apply()
	first := check("one")
	m.planClean()

	// Both jobs are immutable: the provider's effective_labels is ForceNew
	// (resource_vertex_ai_custom_job.go, _pipeline_job.go, 8.12.0), so new
	// labels replace each run, as they do against Google.
	m.write(module("two"))
	if out := m.must("apply", "-auto-approve", "-input=false", "-no-color"); !strings.Contains(out, "2 added, 0 changed, 2 destroyed") {
		t.Errorf("new labels did not replace both jobs:\n%s", lastLines(out, 40))
	}
	job := check("two")
	if _, err := jc.GetCustomJob(ctx, &aiplatformpb.GetCustomJobRequest{Name: first}); status.Code(err) != codes.NotFound {
		t.Errorf("the replaced custom job: %v; want NOT_FOUND", err)
	}
	m.planClean()

	m.importVerify("google_vertex_ai_custom_job.j", job,
		"end_time", "error", "labels", "region", "start_time", "state", "terraform_labels", "update_time", "deletion_policy")
	m.importVerify("google_vertex_ai_pipeline_job.pl", plRun,
		"deletion_policy", "end_time", "error", "job_detail", "labels", "pipeline_job_id", "pipeline_spec", "preflight_validations", "region", "start_time", "state", "terraform_labels", "update_time")
	m.apply()
	m.planClean()

	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	if _, err := jc.GetCustomJob(ctx, &aiplatformpb.GetCustomJobRequest{Name: job}); status.Code(err) != codes.NotFound {
		t.Errorf("the custom job after destroy: %v; want NOT_FOUND", err)
	}
	if _, err := pc.GetPipelineJob(ctx, &aiplatformpb.GetPipelineJobRequest{Name: plRun}); status.Code(err) != codes.NotFound {
		t.Errorf("the pipeline run after destroy: %v; want NOT_FOUND", err)
	}
}
