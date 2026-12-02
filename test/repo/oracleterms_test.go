package repo

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestNothingAcceptsOracleInstantClientTerms (#2316): Oracle's licence
// terms for Oracle Instant Client are accepted only by the end user, so no
// workflow, Makefile target, script, tool or compat or browser test that
// CloudBurrow's CI or a worker runs may accept them or build the image that
// downloads Instant Client: none passes
// --accept-oracle-instant-client-terms, sets
// CLOUDBURROW_ACCEPT_ORACLE_INSTANT_CLIENT_TERMS, writes
// alloydb.acceptOracleInstantClientTerms true, sends the acceptance header
// as Y, or names the oracle_fdw image's build or Instant Client's
// download address. The unit tests that check the plumbing parse the flag
// in process and stop at a fake of the build (cmd/cloudburrow's
// alloydboracle_test.go); docs/alloydb.md's command for the user to run
// themselves is the one place the flag is written to be run.
func TestNothingAcceptsOracleInstantClientTerms(t *testing.T) {
	root := filepath.Join("..", "..")
	run := []*regexp.Regexp{
		regexp.MustCompile(`--accept-oracle-instant-client-terms`),
		regexp.MustCompile(`ACCEPT_ORACLE_INSTANT_CLIENT_TERMS["']?\s*[:=]`),
		regexp.MustCompile(`"acceptOracleInstantClientTerms"\s*:\s*true`),
		regexp.MustCompile(`(?i)Accept-Oracle-Instant-Client-Terms`),
		regexp.MustCompile(`AlloyDBOracleFDW(Build|Dockerfile)|download\.oracle\.com|instantclient`),
	}
	goTests := []*regexp.Regexp{
		regexp.MustCompile(`Setenv\([^)]*ACCEPT_ORACLE_INSTANT_CLIENT_TERMS`),
		regexp.MustCompile(`(?i)(oracleTermsHeader|Accept-Oracle-Instant-Client-Terms"?)\s*,\s*"Y"`),
		regexp.MustCompile(`"acceptOracleInstantClientTerms"\s*:\s*true`),
		regexp.MustCompile(`--accept-oracle-instant-client-terms"`),
		regexp.MustCompile(`AlloyDBOracleFDW(Build|Dockerfile)|download\.oracle\.com`),
	}
	check := func(path string, pats []*regexp.Regexp) {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, re := range pats {
			if loc := re.FindIndex(b); loc != nil {
				line := strings.Count(string(b[:loc[0]]), "\n") + 1
				t.Errorf("%s:%d accepts Oracle Instant Client's terms or builds its image (%s); only the user may", path, line, re)
			}
		}
	}
	for _, dir := range []string{".github", "scripts", "tools"} {
		_ = filepath.WalkDir(filepath.Join(root, dir), func(p string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				check(p, run)
			}
			return nil
		})
	}
	check(filepath.Join(root, "Makefile"), run)
	for _, dir := range []string{filepath.Join("test", "compat"), filepath.Join("test", "browser")} {
		_ = filepath.WalkDir(filepath.Join(root, dir), func(p string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() && strings.HasSuffix(p, "_test.go") {
				check(p, goTests)
			}
			return nil
		})
	}
}
