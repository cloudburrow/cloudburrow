package vertexai

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
	"google.golang.org/protobuf/types/known/structpb"
)

// gcpcOpsIR is testdata/gcpc_MODE_2362.json: testdata/gcpcpy/gcpcops.py's
// pipeline of that mode as kfp 2.18.2 compiles it with GCPC 2.23.0
// (CB_COMPILE_ONLY, in the gcpcpy image with no network), its
// descriptions removed; bucket b, project p, the model fixture, the
// uploaded model projects/p/locations/us-central1/models/m1@1 and the
// endpoint .../endpoints/e1.
func gcpcOpsIR(t *testing.T, mode string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "gcpc_"+mode+"_2362.json"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// googleAPIsRunner is a fakePipelineRunner with a fake Agent Platform and
// Dataproc REST API (GoogleREST): calls are recorded with their bodies;
// operations end on their first GET unless the create answered done.
type googleAPIsRunner struct {
	*fakePipelineRunner
	mu       sync.Mutex
	calls    []string
	bodies   map[string]string
	posts    []string          // every POST, "URL BODY"
	datasets map[string]string // name -> metadata schema
	opErr    map[string]bool   // operation names whose GET ends in an error
}

const gcpcTestPrefix = "https://us-central1-aiplatform.googleapis.com/v1/"

func (r *googleAPIsRunner) GoogleREST(_ context.Context, method, url string, body []byte) (int, []byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	call := method + " " + url
	r.calls = append(r.calls, call)
	r.bodies[call] = string(body)
	if method == "POST" {
		r.posts = append(r.posts, url+" "+string(body))
	}
	notFound := func(what string) (int, []byte, error) {
		return 404, []byte(`{"error": {"code": 404, "message": "` + what + ` not found.", "status": "NOT_FOUND"}}`), nil
	}
	op := func(name string, done bool, extra string) (int, []byte, error) {
		s := `{"name": "` + name + `"`
		if done {
			s += `, "done": true`
		}
		return 200, []byte(s + extra + "}"), nil
	}
	if p, ok := strings.CutPrefix(url, "https://dataproc.googleapis.com/v1/"); ok {
		switch {
		case method == "POST" && strings.Contains(p, "/batches/?batchId="):
			id := p[strings.Index(p, "=")+1:]
			return op("projects/p/regions/us-central1/operations/op-"+id, false,
				`, "metadata": {"@type": "type.googleapis.com/google.cloud.dataproc.v1.BatchOperationMetadata", "batch": "projects/p/locations/us-central1/batches/`+id+`"}`)
		case method == "GET" && strings.Contains(p, "/operations/"):
			if r.opErr[p] {
				return op(p, true, `, "error": {"code": 9, "message": "Batch failed: exit 1"}`)
			}
			return op(p, true, `, "response": {}`)
		}
		return notFound(p)
	}
	p, ok := strings.CutPrefix(url, gcpcTestPrefix)
	if !ok {
		return 0, nil, fmt.Errorf("unexpected URL %s", url)
	}
	switch {
	case method == "GET" && strings.Contains(p, "/operations/"):
		switch {
		case strings.Contains(p, "/models:upload/"):
			return op(p, true, `, "response": {"model": "projects/p/locations/us-central1/models/m1", "modelVersionId": "1"}`)
		case strings.Contains(p, "/datasets/"):
			return op(p, true, `, "response": {}`)
		}
		return op(p, true, `, "response": {}`)
	case method == "POST" && strings.HasSuffix(p, "/endpoints"):
		return op(p+"/e1/operations/1", true, `, "response": {"name": "projects/p/locations/us-central1/endpoints/e1"}`)
	case method == "POST" && strings.HasSuffix(p, "/models:upload"):
		return op(p+"/operations/2", false, "")
	case method == "POST" && strings.HasSuffix(p, ":export") && strings.Contains(p, "/models/"):
		return op(strings.TrimSuffix(p, ":export")+"/operations/3", true,
			`, "metadata": {"genericMetadata": {}, "outputInfo": {"artifactOutputUri": "gs://b/export/model-m1/custom-trained/2026"}}, "response": {}`)
	case method == "POST" && strings.HasSuffix(p, ":deployModel"):
		return op(strings.TrimSuffix(p, ":deployModel")+"/operations/4", false, "")
	case method == "GET" && strings.HasSuffix(p, "/endpoints/e1"):
		return 200, []byte(`{"name": "projects/p/locations/us-central1/endpoints/e1", "deployedModels": [` +
			`{"id": "d0", "model": "projects/p/locations/us-central1/models/m0", "modelVersionId": "1"},` +
			`{"id": "d1", "model": "projects/p/locations/us-central1/models/m1", "modelVersionId": "1"}]}`), nil
	case method == "POST" && strings.HasSuffix(p, ":undeployModel"):
		return op(strings.TrimSuffix(p, ":undeployModel")+"/operations/5", true, `, "response": {}`)
	case method == "DELETE" && strings.HasSuffix(p, "/models/cb-missing"):
		return notFound("Model " + p)
	case method == "DELETE":
		return op(p+"/operations/6", true, `, "response": {}`)
	case method == "GET" && strings.HasSuffix(p, "/models/fixture"):
		return 200, []byte(`{"name": "projects/p/locations/us-central1/models/fixture", "versionId": "3"}`), nil
	case method == "GET" && strings.Contains(p, "/models/"):
		return notFound("The Model " + p)
	case method == "POST" && strings.HasSuffix(p, "/datasets"):
		var ds map[string]any
		_ = json.Unmarshal(body, &ds)
		name := fmt.Sprintf("%s/%d", p, len(r.datasets)+1)
		r.datasets[name], _ = ds["metadataSchemaUri"].(string)
		return op(name+"/operations/7", true, `, "response": {"name": "`+name+`"}`)
	case method == "GET" && strings.Contains(p, "/datasets/"):
		if s, ok := r.datasets[p]; ok {
			return 200, []byte(`{"name": "` + p + `", "metadataSchemaUri": "` + s + `"}`), nil
		}
		return notFound("Dataset " + p)
	case method == "POST" && strings.HasSuffix(p, ":import"):
		return op(strings.TrimSuffix(p, ":import")+"/operations/8", false, "")
	case method == "POST" && strings.HasSuffix(p, ":export"):
		name := strings.TrimSuffix(p, ":export")
		if strings.HasSuffix(r.datasets[name], "/tabular_1.0.0.yaml") {
			return 400, []byte(`{"error": {"code": 400, "message": "ExportData exports a dataset's data items.", "status": "FAILED_PRECONDITION"}}`), nil
		}
		return op(name+"/operations/9", true, `, "response": {"exportedFiles": ["gs://b/export/`+name[strings.LastIndex(name, "/")+1:]+`/data.jsonl"]}`)
	}
	return notFound(p)
}

// gcpcMail is an AlertNotifier that keeps the emails sent.
type gcpcMail struct {
	mu   sync.Mutex
	sent []string
}

func (m *gcpcMail) NotifyChannels(context.Context, string, []string, []byte, string, string) []AlertDelivery {
	return nil
}

func (m *gcpcMail) SendEmail(_ context.Context, project, kind, from string, to []string, subject, body string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sent = append(m.sent, strings.Join([]string{project, kind, from, strings.Join(to, ","), subject, body}, "\n"))
}

func newGoogleAPIsServer(t *testing.T) (*pipelineService, *googleAPIsRunner, *gcpcMail) {
	t.Helper()
	s, base := newPipelineServer(t)
	r := &googleAPIsRunner{fakePipelineRunner: base, bodies: map[string]string{}, datasets: map[string]string{}, opErr: map[string]bool{}}
	s.SetPipelineRunner(r)
	mail := &gcpcMail{}
	s.SetAlertNotifier(mail)
	s.SetConsoleBase("http://localhost:29090/")
	oldLRO, oldSDK := gcpcLROPoll, gcpcSDKPoll
	gcpcLROPoll, gcpcSDKPoll = 20*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { gcpcLROPoll, gcpcSDKPoll = oldLRO, oldSDK })
	return &pipelineService{s: s}, r, mail
}

func runOps(t *testing.T, p *pipelineService, mode string, withProject bool) (*aiplatformpb.PipelineJob, map[string]*aiplatformpb.PipelineTaskDetail) {
	t.Helper()
	params := map[string]*structpb.Value{}
	if withProject {
		params["project"] = structpb.NewStringValue("p")
	}
	j, err := p.CreatePipelineJob(context.Background(), &aiplatformpb.CreatePipelineJobRequest{Parent: "projects/p/locations/us-central1",
		PipelineJob: &aiplatformpb.PipelineJob{PipelineSpec: testSpec(t, gcpcOpsIR(t, mode)),
			RuntimeConfig: &aiplatformpb.PipelineJob_RuntimeConfig{GcsOutputDirectory: "gs://root/runs", ParameterValues: params}}})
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

func outArtifact(d *aiplatformpb.PipelineTaskDetail, key string) (string, map[string]any) {
	if d == nil {
		return "", nil
	}
	a := d.GetOutputs()[key].GetArtifacts()
	if len(a) == 0 {
		return "", nil
	}
	return a[0].GetUri(), a[0].GetMetadata().AsMap()
}

func (r *googleAPIsRunner) body(t *testing.T, call string) map[string]any {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	var m map[string]any
	if err := json.Unmarshal([]byte(r.bodies[call]), &m); err != nil {
		t.Errorf("%s's body %q: %v", call, r.bodies[call], err)
	}
	return m
}

func jsonText(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// TestGCPCRegistryLaunchers (#2362): GCPC's ModelUploadOp, ModelExportOp,
// EndpointCreateOp, ModelDeployOp and ModelGetOp make the requests their
// launchers make (the system labels attached, the unmanaged container
// model's spec snake_cased, empty fields removed), poll the operations,
// and write their outputs (ModelDeployOp's payload has no
// deployed_model_display_name: GCPC 2.23.0's component does not put it in);
// the exit handler's VertexNotificationEmailOp mails its recipient the
// run's final state.
func TestGCPCRegistryLaunchers(t *testing.T) {
	p, r, mail := newGoogleAPIsServer(t)
	done, d := runOps(t, p, "registry", true)
	if done.GetState() != aiplatformpb.PipelineState_PIPELINE_STATE_SUCCEEDED {
		for n, x := range d {
			t.Logf("%s: %v %v", n, x.GetState(), x.GetError())
		}
		t.Fatalf("job = %v %v", done.GetState(), done.GetError())
	}
	billing := done.GetLabels()[PipelineBillingLabel]
	up := r.body(t, "POST "+gcpcTestPrefix+"projects/p/locations/us-central1/models:upload")
	want := `{"model":{"artifact_uri":"gs://b/model","container_spec":{"health_route":"/v1/models/linear","image_uri":"us-central1-docker.pkg.dev/p/r/server:1",` +
		`"ports":[{"container_port":7080}],"predict_route":"/v1/models/linear:predict"},"display_name":"cb-gcpc-model",` +
		`"labels":{"team":"compat","` + PipelineBillingLabel + `":"` + billing + `"},"pipeline_job":"projects/p/locations/us-central1/pipelineJobs/UUID"}}`
	// pipeline_job is the run's {{$.pipeline_job_uuid}}.
	if got := regexp.MustCompile(`pipelineJobs/[0-9a-f-]{36}"`).ReplaceAllString(jsonText(up), `pipelineJobs/UUID"`); got != want {
		t.Errorf("the upload's body =\n%s\nwant\n%s", got, want)
	}
	if uri, md := outArtifact(d["upload"], "model"); uri != gcpcTestPrefix+"projects/p/locations/us-central1/models/m1@1" ||
		md["resourceName"] != "projects/p/locations/us-central1/models/m1@1" {
		t.Errorf("upload's model = %s %v", uri, md)
	}
	if res := gcpOut(d["upload"]); !strings.Contains(res, `"resourceType": "VertexLro"`) ||
		!strings.Contains(res, gcpcTestPrefix+"projects/p/locations/us-central1/models:upload/operations/2") {
		t.Errorf("upload's gcp_resources = %s", res)
	}
	ep := r.body(t, "POST "+gcpcTestPrefix+"projects/p/locations/us-central1/endpoints")
	if got := jsonText(ep); got != `{"display_name":"cb-gcpc-endpoint","labels":{"team":"compat","`+PipelineBillingLabel+`":"`+billing+`"}}` {
		t.Errorf("the endpoint's body = %s", got)
	}
	if uri, md := outArtifact(d["create-endpoint"], "endpoint"); uri != gcpcTestPrefix+"projects/p/locations/us-central1/endpoints/e1" ||
		md["resourceName"] != "projects/p/locations/us-central1/endpoints/e1" {
		t.Errorf("create-endpoint's endpoint = %s %v", uri, md)
	}
	dep := r.body(t, "POST "+gcpcTestPrefix+"projects/p/locations/us-central1/endpoints/e1:deployModel")
	if got := jsonText(dep); got != `{"deployed_model":{"dedicated_resources":{"machine_spec":{"machine_type":"n1-standard-2"},"max_replica_count":1,"min_replica_count":1},`+
		`"model":"projects/p/locations/us-central1/models/m1@1"},"endpoint":"projects/p/locations/us-central1/endpoints/e1","traffic_split":{"0":100}}` {
		t.Errorf("the deploy's body = %s", got)
	}
	exp := r.body(t, "POST "+gcpcTestPrefix+"projects/p/locations/us-central1/models/m1@1:export")
	if got := jsonText(exp); got != `{"name":"projects/p/locations/us-central1/models/m1@1","output_config":{"artifact_destination":{"output_uri_prefix":"gs://b/export"},"export_format_id":"custom-trained"}}` {
		t.Errorf("the export's body = %s", got)
	}
	if got := d["export"].GetExecution().GetMetadata().GetFields()["output:output_info"]; got.GetStructValue().GetFields()["artifactOutputUri"].GetStringValue() != "gs://b/export/model-m1/custom-trained/2026" {
		t.Errorf("export's output_info = %v", got)
	}
	if uri, md := outArtifact(d["get"], "model"); uri != gcpcTestPrefix+"projects/p/locations/us-central1/models/fixture@3" ||
		md["resourceName"] != "projects/p/locations/us-central1/models/fixture@3" {
		t.Errorf("get's model = %s %v", uri, md)
	}
	if len(mail.sent) != 1 {
		t.Fatalf("emails = %q", mail.sent)
	}
	wantMail := "p\npipelines\nnotify-noreply@google.com\nops@example.com\n" + `Vertex Pipelines job "cb-gcpc-registry" task "exit-handler-1"` + "\n" +
		"Hello Agent Platform Customer,\n\n" + `Vertex Pipelines job "cb-gcpc-registry" task "exit-handler-1" ended with the following state: SUCCEEDED.` + "\n\n" +
		"Additional details:\n- Project: p\n- Pipeline name: cb-gcpc-registry\n- Pipeline job ID: " + lastSegment(done.GetName()) + "\n- Start time: " +
		done.GetStartTime().AsTime().UTC().Format(time.RFC3339) + "\n\nTo view this pipeline job in Cloud Console, use the following link: " +
		"http://localhost:29090/agent-platform/pipelines/" + lastSegment(done.GetName()) + "?project=p&region=us-central1\n\nSincerely,\nThe Google Cloud AI Team"
	if mail.sent[0] != wantMail {
		t.Errorf("the email =\n%s\nwant\n%s", mail.sent[0], wantMail)
	}
}

// TestGCPCRegistryTeardownAndErrors (#2362): ModelUndeployOp finds the
// deployed model of the model's version and undeploys it by ID, then
// EndpointDeleteOp and ModelDeleteOp (of the model, its version dropped)
// delete; a missing model fails ModelDeleteOp and ModelGetOp with their
// launchers' texts, and the exit handler's email says FAILED.
func TestGCPCRegistryTeardownAndErrors(t *testing.T) {
	p, r, mail := newGoogleAPIsServer(t)
	done, _ := runOps(t, p, "teardown", false)
	if done.GetState() != aiplatformpb.PipelineState_PIPELINE_STATE_SUCCEEDED {
		t.Fatalf("teardown = %v %v", done.GetState(), done.GetError())
	}
	var vertexCalls []string
	for _, c := range r.calls {
		vertexCalls = append(vertexCalls, strings.Replace(c, gcpcTestPrefix, "", 1))
	}
	if got := strings.Join(vertexCalls, "\n"); got != "GET projects/p/locations/us-central1/endpoints/e1\n"+
		"POST projects/p/locations/us-central1/endpoints/e1:undeployModel\n"+
		"DELETE projects/p/locations/us-central1/endpoints/e1\n"+
		"DELETE projects/p/locations/us-central1/models/m1" {
		t.Errorf("the calls =\n%s", got)
	}
	if got := jsonText(r.body(t, "POST "+gcpcTestPrefix+"projects/p/locations/us-central1/endpoints/e1:undeployModel")); got != `{"deployed_model_id":"d1"}` {
		t.Errorf("the undeploy's body = %s", got)
	}

	done, d := runOps(t, p, "errors", true)
	if done.GetState() != aiplatformpb.PipelineState_PIPELINE_STATE_FAILED {
		t.Fatalf("errors = %v", done.GetState())
	}
	if got := d["delete-missing"].GetError().GetMessage(); !strings.Contains(got,
		"Failed to create the resource. Error: {'code': 404, 'message': 'Model projects/p/locations/us-central1/models/cb-missing not found.', 'status': 'NOT_FOUND'}") {
		t.Errorf("delete-missing's error = %q", got)
	}
	if got := d["get-missing"].GetError().GetMessage(); !strings.Contains(got, "404 The Model projects/p/locations/us-central1/models/cb-missing not found.") {
		t.Errorf("get-missing's error = %q", got)
	}
	if len(mail.sent) != 1 || !strings.Contains(mail.sent[0], `task "exit-handler-1" ended with the following state: FAILED.`) {
		t.Errorf("emails = %q", mail.sent)
	}
}

// TestGCPCDataprocLaunchers (#2362): each Dataproc batch launcher POSTs
// batches/?batchId= (its own ID, or TYPE-TIME-HEX) with the system labels
// and the payload's empty fields removed, names the operation and the
// batch in gcp_resources, and waits for the operation; one that ends with
// an error fails the task with the launcher's text.
func TestGCPCDataprocLaunchers(t *testing.T) {
	p, r, _ := newGoogleAPIsServer(t)
	r.opErr["projects/p/regions/us-central1/operations/op-cb-spark-1"] = true
	done, d := runOps(t, p, "dataproc", true)
	if done.GetState() != aiplatformpb.PipelineState_PIPELINE_STATE_FAILED {
		t.Fatalf("job = %v", done.GetState())
	}
	if got := d["spark"].GetError().GetMessage(); !strings.Contains(got, "Operation failed. Error: {'code': 9, 'message': 'Batch failed: exit 1'}") {
		t.Errorf("spark's error = %q", got)
	}
	billing := done.GetLabels()[PipelineBillingLabel]
	ids := map[string]string{}
	for _, c := range r.calls {
		if !strings.HasPrefix(c, "POST https://dataproc.googleapis.com/v1/projects/p/locations/us-central1/batches/?batchId=") {
			continue
		}
		b := r.body(t, c)
		id := c[strings.Index(c, "=")+1:]
		for k := range b {
			if strings.HasSuffix(k, "_batch") {
				ids[k] = id
			}
		}
		if jsonText(b["labels"]) != `{"team":"compat","`+PipelineBillingLabel+`":"`+billing+`"}` {
			t.Errorf("%s's labels = %v", c, b["labels"])
		}
	}
	if ids["spark_batch"] != "cb-spark-1" {
		t.Errorf("the batch IDs = %v", ids)
	}
	for k, typ := range map[string]string{"pyspark_batch": "dataprocpysparkbatch", "spark_sql_batch": "dataprocsparksqlbatch", "spark_r_batch": "dataprocsparkrbatch"} {
		if !regexp.MustCompile(`^` + typ + `-[0-9]{14}-[0-9a-f]{8}$`).MatchString(ids[k]) {
			t.Errorf("%s's batch ID = %q", k, ids[k])
		}
	}
	sql := r.body(t, "POST https://dataproc.googleapis.com/v1/projects/p/locations/us-central1/batches/?batchId="+ids["spark_sql_batch"])
	if jsonText(sql["spark_sql_batch"]) != `{"query_file_uri":"gs://b/q.sql","query_variables":{"n":"21"}}` || sql["runtime_config"] != nil {
		t.Errorf("the Spark SQL batch = %s", jsonText(sql))
	}
	res := gcpOut(d["pyspark"])
	if !strings.Contains(res, `"resourceUri": "https://dataproc.googleapis.com/v1/projects/p/regions/us-central1/operations/op-`+ids["pyspark_batch"]+`"`) ||
		!strings.Contains(res, `"resourceUri": "https://dataproc.googleapis.com/v1/projects/p/locations/us-central1/batches/`+ids["pyspark_batch"]+`"`) {
		t.Errorf("pyspark's gcp_resources = %s", res)
	}
}

// TestGCPCDatasetLaunchers (#2362): the dataset components create, import
// and export as the Vertex AI SDK does through remote_runner, and the
// SDK's own refusals are its texts.
func TestGCPCDatasetLaunchers(t *testing.T) {
	p, r, _ := newGoogleAPIsServer(t)
	done, d := runOps(t, p, "datasets", true)
	if done.GetState() != aiplatformpb.PipelineState_PIPELINE_STATE_SUCCEEDED {
		t.Fatalf("job = %v %v", done.GetState(), done.GetError())
	}
	billing := done.GetLabels()[PipelineBillingLabel]
	var creates []string
	for _, c := range r.posts {
		if b, ok := strings.CutPrefix(c, gcpcTestPrefix+"projects/p/locations/us-central1/datasets "); ok {
			var m map[string]any
			_ = json.Unmarshal([]byte(b), &m)
			creates = append(creates, jsonText(m))
		}
	}
	sort.Strings(creates)
	want := []string{
		`{"displayName":"cb-gcpc-images","labels":{"team":"compat","` + PipelineBillingLabel + `":"` + billing + `"},"metadataSchemaUri":"` + datasetSchemaPrefix + `image_1.0.0.yaml"}`,
		`{"displayName":"cb-gcpc-series","labels":{"` + PipelineBillingLabel + `":"` + billing + `"},"metadata":{"inputConfig":{"gcsSource":{"uri":["gs://b/series.csv"]}}},"metadataSchemaUri":"` + datasetSchemaPrefix + `time_series_1.0.0.yaml"}`,
		`{"displayName":"cb-gcpc-tabular","labels":{"` + PipelineBillingLabel + `":"` + billing + `"},"metadata":{"inputConfig":{"gcsSource":{"uri":["gs://b/tab.csv"]}}},"metadataSchemaUri":"` + datasetSchemaPrefix + `tabular_1.0.0.yaml"}`,
		`{"displayName":"cb-gcpc-text","labels":{"` + PipelineBillingLabel + `":"` + billing + `"},"metadataSchemaUri":"` + datasetSchemaPrefix + `text_1.0.0.yaml"}`,
		`{"displayName":"cb-gcpc-video","labels":{"` + PipelineBillingLabel + `":"` + billing + `"},"metadataSchemaUri":"` + datasetSchemaPrefix + `video_1.0.0.yaml"}`,
	}
	if strings.Join(creates, "\n") != strings.Join(want, "\n") {
		t.Errorf("the creates =\n%s\nwant\n%s", strings.Join(creates, "\n"), strings.Join(want, "\n"))
	}
	uri, md := outArtifact(d["images"], "dataset")
	name, _ := md["resourceName"].(string)
	if !strings.HasPrefix(name, "projects/p/locations/us-central1/datasets/") || uri != gcpcTestPrefix+name {
		t.Errorf("images' dataset = %s %v", uri, md)
	}
	if got := jsonText(r.body(t, "POST "+gcpcTestPrefix+name+":import")); got != `{"importConfigs":[{"gcsSource":{"uris":["gs://b/flowers.jsonl"]},`+
		`"importSchemaUri":"gs://google-cloud-aiplatform/schema/dataset/ioformat/image_classification_single_label_io_format_1.0.0.yaml"}]}` {
		t.Errorf("the image import = %s", got)
	}
	if uri, _ := outArtifact(d["export-images"], "exported_dataset"); uri != `["gs://b/export/`+lastSegment(name)+`/data.jsonl"]` {
		t.Errorf("export-images' exported_dataset = %s", uri)
	}
	if _, md := outArtifact(d["import-text"], "dataset"); !strings.HasPrefix(fmt.Sprint(md["resourceName"]), "projects/p/locations/us-central1/datasets/") {
		t.Errorf("import-text's dataset = %v", md)
	}

	done, d = runOps(t, p, "dataset_errors", true)
	if done.GetState() != aiplatformpb.PipelineState_PIPELINE_STATE_FAILED {
		t.Fatalf("dataset errors = %v", done.GetState())
	}
	if got := d["no-schema"].GetError().GetMessage(); !strings.Contains(got, "nontabular dataset requires both import_schema_uri and gcs_source for data import.") {
		t.Errorf("no-schema's error = %q", got)
	}
	if got := d["export-tabular"].GetError().GetMessage(); !strings.Contains(got, "400 ExportData exports a dataset's data items.") {
		t.Errorf("export-tabular's error = %q", got)
	}
}

// TestPyReprJSON: Python's repr of what json.loads makes.
func TestPyReprJSON(t *testing.T) {
	for in, want := range map[string]string{
		`{"code": 404, "message": "it's \"x\"", "status": "NOT_FOUND"}`: `{'code': 404, 'message': 'it\'s "x"', 'status': 'NOT_FOUND'}`,
		`{"b": [true, false, null, 1.5, 2e20, 1e-7, 3.0], "a": "x\ny"}`: `{'b': [True, False, None, 1.5, 2e+20, 1e-07, 3.0], 'a': 'x\ny'}`,
		`"don't"`: `"don't"`,
	} {
		if got := pyReprJSON([]byte(in)); got != want {
			t.Errorf("pyReprJSON(%s) = %s, want %s", in, got, want)
		}
	}
	if got := string(pyJSONDumps([]byte(`{"a":[1,"é"],"b":{}}`))); got != "{\"a\": [1, \"\\u00e9\"], \"b\": {}}" {
		t.Errorf("pyJSONDumps = %s", got)
	}
}

// TestRemoveEmptyKeepsExplanationOutputs: recursive_remove_empty keeps a
// top-level explanation_spec.metadata.outputs, even empty.
func TestRemoveEmptyKeepsExplanationOutputs(t *testing.T) {
	var in map[string]any
	_ = json.Unmarshal([]byte(`{"a": "", "explanation_spec": {"parameters": {}, "metadata": {"outputs": {}, "inputs": {}}}}`), &in)
	if got := jsonText(removeEmpty(in)); got != `{"explanation_spec":{"metadata":{"outputs":{}}}}` {
		t.Errorf("removeEmpty = %s", got)
	}
	_ = json.Unmarshal([]byte(`{"explanation_spec": {"parameters": {}, "metadata": {}}}`), &in)
	if got := jsonText(removeEmpty(in)); got != `{}` {
		t.Errorf("removeEmpty = %s", got)
	}
}
