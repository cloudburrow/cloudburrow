package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/config"
)

// TestTheTerraformProviderNeverPointsAtGoogle: whatever is enabled, the
// generated configuration sets endpoints only for Verified services, never a
// googleapis.com one, and names what it left out.
func TestTheTerraformProviderNeverPointsAtGoogle(t *testing.T) {
	all := []config.Service{config.ServiceStorage, config.ServicePubSub, config.ServiceTasks, config.ServiceSecrets, config.ServiceRun}
	for mask := 1; mask < 1<<len(all); mask++ {
		var services []config.Service
		for i, s := range all {
			if mask&(1<<i) != 0 {
				services = append(services, s)
			}
		}
		for _, override := range []bool{false, true} {
			cfg := config.Default()
			cfg.Services = services
			body, skipped := terraformProvider(cfg, override)
			body = unaligned(body)
			if strings.Contains(body, "googleapis.com") || strings.Contains(body, "google.com") {
				t.Fatalf("%v: a Google endpoint in\n%s", services, body)
			}
			set, rows := 0, 0
			for _, e := range terraformEndpoints {
				if slices.Contains(services, e.service) || (e.service == localAIEndpoint && slices.Contains(services, config.ServiceRun)) ||
					((e.service == storageTransferService || e.service == storageInsightsService || e.service == storageBatchService) &&
						slices.Contains(services, config.ServiceStorage)) {
					rows++ // Run has three: Cloud Run v2, Artifact Registry and Cloud Build (#1304); Vertex AI and Document AI are served with it (#1940, #1953)
				}
				in := strings.Contains(body, e.attr)
				if in && !e.verified {
					t.Errorf("%v: unverified %s was set", services, e.attr)
				}
				if in {
					set++
				}
			}
			// The Resource Manager rows are always set: the project registry
			// always runs, whichever services are enabled: v1, Cloud Billing, IAM and IAM beta (#1743), v3, v3 (resource_manager3_), tags and tags_location (#1578), and so do Service Usage and the API Keys API (#1915), and Cloud Quotas and Site Verification (#2030), and core_billing, billing and billing_budgets (#2109), and Cloud Asset (#2361); and since #1578 Cloud Identity, Organization Policy, IAM v2, IAM v3 and workforce pools on that port, and IAM Credentials on the metadata server, which every instance runs.
			if set+len(skipped) != rows+22 {
				t.Errorf("%v: %d set and %d named as skipped, want every enabled service accounted for", services, set, len(skipped))
			}
			// The wrapper signs in with credentials (#3413), so an override
			// clears the module's access_token, and only an override does.
			if override != strings.Contains(body, "access_token = null") {
				t.Errorf("access_token is cleared only in an override (override=%v):\n%s", override, body)
			}
		}
	}
	cfg := config.Default()
	cfg.Services = []config.Service{config.ServiceStorage, config.ServicePubSub}
	body, _ := terraformProvider(cfg, false)
	body = unaligned(body)
	for _, want := range []string{
		`storage_custom_endpoint = "http://127.0.0.1:9001/storage/v1/"`,
		`pubsub_custom_endpoint = "http://127.0.0.1:9002/v1/"`,
		`project = "` + cfg.DefaultProject() + `"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("provider lacks %s:\n%s", want, body)
		}
	}
}

// TestTerraformGetsTheKubernetesEngineAPI (#1913): with gke enabled the
// provider's container_custom_endpoint is the API's port, not skipped (it
// was, with no port, so google_container_* went to Google, where egress
// blocking refused it).
func TestTerraformGetsTheKubernetesEngineAPI(t *testing.T) {
	cfg := config.Default()
	cfg.Services = []config.Service{config.ServiceGKE}
	body, skipped := terraformProvider(cfg, false)
	body = unaligned(body)
	if want := `container_custom_endpoint = "http://127.0.0.1:9030/v1/"`; !strings.Contains(body, want) {
		t.Errorf("provider lacks %s:\n%s", want, body)
	}
	if slices.Contains(skipped, config.ServiceGKE) {
		t.Errorf("gke is named as skipped: %v", skipped)
	}
}

// TestTerraformComputeEndpointFollowsTheComputeService (#1936): with gke
// alone compute_custom_endpoint is the GKE port's instance group managers;
// with compute it is the Compute Engine port, named once.
func TestTerraformComputeEndpointFollowsTheComputeService(t *testing.T) {
	for _, tc := range []struct {
		services []config.Service
		want     string
	}{
		{[]config.Service{config.ServiceGKE}, `compute_custom_endpoint = "http://127.0.0.1:9030/compute/v1/"`},
		{[]config.Service{config.ServiceGKE, config.ServiceCompute}, `compute_custom_endpoint = "http://127.0.0.1:9031/compute/v1/"`},
		{[]config.Service{config.ServiceCompute}, `compute_custom_endpoint = "http://127.0.0.1:9031/compute/v1/"`},
	} {
		cfg := config.Default()
		cfg.Services = tc.services
		body, _ := terraformProvider(cfg, false)
		body = unaligned(body)
		if !strings.Contains(body, tc.want) || strings.Count(body, "compute_custom_endpoint") != 1 {
			t.Errorf("%v: want %s once:\n%s", tc.services, tc.want, body)
		}
	}
}

func TestTerraformArguments(t *testing.T) {
	ours, theirs, bin, err := terraformArgs([]string{"--name", "x", "--binary", "tofu", "--", "-chdir=infra", "apply", "-auto-approve"})
	if err != nil || strings.Join(ours, " ") != "--name x" || bin != "tofu" || strings.Join(theirs, " ") != "-chdir=infra apply -auto-approve" {
		t.Errorf("terraformArgs = %v %v %q %v", ours, theirs, bin, err)
	}
	if dir := moduleDir(theirs); dir != "infra" {
		t.Errorf("moduleDir = %q, want infra", dir)
	}
	// Without "--", every argument is terraform's.
	ours, theirs, bin, _ = terraformArgs([]string{"plan", "-out", "p"})
	if len(ours) != 0 || strings.Join(theirs, " ") != "plan -out p" || bin != "terraform" {
		t.Errorf("terraformArgs without -- = %v %v %q", ours, theirs, bin)
	}
	if dir := moduleDir([]string{"plan", "-chdir=late"}); dir != "." {
		t.Errorf("-chdir after the subcommand is not terraform's -chdir; got %q", dir)
	}
}

// fakeTerraform puts a terraform on PATH that shows the provider file it
// finds, then behaves as script says.
func fakeTerraform(t *testing.T, script string) {
	t.Helper()
	bin := t.TempDir()
	body := "#!/bin/sh\nfor f in cloudburrow_providers*.tf; do echo \"== $f\"; cat \"$f\"; done\n" + script + "\n"
	if err := os.WriteFile(filepath.Join(bin, "terraform"), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func inModule(t *testing.T, mainTF string) string {
	t.Helper()
	dir := t.TempDir()
	if mainTF != "" {
		if err := os.WriteFile(filepath.Join(dir, "main.tf"), []byte(mainTF), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	wd, _ := os.Getwd()
	t.Cleanup(func() { _ = os.Chdir(wd) })
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	return dir
}

// The file is written for the run, passed to terraform, removed afterwards,
// and terraform's own exit status is the wrapper's.
func TestTheWrapperRemovesItsFileAndKeepsTheExitStatus(t *testing.T) {
	fakeTerraform(t, "exit 3")
	for _, c := range []struct {
		module, file string
	}{
		{"", "cloudburrow_providers.tf"},
		{"provider \"google\" {\n  project = \"real-project\"\n}\n", "cloudburrow_providers_override.tf"},
	} {
		dir := inModule(t, c.module)
		var out strings.Builder
		err := runTerraform([]string{"--state-dir", t.TempDir(), "--", "plan"}, &out, &strings.Builder{})
		var exit *exitError
		if !errors.As(err, &exit) || exit.code != 3 {
			t.Fatalf("returned %v, want terraform's exit status 3", err)
		}
		if !strings.Contains(out.String(), "== "+c.file) || !strings.Contains(out.String(), "storage_custom_endpoint") {
			t.Errorf("terraform did not see %s:\n%s", c.file, out.String())
		}
		if left, _ := filepath.Glob(filepath.Join(dir, "cloudburrow_providers*")); len(left) != 0 {
			t.Errorf("left behind: %v", left)
		}
	}
}

func TestTheWrapperRefusesAFileItDidNotWrite(t *testing.T) {
	fakeTerraform(t, "exit 0")
	dir := inModule(t, "")
	mine := filepath.Join(dir, "cloudburrow_providers.tf")
	if err := os.WriteFile(mine, []byte("# someone's own file\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := runTerraform([]string{"--state-dir", t.TempDir(), "--", "plan"}, &strings.Builder{}, &strings.Builder{}); err == nil {
		t.Fatal("a file cloudburrow did not write was replaced")
	}
	if b, _ := os.ReadFile(mine); string(b) != "# someone's own file\n" {
		t.Errorf("the user's file was changed: %q", b)
	}
}

// Ctrl-C reaches the whole process group, as a terminal delivers it. The
// wrapper leaves terraform to stop itself, then removes the file and exits
// with terraform's status.
func TestTheWrapperRemovesItsFileOnSIGINT(t *testing.T) {
	fakeTerraform(t, "trap 'echo interrupted; exit 130' INT\necho started\nwhile :; do sleep 0.1; done")
	dir := inModule(t, "")
	exe, _ := os.Executable()
	cmd := exec.Command(exe, "terraform", "--state-dir", t.TempDir(), "--", "apply")
	cmd.Env = append(os.Environ(), runCLIEnv+"=1")
	cmd.Dir = dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// exec copies the child's output from another goroutine, so the buffer
	// polled below must be safe to read while it is written.
	var out lockedBuffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(out.String(), "started") {
		if time.Now().After(deadline) {
			t.Fatalf("terraform never started:\n%s", out.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "cloudburrow_providers*")); len(left) != 1 {
		t.Fatalf("the provider file is not in place during the run: %v", left)
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGINT)
	err := cmd.Wait()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 130 {
		t.Errorf("exited %v, want terraform's 130\n%s", err, out.String())
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "cloudburrow_providers*")); len(left) != 0 {
		t.Errorf("SIGINT left behind: %v", left)
	}
}

type lockedBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// TestTerraformRefusesWhatItCannotPoint (#1331): Firestore, Spanner and
// Bigtable resources are refused only when the instance does not serve them
// (for Spanner, its REST port), and Bigtable's address is given only when
// it does.
func TestTerraformRefusesWhatItCannotPoint(t *testing.T) {
	dir := t.TempDir()
	module := `resource "google_spanner_database" "db" {}
data "google_firestore_document" "d" {}
  resource "google_bigtable_table" "t" {}
resource "google_storage_bucket" "b" {}
`
	if err := os.WriteFile(filepath.Join(dir, "main.tf"), []byte(module), 0o600); err != nil {
		t.Fatal(err)
	}
	none := config.Default()
	none.Services = []config.Service{config.ServiceStorage}
	if got := unpointed(dir, unpointedResources(none)); len(got) != 3 ||
		!strings.HasPrefix(got[0], "google_spanner_database ") || !strings.HasPrefix(got[1], "google_firestore_document ") ||
		!strings.HasPrefix(got[2], "google_bigtable_table ") {
		t.Errorf("without the emulators: unpointed = %q", got)
	}
	if h := bigtableHost(none); h != "" {
		t.Errorf("bigtableHost without Bigtable = %q", h)
	}
	all := config.Default()
	all.Services = []config.Service{config.ServiceStorage, config.ServiceFirestore, config.ServiceBigtable, config.ServiceSpanner}
	if got := unpointed(dir, unpointedResources(all)); len(got) != 0 {
		t.Errorf("with the emulators: unpointed = %q, want none", got)
	}
	noREST := all
	noREST.Endpoints.SpannerREST = 0
	if got := unpointed(dir, unpointedResources(noREST)); len(got) != 1 || !strings.HasPrefix(got[0], "google_spanner_database ") {
		t.Errorf("without Spanner's REST port: unpointed = %q, want Spanner alone", got)
	}
	if h := bigtableHost(all); h != "127.0.0.1:9012" {
		t.Errorf("bigtableHost = %q", h)
	}
	body, _ := terraformProvider(all, false)
	body = unaligned(body)
	if !strings.Contains(body, `firestore_custom_endpoint = "http://127.0.0.1:9010/v1/"`) {
		t.Errorf("provider lacks the Firestore endpoint:\n%s", body)
	}
	if !strings.Contains(body, `spanner_custom_endpoint = "http://127.0.0.1:9022/v1/"`) {
		t.Errorf("provider lacks Spanner's REST endpoint:\n%s", body)
	}
	if !strings.Contains(body, `bigtable_custom_endpoint = "http://127.0.0.1:9012/v2/"`) {
		t.Errorf("provider lacks Bigtable's admin REST endpoint:\n%s", body)
	}
	for _, c := range []struct {
		args []string
		want string
	}{{[]string{"-chdir=x", "plan"}, "plan"}, {[]string{"init"}, "init"}, {nil, ""}} {
		if got := subcommand(c.args); got != c.want {
			t.Errorf("subcommand(%q) = %q, want %q", c.args, got, c.want)
		}
	}
}

// TestTerraformGetsDocumentAI (#1953): with the local AI endpoint served
// (Cloud Run starts it) and its port pinned, document_ai_custom_endpoint is
// that port's /v1/; without it, a google_document_ai_ resource is refused,
// never sent to Google.
func TestTerraformGetsDocumentAI(t *testing.T) {
	cfg := config.Default()
	cfg.Services = []config.Service{config.ServiceRun}
	cfg.Endpoints.LocalAI = 29650
	body, _ := terraformProvider(cfg, false)
	body = unaligned(body)
	if !strings.Contains(body, `document_ai_custom_endpoint = "http://127.0.0.1:29650/v1/"`) {
		t.Errorf("provider lacks Document AI:\n%s", body)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "main.tf"), []byte(`resource "google_document_ai_processor" "p" {}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := unpointed(dir, unpointedResources(cfg)); len(got) != 0 {
		t.Errorf("with the local AI endpoint: unpointed = %q", got)
	}
	none := config.Default()
	none.Services = []config.Service{config.ServiceStorage}
	if got := unpointed(dir, unpointedResources(none)); len(got) != 1 || !strings.HasPrefix(got[0], "google_document_ai_processor ") {
		t.Errorf("without it: unpointed = %q", got)
	}
}
