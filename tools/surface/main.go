// Command surface audits CloudBurrow's API surface for 1.0 (#2623): every
// RPC and REST method of Google's surface, per service, is tested, answers
// 501 / UNIMPLEMENTED, or is missing.
//
// The surface is tools/coverage's (docs/coverage/coverage.json): every
// method of every service CloudBurrow serves, listed from the Go proto
// descriptors of the official client libraries and, where an API has no
// proto, from the official generated REST client or the discovery
// document's method table the server is built from. CI keeps that file
// current (`go run ./tools/coverage -check`), so this tool reads it rather
// than listing the surface a second way.
//
// On top of it, this tool checks the evidence. A method is only tested when
// a compat test that drives an official Google SDK of its API claims it
// (`// covers:`): the test, and every function of package compat it
// reaches, is read, and a covers: claim on a test that reaches no official
// SDK of the method's API counts for nothing. Statuses:
//
// And the test must run on main CI (ci.go): one that no CI shard selects,
// or that every shard selecting it skips, is no evidence.
//
//   - tested: covered by such a test; the evidence column says whether a
//     call named for the method was found (call) or the SDK is a
//     handwritten client whose calls are not named for the RPC (sdk).
//   - 501: CloudBurrow answers UNIMPLEMENTED (proven in-process by
//     tools/coverage/servers_test.go), or an official-SDK test that runs
//     on CI proves the upstream emulator refuses it.
//   - licence-gated: implemented, its tests waiting for a licence or terms
//     only the end user may accept (CLOUDBURROW_ACCEPT_*), so they never
//     run on CI: buildable as an opt-in, never tested.
//   - missing: none of these. Served with no official-SDK test, an
//     upstream emulator's method no test covers, a covers: claim no SDK
//     backs, a test CI never runs, or a method not served at all.
//
// Outputs: under docs/surface, surface.tsv and surface.json (one row a
// method), README.md (the per-service summary, every missing method and
// every compat test CI never runs) and one page a service (its methods by
// status: each 501 with why); and README.md's support matrix, between its
// surface markers.
//
// The CI check (-check) fails when the outputs are stale, when an API
// served over HTTP only answers a 501 that no test of its package holds to
// naming the method (names501.go), when a method is
// missing that tools/surface/baseline.tsv does not list (a newly served
// method needs a test or a 501), and when the baseline lists a method that
// is no longer missing (so the baseline only shrinks). With -base, the
// baseline of the base commit, it also fails when the baseline gained a
// method.
//
//	go run ./tools/surface                       # write docs/surface and README.md's matrix
//	go run ./tools/surface -check                # CI: stale outputs or a new missing method
//	go run ./tools/surface -check -base old.tsv  # and the baseline did not grow
//	go run ./tools/surface -format tsv|json      # print instead of writing
//	go run ./tools/surface -baseline             # rewrite the baseline to the missing set
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Statuses.
const (
	StatusTested  = "tested"
	Status501     = "501"
	StatusMissing = "missing"
	// StatusLicence: implemented, and claimed by an official-SDK test that
	// never runs on CI because it waits for a licence or terms only the
	// end user may accept (CLOUDBURROW_ACCEPT_MSSQL_EULA): an opt-in
	// CloudBurrow builds but never accepts, so it is not tested.
	StatusLicence = "licence-gated"
)

// coverageRow and coveragePage are docs/coverage/coverage.json's shape.
type coverageRow struct {
	Method string   `json:"method"`
	Status string   `json:"status"`
	Tests  []string `json:"tests"`
	Note   string   `json:"note"`
}

type coveragePage struct {
	Key, Title string
	Rows       []coverageRow `json:"rows"`
}

// Row is one method's audit.
type Row struct {
	Service string `json:"service"`
	Method  string `json:"method"`
	Status  string `json:"status"`
	// Evidence: for tested, call or sdk; for 501, unimplemented (in-process)
	// or refused (an SDK test); for licence-gated, the CLOUDBURROW_ACCEPT_*
	// variable its tests wait for; for missing, untested, unknown,
	// unbacked, never-run or not-served.
	Evidence string `json:"evidence"`
	// Tests are the compat tests behind a tested or refused row that run
	// on main CI, as FuncName; for an unbacked row, the tests whose claim
	// nothing backs; for never-run and licence-gated, the tests that never
	// run on CI.
	Tests []string `json:"tests,omitempty"`
	// Note is the coverage's note: for a 501, why.
	Note string `json:"-"`
}

// Service is one service's rows.
type Service struct {
	Key   string `json:"key"`
	Title string `json:"title"`
	Rows  []Row  `json:"rows"`
}

func (s Service) count(status string) int {
	n := 0
	for _, r := range s.Rows {
		if r.Status == status {
			n++
		}
	}
	return n
}

func main() {
	root := flag.String("root", ".", "repository root")
	check := flag.Bool("check", false, "fail instead of writing when docs/surface is stale or a method is newly missing")
	base := flag.String("base", "", "with -check, the base commit's baseline.tsv: fail when the baseline gained a method")
	format := flag.String("format", "", "print the audit as tsv or json instead of writing docs/surface")
	rebase := flag.Bool("baseline", false, "rewrite tools/surface/baseline.tsv to the methods missing now (CI fails it if it grew)")
	flag.Parse()
	var err error
	if *rebase {
		err = writeBaseline(*root)
	} else {
		err = run(*root, *check, *base, *format)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "surface:", err)
		os.Exit(1)
	}
}

func run(root string, check bool, base, format string) error {
	svcs, ci, err := build(root)
	if err != nil {
		return err
	}
	readme, err := os.ReadFile(filepath.Join(root, "README.md"))
	if err != nil {
		return err
	}
	files, err := render(svcs, ci, readme)
	if err != nil {
		return err
	}
	switch format {
	case "":
	case "tsv", "json":
		_, err := os.Stdout.Write(files["docs/surface/surface."+format])
		return err
	default:
		return fmt.Errorf("-format %q: want tsv or json", format)
	}
	var problems []string
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		want := files[name]
		path := filepath.Join(root, filepath.FromSlash(name))
		if check {
			if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, want) {
				problems = append(problems, fmt.Sprintf("%s is stale; run `go run ./tools/surface` and commit it", name))
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(path, want, 0o644); err != nil {
			return err
		}
	}
	// A service page whose service is gone.
	pages, err := filepath.Glob(filepath.Join(root, "docs", "surface", "*.md"))
	if err != nil {
		return err
	}
	for _, p := range pages {
		name := "docs/surface/" + filepath.Base(p)
		if _, ok := files[name]; ok {
			continue
		}
		if check {
			problems = append(problems, fmt.Sprintf("%s is no service's page; run `go run ./tools/surface`, which removes it", name))
		} else if err := os.Remove(p); err != nil {
			return err
		}
	}
	if !check {
		return nil
	}
	baseline, err := readBaseline(filepath.Join(root, "tools", "surface", "baseline.tsv"))
	if err != nil {
		return err
	}
	problems = append(problems, checkBaseline(svcs, baseline)...)
	problems = append(problems, check501Names(root, svcs)...)
	if base != "" {
		old, err := readBaseline(base)
		if err != nil {
			return err
		}
		problems = append(problems, checkShrinks(old, baseline)...)
	}
	if len(problems) > 0 {
		sort.Strings(problems)
		return fmt.Errorf("%d problem(s):\n  %s", len(problems), strings.Join(problems, "\n  "))
	}
	return nil
}

func build(root string) ([]Service, *ciRuns, error) {
	b, err := os.ReadFile(filepath.Join(root, "docs", "coverage", "coverage.json"))
	if err != nil {
		return nil, nil, err
	}
	var pages []coveragePage
	if err := json.Unmarshal(b, &pages); err != nil {
		return nil, nil, fmt.Errorf("docs/coverage/coverage.json: %w", err)
	}
	code, err := loadCompat(root)
	if err != nil {
		return nil, nil, err
	}
	ci, err := loadCIRuns(root, code)
	if err != nil {
		return nil, nil, err
	}
	var out []Service
	for _, p := range pages {
		s := Service{Key: p.Key, Title: p.Title}
		for _, cr := range p.Rows {
			s.Rows = append(s.Rows, classify(code, ci, p.Key, cr))
		}
		out = append(out, s)
	}
	return out, ci, nil
}

// testName is a coverage test reference's function name:
// "test/compat/x_test.go:12 TestX" gives TestX.
func testName(ref string) string {
	_, fn, _ := strings.Cut(ref, " ")
	return fn
}

// classify grades one coverage row. ci, when not nil, says which compat
// tests run on main CI: a test that never runs there is no evidence.
func classify(code *compatCode, ci *ciRuns, service string, cr coverageRow) Row {
	r := Row{Service: service, Method: cr.Method, Note: cr.Note}
	var names []string
	for _, t := range cr.Tests {
		names = append(names, testName(t))
	}
	sort.Strings(names)
	names = dedupe(names)
	switch cr.Status {
	case "Verified":
		best := EvidenceNone
		var backed []string
		for _, n := range names {
			switch code.evidenceFor(n, cr.Method) {
			case EvidenceCall:
				if best != EvidenceCall {
					backed = nil
				}
				best = EvidenceCall
				backed = append(backed, n)
			case EvidenceSDK:
				if best == EvidenceNone {
					best = EvidenceSDK
				}
				if best == EvidenceSDK {
					backed = append(backed, n)
				}
			}
		}
		switch {
		case best == EvidenceNone:
			r.Status, r.Evidence, r.Tests = StatusMissing, "unbacked", names
		case !ci.anyRuns(backed):
			// Every test that backs the claim never runs on CI.
			r.Status, r.Evidence, r.Tests = StatusMissing, "never-run", backed
			if ci.licence(backed) != "" {
				r.Status, r.Evidence = StatusLicence, ci.licence(backed)
			}
		default:
			r.Status, r.Evidence, r.Tests = StatusTested, string(best), ci.running(backed)
		}
	case "Refused":
		r.Status, r.Evidence, r.Tests = Status501, "refused", names
		if !ci.anyRuns(names) {
			r.Status, r.Evidence = StatusMissing, "never-run"
		} else {
			r.Tests = ci.running(names)
		}
	case "Unimplemented":
		r.Status, r.Evidence = Status501, "unimplemented"
	case "Implemented":
		r.Status, r.Evidence = StatusMissing, "untested"
	case "Not served":
		r.Status, r.Evidence = StatusMissing, "not-served"
	default: // Unknown
		r.Status, r.Evidence = StatusMissing, "unknown"
	}
	return r
}

func dedupe(s []string) []string {
	var out []string
	for i, v := range s {
		if i == 0 || v != s[i-1] {
			out = append(out, v)
		}
	}
	return out
}

// readBaseline reads a baseline: one "service<TAB>method" line a missing
// method; # comments and blank lines are skipped.
func readBaseline(path string) (map[string]bool, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		out[line] = true
	}
	return out, nil
}

const baselineHeader = `# Methods missing (neither tested nor 501) when #2623's audit began, one
# "service<TAB>method" a line. go run ./tools/surface -check fails a missing
# method not listed here and a listed one no longer missing; CI fails a line
# added. Shrink it with go run ./tools/surface -baseline; never add to it.
`

func writeBaseline(root string) error {
	svcs, _, err := build(root)
	if err != nil {
		return err
	}
	var keys []string
	for _, s := range svcs {
		for _, r := range s.Rows {
			if r.Status == StatusMissing {
				keys = append(keys, baselineKey(r))
			}
		}
	}
	sort.Strings(keys)
	body := baselineHeader + strings.Join(keys, "\n")
	if len(keys) > 0 {
		body += "\n"
	}
	return os.WriteFile(filepath.Join(root, "tools", "surface", "baseline.tsv"), []byte(body), 0o644)
}

func baselineKey(r Row) string { return r.Service + "\t" + r.Method }

// checkBaseline fails a missing method the baseline does not list, and a
// baseline entry that is no longer missing.
func checkBaseline(svcs []Service, baseline map[string]bool) []string {
	var problems []string
	missing := map[string]bool{}
	for _, s := range svcs {
		for _, r := range s.Rows {
			if r.Status != StatusMissing {
				continue
			}
			missing[baselineKey(r)] = true
			if !baseline[baselineKey(r)] {
				problems = append(problems, fmt.Sprintf("%s (%s) is missing (%s): give it an official-SDK compat test (// covers:) or answer UNIMPLEMENTED (tools/coverage/registry.json)", r.Method, s.Key, r.Evidence))
			}
		}
	}
	for k := range baseline {
		if !missing[k] {
			problems = append(problems, fmt.Sprintf("tools/surface/baseline.tsv lists %q, which is no longer missing: remove the line (the baseline only shrinks)", strings.ReplaceAll(k, "\t", " ")))
		}
	}
	return problems
}

// checkShrinks fails a baseline entry the base commit's baseline did not have.
func checkShrinks(old, cur map[string]bool) []string {
	var problems []string
	for k := range cur {
		if !old[k] {
			problems = append(problems, fmt.Sprintf("tools/surface/baseline.tsv gained %q: the baseline only shrinks; test the method or answer UNIMPLEMENTED instead", strings.ReplaceAll(k, "\t", " ")))
		}
	}
	return problems
}
