package repo

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Every group `cloudburrow prefetch --on-demand` stores (#2696) has a row
// in docs/install.md's table of offline runs: the compat tests that
// passed under `up --offline` behind the kind egress block from a cache
// prefetch wrote, each one a test that exists, or "not yet" with the
// open issue that will run it. A new group cannot go unrun unnoticed, and
// a renamed or deleted test cannot stay named as its proof.
func TestEveryOnDemandGroupHasAnOfflineRun2696(t *testing.T) {
	root := filepath.Join("..", "..")
	src, err := os.ReadFile(filepath.Join(root, "cmd", "cloudburrow", "prefetchondemand.go"))
	if err != nil {
		t.Fatal(err)
	}
	var groups []string
	for _, m := range regexp.MustCompile(`(?m)^\s+onDemand[A-Z]\w*\s*=\s*"([a-z]+)"$`).FindAllSubmatch(src, -1) {
		groups = append(groups, string(m[1]))
	}
	if len(groups) < 10 {
		t.Fatalf("read only %d on-demand groups in cmd/cloudburrow/prefetchondemand.go: %v", len(groups), groups)
	}

	doc, err := os.ReadFile(filepath.Join(root, "docs", "install.md"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(doc)
	start := strings.Index(text, "| Group | Run offline by |")
	if start < 0 {
		t.Fatal("docs/install.md has no `| Group | Run offline by |` table")
	}
	rows := map[string]string{}
	for _, line := range strings.Split(text[start:], "\n")[2:] {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "|") {
			break
		}
		cells := strings.Split(strings.Trim(line, "|"), "|")
		if len(cells) != 2 {
			t.Fatalf("row %q has %d cells, want 2", line, len(cells))
		}
		rows[strings.Trim(strings.TrimSpace(cells[0]), "`")] = strings.TrimSpace(cells[1])
	}

	compat := map[string]bool{}
	files, err := filepath.Glob(filepath.Join(root, "test", "compat", "*_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	fn := regexp.MustCompile(`(?m)^func (Test\w+)\(t \*testing\.T\)`)
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range fn.FindAllSubmatch(b, -1) {
			compat[string(m[1])] = true
		}
	}

	named := regexp.MustCompile("`(Test\\w+)`")
	for _, g := range groups {
		run, ok := rows[g]
		if !ok {
			t.Errorf("docs/install.md's offline-run table has no row for the on-demand group %s", g)
			continue
		}
		delete(rows, g)
		if strings.HasPrefix(run, "not yet: #") {
			continue
		}
		tests := named.FindAllStringSubmatch(run, -1)
		if len(tests) == 0 {
			t.Errorf("group %s: %q names no compat test and no `not yet: #N` issue", g, run)
		}
		for _, m := range tests {
			if !compat[m[1]] {
				t.Errorf("group %s: %s is not a test in test/compat", g, m[1])
			}
		}
	}
	for g := range rows {
		t.Errorf("docs/install.md's offline-run table has a row for %s, which is not an on-demand group", g)
	}
}
