package repo

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The host tools every compat part and instance-images job needs from
// outside the run (kind, kubectl, the Cloud SQL Auth Proxy, the registry
// clients, the tests' media) are fetched once a run, by the test-binaries
// job, each checked against its pin, and handed to them as the host-tools
// artifact (#3204; docs/ci.md, "Host tools, fetched once a run"). Each part
// used to download kind from GitHub's release page (helm/kind-action, about
// 400 times a main run), and main run 50300018791's crossservice 17/38
// failed in setup on six 403s from github.com.

// hostToolsExternal are the external hosts and commands a compat part or
// instance-images step must not download host tools from.
var hostToolsExternal = []*regexp.Regexp{
	regexp.MustCompile(`helm/kind-action`),
	regexp.MustCompile(`github\.com/[^\s"']+/releases/download/`),
	regexp.MustCompile(`objects\.githubusercontent\.com`),
	regexp.MustCompile(`dl\.k8s\.io`),
	regexp.MustCompile(`huggingface\.co`),
	regexp.MustCompile(`storage\.googleapis\.com/cloud-sql-connectors`),
	regexp.MustCompile(`\bmake\s+(?:-s\s+)?cloud-sql-proxy\b`),
	regexp.MustCompile(`\bwget\s`),
}

// hostToolsAllowed are the only fetch-url.sh and curl calls left in those
// jobs, each a fallback that a normal run does not take: Chrome for Testing
// when the runner image has no Google Chrome, and the latest release's tag
// when the LiteRT-LM image is not in the Actions cache.
var hostToolsAllowed = []string{
	`"Chrome for Testing $CFT" "https://storage.googleapis.com/chrome-for-testing-public/`,
	`curl -sS --fail --connect-timeout 20 -o /dev/null -w '%{redirect_url}' "$GITHUB_SERVER_URL/$GITHUB_REPOSITORY/releases/latest"`,
}

func TestCompatPartsDownloadNoHostTools(t *testing.T) {
	_, jobs := workflowJobs(t, "ci.yml")
	// A call, not the name in a message: its options or quoted arguments follow.
	fetch := regexp.MustCompile(`fetch-url\.sh\s+["-]|(?:^|[\s;&|(]|\$\()curl\s`)
	for _, name := range []string{"compat", "instance-images"} {
		body, ok := jobs[name]
		if !ok {
			t.Fatalf("ci.yml has no %s job", name)
		}
		for i, line := range strings.Split(body, "\n") {
			for _, re := range hostToolsExternal {
				if re.MatchString(line) {
					t.Errorf("ci.yml's %s job, its line %d, downloads a host tool from outside the run (%s); take it from the run's host-tools artifact (.github/scripts/host-tools.sh, #3204):\n  %s", name, i+1, re, strings.TrimSpace(line))
				}
			}
			if fetch.MatchString(line) {
				allowed := false
				for _, a := range hostToolsAllowed {
					if strings.Contains(line, a) {
						allowed = true
					}
				}
				if !allowed {
					t.Errorf("ci.yml's %s job, its line %d, downloads from outside the run; fetch it once a run in .github/scripts/host-tools.sh and take it from the host-tools artifact (#3204), or list a fallback a normal run never takes in hostToolsAllowed:\n  %s", name, i+1, strings.TrimSpace(line))
				}
			}
		}
		if !strings.Contains(body, `.github/scripts/host-tools.sh install "$RUNNER_TEMP/host-tools"`) {
			t.Errorf("ci.yml's %s job does not install kind and kubectl from the run's host tools (host-tools.sh install)", name)
		}
		if !regexp.MustCompile(`fetch-artifact\.sh "\$RUNNER_TEMP/host-tools" host-tools`).MatchString(body) {
			t.Errorf("ci.yml's %s job does not download the host-tools artifact through fetch-artifact.sh", name)
		}
		if !regexp.MustCompile(`(?m)^    needs: \[[^\]]*\btest-binaries\b`).MatchString(body) {
			t.Errorf("ci.yml's %s job does not need test-binaries, whose host-tools artifact it downloads", name)
		}
	}
	compat := jobs["compat"]
	for _, want := range []string{
		`.github/scripts/host-tools.sh media "$RUNNER_TEMP/host-tools" >> "$GITHUB_ENV"`,
		`.github/scripts/host-tools.sh cloud-sql-proxy "$RUNNER_TEMP/host-tools" >> "$GITHUB_ENV"`,
		`scripts/oci-tools.sh --no-fetch "$RUNNER_TEMP/host-tools/oci-tools"`,
	} {
		if !strings.Contains(compat, want) {
			t.Errorf("ci.yml's compat job does not run %s", want)
		}
	}
	if regexp.MustCompile(`oci-tools\.sh\s+"`).MatchString(compat) {
		t.Error("ci.yml's compat job runs scripts/oci-tools.sh without --no-fetch, which downloads the registry clients from GitHub")
	}
	// compat-b, compat-c and compat-retry run compat's steps by alias.
	for _, name := range []string{"compat-b", "compat-c", "compat-retry"} {
		if !strings.Contains(jobs[name], "steps: *compat-steps") {
			t.Errorf("ci.yml's %s job does not run the compat job's steps (steps: *compat-steps)", name)
		}
	}
	tb := jobs["test-binaries"]
	if !strings.Contains(tb, `.github/scripts/host-tools.sh fetch "$RUNNER_TEMP/host-tools"`) ||
		!regexp.MustCompile(`name: host-tools\n\s+path: \$\{\{ runner\.temp \}\}/host-tools\n`).MatchString(tb) {
		t.Error("ci.yml's test-binaries job does not fetch the host tools (host-tools.sh fetch) and upload them as the host-tools artifact")
	}
}

func TestHostToolsPins(t *testing.T) {
	root := filepath.Join("..", "..")
	raw, err := os.ReadFile(filepath.Join(root, ".github", "scripts", "host-tools.sh"))
	if err != nil {
		t.Fatal(err)
	}
	pin := func(name string) string {
		m := regexp.MustCompile(`(?m)^` + name + `=(\S+)$`).FindStringSubmatch(string(raw))
		if m == nil {
			t.Fatalf("host-tools.sh sets no %s", name)
		}
		return m[1]
	}
	var deps struct {
		Components struct {
			Cluster struct {
				Kind struct {
					Version string `json:"version"`
				} `json:"kind"`
				Node struct {
					Version string `json:"version"`
				} `json:"kubernetesNodeImage"`
			} `json:"cluster"`
		} `json:"components"`
	}
	b, err := os.ReadFile(filepath.Join(root, "dependencies.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &deps); err != nil {
		t.Fatal(err)
	}
	if got, want := pin("KIND_VERSION"), deps.Components.Cluster.Kind.Version; got != want {
		t.Errorf("host-tools.sh's KIND_VERSION is %s, dependencies.json's components.cluster.kind %s", got, want)
	}
	if got, want := pin("KUBECTL_VERSION"), deps.Components.Cluster.Node.Version; got != want {
		t.Errorf("host-tools.sh's KUBECTL_VERSION is %s, the node image's (components.cluster.kubernetesNodeImage) %s", got, want)
	}
	hex := regexp.MustCompile(`^[0-9a-f]{64}$`)
	for _, name := range []string{"KIND_SHA256", "KUBECTL_SHA256"} {
		if v := pin(name); !hex.MatchString(v) {
			t.Errorf("host-tools.sh's %s is %q, not a SHA-256", name, v)
		}
	}
}
