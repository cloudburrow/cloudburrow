package repo

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// githubMaxBlob is the largest file GitHub accepts in a push: it blocks
// files larger than 100 MiB, so no blob on github.com is bigger.
const githubMaxBlob = 100 << 20

type checkoutStep struct {
	Uses string            `yaml:"uses"`
	Run  string            `yaml:"run"`
	With map[string]string `yaml:"with"`
}

type checkoutJob struct {
	Steps []checkoutStep `yaml:"steps"`
}

// checkoutLazyFetch says why an actions/checkout step's `with:` lets git
// fetch from github.com outside the action's retried fetch, or "" when it
// does not (#3228). actions/checkout (v7.0.1, src/git-source-provider.ts)
// retries `git fetch` (three tries), `git lfs fetch` and the default
// branch lookup, and nothing else:
//
//   - with `sparse-checkout` and no `filter`, it fetches with
//     --filter=blob:none, so the repository is a partial clone and
//     `git checkout` fetches the sparse set's blobs lazily from the
//     promisor remote, untried again (main run 50381621888's
//     sqlpscconnectors: "could not fetch ... from promisor remote" after a
//     300 s connect timeout). `filter` overrides that; a blob:limit above
//     the largest blob GitHub holds brings every blob in the fetch.
//   - any other filter (tree:0, object:type, a smaller blob:limit) leaves
//     objects behind for checkout to fetch lazily.
//   - `lfs` with `sparse-checkout` skips the retried `git lfs fetch` and
//     lets checkout's smudge filter download the objects.
//   - `submodules` runs `git submodule update`, which is not retried.
func checkoutLazyFetch(with map[string]string) string {
	filter := strings.TrimSpace(with["filter"])
	sparse := strings.TrimSpace(with["sparse-checkout"]) != ""
	if filter == "" && sparse {
		filter = "blob:none"
	}
	if filter != "" {
		n, ok := blobLimit(filter)
		if !ok {
			return fmt.Sprintf("its fetch filter %s leaves objects for git checkout to fetch lazily from the promisor remote, which actions/checkout does not retry", filter)
		}
		if n <= githubMaxBlob {
			return fmt.Sprintf("its fetch filter %s leaves blobs of %d bytes or more (GitHub holds blobs up to %d) for git checkout to fetch lazily, which actions/checkout does not retry", filter, n, githubMaxBlob)
		}
	}
	if sparse && strings.EqualFold(with["lfs"], "true") {
		return "lfs with sparse-checkout skips actions/checkout's retried `git lfs fetch`; git checkout downloads the LFS objects, untried again"
	}
	if s := strings.ToLower(strings.TrimSpace(with["submodules"])); s != "" && s != "false" {
		return "submodules runs `git submodule update`, which actions/checkout does not retry"
	}
	return ""
}

var blobLimitRe = regexp.MustCompile(`^blob:limit=([0-9]+)([kmg]?)$`)

// blobLimit parses git's --filter=blob:limit=<n>[kmg], which omits blobs
// of n bytes or more.
func blobLimit(filter string) (int64, bool) {
	m := blobLimitRe.FindStringSubmatch(strings.ToLower(filter))
	if m == nil {
		return 0, false
	}
	n, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return 0, false
	}
	return n << map[string]int{"": 0, "k": 10, "m": 20, "g": 30}[m[2]], true
}

func TestCheckoutLazyFetchClassifier(t *testing.T) {
	for _, c := range []struct {
		with map[string]string
		lazy bool
	}{
		{map[string]string{}, false},
		{map[string]string{"fetch-depth": "0", "ref": "x"}, false},
		{map[string]string{"sparse-checkout": "a\nb\n"}, true},
		{map[string]string{"sparse-checkout": "a", "filter": "blob:none"}, true},
		{map[string]string{"sparse-checkout": "a", "filter": "tree:0"}, true},
		{map[string]string{"filter": "blob:none"}, true},
		{map[string]string{"sparse-checkout": "a", "filter": "blob:limit=100m"}, true},
		{map[string]string{"sparse-checkout": "a", "filter": "blob:limit=1g"}, false},
		{map[string]string{"sparse-checkout": "a", "filter": "blob:limit=1g", "lfs": "true"}, true},
		{map[string]string{"lfs": "true"}, false},
		{map[string]string{"submodules": "recursive"}, true},
		{map[string]string{"submodules": "false"}, false},
	} {
		if got := checkoutLazyFetch(c.with) != ""; got != c.lazy {
			t.Errorf("checkoutLazyFetch(%q) lazy = %v, want %v", c.with, got, c.lazy)
		}
	}
}

// TestNoCheckoutFetchesLazily: no workflow checkout leaves git a lazy
// fetch from the promisor remote (or another github.com fetch) outside
// actions/checkout's retried fetch, and no run step makes a partial clone
// of its own (#3228; docs/ci.md, "Checkouts fetch everything in the retried
// fetch").
func TestNoCheckoutFetchesLazily(t *testing.T) {
	files, err := filepath.Glob(filepath.Join(workflowsDir, "*.yml"))
	if err != nil {
		t.Fatal(err)
	}
	actions, err := filepath.Glob(filepath.Join("..", "..", ".github", "actions", "*", "action.yml"))
	if err != nil {
		t.Fatal(err)
	}
	partial := regexp.MustCompile(`\bgit\s[^\n]*\s(--filter=|--sparse\b)`)
	checkouts, sparse := 0, 0
	check := func(where string, steps []checkoutStep) {
		for i, s := range steps {
			if partial.MatchString(s.Run) {
				t.Errorf("%s step %d makes a partial clone in a run step (--filter/--sparse): its later reads fetch lazily, outside any retry", where, i)
			}
			if !strings.HasPrefix(s.Uses, "actions/checkout@") {
				continue
			}
			checkouts++
			if s.With["sparse-checkout"] != "" {
				sparse++
			}
			if why := checkoutLazyFetch(s.With); why != "" {
				t.Errorf("%s step %d (actions/checkout): %s; set `filter: blob:limit=1g` (docs/ci.md)", where, i, why)
			}
		}
	}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var w struct {
			Jobs map[string]checkoutJob `yaml:"jobs"`
		}
		if err := yaml.Unmarshal(raw, &w); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		for name, j := range w.Jobs {
			check(filepath.Base(f)+"'s "+name, j.Steps)
		}
	}
	for _, f := range actions {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var a struct {
			Runs struct {
				Steps []checkoutStep `yaml:"steps"`
			} `yaml:"runs"`
		}
		if err := yaml.Unmarshal(raw, &a); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		check(f, a.Runs.Steps)
	}
	// 149 checkouts, 23 of them sparse, on 2026-12-18.
	if checkouts < 100 || sparse < 20 {
		t.Fatalf("found %d checkouts, %d sparse; the check above checked too little", checkouts, sparse)
	}
}
