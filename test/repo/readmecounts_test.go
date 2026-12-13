package repo

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// The README's one-line coverage total is hand-written next to a generated
// table, and it went stale for ten releases (it still gave v0.6.0's 2,152
// of 2,382 methods across 58 surfaces at v0.16.0, #2625). It must be the
// sum of docs/coverage/README.md's rows, which tools/coverage generates.
func TestREADMECoverageTotalMatchesTheCoveragePages(t *testing.T) {
	root := repoRoot(t)
	cov, err := os.ReadFile(filepath.Join(root, "docs", "coverage", "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	row := regexp.MustCompile(`^\| \[[^\]]*\]\([a-z0-9]+\.md\) \| (\d+) \| (\d+) \|`)
	var surfaces, rpcs, verified int
	for _, l := range strings.Split(string(cov), "\n") {
		m := row.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		r, _ := strconv.Atoi(m[1])
		v, _ := strconv.Atoi(m[2])
		surfaces++
		rpcs += r
		verified += v
	}
	if surfaces == 0 {
		t.Fatal("docs/coverage/README.md: no service rows found")
	}
	readme, err := os.ReadFile(filepath.Join(root, "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("%s of %s methods Verified across %d API surfaces", thousands(verified), thousands(rpcs), surfaces)
	if !strings.Contains(string(readme), want) {
		got := regexp.MustCompile(`[\d,]+ of [\d,]+ methods Verified across \d+ API surfaces`).FindString(string(readme))
		t.Errorf("README.md says %q; docs/coverage/README.md sums to %q", got, want)
	}
}

// thousands formats n with a comma between each group of three digits, as
// the README writes its totals.
func thousands(n int) string {
	s := strconv.Itoa(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}
