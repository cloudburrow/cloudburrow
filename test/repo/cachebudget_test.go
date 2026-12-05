package repo

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// actionsCacheLimitMB is GitHub's limit on a repository's Actions caches
// (10 GB); past it the least recently used entries are evicted.
const actionsCacheLimitMB = 10000

// actionsCacheHeadroomMB is what the budget leaves free under the limit:
// room for a key's new entry while its old one, no longer restored, waits
// to be evicted (the generation model's 2.2 GB is the largest, and it
// changes with its pins only), and for the few small entries a branch saves.
const actionsCacheHeadroomMB = 1400

// actionsCacheBudget is every cache any workflow or composite action of
// the repository saves, by key prefix, with the most main keeps of it at
// once, measured with `gh cache list` (2026-12-05) and rounded up. Its sum
// stays actionsCacheHeadroomMB under the limit, and docs/ci.md's table ("The
// Actions cache budget") lists the same rows. A cache of 100 MB or more is
// saved from main only; a branch restores main's.
var actionsCacheBudget = map[string]int{
	"localai-models-":              2250, // the generation model
	"node-images-v1-mysql-":        1300, // MySQL 5.6 to 8.0 and XtraBackup
	"vm-image-":                    970,  // three families: rocky-linux-9 400, debian-12 340, ubuntu-2404-lts 230
	"node-images-v1-postgres-":     850,  // PostgreSQL 9.6 to 18 and PgBouncer
	"localai-instance-models-":     800,
	"bigquery-emulator-tests-":     800, // the patch tests' Go caches
	"go-mod-":                      600,
	"node-images-v1-managedkafka-": 240,
	"osv-scanner-":                 220,
	"node-images-v1-memorystore-":  110,
	"litert-lm-":                   90,
	"bigquery-emulator-":           90, // also saved by a branch that changes its inputs
	"alloydb-rdkit-":               80,
	"node-images-v1-modelgarden-":  60, // python:3.11-slim; llama.cpp and TEI are ghcr.io's
	"node-images-v1-workloads-":    30, // the pipeline task's python; NFS is registry.k8s.io's
	"sample-image-":                30,
	"iso-14496-26-ed2-":            5,
}

// The node-images groups whose images are all another registry's than
// Docker Hub's, which the action does not cache.
var uncachedNodeImageGroups = map[string]bool{"gke": true}

// cacheSave is one step that saves an Actions cache.
type cacheSave struct {
	file, step, prefix string
}

// cacheSaves finds every step of the repository's workflows and composite
// actions that saves a cache (actions/cache, actions/cache/save, and
// setup-go with its cache on), with the literal prefix of its key.
func cacheSaves(t *testing.T) []cacheSave {
	t.Helper()
	root := filepath.Join("..", "..", ".github")
	files, err := filepath.Glob(filepath.Join(root, "workflows", "*.yml"))
	if err != nil {
		t.Fatal(err)
	}
	actions, err := filepath.Glob(filepath.Join(root, "actions", "*", "action.yml"))
	if err != nil {
		t.Fatal(err)
	}
	files = append(files, actions...)
	stepStart := regexp.MustCompile(`(?m)^\s+- `)
	keyLine := regexp.MustCompile(`(?m)^\s+key: (.*)$`)
	output := regexp.MustCompile(`^\$\{\{ steps\.([a-z0-9-]+)\.outputs\.([a-z0-9-]+) \}\}$`)
	var out []cacheSave
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var kept []string
		for _, l := range strings.Split(string(raw), "\n") {
			if !strings.HasPrefix(strings.TrimSpace(l), "#") {
				kept = append(kept, l)
			}
		}
		text := strings.Join(kept, "\n")
		rel, _ := filepath.Rel(root, f)
		idx := stepStart.FindAllStringIndex(text, -1)
		for i, at := range idx {
			end := len(text)
			if i+1 < len(idx) {
				end = idx[i+1][0]
			}
			step := text[at[0]:end]
			if strings.Contains(step, "uses: actions/setup-go@") && !strings.Contains(step, "cache: false") {
				t.Errorf("%s: a setup-go step keeps its own cache (want cache: false; Go's module downloads are the one Go cache):\n%s", rel, step)
			}
			if !strings.Contains(step, "uses: actions/cache@") && !strings.Contains(step, "uses: actions/cache/save@") {
				continue
			}
			m := keyLine.FindStringSubmatch(step)
			if m == nil {
				t.Errorf("%s: a cache save has no key:\n%s", rel, step)
				continue
			}
			key := strings.TrimSpace(m[1])
			// A key from another step's output: the restore it missed
			// (cache-primary-key), or the shell line that wrote it.
			if o := output.FindStringSubmatch(key); o != nil {
				if o[2] == "cache-primary-key" {
					r := regexp.MustCompile(`(?s)id: ` + regexp.QuoteMeta(o[1]) + `\n.*?\n\s+key: ([^\n]*)`).FindStringSubmatch(text)
					if r == nil {
						t.Errorf("%s: no restore step %s gives the key %s", rel, o[1], key)
						continue
					}
					key = r[1]
				} else {
					r := regexp.MustCompile(`echo "` + regexp.QuoteMeta(o[2]) + `=([^"$]*)`).FindStringSubmatch(text)
					if r == nil {
						t.Errorf("%s: no step writes the output %s its cache key reads", rel, o[2])
						continue
					}
					key = r[1]
				}
			}
			prefix, _, _ := strings.Cut(key, "${{")
			out = append(out, cacheSave{file: rel, step: step, prefix: prefix})
		}
	}
	return out
}

// budgetEntry is the actionsCacheBudget prefix a key prefix falls under:
// the longest that is its prefix (node-images-v1- keys carry the group in
// a shell variable, so the action's literal prefix is node-images-v1-).
func budgetEntry(prefix string) string {
	best := ""
	for p := range actionsCacheBudget {
		if strings.HasPrefix(prefix, p) && len(p) > len(best) {
			best = p
		}
	}
	return best
}

// TestActionsCacheBudget holds the repository's Actions caches to GitHub's
// 10 GB with room to spare, so least-recently-used eviction never takes
// what main's runs restore (2026-12-05: 10.46 GB were held, the nightly's
// Dataflow templates 5 GB of them, and the VM images' and node images'
// entries were evicted between runs). Every cache saved anywhere is in
// actionsCacheBudget; the budget's sum leaves actionsCacheHeadroomMB free;
// a cache of 100 MB or more is saved from main only; the nightly saves
// nothing (it carries its builds as artifacts); and docs/ci.md's table is
// the budget's.
func TestActionsCacheBudget(t *testing.T) {
	saves := cacheSaves(t)
	if len(saves) == 0 {
		t.Fatal("found no cache saves; the parser is broken")
	}
	used := map[string]bool{}
	for _, s := range saves {
		if s.file == filepath.Join("workflows", "nightly-sql-ephemeral.yml") {
			t.Errorf("nightly-sql-ephemeral.yml saves an Actions cache (%s); it restores ci.yml's and carries its own builds as artifacts (fetch-artifact.sh --from-main)", s.prefix)
		}
		e := budgetEntry(s.prefix)
		if e == "" && s.prefix == "node-images-v1-" {
			e = s.prefix
		}
		if e == "" {
			t.Errorf("%s saves a cache keyed %q... that actionsCacheBudget (and docs/ci.md's budget table) does not list", s.file, s.prefix)
			continue
		}
		used[e] = true
		big := actionsCacheBudget[e] >= 100
		if e == "node-images-v1-" {
			big = true
		}
		if big && !strings.Contains(s.step, "github.ref == 'refs/heads/main'") && !strings.Contains(s.step, "inputs.save == 'true'") {
			t.Errorf("%s saves %s (100 MB or more) from any ref; save it from main only (github.ref == 'refs/heads/main'):\n%s", s.file, e, s.step)
		}
		if strings.HasPrefix(s.prefix, "node-images-v1-") {
			for p := range actionsCacheBudget {
				if strings.HasPrefix(p, "node-images-v1-") {
					used[p] = true
				}
			}
		}
	}
	total := 0
	var names []string
	for p, mb := range actionsCacheBudget {
		total += mb
		names = append(names, p)
		if !used[p] {
			t.Errorf("actionsCacheBudget lists %s, which nothing saves any more", p)
		}
	}
	sort.Strings(names)
	if total > actionsCacheLimitMB-actionsCacheHeadroomMB {
		t.Errorf("the Actions caches main keeps total %d MB, over the %d MB budget (GitHub's %d MB less %d MB of headroom)",
			total, actionsCacheLimitMB-actionsCacheHeadroomMB, actionsCacheLimitMB, actionsCacheHeadroomMB)
	}

	// Each node-images group the ci.yml matrix runs has its row, but the
	// groups the action caches nothing of.
	_, jobs := workflowJobs(t, "ci.yml")
	m := regexp.MustCompile(`group: \[([^\]]*)\]`).FindStringSubmatch(jobs["node-images"])
	if m == nil {
		t.Fatal("ci.yml's node-images job has no group matrix")
	}
	for _, g := range strings.Split(m[1], ",") {
		g = strings.TrimSpace(g)
		_, ok := actionsCacheBudget["node-images-v1-"+g+"-"]
		if ok == uncachedNodeImageGroups[g] {
			t.Errorf("node-images group %s: in actionsCacheBudget %v, uncached %v; a group whose images are Docker Hub's has a row", g, ok, uncachedNodeImageGroups[g])
		}
	}

	// docs/ci.md's table: the same rows and sizes, and the same total.
	doc, err := os.ReadFile(filepath.Join("..", "..", "docs", "ci.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, sec, ok := strings.Cut(string(doc), "### The Actions cache budget\n")
	if !ok {
		t.Fatal("docs/ci.md has no \"The Actions cache budget\" section")
	}
	sec, _, _ = strings.Cut(sec, "\n### ")
	row := regexp.MustCompile("(?m)^\\| `([a-z0-9.-]+)` \\|[^\\n]*\\| ([0-9]+) \\|$")
	rows := map[string]int{}
	for _, r := range row.FindAllStringSubmatch(sec, -1) {
		n, _ := strconv.Atoi(r[2])
		rows[r[1]] = n
	}
	for _, p := range names {
		if got, ok := rows[p]; !ok || got != actionsCacheBudget[p] {
			t.Errorf("docs/ci.md's budget table gives %s %d MB (listed %v); actionsCacheBudget gives %d", p, got, ok, actionsCacheBudget[p])
		}
	}
	for p := range rows {
		if _, ok := actionsCacheBudget[p]; !ok {
			t.Errorf("docs/ci.md's budget table lists %s, which actionsCacheBudget does not", p)
		}
	}
	if want := "| **Total** | | **" + strconv.Itoa(total) + "** |"; !strings.Contains(sec, want) {
		t.Errorf("docs/ci.md's budget table does not end with %q", want)
	}
}
