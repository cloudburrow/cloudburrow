package repo

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"gopkg.in/yaml.v3"
)

// GITHUB_TOKEN has 1,000 REST API requests an hour for the repository, and
// a run's own jobs spent them: main run 49198198654 (Landing 216) failed 42
// compat parts in setup on X-RateLimit-Remaining 0, when some 360 parts
// each made about ten REST calls in fetch-artifact.sh, and the Landing 217
// pull request's build job failed its gh release download of the pinned
// Spanner emulator. A CI job's own downloads now make none: the run's
// artifacts come through the Actions results service with the job's
// runtime token (.github/actions/results-token), as
// actions/download-artifact gets them, and release assets from their
// plain download URLs (docs/ci.md, "Artifacts without the REST API").

// restWorkflowStep is the part of a workflow or composite action step
// these checks read.
type restWorkflowStep struct {
	Name string            `yaml:"name"`
	Uses string            `yaml:"uses"`
	Run  string            `yaml:"run"`
	Env  map[string]string `yaml:"env"`
	With map[string]any    `yaml:"with"`
}

type restWorkflowJob struct {
	Name     string `yaml:"name"`
	Strategy *struct {
		Matrix any `yaml:"matrix"`
	} `yaml:"strategy"`
	Steps []restWorkflowStep `yaml:"steps"`
}

// restWorkflows: every workflow's jobs, aliases (steps: *compat-steps)
// resolved by the YAML decoder.
func restWorkflows(t *testing.T) map[string]map[string]restWorkflowJob {
	t.Helper()
	files, err := filepath.Glob(filepath.Join("..", "..", ".github", "workflows", "*.yml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no workflows (%v)", err)
	}
	out := map[string]map[string]restWorkflowJob{}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var wf struct {
			Jobs map[string]restWorkflowJob `yaml:"jobs"`
		}
		if err := yaml.Unmarshal(raw, &wf); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		out[filepath.Base(f)] = wf.Jobs
	}
	return out
}

// restActionSteps: a local composite action's steps, nil for any other.
func restActionSteps(t *testing.T, uses string) []restWorkflowStep {
	t.Helper()
	if !strings.HasPrefix(uses, "./.github/actions/") {
		return nil
	}
	raw, err := os.ReadFile(filepath.Join("..", "..", strings.TrimPrefix(uses, "./"), "action.yml"))
	if err != nil {
		t.Fatalf("%s: %v", uses, err)
	}
	var a struct {
		Runs struct {
			Steps []restWorkflowStep `yaml:"steps"`
		} `yaml:"runs"`
	}
	if err := yaml.Unmarshal(raw, &a); err != nil {
		t.Fatalf("%s: %v", uses, err)
	}
	return a.Runs.Steps
}

// restStepCode: what a step runs, its own run: block and its local
// action's, recursively, without comment lines.
func restStepCode(t *testing.T, s restWorkflowStep) string {
	t.Helper()
	var b strings.Builder
	for _, line := range strings.Split(s.Run, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "#") {
			b.WriteString(line + "\n")
		}
	}
	for _, sub := range restActionSteps(t, s.Uses) {
		b.WriteString(restStepCode(t, sub))
	}
	return b.String()
}

// restFetchesRunArtifacts: whether a step's code lists or downloads the
// run's artifacts through the scripts that need the results service: a
// fetch-artifact.sh but --from-main (an earlier run's, which only the
// REST API lists), wait-artifact.sh, dataflow-part-templates.sh (which
// runs fetch-artifact.sh), or kindblock's on-demand node-images fetch.
func restFetchesRunArtifacts(t *testing.T, s restWorkflowStep) string {
	t.Helper()
	code := restStepCode(t, s)
	for _, line := range strings.Split(code, "\n") {
		switch {
		case strings.Contains(line, "fetch-artifact.sh") && !strings.Contains(line, "--from-main"):
			return "fetch-artifact.sh"
		case strings.Contains(line, "wait-artifact.sh"):
			return "wait-artifact.sh"
		case strings.Contains(line, "dataflow-part-templates.sh"):
			return "dataflow-part-templates.sh"
		}
	}
	if s.Env["KINDBLOCK_FETCH_NODE_IMAGES"] == "1" {
		return "kindblock's node-images fetch (KINDBLOCK_FETCH_NODE_IMAGES)"
	}
	return ""
}

const resultsTokenAction = "./.github/actions/results-token"

// restAPIMatrixAllowed: the matrix jobs outside every push's and pull
// request's run whose few REST calls are allowed, and why.
var restAPIMatrixAllowed = map[string]string{
	// The upgrade nightly's few parts download an older release's archive
	// and checksums (gh release download, through bounded.sh): a handful
	// of calls a night, not a run's hundreds.
	"upgrade.yml upgrade": "a nightly's few parts",
	// The release's smoke parts read the release's formula while it is
	// still a draft, which no plain download URL serves.
	"release.yml smoke": "a draft release's asset",
}

// Every job that lists or downloads its run's artifacts through
// fetch-artifact.sh or wait-artifact.sh runs the results-token action
// before it, so they make no REST call; and no compat or matrix job's step
// calls the REST API for release assets or artifacts. A step a run repeats
// in hundreds of parts would spend GITHUB_TOKEN's 1,000 requests an hour.
func TestCIJobsFetchArtifactsWithoutTheRESTAPI(t *testing.T) {
	rest := regexp.MustCompile(`\bgh (release|run download|api)\b|api\.github\.com|GITHUB_API_URL|/actions/artifacts|/releases/assets`)
	need := 0
	for file, jobs := range restWorkflows(t) {
		names := make([]string, 0, len(jobs))
		for n := range jobs {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, name := range names {
			job := jobs[name]
			token := -1
			for i, s := range job.Steps {
				if s.Uses == resultsTokenAction && token < 0 {
					token = i
				}
				if what := restFetchesRunArtifacts(t, s); what != "" {
					need++
					if token < 0 {
						t.Errorf("%s's %s job runs %s in step %d (%q) without %s before it: every artifact would cost REST API calls (main run 49198198654)",
							file, name, what, i+1, s.Name, resultsTokenAction)
					}
				}
			}
			matrix := job.Strategy != nil && job.Strategy.Matrix != nil
			if !matrix && !strings.HasPrefix(name, "compat") || restAPIMatrixAllowed[file+" "+name] != "" {
				continue
			}
			for i, s := range job.Steps {
				if m := rest.FindString(restStepCode(t, s)); m != "" {
					t.Errorf("%s's %s job (a compat or matrix job) calls the GitHub REST API in step %d (%q): %q; fetch release assets from their plain download URL and the run's artifacts with fetch-artifact.sh after %s",
						file, name, i+1, s.Name, m, resultsTokenAction)
				}
				if strings.HasPrefix(s.Uses, "actions/download-artifact@") && s.With["github-token"] != nil {
					t.Errorf("%s's %s job's step %d (%q) gives actions/download-artifact a github-token, which lists artifacts through the REST API",
						file, name, i+1, s.Name)
				}
			}
		}
	}
	if need == 0 {
		t.Fatal("no job fetches its run's artifacts: the check matched nothing")
	}

	// kindblock's on-demand node-images fetches (crossservice and localai
	// parts of run 49198198654 lost agnhost and nfs to the rate limit)
	// run fetch-artifact.sh, inheriting the block step's environment and
	// so the results token, never gh run download's REST path.
	kb, err := os.ReadFile(filepath.Join("..", "..", "scripts", "kind-egress-block.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(kb), `export KINDBLOCK_FETCH_SCRIPT="$PWD/.github/scripts/fetch-artifact.sh"`) {
		t.Error("scripts/kind-egress-block.sh no longer hands kindblock fetch-artifact.sh for its node-images fetches: it would fall back to gh run download and the REST API")
	}

	// The release asset the build job downloads comes from its plain URL,
	// never through gh or the API.
	raw, err := os.ReadFile(filepath.Join("..", "..", "scripts", "spanner-emulator-fetch.sh"))
	if err != nil {
		t.Fatal(err)
	}
	var code []string
	for _, line := range strings.Split(string(raw), "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "#") {
			code = append(code, line)
		}
	}
	src := strings.Join(code, "\n")
	if m := regexp.MustCompile(`\bgh\b|api\.github\.com`).FindString(src); m != "" {
		t.Errorf("scripts/spanner-emulator-fetch.sh uses %q: the pinned release asset must come from its plain download URL", m)
	}
	if !strings.Contains(src, `/releases/download/$tag/$archive`) || !strings.Contains(src, `sha256 -c "SHA256SUMS-$arch"`) {
		t.Error("scripts/spanner-emulator-fetch.sh no longer downloads the release's plain URL and checks the pinned SHA-256")
	}
}

// fakeResultsService serves the results service's ListArtifacts and
// GetSignedArtifactURL for a fakeArtifactAPI's artifacts, and the blobs;
// a REST API call is counted, and answered 500.
type fakeResultsService struct {
	api *fakeArtifactAPI
	t   *testing.T

	mu        sync.Mutex
	listCalls int
	urlCalls  int
	restCalls []string
}

func (f *fakeResultsService) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	const svc = "/twirp/github.actions.results.api.v1.ArtifactService/"
	if strings.HasPrefix(r.URL.Path, "/blob/") {
		f.api.ServeHTTP(w, r)
		return
	}
	if !strings.HasPrefix(r.URL.Path, svc) {
		f.mu.Lock()
		f.restCalls = append(f.restCalls, r.URL.String())
		f.mu.Unlock()
		http.Error(w, "the REST API was called", http.StatusInternalServerError)
		return
	}
	if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer runtime-token" || r.Header.Get("Content-Type") != "application/json" {
		f.t.Errorf("%s %s: Authorization %q, Content-Type %q", r.Method, r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("Content-Type"))
		http.Error(w, `{"code":"unauthenticated"}`, http.StatusUnauthorized)
		return
	}
	var req map[string]string
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		f.t.Errorf("%s: %v", r.URL.Path, err)
		http.Error(w, `{"code":"malformed"}`, http.StatusBadRequest)
		return
	}
	if req["workflow_run_backend_id"] != "run-backend" {
		f.t.Errorf("%s: workflow_run_backend_id %q", r.URL.Path, req["workflow_run_backend_id"])
	}
	f.api.mu.Lock()
	defer f.api.mu.Unlock()
	f.mu.Lock()
	defer f.mu.Unlock()
	switch strings.TrimPrefix(r.URL.Path, svc) {
	case "ListArtifacts":
		f.listCalls++
		if req["workflow_job_run_backend_id"] != "job-backend" {
			f.t.Errorf("ListArtifacts: workflow_job_run_backend_id %q", req["workflow_job_run_backend_id"])
		}
		type art struct {
			Run    string `json:"workflow_run_backend_id"`
			Job    string `json:"workflow_job_run_backend_id"`
			ID     string `json:"database_id"`
			Name   string `json:"name"`
			Size   string `json:"size"`
			Digest string `json:"digest"`
		}
		arts := []art{}
		for _, a := range f.api.arts {
			if n, ok := req["name_filter"]; ok && n != a.name {
				continue
			}
			arts = append(arts, art{"run-backend", fmt.Sprintf("uploader-%d", a.id), strconv.FormatInt(a.id, 10), a.name, strconv.Itoa(len(a.zip)), a.digest})
		}
		json.NewEncoder(w).Encode(map[string]any{"artifacts": arts})
	case "GetSignedArtifactURL":
		f.urlCalls++
		for _, a := range f.api.arts {
			if a.name == req["name"] && req["workflow_job_run_backend_id"] == fmt.Sprintf("uploader-%d", a.id) {
				json.NewEncoder(w).Encode(map[string]string{"signed_url": fmt.Sprintf("http://%s/blob/%d", r.Host, a.id)})
				return
			}
		}
		http.Error(w, `{"code":"not_found"}`, http.StatusNotFound)
	default:
		http.NotFound(w, r)
	}
}

// runResultsScript runs a CI script against the fake as a job that ran
// the results-token action would, with GITHUB_ACTIONS=true.
func runResultsScript(t *testing.T, f *fakeResultsService, script string, withToken bool, args ...string) (error, string, string) {
	t.Helper()
	for _, tool := range []string{"bash", "curl", "jq", "unzip", "sha256sum"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not on PATH", tool)
		}
	}
	path, err := filepath.Abs(filepath.Join("..", "..", ".github", "scripts", script))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	tmp := t.TempDir()
	tokenFile := filepath.Join(tmp, "actions-results-token")
	if err := os.WriteFile(tokenFile, []byte("runtime-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(tmp, "out")
	if script == "fetch-artifact.sh" {
		args = append([]string{dest}, args...)
	}
	cmd := exec.Command("bash", append([]string{path}, args...)...)
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + tmp,
		"GITHUB_ACTIONS=true",
		"GH_TOKEN=rest-token",
		"GITHUB_REPOSITORY=o/r",
		"GITHUB_RUN_ID=7",
		"GITHUB_API_URL=" + srv.URL,
		"RUNNER_TEMP=" + tmp,
		"WAIT_ARTIFACT_POLL=1",
	}
	if withToken {
		cmd.Env = append(cmd.Env,
			"FETCH_RESULTS_URL="+srv.URL+"/",
			"FETCH_RESULTS_TOKEN_FILE="+tokenFile,
			"FETCH_RESULTS_RUN=run-backend",
			"FETCH_RESULTS_JOB=job-backend")
	}
	out, err := cmd.CombinedOutput()
	return err, string(out), dest
}

// fetch-artifact.sh and wait-artifact.sh in a job that ran results-token:
// a plain name, a glob (the newest artifact of each name) and a wait, each
// through the results service alone, the zip checked against its digest;
// a bad digest fails; and in GitHub Actions without the token both refuse
// to run rather than call the REST API.
func TestFetchArtifactThroughTheResultsService(t *testing.T) {
	newFake := func() *fakeResultsService {
		api := fakeRunArtifacts(t)
		// An older copy of alloydb-images-14 (a re-run's): the glob takes
		// the newest alone.
		old := newFakeArtifact(t, 5, "alloydb-images-14")
		api.arts = append(api.arts, old)
		return &fakeResultsService{api: api, t: t}
	}

	f := newFake()
	err, out, dest := runResultsScript(t, f, "fetch-artifact.sh", true, "test-binaries")
	if err != nil {
		t.Fatalf("fetch-artifact.sh test-binaries: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(dest, "test-binaries.tar")); err != nil {
		t.Errorf("test-binaries was not extracted: %v\n%s", err, out)
	}
	if f.listCalls != 1 || f.urlCalls != 1 || len(f.restCalls) != 0 {
		t.Errorf("a plain name: %d ListArtifacts, %d GetSignedArtifactURL and REST calls %q; want 1, 1 and none\n%s", f.listCalls, f.urlCalls, f.restCalls, out)
	}

	f = newFake()
	err, out, dest = runResultsScript(t, f, "fetch-artifact.sh", true, "alloydb-images-*")
	if err != nil {
		t.Fatalf("fetch-artifact.sh 'alloydb-images-*': %v\n%s", err, out)
	}
	for _, n := range []string{"14", "15", "16", "17", "18"} {
		if _, err := os.Stat(filepath.Join(dest, "alloydb-images-"+n+".tar")); err != nil {
			t.Errorf("alloydb-images-%s was not extracted: %v", n, err)
		}
	}
	if f.listCalls != 1 || f.urlCalls != 5 || len(f.restCalls) != 0 || f.api.fetchedBlob[5] != 0 {
		t.Errorf("a glob: %d ListArtifacts, %d GetSignedArtifactURL, REST calls %q, the older copy's blob fetched %d times; want 1, 5, none and 0\n%s",
			f.listCalls, f.urlCalls, f.restCalls, f.api.fetchedBlob[5], out)
	}

	f = newFake()
	for _, a := range f.api.arts {
		if a.name == "test-binaries" {
			a.digest = "sha256:" + strings.Repeat("0", 64)
		}
	}
	if err, out, _ := runResultsScript(t, f, "fetch-artifact.sh", true, "test-binaries"); err == nil || !strings.Contains(out, "digest sha256:") {
		t.Errorf("a zip whose digest is not the service's was taken: %v\n%s", err, out)
	}

	f = newFake()
	if err, out, _ := runResultsScript(t, f, "fetch-artifact.sh", true, "no-such-artifact"); err == nil || !strings.Contains(out, "has no artifact no-such-artifact") || len(f.restCalls) != 0 {
		t.Errorf("a missing plain name: %v, REST calls %q\n%s", err, f.restCalls, out)
	}

	f = newFake()
	err, out, _ = runResultsScript(t, f, "wait-artifact.sh", true, "9999999999", "test-binaries", "alloydb-images-16")
	if err != nil || !strings.Contains(out, "there after") || f.listCalls != 1 || len(f.restCalls) != 0 {
		t.Errorf("wait-artifact.sh of two present artifacts: %v, %d ListArtifacts, REST calls %q; want one call and none\n%s", err, f.listCalls, f.restCalls, out)
	}

	for _, script := range []string{"fetch-artifact.sh", "wait-artifact.sh"} {
		f = newFake()
		args := []string{"test-binaries"}
		if script == "wait-artifact.sh" {
			args = []string{"9999999999", "test-binaries"}
		}
		err, out, _ := runResultsScript(t, f, script, false, args...)
		if err == nil || !strings.Contains(out, "did not run .github/actions/results-token") || len(f.restCalls) != 0 {
			t.Errorf("%s in GitHub Actions without the results token: %v, REST calls %q; want a refusal and none\n%s", script, err, f.restCalls, out)
		}
	}
}

// The results-token action hands the run steps the runtime token in a
// file only the job's user reads, masked, and the backend IDs from its
// scp claim; it fails without a token.
func TestResultsTokenAction(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not on PATH")
	}
	index, err := filepath.Abs(filepath.Join("..", "..", ".github", "actions", "results-token", "index.js"))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join("..", "..", ".github", "actions", "results-token", "action.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "using: node24") || !strings.Contains(string(raw), "main: index.js") {
		t.Error("results-token is not a node24 action running index.js")
	}
	b64 := func(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }
	claims := `{"scp":"Actions.GenericRead:abc Actions.Results:run-1234-abcd:job-5678-efgh Actions.UploadArtifacts:x"}`
	token := b64(`{"alg":"none"}`) + "." + b64(claims) + ".sig"
	run := func(env ...string) (string, string, error) {
		tmp := t.TempDir()
		envFile := filepath.Join(tmp, "github-env")
		cmd := exec.Command(node, index)
		cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "RUNNER_TEMP=" + tmp, "GITHUB_ENV=" + envFile}, env...)
		out, err := cmd.CombinedOutput()
		got, _ := os.ReadFile(envFile)
		return string(out), string(got), err
	}
	out, env, err := run("ACTIONS_RUNTIME_TOKEN="+token, "ACTIONS_RESULTS_URL=https://results.example/")
	if err != nil {
		t.Fatalf("results-token: %v\n%s", err, out)
	}
	if !strings.Contains(out, "::add-mask::"+token+"\n") {
		t.Errorf("the token is not masked:\n%s", out)
	}
	vars := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(env), "\n") {
		k, v, _ := strings.Cut(line, "=")
		vars[k] = v
	}
	if vars["FETCH_RESULTS_URL"] != "https://results.example/" || vars["FETCH_RESULTS_RUN"] != "run-1234-abcd" || vars["FETCH_RESULTS_JOB"] != "job-5678-efgh" {
		t.Errorf("GITHUB_ENV is\n%s", env)
	}
	if strings.Contains(env, token) {
		t.Error("the token itself went to GITHUB_ENV")
	}
	fi, err := os.Stat(vars["FETCH_RESULTS_TOKEN_FILE"])
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("the token file %q: %v, mode %v; want 0600", vars["FETCH_RESULTS_TOKEN_FILE"], err, fi)
	} else if b, _ := os.ReadFile(vars["FETCH_RESULTS_TOKEN_FILE"]); string(b) != token {
		t.Error("the token file does not hold the token")
	}
	if out, _, err := run("ACTIONS_RESULTS_URL=https://results.example/"); err == nil || !strings.Contains(out, "::error title=results-token::") {
		t.Errorf("no runtime token: %v\n%s", err, out)
	}
	if out, _, err := run("ACTIONS_RUNTIME_TOKEN=a.b.c", "ACTIONS_RESULTS_URL=https://results.example/"); err == nil || !strings.Contains(out, "::error title=results-token::") {
		t.Errorf("a token that is no JWT: %v\n%s", err, out)
	}
}
