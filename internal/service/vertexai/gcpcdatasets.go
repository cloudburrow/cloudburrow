package vertexai

// Google Cloud Pipeline Components' dataset components (#2362, round 3):
// ImageDatasetCreateOp, TabularDatasetCreateOp, TextDatasetCreateOp,
// TimeSeriesDatasetCreateOp and VideoDatasetCreateOp, the five
// *DatasetExportDataOp and ImageDatasetImportDataOp,
// TextDatasetImportDataOp and VideoDatasetImportDataOp. Their container
// runs GCPC's aiplatform.remote_runner (--cls_name, --method_name), which
// calls the Vertex AI SDK's class method with the --init.* and --method.*
// arguments. This server does what remote_runner and google-cloud-aiplatform
// 1.165.1's datasets module do (both read from their wheels, 2026-12-02),
// against the instance's Agent Platform REST API
// (https://LOCATION-aiplatform.googleapis.com/v1/..., sent to this
// instance by internal/egress):
//   - create: the run's system labels attached to the labels argument;
//     the datasource as _datasources.create_datasource makes it (a tabular
//     or time series dataset's metadata.inputConfig from gcs_source or
//     bq_source, exactly one; a non-tabular one imports when both
//     gcs_source and import_schema_uri are given, and neither is also
//     accepted); datasets.create, waited for; the dataset read back and its
//     metadata schema checked against the class; then, for an import,
//     datasets.import with the one ImportDataConfig, waited for;
//   - import_data: the dataset (--init.dataset_name, an ID completed with
//     --init.project and --init.location) read and checked, then imported
//     as create imports; a tabular or time series class has no import_data;
//   - export_data: datasets.export to output_dir, waited for; its
//     exported_files are the output, as JSON.
// The output artifact is write_to_artifact's: a resource name becomes
// https://LOCATION-aiplatform.googleapis.com/v1/NAME with metadata
// resourceName; export's JSON list is the URI as it is; nothing is written
// for an empty output. The SDK's own errors are its texts (ValueError,
// NotImplementedError), and an API error is google.api_core's "CODE
// MESSAGE". The SDK waits for an operation by polling it (gcpcSDKPoll).

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// gcpcSDKPoll is how often an operation the SDK waits for is read.
var gcpcSDKPoll = time.Second

const datasetSchemaPrefix = "gs://google-cloud-aiplatform/schema/dataset/metadata/"

// gcpcDatasetClasses are the Vertex AI SDK's typed dataset classes and the
// metadata schema each one is.
var gcpcDatasetClasses = map[string]string{
	"ImageDataset":      datasetSchemaPrefix + "image_1.0.0.yaml",
	"TabularDataset":    datasetSchemaPrefix + "tabular_1.0.0.yaml",
	"TextDataset":       datasetSchemaPrefix + "text_1.0.0.yaml",
	"TimeSeriesDataset": datasetSchemaPrefix + "time_series_1.0.0.yaml",
	"VideoDataset":      datasetSchemaPrefix + "video_1.0.0.yaml",
}

// remoteRunnerResourceRE is remote_runner's RESOURCE_NAME_PATTERN.
var remoteRunnerResourceRE = regexp.MustCompile(`^projects/([\w-]+)/locations/([\w-]+)/([\w\-/]+)/([\w-]+)$`)

// sdkError is a Vertex AI SDK call's error as google.api_core prints it.
type sdkError struct{ msg string }

func (e *sdkError) Error() string { return e.msg }

// grpcToHTTP is google.api_core's HTTP status of a gRPC code.
var grpcToHTTP = map[float64]int{1: 499, 2: 500, 3: 400, 4: 504, 5: 404, 6: 409, 7: 403, 8: 429, 9: 400, 10: 409, 11: 400, 12: 501, 13: 500, 14: 503, 15: 500, 16: 401}

// sdkCall is one Vertex AI REST call as the SDK makes it: the response, or
// "CODE MESSAGE".
func sdkCall(ctx context.Context, api PipelineGoogleAPIs, method, url string, body []byte) (map[string]any, error) {
	code, out, err := api.GoogleREST(ctx, method, url, body)
	if err != nil {
		return nil, err
	}
	var resp map[string]any
	if err := json.Unmarshal(out, &resp); err != nil {
		return nil, fmt.Errorf("%d %s", code, strings.TrimSpace(string(out)))
	}
	if code/100 != 2 {
		e, _ := resp["error"].(map[string]any)
		msg, _ := e["message"].(string)
		return nil, &sdkError{fmt.Sprintf("%d %s", code, msg)}
	}
	return resp, nil
}

// sdkWait is operation.result(): the operation polled until done, its
// error as google.api_core raises it.
func sdkWait(ctx context.Context, api PipelineGoogleAPIs, location string, op map[string]any) (map[string]any, error) {
	name, _ := op["name"].(string)
	for !truthy(op["done"]) {
		select {
		case <-time.After(gcpcSDKPoll):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		next, err := sdkCall(ctx, api, "GET", vertexPrefix(location)+name, nil)
		if err != nil {
			return nil, err
		}
		op = next
	}
	if e, ok := op["error"].(map[string]any); ok {
		c, _ := e["code"].(float64)
		msg, _ := e["message"].(string)
		code, ok := grpcToHTTP[c]
		if !ok {
			code = 500
		}
		return nil, &sdkError{fmt.Sprintf("%d %s", code, msg)}
	}
	resp, _ := op["response"].(map[string]any)
	return resp, nil
}

// remoteRunnerArgs are remote_runner's kwargs: each --KEY VALUE pair, in
// order.
func remoteRunnerArgs(args []string) (cls, method string, init, call map[string]string) {
	init, call = map[string]string{}, map[string]string{}
	key := ""
	for _, a := range args {
		a = strings.TrimSpace(a)
		if key == "" {
			key = strings.TrimPrefix(a, "--")
			if len(a) < 2 {
				key = ""
			}
			continue
		}
		switch {
		case key == "cls_name":
			cls = a
		case key == "method_name":
			method = a
		case strings.HasPrefix(key, "init"):
			init[key[strings.LastIndex(key, ".")+1:]] = a
		case strings.HasPrefix(key, "method"):
			call[key[strings.LastIndex(key, ".")+1:]] = a
		}
		key = ""
	}
	return cls, method, init, call
}

// pyLiteralList is ast.literal_eval of a str argument that may be a list
// of strings ("['gs://a', 'gs://b']"): the list, or nil when it is not
// one (the argument stays a str).
func pyLiteralList(s string) []string {
	t := strings.TrimSpace(s)
	if !strings.HasPrefix(t, "[") || !strings.HasSuffix(t, "]") {
		return nil
	}
	var out []string
	if err := json.Unmarshal([]byte(strings.ReplaceAll(t, "'", `"`)), &out); err != nil {
		return nil
	}
	return out
}

// jsonDict is json.loads of a Dict argument.
func jsonDict(name, s string) (map[string]any, error) {
	if s == "" {
		return nil, nil
	}
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		return nil, fmt.Errorf("json.decoder.JSONDecodeError in %s: %v", name, err)
	}
	m, ok := v.(map[string]any)
	if !ok && v != nil {
		return nil, fmt.Errorf("%s is not a JSON object: %s", name, s)
	}
	return m, nil
}

// aiplatformRunner is remote_runner.runner for the dataset classes.
func (g *gcpcRun) aiplatformRunner(ctx context.Context, cmdArgs []string) error {
	cls, method, init, call := remoteRunnerArgs(cmdArgs)
	schema, ok := gcpcDatasetClasses[cls]
	if !ok {
		return fmt.Errorf("Google Cloud Pipeline Components' aiplatform remote runner for %s.%s is not run on this instance: "+
			"the dataset classes are (AutoML training trains Google's own models, which are not available locally)", cls, method)
	}
	api, err := g.googleAPIs(cls + "." + method)
	if err != nil {
		return err
	}
	var name string
	switch method {
	case "create":
		if call["labels"], err = g.datasetCreateLabels(call["labels"]); err != nil {
			return err
		}
		name, err = g.datasetCreate(ctx, api, cls, schema, call)
	case "import_data":
		if cls == "TabularDataset" || cls == "TimeSeriesDataset" {
			return fmt.Errorf("NotImplementedError: %s class does not support 'import_data'", cls)
		}
		name, err = g.datasetImport(ctx, api, cls, schema, init, call)
	case "export_data":
		return g.datasetExport(ctx, api, cls, schema, init, call)
	default:
		return fmt.Errorf("Google Cloud Pipeline Components' aiplatform remote runner for %s.%s is not run on this instance: "+
			"create, import_data and export_data are", cls, method)
	}
	if err != nil {
		return err
	}
	return g.remoteRunnerOutput(name)
}

// datasetCreateLabels is remote_runner.attach_system_labels: json.dumps of
// the run's system labels with the labels argument merged over them.
func (g *gcpcRun) datasetCreateLabels(arg string) (string, error) {
	var existing any = map[string]any{}
	if arg != "" {
		if err := json.Unmarshal([]byte(arg), &existing); err != nil {
			return "", fmt.Errorf("json.decoder.JSONDecodeError in labels: %v", err)
		}
	}
	l, err := g.attachSystemLabels(existing)
	if err != nil {
		return "", err
	}
	b, _ := json.Marshal(l)
	return string(b), nil
}

// datasetSource is _datasources.create_datasource: the dataset's metadata,
// and the import config when it imports.
func datasetSource(schema, importSchema string, gcs []string, bq string, itemLabels map[string]any) (metadata, importConfig map[string]any, err error) {
	if strings.HasSuffix(schema, "/tabular_1.0.0.yaml") || strings.HasSuffix(schema, "/time_series_1.0.0.yaml") {
		if importSchema != "" {
			kind := "tabular"
			if strings.HasSuffix(schema, "/time_series_1.0.0.yaml") {
				kind = "time series"
			}
			return nil, nil, fmt.Errorf("ValueError: %s dataset does not support data import.", kind)
		}
		switch {
		case len(gcs) > 0 && bq != "":
			return nil, nil, fmt.Errorf("ValueError: Only one of gcs_source or bq_source can be set.")
		case len(gcs) == 0 && bq == "":
			return nil, nil, fmt.Errorf("ValueError: One of gcs_source or bq_source must be set.")
		case len(gcs) > 0:
			uris := make([]any, len(gcs))
			for i, u := range gcs {
				uris[i] = u
			}
			return map[string]any{"inputConfig": map[string]any{"gcsSource": map[string]any{"uri": uris}}}, nil, nil
		}
		return map[string]any{"inputConfig": map[string]any{"bigquerySource": map[string]any{"uri": bq}}}, nil, nil
	}
	switch {
	case importSchema == "" && len(gcs) == 0:
		return nil, nil, nil
	case importSchema != "" && len(gcs) > 0:
		ic := map[string]any{"gcsSource": map[string]any{"uris": gcs}, "importSchemaUri": importSchema}
		if len(itemLabels) > 0 {
			ic["dataItemLabels"] = itemLabels
		}
		return nil, ic, nil
	}
	return nil, nil, fmt.Errorf("ValueError: nontabular dataset requires both import_schema_uri and gcs_source for data import.")
}

// gcsSources is a gcs_source argument: one URI, or a list literal of them.
func gcsSources(s string) []string {
	if s == "" {
		return nil
	}
	if l := pyLiteralList(s); l != nil {
		return l
	}
	return []string{s}
}

func (g *gcpcRun) datasetCreate(ctx context.Context, api PipelineGoogleAPIs, cls, schema string, a map[string]string) (string, error) {
	display := a["display_name"]
	if display == "" {
		display = cls + " " + time.Now().Format("2006-01-02 15:04:05.000000")
	}
	if len([]rune(display)) > 128 {
		return "", fmt.Errorf("ValueError: Display name needs to be less than 128 characters.")
	}
	labels, err := jsonDict("labels", a["labels"])
	if err != nil {
		return "", err
	}
	for _, v := range labels {
		if _, ok := v.(string); !ok {
			b, _ := json.Marshal(labels)
			return "", fmt.Errorf("ValueError: Expect labels to be a mapping of string key value pairs. Got \"%s\".", pyReprJSON(b))
		}
	}
	itemLabels, err := jsonDict("data_item_labels", a["data_item_labels"])
	if err != nil {
		return "", err
	}
	md, ic, err := datasetSource(schema, a["import_schema_uri"], gcsSources(a["gcs_source"]), a["bq_source"], itemLabels)
	if err != nil {
		return "", err
	}
	project, location := a["project"], a["location"]
	if project == "" {
		project = g.r.project
	}
	if location == "" {
		_, location, _ = parseParent("parent", g.r.parent)
	}
	ds := map[string]any{"displayName": display, "metadataSchemaUri": schema}
	if md != nil {
		ds["metadata"] = md
	}
	if len(labels) > 0 {
		ds["labels"] = labels
	}
	if k := a["encryption_spec_key_name"]; k != "" {
		ds["encryptionSpec"] = map[string]any{"kmsKeyName": k}
	}
	body, _ := json.Marshal(ds)
	prefix := vertexPrefix(location)
	op, err := sdkCall(ctx, api, "POST", prefix+"projects/"+project+"/locations/"+location+"/datasets", body)
	if err != nil {
		return "", err
	}
	created, err := sdkWait(ctx, api, location, op)
	if err != nil {
		return "", err
	}
	name, _ := created["name"].(string)
	if err := checkDatasetClass(ctx, api, cls, schema, location, name); err != nil {
		return "", err
	}
	if ic != nil {
		if err := datasetImportWait(ctx, api, location, name, ic); err != nil {
			return "", err
		}
	}
	return name, nil
}

// checkDatasetClass is _Dataset.__init__: the dataset read, and its schema
// one of the class's.
func checkDatasetClass(ctx context.Context, api PipelineGoogleAPIs, cls, schema, location, name string) error {
	d, err := sdkCall(ctx, api, "GET", vertexPrefix(location)+name, nil)
	if err != nil {
		return err
	}
	if d["metadataSchemaUri"] != schema {
		return fmt.Errorf("ValueError: %s class can not be used to retrieve dataset resource %s, check the dataset type", cls, name)
	}
	return nil
}

func datasetImportWait(ctx context.Context, api PipelineGoogleAPIs, location, name string, ic map[string]any) error {
	body, _ := json.Marshal(map[string]any{"importConfigs": []any{ic}})
	op, err := sdkCall(ctx, api, "POST", vertexPrefix(location)+name+":import", body)
	if err != nil {
		return err
	}
	_, err = sdkWait(ctx, api, location, op)
	return err
}

// datasetFromInit is the class's __init__ arguments: the dataset's full
// name (an ID is completed with the project and location) and location.
func (g *gcpcRun) datasetFromInit(init map[string]string) (name, location string) {
	strip := func(v string) string {
		v = strings.TrimPrefix(v, "/gcs/")
		return strings.TrimPrefix(v, "aiplatform://v1/")
	}
	name = strip(init["dataset_name"])
	project, location := strip(init["project"]), strip(init["location"])
	if project == "" {
		project = g.r.project
	}
	if location == "" {
		_, location, _ = parseParent("parent", g.r.parent)
	}
	if m := remoteRunnerResourceRE.FindStringSubmatch(name); m != nil {
		return name, m[2]
	}
	if !strings.Contains(name, "/") {
		name = "projects/" + project + "/locations/" + location + "/datasets/" + name
	}
	return name, location
}

func (g *gcpcRun) datasetImport(ctx context.Context, api PipelineGoogleAPIs, cls, schema string, init, a map[string]string) (string, error) {
	name, location := g.datasetFromInit(init)
	if err := checkDatasetClass(ctx, api, cls, schema, location, name); err != nil {
		return "", err
	}
	itemLabels, err := jsonDict("data_item_labels", a["data_item_labels"])
	if err != nil {
		return "", err
	}
	_, ic, err := datasetSource(schema, a["import_schema_uri"], gcsSources(a["gcs_source"]), "", itemLabels)
	if err != nil {
		return "", err
	}
	if ic == nil {
		return "", fmt.Errorf("AttributeError: 'NonTabularDatasource' object has no attribute 'import_data_config'")
	}
	return name, datasetImportWait(ctx, api, location, name, ic)
}

func (g *gcpcRun) datasetExport(ctx context.Context, api PipelineGoogleAPIs, cls, schema string, init, a map[string]string) error {
	name, location := g.datasetFromInit(init)
	if err := checkDatasetClass(ctx, api, cls, schema, location, name); err != nil {
		return err
	}
	body, _ := json.Marshal(map[string]any{"exportConfig": map[string]any{"gcsDestination": map[string]any{"outputUriPrefix": a["output_dir"]}}})
	op, err := sdkCall(ctx, api, "POST", vertexPrefix(location)+name+":export", body)
	if err != nil {
		return err
	}
	resp, err := sdkWait(ctx, api, location, op)
	if err != nil {
		return err
	}
	files, _ := resp["exportedFiles"].([]any)
	if len(files) == 0 {
		return nil
	}
	out := make([]string, len(files))
	for i, f := range files {
		out[i], _ = f.(string)
	}
	b, _ := json.Marshal(out)
	return g.remoteRunnerOutput(string(pyJSONDumps(b)))
}

// remoteRunnerOutput is write_to_artifact: every output artifact's URI is
// text (a resource name as its Agent Platform URL, with metadata
// resourceName), written to the executor output.
func (g *gcpcRun) remoteRunnerOutput(text string) error {
	outs, _ := g.execInput["outputs"].(map[string]any)
	declared, _ := outs["artifacts"].(map[string]any)
	arts := map[string]any{}
	for name, d := range declared {
		dm, _ := d.(map[string]any)
		list, _ := dm["artifacts"].([]any)
		if len(list) == 0 {
			continue
		}
		rt, _ := list[0].(map[string]any)
		md := map[string]any{}
		if m, ok := rt["metadata"].(map[string]any); ok {
			for k, v := range m {
				md[k] = v
			}
		}
		uri := text
		if m := remoteRunnerResourceRE.FindStringSubmatch(text); m != nil {
			uri = vertexPrefix(m[2]) + text
			md["resourceName"] = text
		} else if strings.HasPrefix(text, "/gcs/") {
			uri = "gs://" + strings.TrimPrefix(text, "/gcs/")
		}
		arts[name] = map[string]any{"artifacts": []any{map[string]any{"name": rt["name"], "uri": uri, "metadata": md}}}
	}
	eo := map[string]any{}
	if len(arts) > 0 {
		eo["artifacts"] = arts
	}
	b, _ := json.Marshal(eo)
	return os.WriteFile(filepath.Join(g.outDir, "executor_output.json"), b, 0o666)
}
