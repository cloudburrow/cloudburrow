//go:build compat

package compat

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
	arpb "cloud.google.com/go/artifactregistry/apiv1/artifactregistrypb"
	"cloud.google.com/go/dataflow/apiv1beta3/dataflowpb"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"cloud.google.com/go/storage"
	"google.golang.org/api/iterator"
	"google.golang.org/protobuf/encoding/protojson"
)

// gcpcDataflowSetup is what both #2362 tests need: the instance's Agent
// Platform port, the GCPC fixture image built, a bucket holding the Beam
// program (testdata/dataflowpy/flex/main.py) and its input, and the ADC
// fixture. It skips without Docker or the fixture.
func gcpcDataflowSetup(t *testing.T, ctx context.Context, h *Harness, sc *storage.Client, bucket string) (port, creds string) {
	t.Helper()
	endpoint := runShardEndpoint(h, envRunLocalAI, EnvPrediction)
	creds = os.Getenv("CLOUDBURROW_TEST_CREDENTIALS")
	if creds == "" {
		t.Skip("CLOUDBURROW_TEST_CREDENTIALS is not set: the SDK needs the instance's ADC fixture")
	}
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker is required")
	}
	build := exec.CommandContext(ctx, "docker", "build", "-t", gcpcPyImage, "testdata/gcpcpy")
	build.Dir = moduleRoot(t)
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the GCPC fixture: %v\n%s", err, out)
	}
	dataflowBucket(t, ctx, sc, h.Project(), bucket)
	main, err := os.ReadFile(filepath.Join(moduleRoot(t), "testdata", "dataflowpy", "flex", "main.py"))
	if err != nil {
		t.Fatal(err)
	}
	put := func(name string, b []byte) {
		t.Helper()
		w := sc.Bucket(bucket).Object(name).NewWriter(ctx)
		if _, err := w.Write(b); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("write gs://%s/%s: %v", bucket, name, err)
		}
	}
	put("main.py", main)
	put("in.txt", []byte("kiwi apple\nkiwi fig\n"))
	_, port, err = net.SplitHostPort(stripScheme(endpoint))
	if err != nil {
		t.Fatal(err)
	}
	return port, creds
}

// runGCPCDataflow runs testdata/gcpcpy/dataflow.py in the fixture on an
// internal network whose one route is the Agent Platform port, and answers
// its RESULT.
func runGCPCDataflow(t *testing.T, ctx context.Context, h *Harness, port, creds string, env ...string) map[string]json.RawMessage {
	t.Helper()
	network := internalNetwork(t, ctx, gcpcPyImage, port)
	args := []string{"run", "--pull=never", "--rm", "--network", network,
		"-v", filepath.Join(moduleRoot(t), "testdata", "gcpcpy", "dataflow.py") + ":/flow/dataflow.py:ro",
		"-v", creds + ":/creds/adc.json:ro",
		"-e", "CB_ENDPOINT=http://host.docker.internal:" + port,
		"-e", "CB_PROJECT=" + h.Project(), "-e", "CB_LOCATION=us-central1",
		"-e", "CB_CREDENTIALS=/creds/adc.json", "-e", "GOOGLE_CLOUD_UNIVERSE_DOMAIN=cloudburrow.localhost"}
	for _, e := range env {
		args = append(args, "-e", e)
	}
	args = append(args, gcpcPyImage, "/flow/dataflow.py")
	out, combined, err := runForResult(exec.CommandContext(ctx, "docker", args...))
	if err != nil {
		t.Fatalf("the GCPC Dataflow flow: %v\n%s", err, combined)
	}
	line := ""
	for _, l := range strings.Split(string(out), "\n") {
		if s, ok := strings.CutPrefix(l, "RESULT "); ok {
			line = s
		}
	}
	var res map[string]json.RawMessage
	if err := json.Unmarshal([]byte(line), &res); err != nil {
		t.Fatalf("the flow printed no result (%v):\n%s", err, combined)
	}
	return res
}

func pipelineJobOf(t *testing.T, what string, raw json.RawMessage) *aiplatformpb.PipelineJob {
	t.Helper()
	j := &aiplatformpb.PipelineJob{}
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(raw, j); err != nil {
		t.Fatalf("the %s run: %v", what, err)
	}
	return j
}

// dataflowJobOfTask is the Dataflow job ID a task's gcp_resources names
// (one DataflowJob under the project's us-central1 jobs), or "".
func dataflowJobOfTask(t *testing.T, d *aiplatformpb.PipelineTaskDetail, project string) string {
	t.Helper()
	r := gcpcResources(t, d)
	prefix := "https://dataflow.googleapis.com/v1b3/projects/" + project + "/locations/us-central1/jobs/"
	if len(r) != 1 || r[0].ResourceType != "DataflowJob" || !strings.HasPrefix(r[0].ResourceURI, prefix) {
		t.Errorf("%s's gcp_resources = %v, want one DataflowJob under %s", d.GetTaskName(), r, prefix)
		return ""
	}
	return strings.TrimPrefix(r[0].ResourceURI, prefix)
}

func objectsText(t *testing.T, ctx context.Context, sc *storage.Client, bucket, prefix string) string {
	t.Helper()
	var got strings.Builder
	it := sc.Bucket(bucket).Objects(ctx, &storage.Query{Prefix: prefix})
	for {
		a, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		r, err := sc.Bucket(bucket).Object(a.Name).NewReader(ctx)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(r)
		r.Close()
		got.Write(b)
	}
	return got.String()
}

// covers: google.cloud.aiplatform.v1.PipelineService/CreatePipelineJob, google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate, google.dataflow.v1beta3.JobsV1Beta3/GetJob
//
// TestPythonDataflowPipelineComponents (#2362): Google Cloud Pipeline
// Components' Dataflow components on Agent Platform Pipelines, with the
// pinned SDKs (testdata/gcpcpy: google-cloud-pipeline-components 2.23.0,
// kfp, google-cloud-aiplatform 1.x) as Google's guides use them. kfp
// compiles a pipeline whose DataflowPythonJobOp launches a Beam program
// from Cloud Storage and whose DataflowFlexTemplateJobOp launches a Python
// Flex Template (its image in the instance's Artifact Registry), each
// waited for by a WaitGcpResourcesOp; aiplatform.PipelineJob runs it to
// SUCCEEDED. Each launch task's gcp_resources names its Dataflow job, which
// the Go client reads DONE (the Flex Template's with the job_name given),
// each wait passes it on, and both jobs' word counts are in Cloud Storage.
// The run carries its vertex-ai-pipelines-run-billing-id label, and both
// jobs carry it too (the Flex Template's beside its payload's own label).
// The Python job's requirements file names an Artifact Registry Python
// repository as pip's index, and the launcher's pip installs a wheel from
// it.
// A second run fails with GCPC's texts: a program whose input does not
// exist submits no job ("No dataflow job was found when running the python
// file."), and a Flex Template whose spec does not exist is refused by
// flexTemplates:launch.
func TestPythonDataflowPipelineComponents(t *testing.T) {
	h, _, c := dataflowEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	defer cancel()
	sc := storageClient(t, h)
	project := h.Project()
	image, bucket := flexImage(t, h, ctx)
	port, creds := gcpcDataflowSetup(t, ctx, h, sc, bucket)
	meta, err := os.ReadFile(filepath.Join(moduleRoot(t), "testdata", "dataflowpy", "flex", "metadata.json"))
	if err != nil {
		t.Fatal(err)
	}
	// The spec `gcloud dataflow flex-template build --image --sdk-language=PYTHON` writes.
	spec := fmt.Sprintf(`{"image": %q, "sdkInfo": {"language": "PYTHON"}, "metadata": %s}`, image, meta)
	w := sc.Bucket(bucket).Object("templates/words.json").NewWriter(ctx)
	if _, err := w.Write([]byte(spec)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	// The launcher's requirements (requirements_file_path), from an
	// Artifact Registry Python repository the file names as pip's index
	// (#2362): a wheel that is not in the Beam SDK image, which the
	// launcher's pip install -r installs, or the task fails with pip's
	// exit status.
	ar, actx := arClient(t, h)
	pyRepo := fmt.Sprintf("gcpc-py-%d", time.Now().UnixNano()%1e6)
	formatRepo(t, actx, ar, runParent(h), pyRepo, &arpb.Repository{Format: arpb.Repository_PYTHON})
	wheelName, wheel := pyWheelOf(t, "cbgcpcextra", "0.1.0", "def hello():\n    return 'hi'\n")
	if code, b := twineUpload(t, pkgBase(h, "python", project, pyRepo), "cbgcpcextra", "0.1.0", wheelName, wheel); code != http.StatusOK {
		t.Fatalf("twine upload = %d %s", code, b)
	}
	reqs := "--index-url https://us-central1-python.pkg.dev/" + project + "/" + pyRepo + "/simple/\ncbgcpcextra==0.1.0\n"
	rw := sc.Bucket(bucket).Object("requirements.txt").NewWriter(ctx)
	if _, err := rw.Write([]byte(reqs)); err != nil {
		t.Fatal(err)
	}
	if err := rw.Close(); err != nil {
		t.Fatal(err)
	}
	flexName := fmt.Sprintf("cb-gcpc-flex-%d", time.Now().UnixNano()%1e6)
	g := "gs://" + bucket
	res := runGCPCDataflow(t, ctx, h, port, creds, "CB_PIPELINE_ROOT="+g+"/root", "CB_MODULE="+g+"/main.py", "CB_TEMP="+g+"/tmp",
		"CB_REQS="+g+"/requirements.txt",
		"CB_INPUT="+g+"/in.txt", "CB_PY_OUTPUT="+g+"/py/counts", "CB_FLEX_OUTPUT="+g+"/flex/counts",
		"CB_FLEX_SPEC="+g+"/templates/words.json", "CB_FLEX_JOB="+flexName, "CB_MISSING="+g+"/missing")

	run := pipelineJobOf(t, "batch", res["batch"])
	if run.GetState() != aiplatformpb.PipelineState_PIPELINE_STATE_SUCCEEDED {
		var failed []string
		for _, d := range run.GetJobDetail().GetTaskDetails() {
			if d.GetError().GetMessage() != "" {
				failed = append(failed, d.GetTaskName()+": "+d.GetError().GetMessage())
			}
		}
		t.Fatalf("the batch run = %v %v\n%s", run.GetState(), run.GetError(), strings.Join(failed, "\n"))
	}
	for _, name := range []string{"python-job", "wait-python", "flex-job", "wait-flex"} {
		if d := gcpcTask(t, run, name); d != nil && d.GetState() != aiplatformpb.PipelineTaskDetail_SUCCEEDED {
			t.Errorf("task %s = %v %v", name, d.GetState(), d.GetError())
		}
	}
	const billingLabel = "vertex-ai-pipelines-run-billing-id"
	billing := run.GetLabels()[billingLabel]
	if len(billing) != 19 || strings.Trim(billing, "0123456789") != "" {
		t.Errorf("the run's labels = %v, want a %s", run.GetLabels(), billingLabel)
	}
	pyID := dataflowJobOfTask(t, gcpcTask(t, run, "python-job"), project)
	flexID := dataflowJobOfTask(t, gcpcTask(t, run, "flex-job"), project)
	if got := dataflowJobOfTask(t, gcpcTask(t, run, "wait-python"), project); got != pyID {
		t.Errorf("wait-python's gcp_resources names %s, want python-job's %s", got, pyID)
	}
	if got := dataflowJobOfTask(t, gcpcTask(t, run, "wait-flex"), project); got != flexID {
		t.Errorf("wait-flex's gcp_resources names %s, want flex-job's %s", got, flexID)
	}
	for _, id := range []string{pyID, flexID} {
		if id == "" {
			continue
		}
		j, err := c.jobs.GetJob(ctx, &dataflowpb.GetJobRequest{ProjectId: project, Location: "us-central1", JobId: id})
		if err != nil {
			t.Fatalf("GetJob %s: %v", id, err)
		}
		if j.GetCurrentState() != dataflowpb.JobState_JOB_STATE_DONE {
			t.Errorf("Dataflow job %s is %v after its wait succeeded", id, j.GetCurrentState())
		}
		if id == flexID && j.GetName() != flexName {
			t.Errorf("the Flex Template's job is named %q, want %q", j.GetName(), flexName)
		}
		// The run's billing ID label, which GCPC's launchers add to each
		// job, beside the Flex Template payload's own labels.
		if billing != "" && j.GetLabels()[billingLabel] != billing {
			t.Errorf("Dataflow job %s's labels = %v, want %s=%s", id, j.GetLabels(), billingLabel, billing)
		}
		if id == flexID && j.GetLabels()["team"] != "compat" {
			t.Errorf("the Flex Template's job's labels = %v, want team=compat too", j.GetLabels())
		}
	}

	for _, prefix := range []string{"py/counts", "flex/counts"} {
		got := objectsText(t, ctx, sc, bucket, prefix)
		for _, want := range []string{"kiwi: 2", "apple: 1", "fig: 1"} {
			if !strings.Contains(got, want) {
				t.Errorf("gs://%s/%s* lacks %q:\n%s", bucket, prefix, want, got)
			}
		}
	}

	bad := pipelineJobOf(t, "errors", res["errors"])
	if bad.GetState() != aiplatformpb.PipelineState_PIPELINE_STATE_FAILED {
		t.Errorf("the errors run = %v, want FAILED", bad.GetState())
	}
	if d := gcpcTask(t, bad, "python-missing-input"); d != nil &&
		(d.GetState() != aiplatformpb.PipelineTaskDetail_FAILED || !strings.Contains(d.GetError().GetMessage(), "No dataflow job was found when running the python file.")) {
		t.Errorf("python-missing-input = %v %v", d.GetState(), d.GetError())
	}
	want := "Dataflow service returned HTTP status 400 from POST: https://dataflow.googleapis.com/v1b3/projects/" + project +
		"/locations/us-central1/flexTemplates:launch. Status: INVALID_ARGUMENT, Message: "
	if d := gcpcTask(t, bad, "flex-missing-spec"); d != nil &&
		(d.GetState() != aiplatformpb.PipelineTaskDetail_FAILED || !strings.Contains(d.GetError().GetMessage(), want)) {
		t.Errorf("flex-missing-spec = %v %v, want an error with %q", d.GetState(), d.GetError(), want)
	}
}

// covers: google.cloud.aiplatform.v1.PipelineService/CancelPipelineJob, google.dataflow.v1beta3.JobsV1Beta3/UpdateJob
//
// TestPythonDataflowPipelineComponentsCancel (#2362): a pipeline whose
// DataflowPythonJobOp launches a streaming Beam job (Pub/Sub to Pub/Sub)
// and whose WaitGcpResourcesOp waits for it is cancelled with
// PipelineJob.cancel() while it waits: the run ends CANCELLED, the wait
// task CANCELLED, and the Dataflow job, which runs until something stops
// it, is CANCELLED, as GCPC's wait launcher cancels it.
func TestPythonDataflowPipelineComponentsCancel(t *testing.T) {
	h, _, c := dataflowEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	defer cancel()
	sc := storageClient(t, h)
	ps := pubsubClient(t, h)
	project := h.Project()
	bucket := fmt.Sprintf("%s-gcpc-df-cancel-%d", project, time.Now().UnixNano()%1e6)
	port, creds := gcpcDataflowSetup(t, ctx, h, sc, bucket)
	suffix := fmt.Sprint(time.Now().UnixNano() % 1e6)
	in, out := fmt.Sprintf("projects/%s/topics/gcpc-in-%s", project, suffix), fmt.Sprintf("projects/%s/topics/gcpc-out-%s", project, suffix)
	sub := fmt.Sprintf("projects/%s/subscriptions/gcpc-in-%s", project, suffix)
	for _, topic := range []string{in, out} {
		if _, err := ps.TopicAdminClient.CreateTopic(ctx, &pubsubpb.Topic{Name: topic}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := ps.SubscriptionAdminClient.CreateSubscription(ctx, &pubsubpb.Subscription{Name: sub, Topic: in}); err != nil {
		t.Fatal(err)
	}
	g := "gs://" + bucket
	res := runGCPCDataflow(t, ctx, h, port, creds, "CB_MODE=cancel", "CB_PIPELINE_ROOT="+g+"/root", "CB_MODULE="+g+"/main.py",
		"CB_TEMP="+g+"/tmp", "CB_SUBSCRIPTION="+sub, "CB_TOPIC="+out)
	run := pipelineJobOf(t, "cancel", res["cancel"])
	var resources string
	_ = json.Unmarshal(res["resources"], &resources)
	if run.GetState() != aiplatformpb.PipelineState_PIPELINE_STATE_CANCELLED {
		t.Errorf("the run = %v %v, want CANCELLED", run.GetState(), run.GetError())
	}
	if d := gcpcTask(t, run, "wait-streaming"); d != nil && d.GetState() != aiplatformpb.PipelineTaskDetail_CANCELLED {
		t.Errorf("wait-streaming = %v %v, want CANCELLED", d.GetState(), d.GetError())
	}
	id := dataflowJobOfTask(t, gcpcTask(t, run, "python-streaming"), project)
	if id == "" || !strings.Contains(resources, id) {
		t.Fatalf("the launch's gcp_resources = %q", resources)
	}
	j := waitDataflowJob(t, ctx, c, project, id, dataflowpb.JobState_JOB_STATE_CANCELLED, dataflowpb.JobState_JOB_STATE_FAILED, dataflowpb.JobState_JOB_STATE_DONE)
	if j.GetCurrentState() != dataflowpb.JobState_JOB_STATE_CANCELLED || j.GetType() != dataflowpb.JobType_JOB_TYPE_STREAMING {
		t.Errorf("the Dataflow job is %v (%v), want a CANCELLED streaming job:\n%s", j.GetCurrentState(), j.GetType(), jobMessages(t, ctx, c, project, id))
	}
}
