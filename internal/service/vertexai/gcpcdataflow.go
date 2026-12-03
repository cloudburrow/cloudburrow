package vertexai

// Google Cloud Pipeline Components' Dataflow components (#2362), run as
// GCPC 2.23.0's launchers run them (read 2026-12-01, the wheel's own
// source), against the instance's Dataflow:
//   - DataflowPythonJobOp (container.v1.dataflow.dataflow_launcher): the
//     program's file, its requirements file and any --requirements_file,
//     --setup_file, --sdk_location or --extra_package of args are staged
//     from Cloud Storage, the requirements pip-installed, and
//     python3 -u FILE --runner DataflowRunner --project P --region L
//     --temp_location T ARGS... run until its output names the job's
//     console URL; gcp_resources names the job (resourceType DataflowJob,
//     https://dataflow.googleapis.com/v1b3/projects/P/locations/L/jobs/ID).
//     The launcher does not wait for the job: WaitGcpResourcesOp does.
//   - DataflowFlexTemplateJobOp (container.preview.dataflow.flex_template.
//     launcher): the payload, empty fields removed, a job name made when it
//     has none, is POSTed to flexTemplates:launch; gcp_resources names the
//     launched job (resourceType the --type argument, DataflowJob).
//   - WaitGcpResourcesOp (container.v1.wait_gcp_resources.launcher): the one
//     DataflowJob of its gcp_resources is polled every 20 seconds until it
//     is JOB_STATE_DONE (the task succeeds) or another terminal state (it
//     fails); a cancelled pipeline job cancels the Dataflow job, as the
//     launcher's SIGTERM handler does (jobs.update with requestedState
//     JOB_STATE_CANCELLED).
// Each error is the launcher's text. The run's system labels
// (VERTEX_AI_PIPELINES_RUN_LABELS: its billing ID label) go on each job as
// the launchers put them: --labels K=V ahead of the program's arguments,
// and launch_parameter.environment.additional_user_labels. The launcher
// has no route to PyPI: a requirements file's pip index that is an
// Artifact Registry Python repository is the instance's (Program.IndexHosts).

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// PipelineDataflow is a PipelineRunner that can also reach the instance's
// Dataflow (#2362).
type PipelineDataflow interface {
	// DataflowREST calls the instance's Dataflow v1b3 REST API as the
	// run's identity: path is from /v1b3/.
	DataflowREST(ctx context.Context, method, path string, body []byte) (int, []byte, error)
	// RunDataflowPython runs p as GCPC's Dataflow launcher runs its
	// program, in a container with Apache Beam whose DataflowRunner
	// reaches the instance's Dataflow, passing each line it prints to
	// line until line answers true. An error is a *DataflowRequirementsError
	// when pip install of p.Requirements failed.
	RunDataflowPython(ctx context.Context, p DataflowPython, line func(string) bool) error
}

// DataflowPython is one run of a DataflowPythonJobOp program.
type DataflowPython struct {
	Project string
	// Files is the host directory of the staged files, mounted at /gcpc.
	Files string
	// Requirements is the staged requirements file's container path, or "".
	Requirements string
	// Command is python3 -u FILE and its arguments, in container paths.
	Command []string
	// IndexHosts are the Artifact Registry Python repository hosts the
	// requirements files name, which the launcher resolves to the
	// instance's Artifact Registry.
	IndexHosts []string
}

// pythonIndexHosts are the Artifact Registry Python repository hosts
// ({location}-python.pkg.dev) the staged files reqs (container paths
// under /gcpc, dir on the host) name, sorted.
func pythonIndexHosts(dir string, reqs []string) []string {
	seen := map[string]bool{}
	for _, r := range reqs {
		b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(strings.TrimPrefix(r, "/gcpc/"))))
		if err != nil {
			continue
		}
		for _, m := range pyIndexHostRE.FindAllStringSubmatch(strings.ToLower(string(b)), -1) {
			seen[m[1]] = true
		}
	}
	return slices.Sorted(maps.Keys(seen))
}

var pyIndexHostRE = regexp.MustCompile(`https://([a-z0-9-]+-python\.pkg\.dev)(?:[/:\s]|$)`)

// DataflowRequirementsError is pip's failure to install the requirements.
type DataflowRequirementsError struct{ Status int }

func (e *DataflowRequirementsError) Error() string {
	return "pip install exited " + strconv.Itoa(e.Status)
}

const (
	dataflowURIPrefix = "https://dataflow.googleapis.com/v1b3"
	// gcpcWaitPoll is wait_gcp_resources' _POLLING_INTERVAL_IN_SECONDS.
	gcpcWaitPollDefault = 20 * time.Second
)

// gcpcWaitPoll is a var so the package's tests poll faster.
var gcpcWaitPoll = gcpcWaitPollDefault

// dataflowJobIDRE is the launcher's _DATAFLOW_JOB_ID_PATTERN.
var dataflowJobIDRE = regexp.MustCompile(`console.cloud.google.com/dataflow/jobs/(?P<location>[a-z|0-9|A-Z|\-|\_]+)/(?P<job_id>[a-z|0-9|A-Z|\-|\_]+)`)

// dataflowURIRE is wait_gcp_resources' _DATAFLOW_URI_TEMPLATE (re.match:
// anchored at the start only).
var dataflowURIRE = regexp.MustCompile(`^(https://dataflow.googleapis.com/v1b3/projects/(.*)/locations/(.*)/jobs/(.*))`)

// gcpcStagedArgs are the launcher's _ARGS_FILES_TO_STAGE.
var gcpcStagedArgs = map[string]bool{"--requirements_file": true, "--setup_file": true, "--sdk_location": true, "--extra_package": true}

var gcsBlobRE = regexp.MustCompile(`^gs://([^/]+)/(.+)$`)

func (g *gcpcRun) dataflowRunner(what string) (PipelineDataflow, error) {
	df, ok := g.r.runner.(PipelineDataflow)
	if !ok {
		return nil, fmt.Errorf("the %s launcher runs a Dataflow job, and Dataflow is not served on this instance (start with --services including dataflow)", what)
	}
	return df, nil
}

// dataflowPython is DataflowPythonJobOp's launcher: create_python_job.
func (g *gcpcRun) dataflowPython(ctx context.Context, project, location string) error {
	df, err := g.dataflowRunner("Dataflow Python job")
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "cb-gcpc-dataflow-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	n := 0
	// stage_file: each file in a directory of its own, by its base name.
	stage := func(gcsPath string) (string, error) {
		m := gcsBlobRE.FindStringSubmatch(gcsPath)
		if m == nil {
			return "", fmt.Errorf("Path %s is invalid blob path.", gcsPath)
		}
		b, err := g.r.runner.ReadObject(ctx, m[1], m[2], 0)
		if err != nil {
			// google-cloud-storage's NotFound, as blob.download_to_file
			// raises it.
			return "", fmt.Errorf("404 GET https://storage.googleapis.com/download/storage/v1/b/%s/o/%s?alt=media: No such object: %s/%s",
				m[1], url.PathEscape(m[2]), m[1], m[2])
		}
		n++
		sub := "s" + strconv.Itoa(n)
		base := path.Base(m[2])
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			return "", err
		}
		if err := os.WriteFile(filepath.Join(dir, sub, base), b, 0o644); err != nil {
			return "", err
		}
		return "/gcpc/" + sub + "/" + base, nil
	}
	p := DataflowPython{Project: project, Files: dir}
	if req := g.args["requirements_file_path"]; req != "" {
		if p.Requirements, err = stage(req); err != nil {
			return err
		}
	}
	// get_system_label_args_list: the run's system labels, each as
	// --labels K=V, ahead of the arguments, so a user's --labels of the
	// same key comes later and wins.
	var list []string
	sl := g.r.systemLabels()
	for _, k := range slices.Sorted(maps.Keys(sl)) {
		list = append(list, "--labels", k+"="+sl[k])
	}
	if a := g.args["args"]; a != "" {
		var raw []any
		if err := json.Unmarshal([]byte(a), &raw); err != nil {
			return fmt.Errorf("the launcher's --args is not a JSON list: %v", err)
		}
		for _, v := range raw {
			s, ok := v.(string)
			if !ok {
				b, _ := json.Marshal(v)
				s = string(b)
			}
			list = append(list, s)
		}
	}
	file, err := stage(g.args["python_module_path"])
	if err != nil {
		return err
	}
	reqs := []string{}
	if p.Requirements != "" {
		reqs = append(reqs, p.Requirements)
	}
	for i, a := range list {
		if !gcpcStagedArgs[a] {
			continue
		}
		if i+1 >= len(list) {
			return errors.New("list index out of range")
		}
		if list[i+1], err = stage(list[i+1]); err != nil {
			return err
		}
		if a == "--requirements_file" {
			reqs = append(reqs, list[i+1])
		}
	}
	// The Artifact Registry Python repositories the requirements files
	// name (pip's --index-url and --extra-index-url, or a requirement's
	// URL): the launcher's pip, and the SDK's stager's pip download, read
	// them from the instance's Artifact Registry.
	p.IndexHosts = pythonIndexHosts(dir, reqs)
	p.Command = append([]string{"python3", "-u", file, "--runner", "DataflowRunner", "--project", project, "--region", location,
		"--temp_location", g.args["temp_location"]}, list...)
	var jobID, jobLoc string
	err = df.RunDataflowPython(ctx, p, func(line string) bool {
		if m := dataflowJobIDRE.FindStringSubmatch(line); m != nil {
			jobID, jobLoc = m[2], m[1]
			return true
		}
		return false
	})
	var rerr *DataflowRequirementsError
	if errors.As(err, &rerr) {
		// subprocess.check_call's CalledProcessError.
		return fmt.Errorf("Command '['pip', 'install', '-r', '%s']' returned non-zero exit status %d.", p.Requirements, rerr.Status)
	}
	if err != nil {
		return err
	}
	if jobID == "" {
		return errors.New("No dataflow job was found when running the python file.")
	}
	return g.writeResources("DataflowJob", fmt.Sprintf("%s/projects/%s/locations/%s/jobs/%s", dataflowURIPrefix, project, jobLoc, jobID))
}

// dataflowFlexTemplate is DataflowFlexTemplateJobOp's launcher:
// launch_flex_template.
func (g *gcpcRun) dataflowFlexTemplate(ctx context.Context, project, location string) error {
	df, err := g.dataflowRunner("Dataflow Flex Template")
	if err != nil {
		return err
	}
	var spec map[string]any
	if err := json.Unmarshal([]byte(g.args["payload"]), &spec); err != nil {
		return fmt.Errorf("Failed to decode JSON from payload: %s", g.args["payload"])
	}
	// insert_system_labels_into_payload: the run's system labels under
	// launch_parameter.environment.additional_user_labels, the payload's
	// own labels winning a key both have (attach_system_labels).
	lp, _ := spec["launch_parameter"].(map[string]any)
	if lp == nil {
		lp = map[string]any{}
		spec["launch_parameter"] = lp
	}
	env, _ := lp["environment"].(map[string]any)
	if env == nil {
		env = map[string]any{}
		lp["environment"] = env
	}
	labels := map[string]any{}
	for k, v := range g.r.systemLabels() {
		labels[k] = v
	}
	if own, ok := env["additional_user_labels"].(map[string]any); ok {
		maps.Copy(labels, own)
	}
	env["additional_user_labels"] = labels
	spec, _ = removeEmpty(spec).(map[string]any)
	// check_if_job_exists: a retried task whose gcp_resources is written.
	if p := g.args["gcp_resources"]; p != "" {
		if b, err := os.ReadFile(g.local(p)); err == nil && len(b) > 0 {
			return nil
		}
	}
	lp, _ = spec["launch_parameter"].(map[string]any)
	if lp == nil {
		lp = map[string]any{}
		spec["launch_parameter"] = lp
	}
	kind := g.args["type"]
	if _, ok := lp["job_name"]; !ok {
		r := make([]byte, 4)
		_, _ = rand.Read(r)
		lp["job_name"] = strings.Join([]string{strings.ToLower(kind), time.Now().Format("20060102150405"), hex.EncodeToString(r)}, "-")
	}
	body, _ := json.Marshal(spec)
	rel := "/v1b3/projects/" + project + "/locations/" + location + "/flexTemplates:launch"
	code, out, err := df.DataflowREST(ctx, "POST", rel, body)
	if err != nil {
		return err
	}
	var resp map[string]any
	if json.Unmarshal(out, &resp) != nil {
		return fmt.Errorf("Failed to decode JSON from response:\n%s", out)
	}
	if code/100 != 2 {
		// _post_resource's HTTPError text.
		e, _ := resp["error"].(map[string]any)
		st, ok1 := e["status"].(string)
		msg, ok2 := e["message"].(string)
		if !ok1 || !ok2 {
			return errors.New(string(out))
		}
		return fmt.Errorf("Dataflow service returned HTTP status %d from POST: %s. Status: %s, Message: %s",
			code, "https://dataflow.googleapis.com"+rel, st, msg)
	}
	if v, _ := spec["validate_only"].(bool); v {
		return nil
	}
	job, _ := resp["job"].(map[string]any)
	id, _ := job["id"].(string)
	pid, _ := job["projectId"].(string)
	loc, _ := job["location"].(string)
	if id == "" || pid == "" || loc == "" {
		return fmt.Errorf("Dataflow Flex Template launch failed. Cannot determine the job resource uri from the response:\n%s", out)
	}
	return g.writeResources(kind, fmt.Sprintf("%s/projects/%s/locations/%s/jobs/%s", dataflowURIPrefix, pid, loc, id))
}

// dataflowJobTerminal are wait_gcp_resources' _JOB_FAILED_STATES.
var dataflowJobFailed = map[string]bool{"JOB_STATE_STOPPED": true, "JOB_STATE_FAILED": true, "JOB_STATE_CANCELLED": true,
	"JOB_STATE_UPDATED": true, "JOB_STATE_DRAINED": true}

// waitGcpResources is WaitGcpResourcesOp's launcher: wait_gcp_resources.
func (g *gcpcRun) waitGcpResources(ctx context.Context) error {
	payload := g.args["payload"]
	var in struct {
		Resources []struct {
			ResourceType string `json:"resourceType"`
			ResourceURI  string `json:"resourceUri"`
		} `json:"resources"`
	}
	if err := json.Unmarshal([]byte(payload), &in); err != nil {
		return fmt.Errorf("Failed to load JSON: %v.", err)
	}
	if len(in.Resources) != 1 {
		return fmt.Errorf("Invalid payload: %s. Wait component support waiting on only one resource at this moment.", payload)
	}
	if in.Resources[0].ResourceType != "DataflowJob" {
		return fmt.Errorf("Invalid payload: %s. Wait component only support waiting on Dataflow job at this moment.", payload)
	}
	m := dataflowURIRE.FindStringSubmatch(in.Resources[0].ResourceURI)
	if m == nil {
		return fmt.Errorf("Invalid dataflow resource URI: %s. Expect: %s.", in.Resources[0].ResourceURI,
			"https://dataflow.googleapis.com/v1b3/projects/[project_id]/locations/[location]/jobs/[job_id]")
	}
	project, location, jobID := m[2], m[3], m[4]
	if p := g.args["gcp_resources"]; p != "" {
		if err := os.WriteFile(g.local(p), []byte(payload), 0o666); err != nil {
			return err
		}
	}
	df, err := g.dataflowRunner("WaitGcpResources")
	if err != nil {
		return err
	}
	rel := "/v1b3/projects/" + url.PathEscape(project) + "/locations/" + url.PathEscape(location) + "/jobs/" + url.PathEscape(jobID)
	get := func(ctx context.Context) (map[string]any, error) {
		code, out, err := df.DataflowREST(ctx, "GET", rel, nil)
		if err != nil {
			return nil, err
		}
		var job map[string]any
		_ = json.Unmarshal(out, &job)
		if code/100 != 2 {
			return nil, httpError(code, "https://dataflow.googleapis.com"+rel+"?alt=json", job, out)
		}
		return job, nil
	}
	for {
		job, err := get(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return g.cancelDataflowJob(ctx, df, rel)
			}
			return err
		}
		st, _ := job["currentState"].(string)
		switch {
		case st == "JOB_STATE_DONE":
			return nil
		case dataflowJobFailed[st]:
			return fmt.Errorf("Job %s failed with error state: %s.", jobID, st)
		}
		select {
		case <-time.After(gcpcWaitPoll):
		case <-ctx.Done():
			return g.cancelDataflowJob(ctx, df, rel)
		}
	}
}

// cancelDataflowJob is the launcher's _send_cancel_request, made when the
// pipeline job is cancelled: the job, as read, with requestedState
// JOB_STATE_CANCELLED, through jobs.update.
func (g *gcpcRun) cancelDataflowJob(ctx context.Context, df PipelineDataflow, rel string) error {
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	code, out, err := df.DataflowREST(c, "GET", rel, nil)
	if err == nil && code/100 == 2 {
		var job map[string]any
		if json.Unmarshal(out, &job) == nil {
			job["requestedState"] = "JOB_STATE_CANCELLED"
			body, _ := json.Marshal(job)
			_, _, _ = df.DataflowREST(c, "PUT", rel, body)
		}
	}
	return ctx.Err()
}

// httpError is googleapiclient's HttpError text.
func httpError(code int, uri string, body map[string]any, raw []byte) error {
	e, _ := body["error"].(map[string]any)
	msg, ok := e["message"].(string)
	if !ok {
		return fmt.Errorf("<HttpError %d when requesting %s returned \"%s\">", code, uri, strings.TrimSpace(string(raw)))
	}
	details := any(msg)
	for _, k := range []string{"detail", "details", "errors"} {
		if v, ok := e[k]; ok {
			details = v
			break
		}
	}
	d, ok := details.(string)
	if !ok {
		b, _ := json.Marshal(details)
		d = string(b)
	}
	return fmt.Errorf("<HttpError %d when requesting %s returned \"%s\". Details: \"%s\">", code, uri, msg, d)
}
