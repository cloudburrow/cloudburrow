package repo

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestStandInTestsRunOrAreByHand: the remotehosts stand-in step
// (scripts/remote-compute-shard.sh standin-tests) requires every
// internal/remotecompute test its pattern selects to PASS, so a test that
// skips unless a variable the step never sets is named (a test run by
// hand, as TestStandInMoveSpeed is) must be in standin_by_hand, which the
// step neither runs nor requires; and standin_by_hand names only such
// tests. Main run 49165304090's remotehosts 5/6 failed on
// TestStandInMoveSpeed's SKIP.
func TestStandInTestsRunOrAreByHand(t *testing.T) {
	root := repoRoot(t)
	script := readStandInFile(t, filepath.Join(root, "scripts", "remote-compute-shard.sh"))
	standin := readStandInFile(t, filepath.Join(root, "scripts", "remote-compute-standin.sh"))
	m := regexp.MustCompile(`(?m)^standin_by_hand='\^\(?([A-Za-z0-9_|]+)\)?\$'$`).FindStringSubmatch(script)
	if m == nil {
		t.Fatal("remote-compute-shard.sh sets no standin_by_hand='^...$'")
	}
	byHand := map[string]bool{}
	for _, n := range strings.Split(m[1], "|") {
		byHand[n] = true
	}
	if !strings.Contains(script, `'StandIn|Provisioned|SessionManagerTunnel' "$standin_by_hand"`) {
		t.Error("the stand-in step's pkg_test and all_passed do not both pass $standin_by_hand")
	}
	selects := regexp.MustCompile(`StandIn|Provisioned|SessionManagerTunnel`)

	dir := filepath.Join(root, "internal", "remotecompute")
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	consts := map[string]string{}
	bodies := map[string]string{}
	constRe := regexp.MustCompile(`(?m)^\s*(?:const\s+)?(env[A-Za-z0-9]+)\s*=\s*"([A-Z0-9_]+)"`)
	funcRe := regexp.MustCompile(`(?m)^func (Test[A-Za-z0-9_]+)\(t \*testing\.T\) \{\n`)
	for _, e := range ents {
		if !strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		src := readStandInFile(t, filepath.Join(dir, e.Name()))
		for _, c := range constRe.FindAllStringSubmatch(src, -1) {
			consts[c[1]] = c[2]
		}
		locs := funcRe.FindAllStringSubmatchIndex(src, -1)
		for i, l := range locs {
			end := len(src)
			if i+1 < len(locs) {
				end = locs[i+1][0]
			}
			bodies[src[l[2]:l[3]]] = src[l[1]:end]
		}
	}
	// A test that begins: v := os.Getenv(envX); if v == "" { t.Skip... }.
	gate := regexp.MustCompile(`^\s*\w+ := os\.Getenv\((env[A-Za-z0-9]+)\)\n\s*if \w+ == "" \{\n\s*t\.Skip`)
	for name, body := range bodies {
		if !selects.MatchString(name) {
			if byHand[name] {
				t.Errorf("standin_by_hand names %s, which the stand-in step's pattern does not select", name)
			}
			continue
		}
		g := gate.FindStringSubmatch(body)
		set := true
		if g != nil {
			v := consts[g[1]]
			if v == "" {
				t.Errorf("%s: the constant %s names no variable this test can find", name, g[1])
				continue
			}
			// Set where the scripts assign it (export NAME=...), not where
			// a comment names it.
			set = strings.Contains(script, v+"=") || strings.Contains(standin, v+"=")
		}
		switch {
		case !set && !byHand[name]:
			t.Errorf("%s skips unless %s is set, which the stand-in step never sets: add it to standin_by_hand or set it", name, consts[g[1]])
		case set && byHand[name]:
			t.Errorf("standin_by_hand names %s, which the stand-in step can run: run it", name)
		}
	}
	for n := range byHand {
		if _, ok := bodies[n]; !ok {
			t.Errorf("standin_by_hand names %s, which internal/remotecompute does not have", n)
		}
	}
}

func readStandInFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
