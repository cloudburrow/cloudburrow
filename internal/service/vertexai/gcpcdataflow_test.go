package vertexai

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
	"google.golang.org/protobuf/types/known/structpb"
)

// gcpcDataflowIR is testdata/gcpc_dataflow_2362.json: testdata/gcpcpy/
// dataflow.py's batch pipeline as kfp 2.18.2 compiles it with GCPC 2.23.0
// (DataflowPythonJobOp and DataflowFlexTemplateJobOp, each waited for by a
// WaitGcpResourcesOp), its descriptions removed; its Cloud Storage paths
// are gs://b/....
func gcpcDataflowIR(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "gcpc_dataflow_2362.json"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// dataflowRunner is a fakePipelineRunner with a fake Dataflow: a program's
// run prints the console URL of job "py-1", a Flex Template launch makes
// job "flex-1", and each job's state is states[id] (JOB_STATE_DONE when
// unset); jobs.update records the state asked for.
type dataflowRunner struct {
	*fakePipelineRunner
	mu       sync.Mutex
	programs []DataflowPython
	files    map[string]string
	calls    []string
	bodies   []string
	states   map[string]string
	noJob    bool
	pipFails bool
}

func (r *dataflowRunner) RunDataflowPython(_ context.Context, p DataflowPython, line func(string) bool) error {
	r.mu.Lock()
	r.programs = append(r.programs, p)
	_ = filepath.Walk(p.Files, func(path string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			b, _ := os.ReadFile(path)
			rel, _ := filepath.Rel(p.Files, path)
			r.files["/gcpc/"+filepath.ToSlash(rel)] = string(b)
		}
		return nil
	})
	noJob, pip := r.noJob, r.pipFails
	r.mu.Unlock()
	if pip && p.Requirements != "" {
		return &DataflowRequirementsError{Status: 1}
	}
	if line("INFO:apache_beam.runners.dataflow.dataflow_runner:Pipeline has additional dependencies to be installed in SDK worker container") {
		return nil
	}
	if noJob {
		line("Traceback (most recent call last):")
		return nil
	}
	line("INFO:apache_beam.runners.dataflow.internal.apiclient:To access the Dataflow monitoring console, please navigate to " +
		"https://console.cloud.google.com/dataflow/jobs/us-central1/py-1?project=p")
	return nil
}

func (r *dataflowRunner) DataflowREST(_ context.Context, method, path string, body []byte) (int, []byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, method+" "+path)
	r.bodies = append(r.bodies, string(body))
	switch {
	case method == "POST" && strings.HasSuffix(path, "/flexTemplates:launch"):
		var req map[string]any
		_ = json.Unmarshal(body, &req)
		lp, _ := req["launch_parameter"].(map[string]any)
		if strings.Contains(lp["container_spec_gcs_path"].(string), "missing") {
			return 400, []byte(`{"error": {"code": 400, "message": "(gs://b/missing.json): Unable to open template file: gs://b/missing.json.", "status": "INVALID_ARGUMENT"}}`), nil
		}
		return 200, []byte(`{"job": {"id": "flex-1", "projectId": "p", "location": "us-central1", "name": "` + lp["job_name"].(string) + `"}}`), nil
	case strings.Contains(path, "/jobs/"):
		id := path[strings.LastIndex(path, "/")+1:]
		if id == "gone" {
			return 404, []byte(`{"error": {"code": 404, "message": "(abc): Job gone not found.", "status": "NOT_FOUND"}}`), nil
		}
		if method == "PUT" {
			var j map[string]any
			_ = json.Unmarshal(body, &j)
			r.states[id] = "JOB_STATE_CANCELLED"
			return 200, body, nil
		}
		st := r.states[id]
		if st == "" {
			st = "JOB_STATE_DONE"
		}
		return 200, []byte(`{"id": "` + id + `", "projectId": "p", "location": "us-central1", "currentState": "` + st + `"}`), nil
	}
	return 404, []byte(`{"error": {"code": 404, "message": "not found", "status": "NOT_FOUND"}}`), nil
}

func newDataflowServer(t *testing.T) (*pipelineService, *dataflowRunner) {
	t.Helper()
	s, base := newPipelineServer(t)
	base.objects["b/main.py"] = []byte("print('main')")
	r := &dataflowRunner{fakePipelineRunner: base, files: map[string]string{}, states: map[string]string{}}
	s.SetPipelineRunner(r)
	old := gcpcWaitPoll
	gcpcWaitPoll = 20 * time.Millisecond
	t.Cleanup(func() { gcpcWaitPoll = old })
	return &pipelineService{s: s}, r
}

func runSpec(t *testing.T, p *pipelineService, spec string) (*aiplatformpb.PipelineJob, map[string]*aiplatformpb.PipelineTaskDetail) {
	t.Helper()
	j, err := p.CreatePipelineJob(context.Background(), &aiplatformpb.CreatePipelineJobRequest{Parent: "projects/p/locations/us-central1",
		PipelineJob: &aiplatformpb.PipelineJob{PipelineSpec: testSpec(t, spec),
			RuntimeConfig: &aiplatformpb.PipelineJob_RuntimeConfig{GcsOutputDirectory: "gs://root/runs",
				ParameterValues: map[string]*structpb.Value{"project": structpb.NewStringValue("p")}}}})
	if err != nil {
		t.Fatal(err)
	}
	done := waitPipeline(t, p, j.GetName())
	d := map[string]*aiplatformpb.PipelineTaskDetail{}
	for _, x := range done.GetJobDetail().GetTaskDetails() {
		d[x.GetTaskName()] = x
	}
	return done, d
}

func gcpOut(d *aiplatformpb.PipelineTaskDetail) string {
	return d.GetExecution().GetMetadata().GetFields()["output:gcp_resources"].GetStringValue()
}

// TestGCPCDataflowLaunchers (#2362): GCPC's DataflowPythonJobOp runs its
// staged program with the DataflowRunner's options and names the job its
// output printed; DataflowFlexTemplateJobOp POSTs flexTemplates:launch with
// the payload's empty fields removed; WaitGcpResourcesOp waits for each to
// be JOB_STATE_DONE and passes gcp_resources on.
func TestGCPCDataflowLaunchers(t *testing.T) {
	p, r := newDataflowServer(t)
	done, d := runSpec(t, p, gcpcDataflowIR(t))
	if done.GetState() != aiplatformpb.PipelineState_PIPELINE_STATE_SUCCEEDED {
		t.Fatalf("job = %v %v", done.GetState(), done.GetError())
	}
	want := `"resourceUri": "https://dataflow.googleapis.com/v1b3/projects/p/locations/us-central1/jobs/py-1"`
	if res := gcpOut(d["python-job"]); !strings.Contains(res, `"resourceType": "DataflowJob"`) || !strings.Contains(res, want) {
		t.Errorf("python-job's gcp_resources = %s", res)
	}
	if res := gcpOut(d["flex-job"]); !strings.Contains(res, "https://dataflow.googleapis.com/v1b3/projects/p/locations/us-central1/jobs/flex-1") {
		t.Errorf("flex-job's gcp_resources = %s", res)
	}
	if res := gcpOut(d["wait-python"]); res != gcpOut(d["python-job"]) {
		t.Errorf("wait-python's gcp_resources = %s, want its input %s", res, gcpOut(d["python-job"]))
	}
	if len(r.programs) != 1 {
		t.Fatalf("programs run = %v", r.programs)
	}
	// The run's billing ID label: on the job, and given to each launch as
	// GCPC's launchers give it (#2362).
	billing := done.GetLabels()[PipelineBillingLabel]
	if !regexp.MustCompile(`^[1-9][0-9]{18}$`).MatchString(billing) {
		t.Fatalf("the run's %s label = %q, want a 19-digit ID", PipelineBillingLabel, billing)
	}
	cmd := strings.Join(r.programs[0].Command, " ")
	if cmd != "python3 -u /gcpc/s1/main.py --runner DataflowRunner --project p --region us-central1 --temp_location gs://b/tmp "+
		"--labels "+PipelineBillingLabel+"="+billing+" --input gs://b/in.txt --output gs://b/py" {
		t.Errorf("the program's command = %s", cmd)
	}
	if r.files["/gcpc/s1/main.py"] != "print('main')" {
		t.Errorf("the staged files = %v", r.files)
	}
	var launch map[string]any
	for i, c := range r.calls {
		if strings.HasSuffix(c, "flexTemplates:launch") {
			if c != "POST /v1b3/projects/p/locations/us-central1/flexTemplates:launch" {
				t.Errorf("the launch = %s", c)
			}
			_ = json.Unmarshal([]byte(r.bodies[i]), &launch)
		}
	}
	b, _ := json.Marshal(launch)
	if string(b) != `{"launch_parameter":{"container_spec_gcs_path":"gs://b/spec.json","environment":{"additional_user_labels":{"`+PipelineBillingLabel+`":"`+billing+`"},"max_workers":2,"temp_location":"gs://b/tmp"},`+
		`"job_name":"cb-gcpc-flex","parameters":{"input":"gs://b/in.txt","output":"gs://b/flex"}}}` {
		t.Errorf("the launch's body = %s", b)
	}
}

// TestGCPCDataflowErrors (#2362): each launcher's error is GCPC's text.
func TestGCPCDataflowErrors(t *testing.T) {
	ir := gcpcDataflowIR(t)
	t.Run("job failed", func(t *testing.T) {
		p, r := newDataflowServer(t)
		r.states["py-1"] = "JOB_STATE_FAILED"
		done, d := runSpec(t, p, ir)
		if done.GetState() != aiplatformpb.PipelineState_PIPELINE_STATE_FAILED {
			t.Fatalf("job = %v", done.GetState())
		}
		if msg := d["wait-python"].GetError().GetMessage(); !strings.Contains(msg, "Job py-1 failed with error state: JOB_STATE_FAILED.") {
			t.Errorf("wait-python's error = %q", msg)
		}
	})
	t.Run("no job", func(t *testing.T) {
		p, r := newDataflowServer(t)
		r.noJob = true
		_, d := runSpec(t, p, ir)
		if msg := d["python-job"].GetError().GetMessage(); !strings.Contains(msg, "No dataflow job was found when running the python file.") {
			t.Errorf("python-job's error = %q", msg)
		}
	})
	t.Run("missing module", func(t *testing.T) {
		p, _ := newDataflowServer(t)
		_, d := runSpec(t, p, strings.ReplaceAll(ir, "gs://b/main.py", "gs://b/nope.py"))
		if msg := d["python-job"].GetError().GetMessage(); !strings.Contains(msg, "404 GET https://storage.googleapis.com/download/storage/v1/b/b/o/nope.py?alt=media: No such object: b/nope.py") {
			t.Errorf("python-job's error = %q", msg)
		}
	})
	t.Run("bad module path", func(t *testing.T) {
		p, _ := newDataflowServer(t)
		_, d := runSpec(t, p, strings.ReplaceAll(ir, "gs://b/main.py", "/local/main.py"))
		if msg := d["python-job"].GetError().GetMessage(); !strings.Contains(msg, "Path /local/main.py is invalid blob path.") {
			t.Errorf("python-job's error = %q", msg)
		}
	})
	t.Run("launch refused", func(t *testing.T) {
		p, _ := newDataflowServer(t)
		_, d := runSpec(t, p, strings.ReplaceAll(ir, "gs://b/spec.json", "gs://b/missing.json"))
		want := "Dataflow service returned HTTP status 400 from POST: https://dataflow.googleapis.com/v1b3/projects/p/locations/us-central1/flexTemplates:launch. " +
			"Status: INVALID_ARGUMENT, Message: (gs://b/missing.json): Unable to open template file: gs://b/missing.json."
		if msg := d["flex-job"].GetError().GetMessage(); !strings.Contains(msg, want) {
			t.Errorf("flex-job's error = %q", msg)
		}
	})
}

// TestGCPCWaitPayloads (#2362): WaitGcpResourcesOp refuses a payload that
// is not one DataflowJob with GCPC's texts, and a job it cannot read with
// googleapiclient's HttpError.
func TestGCPCWaitPayloads(t *testing.T) {
	for _, c := range []struct{ payload, want string }{
		{`{"resources": []}`, `Invalid payload: {"resources": []}. Wait component support waiting on only one resource at this moment.`},
		{`{"resources": [{"resourceType": "CustomJob", "resourceUri": "x"}]}`, "Wait component only support waiting on Dataflow job at this moment."},
		{`{"resources": [{"resourceType": "DataflowJob", "resourceUri": "https://example.com/j"}]}`,
			"Invalid dataflow resource URI: https://example.com/j. Expect: https://dataflow.googleapis.com/v1b3/projects/[project_id]/locations/[location]/jobs/[job_id]."},
		{`{"resources": [{"resourceType": "DataflowJob", "resourceUri": "https://dataflow.googleapis.com/v1b3/projects/p/locations/us-central1/jobs/gone"}]}`,
			`<HttpError 404 when requesting https://dataflow.googleapis.com/v1b3/projects/p/locations/us-central1/jobs/gone?alt=json returned "(abc): Job gone not found."`},
	} {
		p, _ := newDataflowServer(t)
		// The python job's wait takes the payload as a constant.
		q, _ := json.Marshal(c.payload)
		ir := strings.Replace(gcpcDataflowIR(t), `"gcp_resources":{"taskOutputParameter":{"outputParameterKey":"gcp_resources","producerTask":"dataflow-python"}}`,
			`"gcp_resources":{"runtimeValue":{"constant":`+string(q)+`}}`, 1)
		_, d := runSpec(t, p, ir)
		if msg := d["wait-python"].GetError().GetMessage(); !strings.Contains(msg, c.want) {
			t.Errorf("payload %s: error %q, want %q", c.payload, msg, c.want)
		}
	}
}

// TestGCPCWaitCancelsTheJob (#2362): a cancelled pipeline job cancels the
// Dataflow job WaitGcpResourcesOp waits for (jobs.update, requestedState
// JOB_STATE_CANCELLED), and the task is CANCELLED.
func TestGCPCWaitCancelsTheJob(t *testing.T) {
	p, r := newDataflowServer(t)
	r.mu.Lock()
	r.states["py-1"] = "JOB_STATE_RUNNING"
	r.states["flex-1"] = "JOB_STATE_RUNNING"
	r.mu.Unlock()
	ctx := context.Background()
	j, err := p.CreatePipelineJob(ctx, &aiplatformpb.CreatePipelineJobRequest{Parent: "projects/p/locations/us-central1",
		PipelineJob: &aiplatformpb.PipelineJob{PipelineSpec: testSpec(t, gcpcDataflowIR(t)),
			RuntimeConfig: &aiplatformpb.PipelineJob_RuntimeConfig{GcsOutputDirectory: "gs://root/runs",
				ParameterValues: map[string]*structpb.Value{"project": structpb.NewStringValue("p")}}}})
	if err != nil {
		t.Fatal(err)
	}
	// Both waits are polling their job before the cancel: the Flex
	// Template's launch and its wait can trail the Python job's under the
	// race detector, and a job no wait has started on is not cancelled.
	for deadline := time.Now().Add(10 * time.Second); ; {
		r.mu.Lock()
		polls := map[string]int{}
		for _, c := range r.calls {
			if id, ok := strings.CutPrefix(c, "GET /v1b3/projects/p/locations/us-central1/jobs/"); ok {
				polls[id]++
			}
		}
		r.mu.Unlock()
		if polls["py-1"] >= 2 && polls["flex-1"] >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the waits never polled both jobs: %v", polls)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := p.CancelPipelineJob(ctx, &aiplatformpb.CancelPipelineJobRequest{Name: j.GetName()}); err != nil {
		t.Fatal(err)
	}
	done := waitPipeline(t, p, j.GetName())
	if done.GetState() != aiplatformpb.PipelineState_PIPELINE_STATE_CANCELLED {
		t.Errorf("job = %v", done.GetState())
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.states["py-1"] != "JOB_STATE_CANCELLED" || r.states["flex-1"] != "JOB_STATE_CANCELLED" {
		t.Errorf("the Dataflow jobs = %v, want both cancelled", r.states)
	}
	for i, c := range r.calls {
		if strings.HasPrefix(c, "PUT ") && !strings.Contains(r.bodies[i], `"requestedState":"JOB_STATE_CANCELLED"`) {
			t.Errorf("%s sent %s", c, r.bodies[i])
		}
	}
	for _, x := range done.GetJobDetail().GetTaskDetails() {
		if strings.HasPrefix(x.GetTaskName(), "wait-") && x.GetState() != aiplatformpb.PipelineTaskDetail_CANCELLED {
			t.Errorf("%s = %v", x.GetTaskName(), x.GetState())
		}
	}
}

// TestGCPCSystemLabels (#2362): a user's label of the billing key loses to
// the run's on the PipelineJob (the key is reserved) and wins in a Flex
// Template's additional_user_labels (attach_system_labels keeps the
// payload's); each user container reads the run's system labels from
// VERTEX_AI_PIPELINES_RUN_LABELS.
func TestGCPCSystemLabels(t *testing.T) {
	g := &gcpcRun{r: &pipelineRun{labels: map[string]string{PipelineBillingLabel: "1234567890123456789", "team": "x"}},
		args: map[string]string{"type": "DataflowJob", "payload": `{"launch_parameter": {"container_spec_gcs_path": "gs://b/s.json", "job_name": "j",
			"environment": {"additional_user_labels": {"` + PipelineBillingLabel + `": "mine", "env": "dev"}}}}`}}
	r := &dataflowRunner{fakePipelineRunner: &fakePipelineRunner{}, files: map[string]string{}, states: map[string]string{}}
	g.r.runner = r
	if err := g.dataflowFlexTemplate(context.Background(), "p", "us-central1"); err != nil && !strings.Contains(err.Error(), "gcp_resources") {
		t.Fatal(err)
	}
	if len(r.bodies) != 1 || !strings.Contains(r.bodies[0], `"additional_user_labels":{"env":"dev","`+PipelineBillingLabel+`":"mine"}`) {
		t.Errorf("the launch = %v", r.bodies)
	}
	if got := g.r.systemLabels(); len(got) != 1 || got[PipelineBillingLabel] != "1234567890123456789" {
		t.Errorf("systemLabels = %v, want the billing ID only", got)
	}

	p, _ := newPipelineServer(t)
	j, err := (&pipelineService{s: p}).CreatePipelineJob(context.Background(), &aiplatformpb.CreatePipelineJobRequest{Parent: "projects/p/locations/us-central1",
		PipelineJob: &aiplatformpb.PipelineJob{PipelineSpec: testSpec(t, gcpcDataflowIR(t)), Labels: map[string]string{PipelineBillingLabel: "mine"},
			RuntimeConfig: &aiplatformpb.PipelineJob_RuntimeConfig{GcsOutputDirectory: "gs://root/runs",
				ParameterValues: map[string]*structpb.Value{"project": structpb.NewStringValue("p")}}}})
	if err != nil {
		t.Fatal(err)
	}
	if id := j.GetLabels()[PipelineBillingLabel]; id == "mine" || len(id) != 19 {
		t.Errorf("the created job's billing label = %q, want the run's own ID", id)
	}
}

// TestPythonIndexHosts: the Artifact Registry Python hosts a staged
// requirements file names, as an index option or a requirement's URL.
func TestPythonIndexHosts(t *testing.T) {
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, "s1"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "s1", "requirements.txt"), []byte("--index-url https://us-central1-python.pkg.dev/p/r/simple/\n"+
		"--extra-index-url=https://EUROPE-WEST1-python.pkg.dev/p/r2/simple\nfoo==1\nbar @ https://us-python.pkg.dev/p/r/bar/bar-1.whl\n"+
		"# https://us-docker.pkg.dev/p/r is not an index\n"), 0o644)
	got := pythonIndexHosts(dir, []string{"/gcpc/s1/requirements.txt", "/gcpc/s9/none.txt"})
	want := []string{"europe-west1-python.pkg.dev", "us-central1-python.pkg.dev", "us-python.pkg.dev"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("pythonIndexHosts = %v, want %v", got, want)
	}
}
