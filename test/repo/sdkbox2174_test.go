package repo

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestSDKSuitesRunOnlyInTheirBox (#2174): the official Python and Node.js
// suites (test/compat-python, test/compat-node) run only in their box,
// test/tools/sdkbox, on an internal Docker network, never on the host,
// where only their in-process guards stood. So:
//
//   - `make compat-python` and `make compat-node` run them through
//     $(SDKBOX), and neither recipe installs or runs a client on the host
//     (no venv, pip, npm or host python/node);
//   - no workflow runs either suite, or installs its clients, another way;
//   - each box image is pinned by digest, and the runner's images are
//     built from the committed locks.
func TestSDKSuitesRunOnlyInTheirBox(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "Makefile"))
	if err != nil {
		t.Fatal(err)
	}
	hostRun := regexp.MustCompile(`\bpip3? install\b|-m venv\b|\bnpm (ci|install)\b|\$\((PYTHON|NODE|NPM)\)|\.venv-compat`)
	for _, c := range []struct{ target, suite string }{{"compat-python", "python"}, {"compat-node", "node"}} {
		recipe := makeRecipe(string(raw), c.target)
		if recipe == "" {
			t.Errorf("the Makefile has no %s recipe", c.target)
			continue
		}
		if !strings.Contains(recipe, "$(SDKBOX) -suite "+c.suite+" -- ") {
			t.Errorf("make %s does not run the suite through $(SDKBOX) -suite %s:\n%s", c.target, c.suite, recipe)
		}
		if strings.Count(recipe, "$(SDKBOX)") != 1 {
			t.Errorf("make %s has a command besides the box's:\n%s", c.target, recipe)
		}
		if m := hostRun.FindString(recipe); m != "" {
			t.Errorf("make %s installs or runs a client on the host (%q):\n%s", c.target, m, recipe)
		}
	}
	if !regexp.MustCompile(`(?m)^SDKBOX \?= go run \./test/tools/sdkbox$`).Match(raw) {
		t.Error("the Makefile's SDKBOX default is not go run ./test/tools/sdkbox")
	}

	files, err := filepath.Glob(filepath.Join(workflowsDir, "*.yml"))
	if err != nil {
		t.Fatal(err)
	}
	direct := regexp.MustCompile(`(?i)(pytest|pip3? install)[^\n]*test/compat-python|test/compat-python[^\n]*(pytest|pip3? install)|` +
		`cd [^\n]*test/compat-node|node [^\n]*--test[^\n]*\.test\.mjs|guard\.mjs`)
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for i, l := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(strings.TrimSpace(l), "#") {
				continue
			}
			if m := direct.FindString(l); m != "" {
				t.Errorf("%s:%d runs an SDK suite outside its box (%q); use make compat-python/compat-node", filepath.Base(f), i+1, m)
			}
		}
	}

	from := regexp.MustCompile(`(?m)^FROM \S+@sha256:[0-9a-f]{64}$`)
	for _, d := range []string{"compat-python", "compat-node"} {
		b, err := os.ReadFile(filepath.Join("..", d, "Dockerfile"))
		if err != nil {
			t.Fatal(err)
		}
		if n := len(regexp.MustCompile(`(?m)^FROM `).FindAll(b, -1)); n != 1 || !from.Match(b) {
			t.Errorf("test/%s/Dockerfile: want one FROM, pinned by digest", d)
		}
	}
}

// makeRecipe is target's recipe in a Makefile: its tab-indented lines after
// "target:", up to the first line that is not one.
func makeRecipe(makefile, target string) string {
	lines := strings.Split(makefile, "\n")
	for i, l := range lines {
		if !strings.HasPrefix(l, target+":") {
			continue
		}
		var out []string
		for _, r := range lines[i+1:] {
			if !strings.HasPrefix(r, "\t") {
				break
			}
			out = append(out, r)
		}
		return strings.Join(out, "\n")
	}
	return ""
}
