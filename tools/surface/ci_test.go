package main

import (
	"os/exec"
	"reflect"
	"strings"
	"testing"
)

// Planted tests, each with the guard a real one has.
const guardSrc = `package compat

import (
	"os"
	"runtime"
	"strings"
	"testing"
)

const (
	EnvKMS       = "CLOUDBURROW_TEST_KMS"
	EnvAccept    = "CLOUDBURROW_ACCEPT_MSSQL_EULA"
	EnvMetal     = "CLOUDBURROW_TEST_METAL"
	EnvResources = "CLOUDBURROW_TEST_RESOURCEMANAGER"
)

type Harness struct{ t *testing.T }

func New(t *testing.T) *Harness                 { return &Harness{t: t} }
func (h *Harness) Endpoint(env string) string { return os.Getenv(env) }

func optedIn() bool { return os.Getenv(EnvAccept) == "Y" }

func kmsClient(h *Harness) string { return h.Endpoint(EnvKMS) }

func metal(t *testing.T) *Harness {
	if runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" {
		t.Skip("Apple silicon only")
	}
	return New(t)
}

// shardEndpoint exports the shard's own name under the shared one.
func shardEndpoint(h *Harness, own, shared string) string {
	addr := h.Endpoint(own)
	h.t.Setenv(shared, addr)
	return addr
}

func TestKMS(t *testing.T)    { h := New(t); kmsClient(h) }
func TestLicence(t *testing.T) {
	h := New(t)
	kmsClient(h)
	if !optedIn() {
		t.Skip("accept the licence")
	}
}
func TestRefusedWithoutLicence(t *testing.T) {
	if optedIn() {
		t.Skip("accepted")
	}
}
func TestMetal(t *testing.T) { metal(t) }
func TestSwitch(t *testing.T) {
	if v := strings.TrimSpace(os.Getenv("CLOUDBURROW_TEST_SWITCH")); v == "" {
		t.Skip("off")
	}
}
func TestSkipsWhenSet(t *testing.T) {
	if os.Getenv(EnvKMS) != "" {
		t.Skip("served")
	}
}
func TestSetenv(t *testing.T) {
	h := New(t)
	shardEndpoint(h, "CLOUDBURROW_TEST_OWN_RM", EnvResources)
	h.Endpoint(EnvResources)
}
func TestUnknownGuard(t *testing.T) {
	if os.Getenv("CB_TOOLS") == "" {
		t.Skip("a runner's tool")
	}
}
func TestReturnsFirst(t *testing.T) {
	if os.Getenv("CB_TOOLS") == "" {
		return
	}
	kmsClient(New(t))
}
func TestUnselected(t *testing.T) {}
`

func TestCIRuns(t *testing.T) {
	root := repo(t, map[string]string{"test/compat/x_test.go": guardSrc})
	c, err := loadCompat(root)
	if err != nil {
		t.Fatal(err)
	}
	all := map[string]bool{}
	for _, n := range c.testNames() {
		if n != "TestUnselected" {
			all[n] = true
		}
	}
	shards := []*ciShard{
		{name: "served", tests: all, env: map[string]string{"CLOUDBURROW_TEST_KMS": valueUnknown, "CLOUDBURROW_TEST_OWN_RM": valueUnknown}},
		{name: "storage", tests: all, env: map[string]string{"CLOUDBURROW_TEST_SWITCH": valueMaybe}},
	}
	ci := c.ciRuns(c.testNames(), shards)
	var never []string
	for n := range ci.never {
		never = append(never, n)
	}
	want := []string{"TestLicence", "TestMetal", "TestUnselected"}
	if !reflect.DeepEqual(sortedCopy(never), want) {
		t.Fatalf("never-run tests = %v; want %v", sortedCopy(never), want)
	}
	if got := ci.never["TestLicence"]; got.Licence != "CLOUDBURROW_ACCEPT_MSSQL_EULA" || !strings.Contains(got.Why, "never set on CI") {
		t.Errorf("TestLicence = %+v; want licence-gated on CLOUDBURROW_ACCEPT_MSSQL_EULA", got)
	}
	if got := ci.never["TestMetal"]; got.Licence != "" || !strings.Contains(got.Why, "runtime.GOOS") {
		t.Errorf("TestMetal = %+v; want its runtime.GOOS guard", got)
	}
	if got := ci.never["TestUnselected"]; !strings.Contains(got.Why, "no CI shard selects it") {
		t.Errorf("TestUnselected = %+v", got)
	}
	if !ci.runs("TestKMS") || ci.licence([]string{"TestKMS", "TestLicence"}) != "CLOUDBURROW_ACCEPT_MSSQL_EULA" {
		t.Error("runs or licence answer wrong")
	}
	var none *ciRuns
	if !none.runs("TestAnything") || none.licence([]string{"TestLicence"}) != "" {
		t.Error("a nil ciRuns does not let every test run")
	}
}

func sortedCopy(s []string) []string {
	out := append([]string(nil), s...)
	for i := range out {
		for j := i + 1; j < len(out); j++ {
			if out[j] < out[i] {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out
}

// The classification of a row whose only tests never run on CI.
func TestClassifyNeverRun(t *testing.T) {
	root := repo(t, map[string]string{"test/compat/x_test.go": compatSrc})
	c, err := loadCompat(root)
	if err != nil {
		t.Fatal(err)
	}
	ci := &ciRuns{never: map[string]neverRun{
		"TestTasksCall": {Why: "skips"},
		"TestGcloud":    {Why: "licence", Licence: "CLOUDBURROW_ACCEPT_X"},
	}}
	row := func(tests ...string) coverageRow {
		return coverageRow{Method: "google.cloud.tasks.v2.CloudTasks/CreateQueue", Status: "Verified", Tests: tests}
	}
	for _, tc := range []struct {
		in   coverageRow
		want Row
	}{
		{row("a TestTasksCall"), Row{Status: StatusMissing, Evidence: "never-run", Tests: []string{"TestTasksCall"}}},
		{coverageRow{Method: "google.cloud.tasks.v2.CloudTasks/ListQueues", Status: "Verified", Tests: []string{"b TestGcloud"}}, Row{Status: StatusLicence, Evidence: "CLOUDBURROW_ACCEPT_X", Tests: []string{"TestGcloud"}}},
		{row("a TestTasksCall", "b TestDNS"), Row{Status: StatusMissing, Evidence: "never-run", Tests: []string{"TestTasksCall"}}},
		{coverageRow{Method: "m/A", Status: "Refused", Tests: []string{"x TestTasksCall"}}, Row{Status: StatusMissing, Evidence: "never-run", Tests: []string{"TestTasksCall"}}},
	} {
		got := classify(c, ci, "s", tc.in)
		if got.Status != tc.want.Status || got.Evidence != tc.want.Evidence || !reflect.DeepEqual(got.Tests, tc.want.Tests) {
			t.Errorf("classify(%v) = %+v; want %+v", tc.in.Tests, got, tc.want)
		}
	}
	// A test that runs still backs the claim, and only it is listed.
	ci.never = map[string]neverRun{"TestDNS": {Why: "x"}}
	if got := classify(c, ci, "s", row("a TestTasksCall", "b TestDNS")); got.Status != StatusTested || !reflect.DeepEqual(got.Tests, []string{"TestTasksCall"}) {
		t.Errorf("classify with one test running = %+v", got)
	}
}

// The shard planner is read as CI reads it: the repository's every shard
// selects tests, and the localai shard sets CLOUDBURROW_TEST_EMBEDDINGS.
func TestLoadCIRunsReadsTheShardPlanner(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash is not on PATH")
	}
	code, err := loadCompat("../..")
	if err != nil {
		t.Fatal(err)
	}
	ci, err := loadCIRuns("../..", code)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(code.testNames()); len(ci.never) == 0 || len(ci.never) > n/10 {
		t.Errorf("%d of %d compat tests never run on CI; want some (the licence-gated ones) and few", len(ci.never), n)
	}
	for _, name := range []string{"TestCloudSQLServerInstance", "TestModelGardenDeploysAGGUFModelOnTheAppleGPU"} {
		if ci.runs(name) {
			t.Errorf("%s runs on CI, but it waits for a licence or a Mac", name)
		}
	}
	if ci.never["TestCloudSQLServerInstance"].Licence != "CLOUDBURROW_ACCEPT_MSSQL_EULA" {
		t.Errorf("TestCloudSQLServerInstance = %+v; want licence-gated", ci.never["TestCloudSQLServerInstance"])
	}
	for _, name := range []string{"TestModelGardenDeploysAGGUFModelOnLlamaCpp", "TestCloudSQLServerRefusedWithoutEULA", "TestAgentPlatformRAGEngineV1Beta1_2623"} {
		if !ci.runs(name) {
			t.Errorf("%s never runs on CI: %s", name, ci.never[name].Why)
		}
	}
}

func TestWorkflowVarsSkipComments(t *testing.T) {
	root := repo(t, map[string]string{
		".github/workflows/ci.yml":                    "# CLOUDBURROW_ACCEPT_MSSQL_EULA=Y is the user's\nenv:\n  CLOUDBURROW_TEST_MEDIA: /m\nrun: scripts/x.sh\n",
		".github/workflows/nightly-sql-ephemeral.yml": "",
		"scripts/compat-shards.sh":                    "export CLOUDBURROW_TEST_TIMESFM=1\n",
		"scripts/x.sh":                                "CLOUDBURROW_TEST_FROM_SCRIPT=1 run\n",
	})
	got, err := workflowVars(root)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"CLOUDBURROW_TEST_MEDIA": valueMaybe, "CLOUDBURROW_TEST_TIMESFM": valueMaybe, "CLOUDBURROW_TEST_FROM_SCRIPT": valueMaybe}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("workflowVars = %v; want %v", got, want)
	}
}

// render splices README.md's matrix between its markers and writes a page
// a service listing its 501s with why.
func TestRenderReadmeAndPages(t *testing.T) {
	svcs := []Service{{Key: "tasks", Title: "Cloud Tasks", Rows: []Row{
		{Service: "tasks", Method: "t.v2.CloudTasks/CreateQueue", Status: StatusTested, Evidence: "call", Tests: []string{"TestTasks"}},
		{Service: "tasks", Method: "t.v2.CloudTasks/RunTask", Status: Status501, Evidence: "unimplemented", Note: "returns UNIMPLEMENTED (in-process check): not modelled"},
		{Service: "tasks", Method: "t.v2.CloudTasks/BuyLicence", Status: StatusLicence, Evidence: "CLOUDBURROW_ACCEPT_X", Tests: []string{"TestLicence"}},
	}}}
	readme := []byte("# Top\n\n" + readmeBegin + "\nstale\n" + readmeEnd + "\n\n## After\n")
	out, err := render(svcs, nil, readme)
	if err != nil {
		t.Fatal(err)
	}
	r := string(out["README.md"])
	if !strings.HasPrefix(r, "# Top\n\n"+readmeBegin+"\n") || !strings.HasSuffix(r, readmeEnd+"\n\n## After\n") || strings.Contains(r, "stale") ||
		!strings.Contains(r, "| [Cloud Tasks](docs/surface/tasks.md) | 3 | 1 | 1 | 1 | 0 |") {
		t.Errorf("README.md =\n%s", r)
	}
	page := string(out["docs/surface/tasks.md"])
	for _, want := range []string{"## Answers 501", "| `t.v2.CloudTasks/RunTask` | not modelled |", "## Licence-gated: not run in CI", "`CLOUDBURROW_ACCEPT_X`", "## Tested"} {
		if !strings.Contains(page, want) {
			t.Errorf("tasks.md lacks %q:\n%s", want, page)
		}
	}
	if _, err := render(svcs, nil, []byte("# no markers\n")); err == nil {
		t.Error("render of a README.md without markers succeeded")
	}
}
