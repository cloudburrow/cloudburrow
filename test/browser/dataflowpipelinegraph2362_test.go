//go:build browser

package browser

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// waitSpec2362 is a compiled KFP pipeline (IR) of GCPC 2.23.0's
// WaitGcpResourcesOp, as kfp compiles it, whose gcp_resources names the
// Dataflow job RESOURCES.
func waitSpec2362(resources string) string {
	q, _ := json.Marshal(resources)
	return `{"pipelineInfo": {"name": "browser-gcpc-dataflow"}, "schemaVersion": "2.1.0", "sdkVersion": "kfp-2.18.2",
 "root": {"dag": {"tasks": {"wait-gcp-resources": {"taskInfo": {"name": "wait-dataflow"}, "componentRef": {"name": "comp-wait-gcp-resources"},
   "inputs": {"parameters": {"gcp_resources": {"runtimeValue": {"constant": ` + string(q) + `}}}}}}}},
 "components": {"comp-wait-gcp-resources": {"executorLabel": "exec-wait-gcp-resources",
   "inputDefinitions": {"parameters": {"gcp_resources": {"parameterType": "STRING"}}},
   "outputDefinitions": {"parameters": {"gcp_resources": {"parameterType": "STRING"}}}}},
 "deploymentSpec": {"executors": {"exec-wait-gcp-resources": {"container": {"image": "gcr.io/ml-pipeline/google-cloud-pipeline-components:2.23.0",
   "command": ["python3", "-u", "-m", "google_cloud_pipeline_components.container.v1.wait_gcp_resources.launcher"],
   "args": ["--type", "Wait", "--project", "", "--location", "", "--payload", "{{$.inputs.parameters['gcp_resources']}}",
     "--gcp_resources", "{{$.outputs.parameters['gcp_resources'].output_file}}"]}}}}}`
}

// TestDataflowJobFromThePipelineRunGraphPage (#2362): a Dataflow job (a
// classic template's, run through the console) is waited for by a
// pipeline of GCPC's WaitGcpResourcesOp, which Succeeds once the job is
// Done; on the run's graph, the step's Node info names the Dataflow job,
// linked, and the link opens the job's page. The node chosen passes the
// accessibility audit.
func TestDataflowJobFromThePipelineRunGraphPage(t *testing.T) {
	for _, s := range []string{"vertex-pipeline-runs", "dataflow", "storage"} {
		needService(t, s)
	}
	project := servedProject(t)
	q := "?project=" + url.QueryEscape(project)
	r := "&region=us-central1"
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	sc, _ := storageSDK(t)
	stamp := time.Now().UnixNano() % 1e6
	bucket := fmt.Sprintf("pl-dataflow-%d", stamp)
	fixture(t, "storage", project, `{"name":"`+bucket+`"}`, bucket)
	t.Cleanup(func() {
		it := sc.Bucket(bucket).Objects(context.Background(), nil)
		for {
			a, err := it.Next()
			if err != nil {
				break
			}
			_ = sc.Bucket(bucket).Object(a.Name).Delete(context.Background())
		}
	})
	pb, err := os.ReadFile(filepath.Join("..", "..", "testdata", "dataflowpy", "graph.pb"))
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
	put("staging/graph.pb", pb)
	put("templates/words", []byte(fmt.Sprintf(`{"type": "JOB_TYPE_BATCH", "environment": {
  "sdkPipelineOptions": {"options": {"pipelineUrl": "gs://%s/staging/graph.pb"}},
  "userAgent": {"name": "Apache Beam Python 3.12 SDK", "version": "2.78.0"}}}`, bucket)))

	jobName := fmt.Sprintf("gcpc-wait-%d", stamp)
	body := fmt.Sprintf(`{"jobName": %q, "region": "us-central1", "template": "custom", "gcsPath": "gs://%s/templates/words", "tempLocation": "gs://%s/tmp"}`,
		jobName, bucket, bucket)
	if code, resp := consoleDo(t, http.MethodPost, "/api/resources/dataflow"+q, body); code != http.StatusOK {
		t.Fatalf("run the Dataflow job = %d: %s", code, resp)
	}
	var jobPath string // REGION/JOB_ID
	for deadline := time.Now().Add(time.Minute); jobPath == ""; {
		_, list := consoleDo(t, http.MethodGet, "/api/resources/dataflow"+q, "")
		var l struct {
			Items []struct {
				Name  string
				Opens []string
			}
		}
		_ = json.Unmarshal([]byte(list), &l)
		for _, it := range l.Items {
			if it.Name == jobName && len(it.Opens) == 1 {
				jobPath = it.Opens[0]
			}
		}
		if jobPath == "" && time.Now().After(deadline) {
			t.Fatalf("the Dataflow job %s is not listed: %s", jobName, list)
		}
		time.Sleep(time.Second)
	}
	region, jobID, _ := strings.Cut(jobPath, "/")
	resources := fmt.Sprintf(`{"resources": [{"resourceType": "DataflowJob", "resourceUri": "https://dataflow.googleapis.com/v1b3/projects/%s/locations/%s/jobs/%s"}]}`,
		project, region, jobID)

	type item struct {
		Name, Status string
		Fields       map[string]string
	}
	runName := fmt.Sprintf("dataflow wait %d", stamp)
	spec, _ := json.Marshal(waitSpec2362(resources))
	if code, resp := consoleDo(t, http.MethodPost, "/api/resources/vertex-pipeline-runs"+q+r,
		fmt.Sprintf(`{"spec": %s, "displayName": %q, "output": "gs://%s/root", "caching": "disabled"}`, spec, runName, bucket)); code != http.StatusOK {
		t.Fatalf("create the run = %d: %s", code, resp)
	}
	var run item
	for deadline := time.Now().Add(8 * time.Minute); ; {
		_, list := consoleDo(t, http.MethodGet, "/api/resources/vertex-pipeline-runs"+q+r, "")
		var l struct{ Items []item }
		_ = json.Unmarshal([]byte(list), &l)
		for _, it := range l.Items {
			if it.Fields["Run name"] == runName {
				run = it
			}
		}
		if run.Status == "Succeeded" || run.Status == "Failed" || time.Now().After(deadline) {
			break
		}
		time.Sleep(3 * time.Second)
	}
	if run.Status != "Succeeded" {
		t.Fatalf("the run = %+v", run)
	}
	t.Cleanup(func() {
		consoleDo(t, http.MethodDelete, "/api/resources/vertex-pipeline-runs"+q+r+"&name="+url.QueryEscape(run.Name), "")
	})

	p := open(t)
	p.navigate("/agent-platform/pipelines" + q)
	p.waitFor(rowReady(runName))
	p.follow(run.Name)
	node := `[...document.querySelectorAll("#view button.pl-node")].find((b) => b.querySelector(".pl-node-name").textContent === "wait-dataflow")`
	p.waitFor(node + ` !== undefined`)
	var runPath string
	p.eval(`location.pathname + location.search`, &runPath)
	p.clickExpr(node)
	link := `[...document.querySelectorAll(".pl-pane a")].find((a) => a.textContent.trim() === ` + fmt.Sprintf("%q", jobID) + `)`
	p.waitFor(`document.querySelector(".pl-pane h2").textContent === "Node info" && ` + link + ` !== undefined`)
	var pane, href string
	p.eval(`document.querySelector(".pl-pane").textContent`, &pane)
	if !strings.Contains(pane, "Dataflow job") {
		t.Errorf("wait-dataflow's Node info = %s", pane)
	}
	p.eval(link+`.getAttribute("href")`, &href)
	if want := "/dataflow/jobs/" + url.PathEscape(jobPath) + "?project=" + url.QueryEscape(project); href != want {
		t.Errorf("the Dataflow job link = %q, want %q", href, want)
	}
	p.clickExpr(link)
	p.waitFor(`location.pathname.startsWith("/dataflow/jobs/") && document.querySelector("#view").textContent.includes(` + fmt.Sprintf("%q", jobName) + `)`)

	auditScreens(t, []a11yPage{
		{"pipeline run graph with a Dataflow wait chosen", runPath, node + ` !== undefined`,
			`(() => { const go = () => { const b = [...document.querySelectorAll("#view button.pl-node")].find((b) => b.textContent.includes("wait-dataflow"));
				if (b) b.click(); else setTimeout(go, 100); }; go(); })()`},
	})
}
