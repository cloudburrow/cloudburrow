package repo

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestNothingAcceptsTheGatedModelLicences (#2295): the TimesFM and TabFM
// Non-Commercial Licenses forbid production and commercial use and are
// accepted only by the end user, so nothing CloudBurrow's CI or a worker
// runs may accept them or download the checkpoints: no workflow, Makefile
// target or script passes --accept-timesfm-noncommercial-terms or
// --accept-tabfm-noncommercial-terms or sets their variables; no Go test
// anywhere sets the variables or passes the flags; no compat or browser
// test sends the console's acceptance header as Y (the compat tests use
// the fixture instead: CLOUDBURROW_TEST_GATED_MODEL_FIXTURE, whose hub
// serves no Google checkpoint); and nothing names a Hugging Face download
// URL of the checkpoints but the runtime's fetch_pinned.py, which builds
// it only after an acceptance.
func TestNothingAcceptsTheGatedModelLicences(t *testing.T) {
	root := filepath.Join("..", "..")
	run := []*regexp.Regexp{
		regexp.MustCompile(`--accept-(timesfm|tabfm)-noncommercial-terms`),
		regexp.MustCompile(`ACCEPT_(TIMESFM|TABFM)_NONCOMMERCIAL_TERMS["']?\s*[:=]`),
	}
	goTests := []*regexp.Regexp{
		regexp.MustCompile(`Setenv\([^)]*ACCEPT_(TIMESFM|TABFM)_NONCOMMERCIAL_TERMS`),
		regexp.MustCompile(`ACCEPT_(TIMESFM|TABFM)_NONCOMMERCIAL_TERMS"?\s*[:=]\s*"Y"`),
		regexp.MustCompile(`"--?accept-(timesfm|tabfm)-noncommercial-terms(=\w+)?"\s*[,}]`),
	}
	liveTests := append([]*regexp.Regexp{
		regexp.MustCompile(`(?i)(TermsHeader\([^)]*\)|NonCommercial-Terms"?)\s*,\s*"Y"`),
	}, goTests...)
	download := regexp.MustCompile(`huggingface\.co/google/(timesfm-3\.0|tabfm-1\.[01]\.0)-pytorch/resolve`)
	check := func(path string, pats []*regexp.Regexp) {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, re := range append(pats, download) {
			if loc := re.FindIndex(b); loc != nil {
				line := strings.Count(string(b[:loc[0]]), "\n") + 1
				t.Errorf("%s:%d accepts a gated model's non-commercial licence or downloads its checkpoint (%s); only the user may", path, line, re)
			}
		}
	}
	self, _ := filepath.Abs("gatedterms2295_test.go")
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", "vendor", "testdata":
				return filepath.SkipDir
			}
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		abs, _ := filepath.Abs(p)
		switch {
		case abs == self:
		case strings.HasPrefix(rel, ".github"+string(filepath.Separator)), strings.HasPrefix(rel, "scripts"+string(filepath.Separator)), rel == "Makefile":
			check(p, run)
		case strings.HasSuffix(p, "_test.go") && (strings.HasPrefix(rel, filepath.Join("test", "compat")) || strings.HasPrefix(rel, filepath.Join("test", "browser"))):
			check(p, liveTests)
		case strings.HasSuffix(p, "_test.go"):
			check(p, goTests)
		}
		return nil
	})
}
