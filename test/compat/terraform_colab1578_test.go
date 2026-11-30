//go:build compat

package compat

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
	nbpb "cloud.google.com/go/notebooks/apiv2/notebookspb"
	"github.com/google/uuid"
)

// Terraform's Colab Enterprise and Vertex AI Workbench resources (#1578),
// through colab_custom_endpoint and workbench_custom_endpoint, which
// `cloudburrow terraform` points at the local AI endpoint: each applies,
// is read back with Google's official client, plans clean, changes in
// place where the provider updates, is imported again and reads back what
// apply wrote (importVerify), and destroys.

// importVerify is the provider's own import check (ImportStateVerify):
// each address is dropped from the state and imported again by its ID,
// and what the import read must equal what apply had written, but for the
// attributes the provider's acceptance test of that resource leaves out
// (ImportStateVerifyIgnore, 8.12.0), which it cannot read back: virtual
// fields such as desired_state, the location the ID carries, and inputs the
// API does not return.
func (m *tfModule) importVerify(addr, id string, ignore ...string) {
	m.t.Helper()
	before := m.stateAttrs(addr)
	m.must("state", "rm", "-no-color", addr)
	m.must("import", "-input=false", "-no-color", addr, id)
	after := m.stateAttrs(addr)
	skip := func(k string) bool {
		for _, i := range ignore {
			if k == i || strings.HasPrefix(k, i+".") {
				return true
			}
		}
		return false
	}
	for k, v := range before {
		if !skip(k) && after[k] != v {
			m.t.Errorf("%s imported as %s: %s = %q, applied %q", addr, id, k, after[k], v)
		}
	}
	for k, v := range after {
		if _, ok := before[k]; !ok && !skip(k) {
			m.t.Errorf("%s imported as %s: %s = %q, which apply did not write", addr, id, k, v)
		}
	}
}

// stateAttrs flattens one resource's values in `terraform show -json` to
// Terraform's own attribute paths (gce_setup.0.boot_disk.0.disk_type), the
// paths ImportStateVerifyIgnore names. Nulls, empty lists and empty maps
// are left out, as the SDK's flatmap leaves them.
func (m *tfModule) stateAttrs(addr string) map[string]string {
	m.t.Helper()
	var st struct {
		Values struct {
			RootModule struct {
				Resources []struct {
					Address string         `json:"address"`
					Values  map[string]any `json:"values"`
				} `json:"resources"`
			} `json:"root_module"`
		} `json:"values"`
	}
	if err := json.Unmarshal([]byte(m.stdout("show", "-json", "-no-color")), &st); err != nil {
		m.t.Fatalf("terraform show -json: %v", err)
	}
	out := map[string]string{}
	var walk func(prefix string, v any)
	walk = func(prefix string, v any) {
		switch v := v.(type) {
		case nil:
		case map[string]any:
			for k, e := range v {
				walk(strings.TrimPrefix(prefix+"."+k, "."), e)
			}
		case []any:
			for i, e := range v {
				walk(fmt.Sprintf("%s.%d", prefix, i), e)
			}
		default:
			out[prefix] = fmt.Sprint(v)
		}
	}
	for _, r := range st.Values.RootModule.Resources {
		if r.Address == addr {
			walk("", r.Values)
			return out
		}
	}
	m.t.Fatalf("%s is not in the state", addr)
	return nil
}

// covers: google.cloud.aiplatform.v1.NotebookService/CreateNotebookRuntimeTemplate, google.cloud.aiplatform.v1.NotebookService/GetNotebookRuntimeTemplate, google.cloud.aiplatform.v1.NotebookService/UpdateNotebookRuntimeTemplate, google.cloud.aiplatform.v1.NotebookService/DeleteNotebookRuntimeTemplate, google.cloud.aiplatform.v1.NotebookService/AssignNotebookRuntime, google.cloud.aiplatform.v1.NotebookService/GetNotebookRuntime, google.cloud.aiplatform.v1.NotebookService/StopNotebookRuntime, google.cloud.aiplatform.v1.NotebookService/StartNotebookRuntime, google.cloud.aiplatform.v1.NotebookService/DeleteNotebookRuntime, google.cloud.aiplatform.v1.NotebookService/CreateNotebookExecutionJob, google.cloud.aiplatform.v1.NotebookService/GetNotebookExecutionJob, google.cloud.aiplatform.v1.NotebookService/DeleteNotebookExecutionJob, google.cloud.aiplatform.v1.ScheduleService/CreateSchedule, google.cloud.aiplatform.v1.ScheduleService/GetSchedule, google.cloud.aiplatform.v1.ScheduleService/UpdateSchedule, google.cloud.aiplatform.v1.ScheduleService/PauseSchedule, google.cloud.aiplatform.v1.ScheduleService/DeleteSchedule
//
// TestTerraformColabEnterprise (#1578): google_colab_runtime_template,
// google_colab_runtime assigned from it, google_colab_notebook_execution
// of a notebook given as contents, and google_colab_schedule of one in
// Cloud Storage. The official NotebookClient and ScheduleClient read each;
// the execution runs on a runtime made from the template and writes the
// executed notebook to gs://BUCKET/JOB_ID/; the plan is clean; the
// template's display name and the schedule's display name change in
// place, the runtime stops in place (desired_state) and the schedule
// pauses; each is imported again and reads back what apply wrote;
// destroy removes them.
func TestTerraformColabEnterprise(t *testing.T) {
	h := New(t)
	_, clients := notebookClients(t, h)
	_, sc := scheduleClient(t, h)
	runShardEndpoint(h, "CLOUDBURROW_TEST_RUN_BIGQUERY", EnvBigQuery)
	gcs := dataformStorage(t, h)
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker is required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Minute)
	t.Cleanup(cancel)
	c := clients["grpc"]
	m := newTFModule(t)
	project := m.project
	parent := fmt.Sprintf("projects/%s/locations/us-central1", project)
	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
	in, out := "tf-colab-in-"+suffix, "tf-colab-out-"+suffix
	dataformBucket(ctx, t, gcs, project, in)
	dataformBucket(ctx, t, gcs, project, out)
	colabPut(ctx, t, gcs, in, "run.ipynb", colabNotebook)
	tplID, rtID, jobID := "tf-tpl-"+suffix, "tf-rt-"+suffix, "tf-job-"+suffix
	module := func(tplName, state, schedName, schedState string) string {
		// The schedule's encoder reads the provider's region for its
		// request's parent (resourceColabScheduleEncoder, 8.12.0), as
		// Google's own acceptance tests set it.
		return fmt.Sprintf(`
provider "google" {
  region = "us-central1"
}

resource "google_colab_runtime_template" "t" {
  name         = %[1]q
  display_name = %[2]q
  location     = "us-central1"
  description  = "made by Terraform"
  labels       = { team = "burrow" }
  machine_spec {
    machine_type = "e2-standard-4"
  }
  data_persistent_disk_spec {
    disk_type    = "pd-standard"
    disk_size_gb = 100
  }
  network_spec {
    enable_internet_access = true
  }
  idle_shutdown_config {
    idle_timeout = "3600s"
  }
  euc_config {
    euc_disabled = false
  }
  software_config {
    env {
      name  = "TEAM"
      value = "burrow"
    }
  }
}

resource "google_colab_runtime" "r" {
  name          = %[3]q
  location      = "us-central1"
  display_name  = "Terraform runtime"
  description   = "assigned by Terraform"
  runtime_user  = "dev@example.com"
  desired_state = %[4]q
  notebook_runtime_template_ref {
    notebook_runtime_template = google_colab_runtime_template.t.id
  }
}

resource "google_colab_notebook_execution" "e" {
  notebook_execution_job_id               = %[5]q
  display_name                            = "Terraform execution"
  location                                = "us-central1"
  notebook_runtime_template_resource_name = google_colab_runtime_template.t.id
  gcs_output_uri                          = "gs://%[6]s"
  execution_user                          = "dev@example.com"
  direct_notebook_source {
    content = %[7]q
  }
}

resource "google_colab_schedule" "s" {
  display_name             = %[8]q
  location                 = "us-central1"
  max_concurrent_run_count = 1
  cron                     = "TZ=America/New_York 0 0 1 1 *"
  desired_state            = %[9]q
  create_notebook_execution_job_request {
    notebook_execution_job {
      display_name                            = "Scheduled by Terraform"
      notebook_runtime_template_resource_name = google_colab_runtime_template.t.id
      gcs_output_uri                          = "gs://%[6]s"
      execution_user                          = "dev@example.com"
      gcs_notebook_source {
        uri = "gs://%[10]s/run.ipynb"
      }
    }
  }
}

output "schedule" {
  value = google_colab_schedule.s.id
}
`, tplID, tplName, rtID, state, jobID, out, base64.StdEncoding.EncodeToString([]byte(colabNotebook)), schedName, schedState, in)
	}
	readTemplate := func(display string) {
		t.Helper()
		tpl, err := c.GetNotebookRuntimeTemplate(ctx, &aiplatformpb.GetNotebookRuntimeTemplateRequest{Name: parent + "/notebookRuntimeTemplates/" + tplID})
		if err != nil || tpl.GetDisplayName() != display || tpl.GetMachineSpec().GetMachineType() != "e2-standard-4" ||
			tpl.GetIdleShutdownConfig().GetIdleTimeout().AsDuration() != time.Hour || tpl.GetLabels()["team"] != "burrow" ||
			len(tpl.GetSoftwareConfig().GetEnv()) != 1 || tpl.GetSoftwareConfig().GetEnv()[0].GetValue() != "burrow" {
			t.Errorf("GetNotebookRuntimeTemplate = %v, %v; want %q", tpl, err, display)
		}
	}
	readRuntime := func(want aiplatformpb.NotebookRuntime_RuntimeState) {
		t.Helper()
		r, err := c.GetNotebookRuntime(ctx, &aiplatformpb.GetNotebookRuntimeRequest{Name: parent + "/notebookRuntimes/" + rtID})
		if err != nil || r.GetRuntimeState() != want || r.GetRuntimeUser() != "dev@example.com" ||
			r.GetNotebookRuntimeTemplateRef().GetNotebookRuntimeTemplate() != parent+"/notebookRuntimeTemplates/"+tplID {
			t.Errorf("GetNotebookRuntime = %v, %v; want %v", r, err, want)
		}
	}
	readSchedule := func(name, display string, want aiplatformpb.Schedule_State) {
		t.Helper()
		s, err := sc.GetSchedule(ctx, &aiplatformpb.GetScheduleRequest{Name: name})
		if err != nil || s.GetDisplayName() != display || s.GetState() != want || s.GetCron() != "TZ=America/New_York 0 0 1 1 *" ||
			s.GetCreateNotebookExecutionJobRequest().GetNotebookExecutionJob().GetGcsNotebookSource().GetUri() != "gs://"+in+"/run.ipynb" {
			t.Errorf("GetSchedule = %v, %v; want %q %v", s, err, display, want)
		}
	}

	m.write(module("Terraform template", "RUNNING", "Terraform schedule", "ACTIVE"))
	m.must("init", "-input=false", "-no-color")
	m.apply()
	schedule := m.must("output", "-raw", "schedule")
	readTemplate("Terraform template")
	readRuntime(aiplatformpb.NotebookRuntime_RUNNING)
	readSchedule(schedule, "Terraform schedule", aiplatformpb.Schedule_ACTIVE)
	job := waitExecution(ctx, t, c, parent+"/notebookExecutionJobs/"+jobID)
	if job.GetJobState() != aiplatformpb.JobState_JOB_STATE_SUCCEEDED || job.GetNotebookRuntimeTemplateResourceName() != parent+"/notebookRuntimeTemplates/"+tplID {
		t.Errorf("the execution = %v", job)
	}
	if got := string(dfReadObject(ctx, t, gcs, out, jobID+"/notebook.ipynb")); !strings.Contains(got, "42") {
		t.Errorf("the executed notebook = %q, want its output 42", got)
	}
	m.planClean()

	m.write(module("Renamed by Terraform", "STOPPED", "Renamed schedule", "PAUSED"))
	if out := m.must("apply", "-auto-approve", "-input=false", "-no-color"); !tfInPlaceOnly(out) {
		t.Errorf("the update was not in place:\n%s", lastLines(out, 40))
	}
	readTemplate("Renamed by Terraform")
	readRuntime(aiplatformpb.NotebookRuntime_STOPPED)
	readSchedule(schedule, "Renamed schedule", aiplatformpb.Schedule_PAUSED)
	m.planClean()

	// The ignored attributes are the provider's acceptance tests' of each
	// resource (resource_colab_*_generated_test.go, 8.12.0).
	m.importVerify("google_colab_runtime_template.t", parent+"/notebookRuntimeTemplates/"+tplID, "labels", "location", "terraform_labels")
	m.importVerify("google_colab_runtime.r", parent+"/notebookRuntimes/"+rtID, "auto_upgrade", "desired_state", "expiration_time", "location", "name")
	m.importVerify("google_colab_notebook_execution.e", parent+"/notebookExecutionJobs/"+jobID,
		"custom_environment_spec.0.shielded_instance_config", "location", "notebook_execution_job_id", "workbench_runtime")
	m.importVerify("google_colab_schedule.s", schedule, "desired_state", "last_scheduled_run_response", "location", "next_run_time", "started_run_count")

	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	_, err := c.GetNotebookRuntimeTemplate(ctx, &aiplatformpb.GetNotebookRuntimeTemplateRequest{Name: parent + "/notebookRuntimeTemplates/" + tplID})
	tfNotFound(t, "GetNotebookRuntimeTemplate", err)
	_, err = c.GetNotebookRuntime(ctx, &aiplatformpb.GetNotebookRuntimeRequest{Name: parent + "/notebookRuntimes/" + rtID})
	tfNotFound(t, "GetNotebookRuntime", err)
	_, err = c.GetNotebookExecutionJob(ctx, &aiplatformpb.GetNotebookExecutionJobRequest{Name: parent + "/notebookExecutionJobs/" + jobID})
	tfNotFound(t, "GetNotebookExecutionJob", err)
	_, err = sc.GetSchedule(ctx, &aiplatformpb.GetScheduleRequest{Name: schedule})
	tfNotFound(t, "GetSchedule", err)
}

// covers: google.cloud.notebooks.v2.NotebookService/CreateInstance, google.cloud.notebooks.v2.NotebookService/GetInstance, google.cloud.notebooks.v2.NotebookService/UpdateInstance, google.cloud.notebooks.v2.NotebookService/StopInstance, google.cloud.notebooks.v2.NotebookService/DeleteInstance
//
// TestTerraformWorkbenchInstance (#1578): a google_workbench_instance
// with a machine type, disks, metadata and labels. The official
// notebooks/apiv2 client reads it ACTIVE with what the module set; the
// plan is clean; its labels change and it stops in place
// (desired_state); it is imported again and reads back what apply wrote;
// destroy deletes it.
func TestTerraformWorkbenchInstance(t *testing.T) {
	h := New(t)
	_, clients := workbenchClients(t, h)
	runShardEndpoint(h, "CLOUDBURROW_TEST_RUN_BIGQUERY", EnvBigQuery)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	t.Cleanup(cancel)
	c := clients["rest"]
	m := newTFModule(t)
	zone := "us-central1-a"
	id := "tf-wb-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
	name := fmt.Sprintf("projects/%s/locations/%s/instances/%s", m.project, zone, id)
	module := func(env, state string) string {
		return fmt.Sprintf(`
resource "google_workbench_instance" "w" {
  name          = %[1]q
  location      = %[2]q
  desired_state = %[4]q
  labels        = { env = %[3]q }
  gce_setup {
    machine_type = "e2-standard-4"
    boot_disk {
      disk_size_gb = 150
      disk_type    = "PD_BALANCED"
    }
    data_disks {
      disk_size_gb = 100
      disk_type    = "PD_BALANCED"
    }
    metadata = {
      idle-timeout-seconds = "3600"
    }
  }
}
`, id, zone, env, state)
	}
	read := func(env string, want nbpb.State) {
		t.Helper()
		i, err := c.GetInstance(ctx, &nbpb.GetInstanceRequest{Name: name})
		if err != nil || i.GetState() != want || i.GetLabels()["env"] != env || i.GetGceSetup().GetMachineType() != "e2-standard-4" ||
			i.GetGceSetup().GetBootDisk().GetDiskSizeGb() != 150 || i.GetGceSetup().GetMetadata()["idle-timeout-seconds"] != "3600" {
			t.Errorf("GetInstance = %v, %v; want %s %v", i, err, env, want)
		}
	}
	m.write(module("dev", "ACTIVE"))
	m.must("init", "-input=false", "-no-color")
	m.apply()
	read("dev", nbpb.State_ACTIVE)
	m.planClean()
	m.write(module("prod", "STOPPED"))
	if out := m.must("apply", "-auto-approve", "-input=false", "-no-color"); !tfInPlaceOnly(out) {
		t.Errorf("the update was not in place:\n%s", lastLines(out, 40))
	}
	read("prod", nbpb.State_STOPPED)
	m.planClean()
	// The provider's acceptance tests' ignored attributes
	// (resource_workbench_instance_generated_test.go, 8.12.0): the disk
	// types and image are kept from the configuration, never read back.
	m.importVerify("google_workbench_instance.w", name, "desired_state", "gce_setup.0.boot_disk.0.disk_type", "gce_setup.0.data_disks.0.disk_type",
		"gce_setup.0.vm_image", "instance_id", "instance_owners", "labels", "location", "name", "terraform_labels", "update_time")
	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	_, err := c.GetInstance(ctx, &nbpb.GetInstanceRequest{Name: name})
	tfNotFound(t, "GetInstance", err)
}
