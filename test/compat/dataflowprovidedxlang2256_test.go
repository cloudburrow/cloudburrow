//go:build compat

package compat

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/dataflow/apiv1beta3/dataflowpb"
)

// pythonUDF is a Python UDF (templates/create-template-udf) that
// uppercases a CSV line's name and parses its age, as JSON.
const pythonUDF = "import json\n\ndef transform(line):\n  name, age = line.split(',')\n  return json.dumps({'name': name.upper(), 'age': int(age)})\n"

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestGcloudDataflowProvidedXlangTextToBigQuery (#2256): `gcloud dataflow
// flex-template run` of Google's GCS_Text_to_BigQuery_Xlang (Text Files
// on Cloud Storage to BigQuery with BigQuery Storage API & Python UDF
// support, templates/provided/cloud-storage-to-bigquery) transforms each
// line with the Python UDF pythonExternalTextTransformGcsPath names,
// through Beam's Python expansion service on the launcher and a Python
// SDK harness beside the Java one on the workers, and writes the rows to
// BigQuery; the job is DONE.
func TestGcloudDataflowProvidedXlangTextToBigQuery(t *testing.T) {
	h, _, c := dataflowEnv(t)
	h.Endpoint(EnvStorage)
	h.Endpoint(EnvBigQuery)
	bq, project := bigqueryClient(t, h)
	sc := storageClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	suffix := fmt.Sprint(time.Now().UnixNano() % 1e6)
	bucket := fmt.Sprintf("%s-dataflow-xlang-%s", project, suffix)
	dataflowBucket(t, ctx, sc, project, bucket)
	put := bucketWriter(t, ctx, sc, bucket)
	ds := "provided_xlang_" + suffix
	if err := bq.Dataset(ds).Create(ctx, nil); err != nil {
		t.Fatal(err)
	}
	put("text/people.csv", "Ada,36\nGrace,45\n")
	put("text/schema.json", `{"BigQuery Schema": [{"name": "name", "type": "STRING"}, {"name": "age", "type": "INTEGER"}]}`)
	put("text/udf.py", pythonUDF)
	gc := gcloudDataflow(t, h, project)
	name := "provided-xlang-text-" + suffix
	out, err := gc("dataflow", "flex-template", "run", name, "--region=us-central1",
		"--template-file-gcs-location=gs://dataflow-templates-us-central1/latest/flex/GCS_Text_to_BigQuery_Xlang", "--temp-location=gs://"+bucket+"/tmp",
		"--parameters=inputFilePattern=gs://"+bucket+"/text/people.csv,JSONPath=gs://"+bucket+"/text/schema.json"+
			",outputTable="+project+":"+ds+".people,bigQueryLoadingTemporaryDirectory=gs://"+bucket+"/bqtmp"+
			",pythonExternalTextTransformGcsPath=gs://"+bucket+"/text/udf.py,pythonExternalTextTransformFunctionName=transform",
		"--format=value(job.id)")
	id := strings.TrimSpace(out)
	if err != nil || id == "" || strings.ContainsAny(id, " \n") {
		t.Fatalf("flex-template run: %v\n%s", err, out)
	}
	j := waitDataflowJob(t, ctx, c, project, id, dataflowpb.JobState_JOB_STATE_DONE, dataflowpb.JobState_JOB_STATE_FAILED)
	if j.CurrentState != dataflowpb.JobState_JOB_STATE_DONE {
		t.Fatalf("GCS_Text_to_BigQuery_Xlang's job is %s:\n%s", j.CurrentState, jobMessages(t, ctx, c, project, id))
	}
	if got := providedRows(t, ctx, bq, "SELECT name, age FROM `"+project+"."+ds+".people` ORDER BY name"); got != "ADA=36,GRACE=45" {
		t.Errorf("the table has %s; want ADA=36,GRACE=45", got)
	}
}
