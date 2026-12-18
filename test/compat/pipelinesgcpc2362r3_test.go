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
	"regexp"
	"strings"
	"testing"
	"time"

	aiplatform "cloud.google.com/go/aiplatform/apiv1"
	"cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
	dataproc "cloud.google.com/go/dataproc/v2/apiv1"
	"cloud.google.com/go/dataproc/v2/apiv1/dataprocpb"
	"cloud.google.com/go/storage"
	"github.com/google/uuid"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/structpb"
)

// gcpcOps runs testdata/gcpcpy/gcpcops.py's pipeline mode in the GCPC
// fixture on an internal Docker network whose one route is a relay to the
// instance's Agent Platform port, and returns the run as the SDK read it
// last.
func gcpcOps(t *testing.T, ctx context.Context, h *Harness, port, creds, bucket, mode string, env ...string) *aiplatformpb.PipelineJob {
	t.Helper()
	network := internalNetwork(t, ctx, gcpcPyImage, port)
	args := []string{"run", "--pull=never", "--rm", "--network", network,
		"-v", filepath.Join(moduleRoot(t), "testdata", "gcpcpy", "gcpcops.py") + ":/flow/gcpcops.py:ro",
		"-v", creds + ":/creds/adc.json:ro",
		"-e", "CB_ENDPOINT=http://host.docker.internal:" + port,
		"-e", "CB_PROJECT=" + h.Project(), "-e", "CB_LOCATION=us-central1",
		"-e", "CB_CREDENTIALS=/creds/adc.json", "-e", "CB_MODE=" + mode, "-e", "CB_BUCKET=" + bucket,
		"-e", "CB_PIPELINE_ROOT=gs://" + bucket + "/root", "-e", "CB_STAGING=gs://" + bucket + "/staging",
		"-e", "GOOGLE_CLOUD_UNIVERSE_DOMAIN=cloudburrow.localhost"}
	for _, e := range env {
		args = append(args, "-e", e)
	}
	out, combined, err := runForResult(exec.CommandContext(ctx, "docker", append(args, gcpcPyImage, "/flow/gcpcops.py")...))
	if err != nil {
		t.Fatalf("the %s flow: %v\n%s", mode, err, combined)
	}
	var res struct{ Run json.RawMessage }
	line := ""
	for _, l := range strings.Split(string(out), "\n") {
		if s, ok := strings.CutPrefix(l, "RESULT "); ok {
			line = s
		}
	}
	if err := json.Unmarshal([]byte(line), &res); err != nil {
		t.Fatalf("the %s flow printed no result (%v):\n%s", mode, err, combined)
	}
	pj := &aiplatformpb.PipelineJob{}
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(res.Run, pj); err != nil {
		t.Fatalf("the %s run: %v", mode, err)
	}
	return pj
}

// gcpcSetup builds the GCPC fixture and returns the Agent Platform port and
// the ADC fixture, or skips.
func gcpcSetup(t *testing.T, ctx context.Context, endpoint string) (port, creds string) {
	t.Helper()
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
	_, port, err := net.SplitHostPort(stripScheme(endpoint))
	if err != nil {
		t.Fatal(err)
	}
	return port, creds
}

// gcpcOutArtifact is the first artifact of a task's output key: its URI and
// metadata.
func gcpcOutArtifact(d *aiplatformpb.PipelineTaskDetail, key string) (string, map[string]any) {
	if d == nil {
		return "", nil
	}
	a := d.GetOutputs()[key].GetArtifacts()
	if len(a) == 0 {
		return "", nil
	}
	return a[0].GetUri(), a[0].GetMetadata().AsMap()
}

func gcpcTaskError(t *testing.T, pj *aiplatformpb.PipelineJob, task, want string) {
	t.Helper()
	d := gcpcTask(t, pj, task)
	if d == nil {
		return
	}
	if d.GetState() != aiplatformpb.PipelineTaskDetail_FAILED || !strings.Contains(d.GetError().GetMessage(), want) {
		t.Errorf("%s = %v %q, want FAILED with %q", task, d.GetState(), d.GetError().GetMessage(), want)
	}
}

// covers: google.cloud.aiplatform.v1.PipelineService/CreatePipelineJob, google.cloud.aiplatform.v1.PipelineService/GetPipelineJob, google.cloud.aiplatform.v1.ModelService/UploadModel, google.cloud.aiplatform.v1.ModelService/GetModel, google.cloud.aiplatform.v1.ModelService/ExportModel, google.cloud.aiplatform.v1.ModelService/DeleteModel, google.cloud.aiplatform.v1.EndpointService/CreateEndpoint, google.cloud.aiplatform.v1.EndpointService/GetEndpoint, google.cloud.aiplatform.v1.EndpointService/DeployModel, google.cloud.aiplatform.v1.EndpointService/UndeployModel, google.cloud.aiplatform.v1.EndpointService/DeleteEndpoint, google.cloud.aiplatform.v1.PredictionService/Predict
//
// TestPythonGCPCModelsAndEndpoints (#2362): Google Cloud Pipeline
// Components' Model and Endpoint components and VertexNotificationEmailOp,
// with Google's Python SDKs pinned (testdata/gcpcpy: GCPC 2.23.0, kfp,
// google-cloud-aiplatform 1.x) as Google's guides use them
// (testdata/gcpcpy/gcpcops.py), on an internal Docker network whose only
// route is a relay to the instance's Agent Platform port:
//   - in an ExitHandler whose exit task is VertexNotificationEmailOp,
//     ModelUploadOp uploads an imported UnmanagedContainerModel (the model
//     server fixture), labelled team=compat beside the run's billing label;
//     ModelExportOp exports it ("custom-trained") to Cloud Storage;
//     EndpointCreateOp makes an endpoint and ModelDeployOp deploys the model
//     to it, which then predicts through the Go client; ModelGetOp reads a
//     model the Go client uploaded, its output naming the version; the
//     email reaches the console's mail sink saying SUCCEEDED;
//   - ModelUndeployOp, EndpointDeleteOp and ModelDeleteOp take them down;
//   - ModelDeleteOp and ModelGetOp of a model that does not exist fail with
//     their launchers' texts, and the email says FAILED.
//
// The scale shard's, as the model server fixture is.
func TestPythonGCPCModelsAndEndpoints(t *testing.T) {
	h := New(t)
	endpoint := runShardEndpoint(h, envRunLocalAI, EnvPrediction)
	scaleShardEndpoint(h, envScaleRun, EnvRun)
	shardEndpoint(h, "CLOUDBURROW_TEST_RUN_STORAGE", EnvStorage)
	console := consoleAddr(t, h)
	gcs := dataformStorage(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	defer cancel()
	port, creds := gcpcSetup(t, ctx, endpoint)
	buildModelServer(t, ctx)
	image := pushModelServer(t, ctx, h)
	mc, ec, pc := modelRegistryClients(t, h)
	parent := runParent(h)
	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
	bucket := "gcpc-reg-" + suffix
	dataformBucket(ctx, t, gcs, h.Project(), bucket)
	dsPutObject(t, ctx, gcs, bucket, "model/model.json", `{"weight":2,"bias":1}`)

	// The model ModelGetOp reads, uploaded with the Go client.
	fixture := "gcpc-get-" + suffix
	up, err := mc.UploadModel(ctx, &aiplatformpb.UploadModelRequest{Parent: parent, ModelId: fixture, Model: &aiplatformpb.Model{
		DisplayName: "gcpc-get", ArtifactUri: "gs://" + bucket + "/model",
		ContainerSpec: &aiplatformpb.ModelContainerSpec{ImageUri: image, PredictRoute: "/v1/models/linear:predict",
			HealthRoute: "/v1/models/linear", Ports: []*aiplatformpb.Port{{ContainerPort: 7080}}}}})
	if err != nil {
		t.Fatalf("UploadModel: %v", err)
	}
	if _, err := up.Wait(ctx); err != nil {
		t.Fatalf("UploadModel operation: %v", err)
	}
	t.Cleanup(func() {
		if op, err := mc.DeleteModel(context.Background(), &aiplatformpb.DeleteModelRequest{Name: parent + "/models/" + fixture}); err == nil {
			_ = op.Wait(context.Background())
		}
	})

	mail := "gcpc-" + suffix + "@example.com"
	pj := gcpcOps(t, ctx, h, port, creds, bucket, "registry", "CB_MAIL="+mail, "CB_ARTIFACT=gs://"+bucket+"/model",
		"CB_IMAGE="+image, "CB_EXPORT=gs://"+bucket+"/export", "CB_MODEL_ID="+fixture)
	if pj.GetState() != aiplatformpb.PipelineState_PIPELINE_STATE_SUCCEEDED {
		for _, d := range pj.GetJobDetail().GetTaskDetails() {
			t.Logf("%s: %v %v", d.GetTaskName(), d.GetState(), d.GetError())
		}
		t.Fatalf("the registry run = %v %v", pj.GetState(), pj.GetError())
	}
	billing := pj.GetLabels()[gcpcBillingLabel]
	_, md := gcpcOutArtifact(gcpcTask(t, pj, "upload"), "model")
	uploaded, _ := md["resourceName"].(string)
	if !regexp.MustCompile(`^` + regexp.QuoteMeta(parent) + `/models/[^/@]+@1$`).MatchString(uploaded) {
		t.Fatalf("upload's model = %v, want MODEL@1 under %s", md, parent)
	}
	model := strings.TrimSuffix(uploaded, "@1")
	t.Cleanup(func() {
		if op, err := mc.DeleteModel(context.Background(), &aiplatformpb.DeleteModelRequest{Name: model}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	m, err := mc.GetModel(ctx, &aiplatformpb.GetModelRequest{Name: model})
	if err != nil {
		t.Fatalf("GetModel of the uploaded model: %v", err)
	}
	if fmt.Sprint(m.GetLabels()) != fmt.Sprint(map[string]string{gcpcBillingLabel: billing, "team": "compat"}) ||
		m.GetDisplayName() != "cb-gcpc-model" || m.GetContainerSpec().GetImageUri() != image || m.GetArtifactUri() != "gs://"+bucket+"/model" {
		t.Errorf("the uploaded model = %v", m)
	}
	_, md = gcpcOutArtifact(gcpcTask(t, pj, "create-endpoint"), "endpoint")
	ep, _ := md["resourceName"].(string)
	if !strings.HasPrefix(ep, parent+"/endpoints/") {
		t.Fatalf("create-endpoint's endpoint = %v", md)
	}
	t.Cleanup(func() {
		bg, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		if e, err := ec.GetEndpoint(bg, &aiplatformpb.GetEndpointRequest{Name: ep}); err == nil {
			for _, d := range e.GetDeployedModels() {
				if op, err := ec.UndeployModel(bg, &aiplatformpb.UndeployModelRequest{Endpoint: ep, DeployedModelId: d.GetId()}); err == nil {
					_, _ = op.Wait(bg)
				}
			}
			if op, err := ec.DeleteEndpoint(bg, &aiplatformpb.DeleteEndpointRequest{Name: ep}); err == nil {
				_ = op.Wait(bg)
			}
		}
	})
	e, err := ec.GetEndpoint(ctx, &aiplatformpb.GetEndpointRequest{Name: ep})
	if err != nil {
		t.Fatalf("GetEndpoint: %v", err)
	}
	if fmt.Sprint(e.GetLabels()) != fmt.Sprint(map[string]string{gcpcBillingLabel: billing, "team": "compat"}) ||
		len(e.GetDeployedModels()) != 1 || e.GetDeployedModels()[0].GetModel() != model {
		t.Errorf("the endpoint = %v", e)
	}
	inst, _ := structpb.NewValue(map[string]any{"x": 3})
	if resp, err := pc.Predict(ctx, &aiplatformpb.PredictRequest{Endpoint: ep, Instances: []*structpb.Value{inst}}); err != nil {
		t.Errorf("Predict: %v", err)
	} else if got := resp.GetPredictions()[0].GetNumberValue(); got != 7 {
		t.Errorf("Predict(3) = %v, want 7", got)
	}
	exported := false
	it := gcs.Bucket(bucket).Objects(ctx, &storage.Query{Prefix: "export/"})
	for {
		a, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		exported = exported || regexp.MustCompile(`^export/model-[^/]+/custom-trained/[^/]+/model\.json$`).MatchString(a.Name)
	}
	if !exported {
		t.Errorf("ModelExportOp wrote no export/model-ID/custom-trained/TIME/model.json")
	}
	if _, md := gcpcOutArtifact(gcpcTask(t, pj, "get"), "model"); md["resourceName"] != parent+"/models/"+fixture+"@1" {
		t.Errorf("get's model = %v", md)
	}
	msg := waitMail(t, console, mail, `Vertex Pipelines job "cb-gcpc-registry" task`, 2*time.Minute)
	if !strings.Contains(msg.From, "notify-noreply@google.com") || !strings.Contains(msg.Text, "ended with the following state: SUCCEEDED.") ||
		!strings.Contains(msg.Text, "Pipeline job ID: "+lastSegment(pj.GetName())) || !strings.Contains(msg.Text, "The Google Cloud AI Team") {
		t.Errorf("the email = %+v", msg)
	}

	pj = gcpcOps(t, ctx, h, port, creds, bucket, "teardown", "CB_UPLOADED="+uploaded, "CB_ENDPOINT_NAME="+ep)
	if pj.GetState() != aiplatformpb.PipelineState_PIPELINE_STATE_SUCCEEDED {
		t.Fatalf("the teardown run = %v %v", pj.GetState(), pj.GetError())
	}
	if _, err := ec.GetEndpoint(ctx, &aiplatformpb.GetEndpointRequest{Name: ep}); status.Code(err) != codes.NotFound {
		t.Errorf("GetEndpoint after EndpointDeleteOp: %v", err)
	}
	if _, err := mc.GetModel(ctx, &aiplatformpb.GetModelRequest{Name: model}); status.Code(err) != codes.NotFound {
		t.Errorf("GetModel after ModelDeleteOp: %v", err)
	}

	pj = gcpcOps(t, ctx, h, port, creds, bucket, "errors", "CB_MAIL="+mail)
	if pj.GetState() != aiplatformpb.PipelineState_PIPELINE_STATE_FAILED {
		t.Fatalf("the errors run = %v", pj.GetState())
	}
	gcpcTaskError(t, pj, "delete-missing", "Failed to create the resource. Error: {'code': 404, ")
	gcpcTaskError(t, pj, "get-missing", "404 ")
	msg = waitMail(t, console, mail, `Vertex Pipelines job "cb-gcpc-registry-errors" task`, 2*time.Minute)
	if !strings.Contains(msg.Text, "ended with the following state: FAILED.") {
		t.Errorf("the errors run's email = %+v", msg)
	}
}

// covers: google.cloud.aiplatform.v1.DatasetService/CreateDataset, google.cloud.aiplatform.v1.DatasetService/ImportData, google.cloud.aiplatform.v1.DatasetService/ExportData, google.cloud.aiplatform.v1.DatasetService/GetDataset, google.cloud.aiplatform.v1.DatasetService/ListDataItems
//
// TestPythonGCPCDatasets (#2362): GCPC's dataset components, which run the
// Vertex AI SDK's dataset classes (remote_runner), with the pinned SDKs:
// ImageDatasetCreateOp with an import and ImageDatasetExportDataOp; the
// Text and Video datasets' Create, ImportData and ExportData components;
// TabularDatasetCreateOp and TimeSeriesDatasetCreateOp from CSV files, each
// dataset carrying the run's billing label (and the image dataset its
// team=compat), its items imported and its export in Cloud Storage. The
// SDK's own refusals fail their tasks with its texts: a non-tabular
// create with gcs_source but no import_schema_uri, and a tabular export.
func TestPythonGCPCDatasets(t *testing.T) {
	h := New(t)
	endpoint := runShardEndpoint(h, envRunLocalAI, EnvPrediction)
	shardEndpoint(h, "CLOUDBURROW_TEST_RUN_STORAGE", EnvStorage)
	gcs := dataformStorage(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	port, creds := gcpcSetup(t, ctx, endpoint)
	dc, err := aiplatform.NewDatasetClient(ctx, vertexOpts(endpoint)...)
	if err != nil {
		t.Fatal(err)
	}
	defer dc.Close()
	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
	bucket := "gcpc-ds-" + suffix
	dataformBucket(ctx, t, gcs, h.Project(), bucket)
	var lines []string
	for i, label := range []string{"daisy", "rose", "tulip"} {
		obj := fmt.Sprintf("img/%d.jpg", i)
		dsPutObject(t, ctx, gcs, bucket, obj, fmt.Sprintf("image %d", i))
		lines = append(lines, `{"imageGcsUri": "gs://`+bucket+"/"+obj+`", "classificationAnnotation": {"displayName": "`+label+`"}}`)
	}
	dsPutObject(t, ctx, gcs, bucket, "flowers.jsonl", strings.Join(lines, "\n")+"\n")
	dsPutObject(t, ctx, gcs, bucket, "reviews.jsonl", `{"textContent": "lovely", "sentimentAnnotation": {"sentiment": 1, "sentimentMax": 1}}`+"\n"+
		`{"textContent": "awful", "sentimentAnnotation": {"sentiment": 0, "sentimentMax": 1}}`+"\n")
	dsPutObject(t, ctx, gcs, bucket, "clip.mp4", "video")
	dsPutObject(t, ctx, gcs, bucket, "videos.jsonl", `{"videoGcsUri": "gs://`+bucket+`/clip.mp4", "timeSegmentAnnotations": [{"displayName": "run", "startTime": "0s", "endTime": "1s"}]}`+"\n")
	dsPutObject(t, ctx, gcs, bucket, "tab.csv", "x,y\n1,3\n2,5\n3,7\n")
	dsPutObject(t, ctx, gcs, bucket, "series.csv", "id,t,y\na,2026-01-01,1\na,2026-01-02,2\n")

	pj := gcpcOps(t, ctx, h, port, creds, bucket, "datasets")
	if pj.GetState() != aiplatformpb.PipelineState_PIPELINE_STATE_SUCCEEDED {
		for _, d := range pj.GetJobDetail().GetTaskDetails() {
			t.Logf("%s: %v %v", d.GetTaskName(), d.GetState(), d.GetError())
		}
		t.Fatalf("the datasets run = %v %v", pj.GetState(), pj.GetError())
	}
	billing := pj.GetLabels()[gcpcBillingLabel]
	for task, want := range map[string]struct {
		schema string
		items  int
		labels map[string]string
	}{
		"images":       {"image_1.0.0.yaml", 3, map[string]string{gcpcBillingLabel: billing, "team": "compat"}},
		"import-text":  {"text_1.0.0.yaml", 2, map[string]string{gcpcBillingLabel: billing}},
		"import-video": {"video_1.0.0.yaml", 1, map[string]string{gcpcBillingLabel: billing}},
		"tabular":      {"tabular_1.0.0.yaml", -1, map[string]string{gcpcBillingLabel: billing}},
		"series":       {"time_series_1.0.0.yaml", -1, map[string]string{gcpcBillingLabel: billing}},
	} {
		uri, md := gcpcOutArtifact(gcpcTask(t, pj, task), "dataset")
		name, _ := md["resourceName"].(string)
		if uri != "https://us-central1-aiplatform.googleapis.com/v1/"+name {
			t.Errorf("%s's dataset = %s %v", task, uri, md)
			continue
		}
		ds, err := dc.GetDataset(ctx, &aiplatformpb.GetDatasetRequest{Name: name})
		if err != nil {
			t.Errorf("GetDataset of %s: %v", task, err)
			continue
		}
		t.Cleanup(func() {
			if op, err := dc.DeleteDataset(context.Background(), &aiplatformpb.DeleteDatasetRequest{Name: name}); err == nil {
				_ = op.Wait(context.Background())
			}
		})
		if !strings.HasSuffix(ds.GetMetadataSchemaUri(), "/"+want.schema) || fmt.Sprint(ds.GetLabels()) != fmt.Sprint(want.labels) {
			t.Errorf("%s's dataset = %s %v", task, ds.GetMetadataSchemaUri(), ds.GetLabels())
		}
		if want.items < 0 {
			continue
		}
		n := 0
		for it := dc.ListDataItems(ctx, &aiplatformpb.ListDataItemsRequest{Parent: name}); ; n++ {
			if _, err := it.Next(); err == iterator.Done {
				break
			} else if err != nil {
				t.Fatalf("ListDataItems of %s: %v", task, err)
			}
		}
		if n != want.items {
			t.Errorf("%s's dataset has %d items, want %d", task, n, want.items)
		}
	}
	for _, task := range []string{"export-images", "export-text", "export-video"} {
		uri, _ := gcpcOutArtifact(gcpcTask(t, pj, task), "exported_dataset")
		var files []string
		if err := json.Unmarshal([]byte(uri), &files); err != nil || len(files) == 0 {
			t.Errorf("%s's exported_dataset = %q, want the JSON list of files", task, uri)
			continue
		}
		obj := strings.TrimPrefix(files[0], "gs://"+bucket+"/")
		if _, err := gcs.Bucket(bucket).Object(obj).Attrs(ctx); err != nil {
			t.Errorf("%s's %s: %v", task, files[0], err)
		}
	}

	pj = gcpcOps(t, ctx, h, port, creds, bucket, "dataset-errors")
	if pj.GetState() != aiplatformpb.PipelineState_PIPELINE_STATE_FAILED {
		t.Fatalf("the dataset-errors run = %v", pj.GetState())
	}
	gcpcTaskError(t, pj, "no-schema", "nontabular dataset requires both import_schema_uri and gcs_source for data import.")
	gcpcTaskError(t, pj, "export-tabular", "400 ")
	if _, md := gcpcOutArtifact(gcpcTask(t, pj, "tabular"), "dataset"); md["resourceName"] != nil {
		name := md["resourceName"].(string)
		t.Cleanup(func() {
			if op, err := dc.DeleteDataset(context.Background(), &aiplatformpb.DeleteDatasetRequest{Name: name}); err == nil {
				_ = op.Wait(context.Background())
			}
		})
	}
}

// dataprocGCPCSQL is the Spark SQL batch's query file: ${n} is its
// query_variables' n.
const dataprocGCPCSQL = "SELECT ${n} * 2 AS answer;\n"

// dataprocGCPCCount is the PySpark batch's main file.
const dataprocGCPCCount = `
import sys
from pyspark.sql import SparkSession

spark = SparkSession.builder.appName("gcpc-pyspark").getOrCreate()
print("counted", spark.range(5).count(), "for", sys.argv[1])
`

// covers: google.cloud.dataproc.v1.BatchController/CreateBatch, google.cloud.dataproc.v1.BatchController/GetBatch
//
// TestDataprocPipelineBatchComponents (#2362): GCPC's Dataproc Serverless
// components, with the pinned SDKs, from an Agent Platform pipeline:
// DataprocPySparkBatchOp, DataprocSparkBatchOp (SparkPi from the runtime's
// examples jar, with its own batch_id), DataprocSparkSqlBatchOp (a query
// file with query_variables) and DataprocSparkRBatchOp, each labelled
// team=compat. Every task SUCCEEDS, its gcp_resources naming the Dataproc
// operation and batch, which the official Go client reads SUCCEEDED with
// the run's billing label beside team=compat. The spark shard's, whose
// instance runs Dataproc's batches on the pinned apache/spark images.
func TestDataprocPipelineBatchComponents(t *testing.T) {
	h, addr, _ := dataprocEnv(t)
	endpoint := runShardEndpoint(h, envRunLocalAI, EnvPrediction)
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	defer cancel()
	port, creds := gcpcSetup(t, ctx, endpoint)
	sc := storageClient(t, h)
	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
	bucket := "gcpc-dp-" + suffix
	dataformBucket(ctx, t, sc, h.Project(), bucket)
	dsPutObject(t, ctx, sc, bucket, "count.py", dataprocGCPCCount)
	dsPutObject(t, ctx, sc, bucket, "q.sql", dataprocGCPCSQL)
	dsPutObject(t, ctx, sc, bucket, "count.R", dataprocSparkR)
	sparkID := "gcpc-spark-" + suffix

	pj := gcpcOps(t, ctx, h, port, creds, bucket, "dataproc", "CB_SPARK_ID="+sparkID)
	if pj.GetState() != aiplatformpb.PipelineState_PIPELINE_STATE_SUCCEEDED {
		for _, d := range pj.GetJobDetail().GetTaskDetails() {
			t.Logf("%s: %v %v", d.GetTaskName(), d.GetState(), d.GetError())
		}
		t.Fatalf("the dataproc run = %v %v", pj.GetState(), pj.GetError())
	}
	billing := pj.GetLabels()[gcpcBillingLabel]
	bc, err := dataproc.NewBatchControllerClient(ctx, append(dataprocGRPC(), option.WithEndpoint(addr))...)
	if err != nil {
		t.Fatal(err)
	}
	defer bc.Close()
	const prefix = "https://dataproc.googleapis.com/v1/"
	for task, typ := range map[string]string{"pyspark": "dataprocpysparkbatch", "spark": "", "spark-sql": "dataprocsparksqlbatch", "spark-r": "dataprocsparkrbatch"} {
		r := gcpcResources(t, gcpcTask(t, pj, task))
		var op, batch string
		for _, x := range r {
			switch x.ResourceType {
			case "DataprocLro":
				op = x.ResourceURI
			case "DataprocBatch":
				batch = strings.TrimPrefix(x.ResourceURI, prefix)
			}
		}
		if len(r) != 2 || !strings.HasPrefix(op, prefix+"projects/"+h.Project()+"/regions/us-central1/operations/") ||
			!strings.HasPrefix(batch, "projects/"+h.Project()+"/locations/us-central1/batches/") {
			t.Errorf("%s's gcp_resources = %v", task, r)
			continue
		}
		id := lastSegment(batch)
		if typ == "" && id != sparkID || typ != "" && !regexp.MustCompile(`^`+typ+`-[0-9]{14}-[0-9a-f]{8}$`).MatchString(id) {
			t.Errorf("%s's batch ID = %s", task, id)
		}
		b, err := bc.GetBatch(ctx, &dataprocpb.GetBatchRequest{Name: batch})
		if err != nil {
			t.Errorf("GetBatch of %s: %v", task, err)
			continue
		}
		if b.GetState() != dataprocpb.Batch_SUCCEEDED || fmt.Sprint(b.GetLabels()) != fmt.Sprint(map[string]string{gcpcBillingLabel: billing, "team": "compat"}) {
			t.Errorf("%s's batch = %v %s, labels %v", task, b.GetState(), b.GetStateMessage(), b.GetLabels())
		}
	}
}
