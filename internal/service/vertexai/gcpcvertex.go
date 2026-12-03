package vertexai

// Google Cloud Pipeline Components' Endpoint and Model launchers (#2362,
// round 3), run by this server as their code runs them in GCPC's image,
// against the instance's own Agent Platform REST API: each request goes to
// https://LOCATION-aiplatform.googleapis.com/v1/..., which internal/egress
// sends to this instance's endpoint of the API (never to Google), as the
// run's identity.
//
// Each follows google-cloud-pipeline-components 2.23.0's container/v1 code
// (the wheel's own source, read 2026-12-02):
//   - endpoint.create_endpoint (EndpointCreateOp): the payload, the run's
//     system labels attached to its labels (the payload's own win a key
//     both have) and empty fields removed, is POSTed to
//     projects/P/locations/L/endpoints; the operation is written to
//     gcp_resources as a VertexLro and polled every 20 s until done; the
//     google.VertexEndpoint artifact "endpoint" names the response's
//     endpoint.
//   - endpoint.deploy_model (ModelDeployOp): the payload, empty fields
//     removed, is POSTed to ENDPOINT:deployModel, the endpoint's location
//     read from its name; polled the same way.
//   - endpoint.undeploy_model (ModelUndeployOp): the endpoint is read, the
//     deployed model of the payload's model found (any version, or the one
//     its @VERSION names) and ENDPOINT:undeployModel POSTed with its ID and
//     the payload's traffic_split.
//   - endpoint.delete_endpoint (EndpointDeleteOp) and model.delete_model
//     (ModelDeleteOp, the whole model, not only the version): DELETE, then
//     polled.
//   - model.upload_model (ModelUploadOp): the payload with the run's system
//     labels, and the unmanaged_container_model artifact's predictSchemata,
//     containerSpec (snake_cased) and URI, empty fields removed, is
//     POSTed to projects/P/locations/L/models:upload as {"model": ...}
//     with parent_model when given; the google.VertexModel "model" names
//     MODEL@VERSION.
//   - model.export_model (ModelExportOp): MODEL:export, polled; the
//     operation's metadata.outputInfo is the output_info parameter.
//   - model.get_model (ModelGetOp): the model's GET; "model" names
//     NAME@VERSION_ID.
// The launchers' errors are theirs: a response whose error has a code is
// "Failed to create the resource. Error: {...}" with the error as Python
// prints the dict, the name checks' "Invalid endpoint name: ..." and
// "Invalid model name: ...", and "Model M not found at endpoint E.".
// As GCPC's poll_lro does, an operation that ends with an error fails the
// task through that same text, and the poll is cancelled
// (OPERATION:cancel) when the pipeline job is.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// PipelineGoogleAPIs is a PipelineRunner that can call this instance's
// googleapis.com REST APIs as GCPC's launchers call Google's (#2362).
type PipelineGoogleAPIs interface {
	// GoogleREST sends method to url, a googleapis.com URL, with body (nil
	// for none) as the run's identity, to this instance's own endpoint of
	// that API; it answers the HTTP status and body.
	GoogleREST(ctx context.Context, method, url string, body []byte) (int, []byte, error)
}

// gcpcLROPoll is lro_remote_runner's _POLLING_INTERVAL_IN_SECONDS; a var
// so the package's tests poll faster.
var gcpcLROPoll = 20 * time.Second

// lroUserErrorCodes are lro_remote_runner's _LRO_USER_ERROR_CODES.
var lroUserErrorCodes = map[float64]bool{400: true, 403: true, 409: true}

func vertexPrefix(location string) string {
	return "https://" + location + "-aiplatform.googleapis.com/v1/"
}

// The launchers' name templates (re.match: anchored at the start, .*
// greedy).
var (
	gcpcEndpointNameRE = regexp.MustCompile(`^(projects/(.*)/locations/(.*)/endpoints/(.*))`)
	gcpcModelNameRE    = regexp.MustCompile(`^(projects/(.*)/locations/(.*)/models/(.*))`)
)

func (g *gcpcRun) googleAPIs(what string) (PipelineGoogleAPIs, error) {
	api, ok := g.r.runner.(PipelineGoogleAPIs)
	if !ok {
		return nil, fmt.Errorf("the %s launcher calls Google APIs, which this instance does not reach", what)
	}
	return api, nil
}

// lroRequest is LroRemoteRunner.request: the response's JSON, or the
// launcher's error when it carries one.
func lroRequest(ctx context.Context, api PipelineGoogleAPIs, method, url string, body []byte) (map[string]any, error) {
	_, out, err := api.GoogleREST(ctx, method, url, body)
	if err != nil {
		return nil, err
	}
	var resp map[string]any
	if err := json.Unmarshal(out, &resp); err != nil {
		return nil, fmt.Errorf("the response of %s %s is not JSON: %s", strings.ToUpper(method), url, bytes.TrimSpace(out))
	}
	if e, ok := resp["error"].(map[string]any); ok && truthy(e["code"]) {
		var raw map[string]json.RawMessage
		_ = json.Unmarshal(out, &raw)
		return nil, fmt.Errorf("Failed to create the resource. Error: %s", pyReprJSON(raw["error"]))
	}
	return resp, nil
}

// createLRO is LroRemoteRunner.create_lro: the request, then gcp_resources
// naming its operation (a VertexLro).
func (g *gcpcRun) createLRO(ctx context.Context, api PipelineGoogleAPIs, location, method, url string, body []byte) (map[string]any, error) {
	lro, err := lroRequest(ctx, api, method, url, body)
	if err != nil {
		return nil, err
	}
	name, ok := lro["name"].(string)
	if !ok {
		return nil, fmt.Errorf("KeyError: 'name'")
	}
	if err := g.writeResources("VertexLro", vertexPrefix(location)+name); err != nil {
		return nil, err
	}
	return lro, nil
}

// pollLRO is LroRemoteRunner.poll_lro: until the operation is done, every
// gcpcLROPoll; when the pipeline job is cancelled meanwhile, the operation
// is cancelled (send_cancel_request).
func (g *gcpcRun) pollLRO(ctx context.Context, api PipelineGoogleAPIs, location string, lro map[string]any) (map[string]any, error) {
	name, _ := lro["name"].(string)
	for !truthy(lro["done"]) {
		select {
		case <-time.After(gcpcLROPoll):
		case <-ctx.Done():
			c, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			defer cancel()
			if name != "" {
				_, _ = lroRequest(c, api, "POST", vertexPrefix(location)+name+":cancel", []byte{})
			}
			return nil, ctx.Err()
		}
		next, err := lroRequest(ctx, api, "GET", vertexPrefix(location)+name, []byte{})
		if err != nil {
			if ctx.Err() != nil {
				continue
			}
			return nil, err
		}
		lro = next
	}
	return lro, nil
}

// lroField is a nested key of an operation, as the launcher indexes it
// (a missing key is Python's KeyError).
func lroField(m map[string]any, keys ...string) (any, error) {
	var v any = m
	for _, k := range keys {
		mm, _ := v.(map[string]any)
		x, ok := mm[k]
		if !ok {
			return nil, fmt.Errorf("KeyError: '%s'", k)
		}
		v = x
	}
	return v, nil
}

// payloadJSON is json.loads(payload, strict=False).
func (g *gcpcRun) payloadJSON() (map[string]any, error) {
	var p map[string]any
	if err := json.Unmarshal([]byte(g.args["payload"]), &p); err != nil {
		return nil, fmt.Errorf("the launcher's --payload is not JSON: %v", err)
	}
	return p, nil
}

func (g *gcpcRun) checkType(want string) error {
	if g.args["type"] != want {
		return fmt.Errorf("Incorrect job type: %s", g.args["type"])
	}
	return nil
}

// createEndpoint is create_endpoint.remote_runner.create_endpoint.
func (g *gcpcRun) createEndpoint(ctx context.Context, project, location string) error {
	if err := g.checkType("CreateEndpoint"); err != nil {
		return err
	}
	api, err := g.googleAPIs("Endpoint create")
	if err != nil {
		return err
	}
	spec, err := g.payloadJSON()
	if err != nil {
		return err
	}
	if err := g.insertSystemLabels(spec); err != nil {
		return err
	}
	body, _ := json.Marshal(removeEmpty(spec))
	prefix := vertexPrefix(location)
	lro, err := g.createLRO(ctx, api, location, "POST", prefix+"projects/"+project+"/locations/"+location+"/endpoints", body)
	if err != nil {
		return err
	}
	if lro, err = g.pollLRO(ctx, api, location, lro); err != nil {
		return err
	}
	v, err := lroField(lro, "response", "name")
	if err != nil {
		return err
	}
	name, _ := v.(string)
	return g.writeOutputs(gcpcArtifact{name: "endpoint", uri: prefix + name, metadata: map[string]any{"resourceName": name}})
}

// endpointLocation is the location the launchers read from an endpoint's
// name, or their error.
func endpointLocation(name string) (string, error) {
	m := gcpcEndpointNameRE.FindStringSubmatch(name)
	if m == nil {
		return "", fmt.Errorf("Invalid endpoint name: %s. Expect: %s.", name, "projects/[project_id]/locations/[location]/endpoints/[endpoint_id]")
	}
	return m[3], nil
}

func modelLocation(name, shown string) (string, error) {
	m := gcpcModelNameRE.FindStringSubmatch(name)
	if m == nil {
		return "", fmt.Errorf("Invalid model name: %s. Expect: %s.", shown, "projects/[project_id]/locations/[location]/models/[model_id]")
	}
	return m[3], nil
}

// stringField is request[key] as the launcher reads it.
func stringField(req map[string]any, key string) (string, error) {
	v, ok := req[key]
	if !ok {
		return "", fmt.Errorf("KeyError: '%s'", key)
	}
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("TypeError: expected string or bytes-like object, got '%s'", pyTypeName(v))
	}
	return s, nil
}

// deployModel is deploy_model.remote_runner.deploy_model.
func (g *gcpcRun) deployModel(ctx context.Context) error {
	if err := g.checkType("DeployModel"); err != nil {
		return err
	}
	return g.endpointLRO(ctx, "Model deploy", "deployModel")
}

// deleteEndpoint is delete_endpoint.remote_runner.delete_endpoint.
func (g *gcpcRun) deleteEndpoint(ctx context.Context) error {
	if err := g.checkType("DeleteEndpoint"); err != nil {
		return err
	}
	return g.endpointLRO(ctx, "Endpoint delete", "")
}

// endpointLRO posts the payload to ENDPOINT:verb (or deletes the endpoint
// when verb is ""), then polls the operation.
func (g *gcpcRun) endpointLRO(ctx context.Context, what, verb string) error {
	api, err := g.googleAPIs(what)
	if err != nil {
		return err
	}
	p, err := g.payloadJSON()
	if err != nil {
		return err
	}
	req, _ := removeEmpty(p).(map[string]any)
	endpoint, err := stringField(req, "endpoint")
	if err != nil {
		return err
	}
	location, err := endpointLocation(endpoint)
	if err != nil {
		return err
	}
	var lro map[string]any
	if verb == "" {
		lro, err = g.createLRO(ctx, api, location, "DELETE", "https://"+location+"-aiplatform.googleapis.com/v1/"+endpoint, []byte{})
	} else {
		body, _ := json.Marshal(req)
		lro, err = g.createLRO(ctx, api, location, "POST", vertexPrefix(location)+endpoint+":"+verb, body)
	}
	if err != nil {
		return err
	}
	_, err = g.pollLRO(ctx, api, location, lro)
	return err
}

// undeployModel is undeploy_model.remote_runner.undeploy_model.
func (g *gcpcRun) undeployModel(ctx context.Context) error {
	if err := g.checkType("UndeployModel"); err != nil {
		return err
	}
	api, err := g.googleAPIs("Model undeploy")
	if err != nil {
		return err
	}
	p, err := g.payloadJSON()
	if err != nil {
		return err
	}
	req, _ := removeEmpty(p).(map[string]any)
	endpointName, err := stringField(req, "endpoint")
	if err != nil {
		return err
	}
	location, err := endpointLocation(endpointName)
	if err != nil {
		return err
	}
	endpoint, err := lroRequest(ctx, api, "GET", vertexPrefix(location)+endpointName, []byte{})
	if err != nil {
		return err
	}
	full, err := stringField(req, "model")
	if err != nil {
		return err
	}
	// full_model_name.rsplit('@'): more than one @ cannot be unpacked.
	noVersion, version, hasVersion := full, "", false
	if parts := strings.Split(full, "@"); len(parts) == 2 {
		noVersion, version, hasVersion = parts[0], parts[1], true
	} else if len(parts) > 2 {
		return fmt.Errorf("ValueError: too many values to unpack (expected 2)")
	}
	deployed, ok := endpoint["deployedModels"]
	if !ok {
		return fmt.Errorf("KeyError: 'deployedModels'")
	}
	list, _ := deployed.([]any)
	id := ""
	for _, d := range list {
		dm, _ := d.(map[string]any)
		if dm["model"] != noVersion {
			continue
		}
		if hasVersion {
			v, ok := dm["modelVersionId"]
			if !ok {
				return fmt.Errorf("KeyError: 'modelVersionId'")
			}
			if v != version {
				continue
			}
		}
		if id, _ = dm["id"].(string); id == "" {
			return fmt.Errorf("KeyError: 'id'")
		}
		break
	}
	if id == "" {
		return fmt.Errorf("Model %s not found at endpoint %s.", full, endpointName)
	}
	body := map[string]any{"deployed_model_id": id}
	if ts, ok := req["traffic_split"]; ok {
		body["traffic_split"] = ts
	}
	if location, err = modelLocation(noVersion, full); err != nil {
		return err
	}
	b, _ := json.Marshal(body)
	lro, err := g.createLRO(ctx, api, location, "POST", vertexPrefix(location)+endpointName+":undeployModel", b)
	if err != nil {
		return err
	}
	_, err = g.pollLRO(ctx, api, location, lro)
	return err
}

// deleteModel is delete_model.remote_runner.delete_model: the whole model,
// its version (@VERSION) dropped from the name.
func (g *gcpcRun) deleteModel(ctx context.Context) error {
	if err := g.checkType("DeleteModel"); err != nil {
		return err
	}
	api, err := g.googleAPIs("Model delete")
	if err != nil {
		return err
	}
	p, err := g.payloadJSON()
	if err != nil {
		return err
	}
	req, _ := removeEmpty(p).(map[string]any)
	name, err := stringField(req, "model")
	if err != nil {
		return err
	}
	location, err := modelLocation(name, name)
	if err != nil {
		return err
	}
	if i := strings.LastIndex(name, "@"); i >= 0 {
		name = name[:i]
	}
	lro, err := g.createLRO(ctx, api, location, "DELETE", vertexPrefix(location)+name, []byte{})
	if err != nil {
		return err
	}
	_, err = g.pollLRO(ctx, api, location, lro)
	return err
}

// exportModel is export_model.remote_runner.export_model.
func (g *gcpcRun) exportModel(ctx context.Context) error {
	if err := g.checkType("ExportModel"); err != nil {
		return err
	}
	api, err := g.googleAPIs("Model export")
	if err != nil {
		return err
	}
	p, err := g.payloadJSON()
	if err != nil {
		return err
	}
	req, _ := removeEmpty(p).(map[string]any)
	name, err := stringField(req, "name")
	if err != nil {
		return err
	}
	location, err := modelLocation(name, name)
	if err != nil {
		return err
	}
	body, _ := json.Marshal(req)
	lro, err := g.createLRO(ctx, api, location, "POST", vertexPrefix(location)+name+":export", body)
	if err != nil {
		return err
	}
	if lro, err = g.pollLRO(ctx, api, location, lro); err != nil {
		return err
	}
	info, err := lroField(lro, "metadata", "outputInfo")
	if err != nil {
		return err
	}
	out := g.args["output_info"]
	if out == "" {
		return fmt.Errorf("the launcher has no --output_info")
	}
	b, _ := json.Marshal(info)
	return os.WriteFile(g.local(out), pyJSONDumps(b), 0o666)
}

// uploadModel is upload_model.remote_runner.upload_model.
func (g *gcpcRun) uploadModel(ctx context.Context, project, location string) error {
	if err := g.checkType("UploadModel"); err != nil {
		return err
	}
	api, err := g.googleAPIs("Model upload")
	if err != nil {
		return err
	}
	spec, err := g.payloadJSON()
	if err != nil {
		return err
	}
	if err := g.insertSystemLabels(spec); err != nil {
		return err
	}
	// append_unmanaged_model_artifact_into_payload.
	if list := g.ins.arts["unmanaged_container_model"]; len(list) > 0 {
		md := list[0].Metadata
		ps, ok := md["predictSchemata"]
		if !ok {
			ps = map[string]any{}
		}
		cs, ok := md["containerSpec"]
		if !ok {
			cs = map[string]any{}
		}
		spec["predict_schemata"] = camelToSnakeKeys(ps)
		spec["container_spec"] = camelToSnakeKeys(cs)
		spec["artifact_uri"] = list[0].URI
	}
	model := removeEmpty(spec).(map[string]any)
	req := map[string]any{"model": model}
	if parent := g.args["parent_model_name"]; parent != "" {
		if i := strings.LastIndex(parent, "@"); i >= 0 {
			parent = parent[:i]
		}
		req["parent_model"] = parent
	}
	// explanation_spec.metadata, put back when the payload's is not empty.
	if es, ok := spec["explanation_spec"].(map[string]any); ok {
		if md, ok := es["metadata"]; ok && truthy(md) {
			mes, _ := model["explanation_spec"].(map[string]any)
			if mes == nil {
				return fmt.Errorf("KeyError: 'explanation_spec'")
			}
			mes["metadata"] = md
		}
	}
	body, _ := json.Marshal(req)
	prefix := vertexPrefix(location)
	lro, err := g.createLRO(ctx, api, location, "POST", prefix+"projects/"+project+"/locations/"+location+"/models:upload", body)
	if err != nil {
		return err
	}
	if lro, err = g.pollLRO(ctx, api, location, lro); err != nil {
		return err
	}
	v, err := lroField(lro, "response", "model")
	if err != nil {
		return err
	}
	name, _ := v.(string)
	if resp, _ := lro["response"].(map[string]any); resp != nil {
		if ver, ok := resp["modelVersionId"]; ok {
			name += "@" + pyStr(ver)
		}
	}
	return g.writeOutputs(gcpcArtifact{name: "model", uri: prefix + name, metadata: map[string]any{"resourceName": name}})
}

// getModel is get_model.remote_runner.get_model: the model's
// projects/P/locations/L/models/MODEL_NAME, read; "model" names it at its
// version ID.
func (g *gcpcRun) getModel(ctx context.Context) error {
	project, location := g.args["project"], g.args["location"]
	if location == "" || project == "" {
		return fmt.Errorf("Model resource name must be in the format projects/{project}/locations/{location}/models/{model_name}")
	}
	api, err := g.googleAPIs("Model get")
	if err != nil {
		return err
	}
	prefix := vertexPrefix(location)
	name := "projects/" + project + "/locations/" + location + "/models/" + g.args["model_name"]
	code, out, err := api.GoogleREST(ctx, "GET", prefix+name, nil)
	if err != nil {
		return err
	}
	var m struct {
		Name      string `json:"name"`
		VersionID string `json:"versionId"`
		Error     *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(out, &m); err != nil {
		return fmt.Errorf("the response of GET %s is not JSON: %s", prefix+name, bytes.TrimSpace(out))
	}
	if code/100 != 2 {
		// google.api_core's GoogleAPICallError: "CODE MESSAGE".
		msg := strings.TrimSpace(string(out))
		if m.Error != nil {
			msg = m.Error.Message
		}
		return fmt.Errorf("%d %s", code, msg)
	}
	base, _, _ := strings.Cut(m.Name, "@")
	full := base + "@" + m.VersionID
	return g.writeOutputs(gcpcArtifact{name: "model", uri: prefix + full, metadata: map[string]any{"resourceName": full}})
}

// pyStr is str(v) of a JSON value.
func pyStr(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	b, _ := json.Marshal(v)
	return pyReprJSON(b)
}

// pyJSONDumps is Python's json.dumps of a JSON value: ", " and ": "
// separators, non-ASCII escaped.
func pyJSONDumps(b []byte) []byte {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var w bytes.Buffer
	var write func() error
	write = func() error {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		switch t := tok.(type) {
		case json.Delim:
			end := byte('}')
			if t == '[' {
				end = ']'
			}
			w.WriteByte(byte(t))
			for i := 0; dec.More(); i++ {
				if i > 0 {
					w.WriteString(", ")
				}
				if t == '{' {
					k, _ := dec.Token()
					w.WriteString(pyJSONString(k.(string)))
					w.WriteString(": ")
				}
				if err := write(); err != nil {
					return err
				}
			}
			_, _ = dec.Token()
			w.WriteByte(end)
		case string:
			w.WriteString(pyJSONString(t))
		case json.Number:
			w.WriteString(t.String())
		case bool:
			w.WriteString(strconv.FormatBool(t))
		case nil:
			w.WriteString("null")
		}
		return nil
	}
	if err := write(); err != nil {
		return b
	}
	return w.Bytes()
}

// pyJSONString is a string as json.dumps (ensure_ascii) writes it.
func pyJSONString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"':
			b.WriteString(`\"`)
		case r == '\\':
			b.WriteString(`\\`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\b':
			b.WriteString(`\b`)
		case r == '\f':
			b.WriteString(`\f`)
		case r < 0x20 || r > 0x7e:
			if r > 0xffff {
				r -= 0x10000
				fmt.Fprintf(&b, `\u%04x\u%04x`, 0xd800+(r>>10), 0xdc00+(r&0x3ff))
			} else {
				fmt.Fprintf(&b, `\u%04x`, r)
			}
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// pyReprJSON is repr() of the value json.loads makes of b: a dict in its
// keys' order, ints and floats as Python prints them, True/False/None.
func pyReprJSON(b []byte) string {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var w strings.Builder
	var write func() error
	write = func() error {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		switch t := tok.(type) {
		case json.Delim:
			end := "}"
			if t == '[' {
				end = "]"
			}
			w.WriteString(string(t))
			for i := 0; dec.More(); i++ {
				if i > 0 {
					w.WriteString(", ")
				}
				if t == '{' {
					k, _ := dec.Token()
					w.WriteString(pyReprString(k.(string)))
					w.WriteString(": ")
				}
				if err := write(); err != nil {
					return err
				}
			}
			_, _ = dec.Token()
			w.WriteString(end)
		case string:
			w.WriteString(pyReprString(t))
		case json.Number:
			w.WriteString(pyReprNumber(t))
		case bool:
			if t {
				w.WriteString("True")
			} else {
				w.WriteString("False")
			}
		case nil:
			w.WriteString("None")
		}
		return nil
	}
	if err := write(); err != nil {
		return strings.TrimSpace(string(b))
	}
	return w.String()
}

// pyReprNumber is repr() of a JSON number as json.loads makes it: an int
// when it has no fraction or exponent, else a float.
func pyReprNumber(n json.Number) string {
	s := n.String()
	if !strings.ContainsAny(s, ".eE") {
		return s
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return s
	}
	return pyFloatRepr(f)
}

// pyFloatRepr is repr() of a float: the shortest round-tripping digits,
// scientific below 1e-4 and from 1e16, ".0" on an integral value.
func pyFloatRepr(f float64) string {
	abs := f
	if abs < 0 {
		abs = -abs
	}
	if abs != 0 && (abs < 1e-4 || abs >= 1e16) {
		s := strconv.FormatFloat(f, 'e', -1, 64)
		mant, exp, _ := strings.Cut(s, "e")
		sign := exp[0]
		exp = strings.TrimLeft(exp[1:], "0")
		if len(exp) < 2 {
			exp = strings.Repeat("0", 2-len(exp)) + exp
		}
		if sign == '+' {
			return mant + "e+" + exp
		}
		return mant + "e-" + exp
	}
	s := strconv.FormatFloat(f, 'f', -1, 64)
	if !strings.Contains(s, ".") {
		s += ".0"
	}
	return s
}

// pyReprString is repr() of a str: single quotes unless it holds a single
// quote and no double one.
func pyReprString(s string) string {
	q := byte('\'')
	if strings.Contains(s, "'") && !strings.Contains(s, `"`) {
		q = '"'
	}
	var b strings.Builder
	b.WriteByte(q)
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		i += size
		switch {
		case r == utf8.RuneError && size == 1:
			fmt.Fprintf(&b, `\x%02x`, s[i-1])
		case r == '\\':
			b.WriteString(`\\`)
		case byte(r) == q && r < 0x80:
			b.WriteByte('\\')
			b.WriteByte(q)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\x%02x`, r)
		case r >= 0x80 && !unicode.IsPrint(r):
			switch {
			case r <= 0xff:
				fmt.Fprintf(&b, `\x%02x`, r)
			case r <= 0xffff:
				fmt.Fprintf(&b, `\u%04x`, r)
			default:
				fmt.Fprintf(&b, `\U%08x`, r)
			}
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte(q)
	return b.String()
}

// pyTypeName is type(v).__name__ of a JSON value.
func pyTypeName(v any) string {
	switch v.(type) {
	case nil:
		return "NoneType"
	case bool:
		return "bool"
	case float64:
		return "float"
	case string:
		return "str"
	case []any:
		return "list"
	case map[string]any:
		return "dict"
	}
	return "object"
}
