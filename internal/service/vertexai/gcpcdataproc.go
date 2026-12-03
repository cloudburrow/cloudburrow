package vertexai

// Google Cloud Pipeline Components' Dataproc Serverless launchers (#2362,
// round 3): DataprocPySparkBatchOp, DataprocSparkBatchOp,
// DataprocSparkRBatchOp and DataprocSparkSqlBatchOp, run by this server as
// dataproc_util.create_batch (google-cloud-pipeline-components 2.23.0,
// read 2026-12-02) runs them, against the instance's Dataproc through
// https://dataproc.googleapis.com/v1/..., which internal/egress sends to
// this instance (never to Google):
//   - the payload's labels get the run's system labels (the payload's own
//     win a key both have), its empty fields are removed;
//   - with no batch_id one is made: TYPE (lower case), the time as
//     YYYYmmddHHMMSS and 8 hex digits, joined with "-";
//   - POST projects/P/locations/L/batches/?batchId=ID; gcp_resources names
//     the operation (DataprocLro) and the batch (DataprocBatch);
//   - the operation is polled every 20 s until done; an error in it fails
//     the task with "Operation failed. Error: {...}" (Python's dict), and an
//     HTTP error with "Error CODE returned from GET|POST: URL. Status: S,
//     Message: M"; when the pipeline job is cancelled the operation is
//     cancelled (OPERATION:cancel);
//   - a retried task whose gcp_resources names the operation already waits
//     for it (check_if_operation_exists).

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"
)

const dataprocURIPrefix = "https://dataproc.googleapis.com/v1"

// gcpcDataprocTypes are the launchers' --type values.
var gcpcDataprocTypes = map[string]string{
	"dataproc.create_pyspark_batch":   "DataprocPySparkBatch",
	"dataproc.create_spark_batch":     "DataprocSparkBatch",
	"dataproc.create_spark_r_batch":   "DataprocSparkRBatch",
	"dataproc.create_spark_sql_batch": "DataprocSparkSqlBatch",
}

// dataprocOperationURIRE is _DATAPROC_OPERATION_URI_TEMPLATE.
var dataprocOperationURIRE = regexp.MustCompile(`^(` + regexp.QuoteMeta(dataprocURIPrefix) + `/projects/(.*)/regions/(.*)/operations/(.*))`)

// dataprocRequest is _get_resource / _post_resource: the JSON, or the
// launcher's RuntimeError text.
func dataprocRequest(ctx context.Context, api PipelineGoogleAPIs, method, url string, body []byte) (map[string]any, error) {
	resp, _, err := dataprocRequestRaw(ctx, api, method, url, body)
	return resp, err
}

// dataprocRequestRaw is dataprocRequest with the response's bytes.
func dataprocRequestRaw(ctx context.Context, api PipelineGoogleAPIs, method, url string, body []byte) (map[string]any, []byte, error) {
	code, out, err := api.GoogleREST(ctx, method, url, body)
	if err != nil {
		return nil, nil, err
	}
	var resp map[string]any
	jerr := json.Unmarshal(out, &resp)
	if code/100 != 2 {
		e, _ := resp["error"].(map[string]any)
		st, ok1 := e["status"]
		msg, ok2 := e["message"]
		if jerr != nil || !ok1 || !ok2 {
			return nil, nil, fmt.Errorf("%s", out)
		}
		return nil, nil, fmt.Errorf("Error %d returned from %s: %s. Status: %s, Message: %s", code, method, url, pyStr(st), pyStr(msg))
	}
	if jerr != nil {
		return nil, nil, fmt.Errorf("Failed to decode JSON from response:\n%s", out)
	}
	return resp, out, nil
}

// dataprocBatch is the Dataproc launchers' create_batch.
func (g *gcpcRun) dataprocBatch(ctx context.Context, module, project, location string) error {
	kind := gcpcDataprocTypes[module]
	if g.args["type"] != kind {
		return fmt.Errorf("Incorrect job type: %s", g.args["type"])
	}
	api, err := g.googleAPIs("Dataproc batch")
	if err != nil {
		return err
	}
	var spec map[string]any
	if err := json.Unmarshal([]byte(g.args["payload"]), &spec); err != nil {
		return fmt.Errorf("Failed to decode JSON from payload: %s", g.args["payload"])
	}
	if err := g.insertSystemLabels(spec); err != nil {
		return err
	}
	req, _ := removeEmpty(spec).(map[string]any)
	lro, raw, err := g.existingDataprocOperation(ctx, api)
	if err != nil {
		return err
	}
	if lro == nil {
		id := g.args["batch_id"]
		if id == "" {
			r := make([]byte, 4)
			_, _ = rand.Read(r)
			id = strings.Join([]string{strings.ToLower(kind), time.Now().Format("20060102150405"), hex.EncodeToString(r)}, "-")
		}
		body, _ := json.Marshal(req)
		url := dataprocURIPrefix + "/projects/" + project + "/locations/" + location + "/batches/?batchId=" + id
		if lro, raw, err = dataprocRequestRaw(ctx, api, "POST", url, body); err != nil {
			return err
		}
		name, ok1 := lro["name"].(string)
		md, _ := lro["metadata"].(map[string]any)
		batch, ok2 := md["batch"].(string)
		if !ok1 || !ok2 {
			return fmt.Errorf("Failed to parse Operation resource.")
		}
		b, _ := json.MarshalIndent(map[string]any{"resources": []any{
			map[string]any{"resourceType": "DataprocLro", "resourceUri": dataprocURIPrefix + "/" + name},
			map[string]any{"resourceType": "DataprocBatch", "resourceUri": dataprocURIPrefix + "/" + batch},
		}}, "", "  ")
		if p := g.args["gcp_resources"]; p != "" {
			if err := os.WriteFile(g.local(p), b, 0o666); err != nil {
				return err
			}
		}
	}
	return g.waitDataprocBatch(ctx, api, lro, raw)
}

// existingDataprocOperation is check_if_operation_exists: the operation a
// written gcp_resources names, or nil.
func (g *gcpcRun) existingDataprocOperation(ctx context.Context, api PipelineGoogleAPIs) (map[string]any, []byte, error) {
	p := g.args["gcp_resources"]
	if p == "" {
		return nil, nil, nil
	}
	b, err := os.ReadFile(g.local(p))
	if err != nil || len(b) == 0 {
		return nil, nil, nil
	}
	var res struct {
		Resources []struct {
			ResourceType string `json:"resourceType"`
			ResourceURI  string `json:"resourceUri"`
		} `json:"resources"`
	}
	if err := json.Unmarshal(b, &res); err != nil {
		return nil, nil, fmt.Errorf("the gcp_resources of the earlier attempt: %v", err)
	}
	if len(res.Resources) != 2 {
		return nil, nil, fmt.Errorf("gcp_resources should contain 2 resources, found %d.", len(res.Resources))
	}
	types := []string{res.Resources[0].ResourceType, res.Resources[1].ResourceType}
	sort.Strings(types)
	if types[0] != "DataprocBatch" || types[1] != "DataprocLro" {
		return nil, nil, fmt.Errorf("gcp_resources should contain aDataprocLro resource and a DataprocBatch resource")
	}
	for _, r := range res.Resources {
		if r.ResourceType != "DataprocLro" {
			continue
		}
		if !dataprocOperationURIRE.MatchString(r.ResourceURI) {
			return nil, nil, fmt.Errorf("Invalid Resource uri: %s. Expect: %s.", r.ResourceURI,
				"https://dataproc.googleapis.com/v1/projects/[projectId]/regions/[region]/operations/[operationId]")
		}
		return dataprocRequestRaw(ctx, api, "GET", r.ResourceURI, nil)
	}
	return nil, nil, nil
}

// waitDataprocBatch is wait_for_batch.
func (g *gcpcRun) waitDataprocBatch(ctx context.Context, api PipelineGoogleAPIs, lro map[string]any, raw []byte) error {
	name, _ := lro["name"].(string)
	uri := dataprocURIPrefix + "/" + name
	for !truthy(lro["done"]) {
		select {
		case <-time.After(gcpcLROPoll):
		case <-ctx.Done():
			c, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			defer cancel()
			if name != "" {
				_, _ = dataprocRequest(c, api, "POST", uri+":cancel", []byte{})
			}
			return ctx.Err()
		}
		next, out, err := dataprocRequestRaw(ctx, api, "GET", uri, nil)
		if err != nil {
			if ctx.Err() != nil {
				continue
			}
			return err
		}
		lro, raw = next, out
	}
	if e, ok := lro["error"].(map[string]any); ok && truthy(e["code"]) {
		var m map[string]json.RawMessage
		_ = json.Unmarshal(raw, &m)
		return fmt.Errorf("Operation failed. Error: %s", pyReprJSON(m["error"]))
	}
	return nil
}
