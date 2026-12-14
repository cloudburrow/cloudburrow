package repo

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// No test downloads an Apache release itself (#2922). The nightly's
// TestDataflowProvidedBigtableChangeStreamsToHBase downloaded HBase's
// binary release (386 MB) from archive.apache.org in the test binary
// every night, behind gocage, which refused it (nightly run 49085529600),
// outside any carried artifact, from a host that throttles. So:
//
//   - no test source (the files under test/, but test/repo's, and under
//     testdata/) names an Apache download host (apacheHostRe), but
//     test/compat's apacheDownload's apacheMirrors, and the Dockerfiles'
//     Maven release fallback inside their maven-downloads stage (held by
//     TestNoJobFetchesFromMavenCentralBeyondItsCache);
//   - test/compat's apachePins are .github/scripts/apache-downloads.sh's
//     pins, fetched from the same mirrors;
//   - COMPAT_APACHE_DOWNLOAD_TESTS is exactly the tests that reach
//     apacheDownload, all of them in the nightly's dataflow shard;
//   - each nightly dataflow part with such a test fetches the set
//     (.github/actions/apache-downloads, keep: "false") after choosing its
//     tests, and the nightly's apache-downloads job keeps it on main.

// apacheHostRe matches a URL of Apache's download hosts: its CDN, main
// download site, archive, and the closer.lua mirror picker.
var apacheHostRe = regexp.MustCompile(`https?://(dlcdn\.apache\.org|downloads\.apache\.org|archive\.apache\.org|www\.apache\.org/dyn/|apache\.org/dyn/|mirrors?\.[a-z0-9.-]+/apache/)`)

// apacheMavenFallbackRe is a Dockerfile's Maven release fallback, inside
// its maven-downloads stage (checkMavenDockerfile).
var apacheMavenFallbackRe = regexp.MustCompile(`^\s*https://archive\.apache\.org/dist/maven/maven-3/[0-9.]+/binaries; do \\$`)

func TestNoJobFetchesFromApacheBeyondItsCache(t *testing.T) {
	root := repoRoot(t)
	mirrors, pins := checkApacheSources(t, root)

	// The script's pins and mirrors are the tests'.
	out, err := exec.Command("bash", filepath.Join(root, ".github", "scripts", "apache-downloads.sh"), "pins").Output()
	if err != nil {
		t.Fatalf("apache-downloads.sh pins: %v", err)
	}
	script := map[string]string{}
	for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		f := strings.Fields(l)
		if len(f) != 2 || len(f[1]) != 128 {
			t.Errorf("apache-downloads.sh pins line %q: want \"<path> <sha512>\"", l)
			continue
		}
		script[f[0]] = f[1]
	}
	if len(pins) == 0 {
		t.Error("test/compat's apachePins is empty or unresolved: the checks below would check nothing")
	}
	for p, sum := range pins {
		if script[p] != sum {
			t.Errorf("apachePins[%q] = %s; apache-downloads.sh pins it %q: CI would fetch another file than the test checks", p, sum, script[p])
		}
		urls, err := exec.Command("bash", filepath.Join(root, ".github", "scripts", "apache-downloads.sh"), "urls", p).Output()
		if err != nil {
			t.Fatalf("apache-downloads.sh urls: %v", err)
		}
		var want []string
		for _, m := range mirrors {
			want = append(want, m+p)
		}
		if got := strings.Fields(string(urls)); !slices.Equal(got, want) {
			t.Errorf("apache-downloads.sh urls %s = %v; test/compat's apacheMirrors give %v", p, got, want)
		}
	}
	for p := range script {
		if _, ok := pins[p]; !ok {
			t.Errorf("apache-downloads.sh pins %s, which no test downloads (test/compat's apachePins)", p)
		}
	}

	// The tests that download one, and where they run.
	compatDir := filepath.Join(root, "test", "compat")
	users := testsReaching(t, compatDir, regexp.MustCompile(`\bapacheDownload\(`))
	if len(users) == 0 {
		t.Error("no compat test reaches apacheDownload: the checks below would check nothing")
	}
	listed := regexp.MustCompile(compatShardsVar(t, "COMPAT_APACHE_DOWNLOAD_TESTS"))
	dataflow := regexp.MustCompile(compatShardsVar(t, "COMPAT_DATAFLOW_TESTS"))
	for name := range compatTestNames(t) {
		if users[name] != listed.MatchString(name) {
			t.Errorf("%s: downloads an Apache release %v, in COMPAT_APACHE_DOWNLOAD_TESTS %v (scripts/compat-shards.sh)", name, users[name], listed.MatchString(name))
		}
		if users[name] && !dataflow.MatchString(name) {
			t.Errorf("%s downloads an Apache release but runs outside the nightly's dataflow shard, whose parts are the only ones that fetch the Apache downloads: fetch them there too, and check it here", name)
		}
	}

	// The action: an earlier main run's copy, the gaps from Apache,
	// APACHE_DOWNLOADS, and a fresh copy from main only.
	act, err := os.ReadFile(filepath.Join(root, ".github", "actions", "apache-downloads", "action.yml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`bash .github/scripts/fetch-artifact.sh --from-main "$dir" "$NAME"`,
		`bash .github/scripts/apache-downloads.sh fetch "$dir"`,
		`echo "APACHE_DOWNLOADS=$dir" >> "$GITHUB_ENV"`,
		`if: inputs.keep == 'true' && steps.fetch.outputs.complete == 'true' && github.ref == 'refs/heads/main'`,
		`name: ${{ steps.key.outputs.name }}`,
	} {
		if !strings.Contains(string(act), want) {
			t.Errorf(".github/actions/apache-downloads does not contain %q", want)
		}
	}
	if strings.Contains(string(act), "actions/cache") {
		t.Error(".github/actions/apache-downloads uses the Actions cache, which has no room for it (docs/ci.md, \"The Actions cache budget\"); carry the files as artifacts")
	}

	checkApacheJobs(t)
}

// checkApacheSources walks the test sources: no file names an Apache
// download host (apacheHostRe) but test/compat's apacheMirrors (Go string
// literals; comments may name the hosts) and the Dockerfiles' Maven
// release fallback. It answers apacheMirrors and apachePins, the latter's
// keys and values resolved through test/compat's constants.
func checkApacheSources(t *testing.T, root string) ([]string, map[string]string) {
	t.Helper()
	fset := token.NewFileSet()
	consts := map[string]string{}
	var mirrors []string
	var pinsLit *ast.CompositeLit
	for _, top := range []string{"test", "testdata"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(p string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() && (d.Name() == "node_modules" || d.Name() == ".git" || p == filepath.Join(root, "test", "repo")) {
				return filepath.SkipDir
			}
			if d.IsDir() {
				return nil
			}
			src, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			if bytes.IndexByte(src, 0) >= 0 {
				return nil // binary
			}
			rel, _ := filepath.Rel(root, p)
			rel = filepath.ToSlash(rel)
			if !strings.HasSuffix(p, ".go") {
				for i, l := range strings.Split(string(src), "\n") {
					if !apacheHostRe.MatchString(l) {
						continue
					}
					if d.Name() == "Dockerfile" && apacheMavenFallbackRe.MatchString(l) {
						continue
					}
					t.Errorf("%s:%d names an Apache download host (%s): a test downloads a pinned Apache release only through test/compat's apacheDownload, from what CI fetched once a pin (APACHE_DOWNLOADS, #2922)", rel, i+1, strings.TrimSpace(l))
				}
				return nil
			}
			af, err := parser.ParseFile(fset, p, src, 0)
			if err != nil {
				return err
			}
			inMirrors := func(n ast.Node) bool { return false }
			for _, decl := range af.Decls {
				gd, ok := decl.(*ast.GenDecl)
				if !ok {
					continue
				}
				for _, spec := range gd.Specs {
					vs, ok := spec.(*ast.ValueSpec)
					if !ok || len(vs.Names) != len(vs.Values) {
						continue
					}
					for i, n := range vs.Names {
						v := vs.Values[i]
						if bl, ok := v.(*ast.BasicLit); ok && bl.Kind == token.STRING && gd.Tok == token.CONST && af.Name.Name == "compat" {
							if s, err := strconv.Unquote(bl.Value); err == nil {
								consts[n.Name] = s
							}
						}
						if rel != "test/compat/apachedownloads2922_test.go" {
							continue
						}
						cl, ok := v.(*ast.CompositeLit)
						if !ok {
							continue
						}
						switch n.Name {
						case "apacheMirrors":
							for _, e := range cl.Elts {
								if bl, ok := e.(*ast.BasicLit); ok {
									if s, err := strconv.Unquote(bl.Value); err == nil {
										mirrors = append(mirrors, s)
									}
								}
							}
							lo, hi := cl.Pos(), cl.End()
							inMirrors = func(n ast.Node) bool { return n.Pos() >= lo && n.End() <= hi }
						case "apachePins":
							pinsLit = cl
						}
					}
				}
			}
			ast.Inspect(af, func(n ast.Node) bool {
				bl, ok := n.(*ast.BasicLit)
				if !ok || bl.Kind != token.STRING || !apacheHostRe.MatchString(bl.Value) || inMirrors(bl) {
					return true
				}
				t.Errorf("%s:%d names an Apache download host (%s): download a pinned Apache release with test/compat's apacheDownload, which takes CI's copy (APACHE_DOWNLOADS) fetched once a pin (#2922)",
					rel, fset.Position(bl.Pos()).Line, bl.Value)
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(mirrors) == 0 {
		t.Error("test/compat/apachedownloads2922_test.go has no apacheMirrors")
	}
	pins := map[string]string{}
	if pinsLit == nil {
		t.Error("test/compat/apachedownloads2922_test.go has no apachePins")
		return mirrors, pins
	}
	val := func(e ast.Expr) (string, bool) {
		switch e := e.(type) {
		case *ast.BasicLit:
			s, err := strconv.Unquote(e.Value)
			return s, err == nil
		case *ast.Ident:
			s, ok := consts[e.Name]
			return s, ok
		}
		return "", false
	}
	for _, e := range pinsLit.Elts {
		kv, ok := e.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		k, ok1 := val(kv.Key)
		v, ok2 := val(kv.Value)
		if !ok1 || !ok2 {
			t.Errorf("apachePins: an entry whose key or value is no string constant of test/compat")
			continue
		}
		pins[k] = v
	}
	return mirrors, pins
}

// checkApacheJobs: the nightly's dataflow parts fetch the Apache downloads
// after choosing their tests, when their tests need them; its
// apache-downloads job keeps them on main; job-durations waits for it.
func checkApacheJobs(t *testing.T) {
	t.Helper()
	const file = "nightly-sql-ephemeral.yml"
	var wf struct {
		Jobs map[string]struct {
			Needs       any               `yaml:"needs"`
			Permissions map[string]string `yaml:"permissions"`
			Steps       []mdStep          `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(readWorkflow(t, file)), &wf); err != nil {
		t.Fatal(err)
	}
	keeper, ok := wf.Jobs["apache-downloads"]
	if !ok {
		t.Errorf("%s has no apache-downloads job to keep the Apache downloads for the next nights", file)
	} else {
		kept := false
		for _, s := range keeper.Steps {
			if s.Uses == "./.github/actions/apache-downloads" && s.With["keep"] == nil {
				kept = true
			}
			if strings.HasPrefix(s.Uses, "actions/checkout@") {
				sc, _ := s.With["sparse-checkout"].(string)
				for _, p := range []string{".github/actions/apache-downloads", ".github/scripts/apache-downloads.sh", ".github/scripts/fetch-artifact.sh", ".github/scripts/gh-api.sh"} {
					if !slices.Contains(strings.Fields(sc), p) {
						t.Errorf("%s's apache-downloads job's sparse checkout lacks %s, which .github/actions/apache-downloads runs", file, p)
					}
				}
			}
		}
		if !kept {
			t.Errorf("%s's apache-downloads job does not run .github/actions/apache-downloads with its default keep, which uploads the set on main", file)
		}
		if keeper.Permissions["actions"] != "read" {
			t.Errorf("%s's apache-downloads fetches an earlier main run's artifact without permissions actions: read", file)
		}
	}
	needs, _ := wf.Jobs["job-durations"].Needs.([]any)
	if !slices.Contains(needs, any("apache-downloads")) {
		t.Errorf("%s's job-durations does not need apache-downloads: its time would go unchecked", file)
	}
	j := wf.Jobs["dataflow"]
	part, fetch, tests := -1, -1, -1
	for i, s := range j.Steps {
		if s.ID == "part" && strings.Contains(s.Run, `echo "apache_downloads=$(compat_part_apache_downloads "$d/items")" | tee -a "$GITHUB_OUTPUT"`) {
			part = i
		}
		if s.Uses == "./.github/actions/apache-downloads" && s.With["keep"] == "false" && s.If == "steps.part.outputs.apache_downloads == 'true'" {
			fetch = i
		}
		if tests < 0 && strings.Contains(s.Run, "$COMPAT_TEST") {
			tests = i
		}
	}
	if part < 0 || fetch < part || (tests >= 0 && tests < fetch) {
		t.Errorf("%s's dataflow does not fetch the Apache downloads (.github/actions/apache-downloads, keep: \"false\", if its part's apache_downloads is true) after choosing its tests and before running them (part step %d, fetch %d, tests %d)", file, part, fetch, tests)
	}
	if j.Permissions["actions"] != "read" {
		t.Errorf("%s's dataflow fetches an earlier main run's artifact without permissions actions: read", file)
	}
}
