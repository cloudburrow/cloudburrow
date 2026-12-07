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
//   - tested: covered by such a test; the evidence column says whether a
//     call named for the method was found (call) or the SDK is a
//     handwritten client whose calls are not named for the RPC (sdk).
//   - 501: CloudBurrow answers UNIMPLEMENTED (proven in-process by
//     tools/coverage/servers_test.go), or an official-SDK test proves the
//     upstream emulator refuses it.
//   - missing: neither. Served with no official-SDK test, an upstream
//     emulator's method no test covers, a covers: claim no SDK backs, or a
//     method not served at all.
//
// Outputs, under docs/surface: surface.tsv and surface.json (one row a
// method) and README.md (the per-service summary and every missing method).
//
// The CI check (-check) fails when the outputs are stale, when a method is
// missing that tools/surface/baseline.tsv does not list (a newly served
// method needs a test or a 501), and when the baseline lists a method that
// is no longer missing (so the baseline only shrinks). With -base, the
// baseline of the base commit, it also fails when the baseline gained a
// method.
//
//	go run ./tools/surface                       # write docs/surface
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
	// or refused (an SDK test); for missing, untested, unknown,
	// unbacked or not-served.
	Evidence string `json:"evidence"`
	// Tests are the compat tests behind a tested or refused row, as
	// FuncName; for an unbacked row, the tests whose claim nothing backs.
	Tests []string `json:"tests,omitempty"`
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
	svcs, err := build(root)
	if err != nil {
		return err
	}
	files := render(svcs)
	switch format {
	case "":
	case "tsv", "json":
		_, err := os.Stdout.Write(files["surface."+format])
		return err
	default:
		return fmt.Errorf("-format %q: want tsv or json", format)
	}
	var problems []string
	for name, want := range files {
		path := filepath.Join(root, "docs", "surface", name)
		if check {
			if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, want) {
				problems = append(problems, fmt.Sprintf("%s is stale; run `go run ./tools/surface` and commit it", path))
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
	if !check {
		return nil
	}
	baseline, err := readBaseline(filepath.Join(root, "tools", "surface", "baseline.tsv"))
	if err != nil {
		return err
	}
	problems = append(problems, checkBaseline(svcs, baseline)...)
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

func build(root string) ([]Service, error) {
	b, err := os.ReadFile(filepath.Join(root, "docs", "coverage", "coverage.json"))
	if err != nil {
		return nil, err
	}
	var pages []coveragePage
	if err := json.Unmarshal(b, &pages); err != nil {
		return nil, fmt.Errorf("docs/coverage/coverage.json: %w", err)
	}
	code, err := loadCompat(root)
	if err != nil {
		return nil, err
	}
	var out []Service
	for _, p := range pages {
		s := Service{Key: p.Key, Title: p.Title}
		for _, cr := range p.Rows {
			s.Rows = append(s.Rows, classify(code, p.Key, cr))
		}
		out = append(out, s)
	}
	return out, nil
}

// testName is a coverage test reference's function name:
// "test/compat/x_test.go:12 TestX" gives TestX.
func testName(ref string) string {
	_, fn, _ := strings.Cut(ref, " ")
	return fn
}

func classify(code *compatCode, service string, cr coverageRow) Row {
	r := Row{Service: service, Method: cr.Method}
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
		if best == EvidenceNone {
			r.Status, r.Evidence, r.Tests = StatusMissing, "unbacked", names
		} else {
			r.Status, r.Evidence, r.Tests = StatusTested, string(best), backed
		}
	case "Refused":
		r.Status, r.Evidence, r.Tests = Status501, "refused", names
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
	svcs, err := build(root)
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

func render(svcs []Service) map[string][]byte {
	out := map[string][]byte{}

	var tsv bytes.Buffer
	tsv.WriteString("service\tmethod\tstatus\tevidence\ttests\n")
	for _, s := range svcs {
		for _, r := range s.Rows {
			fmt.Fprintf(&tsv, "%s\t%s\t%s\t%s\t%s\n", r.Service, r.Method, r.Status, r.Evidence, strings.Join(r.Tests, ","))
		}
	}
	out["surface.tsv"] = tsv.Bytes()

	// One row a line, so a change to one method is a one-line diff.
	var js bytes.Buffer
	js.WriteString("[\n")
	for i, s := range svcs {
		k, _ := json.Marshal(s.Key)
		ti, _ := json.Marshal(s.Title)
		fmt.Fprintf(&js, "{\"key\": %s, \"title\": %s, \"rows\": [\n", k, ti)
		for j, r := range s.Rows {
			b, _ := json.Marshal(r)
			js.Write(b)
			if j < len(s.Rows)-1 {
				js.WriteString(",")
			}
			js.WriteString("\n")
		}
		js.WriteString("]}")
		if i < len(svcs)-1 {
			js.WriteString(",")
		}
		js.WriteString("\n")
	}
	js.WriteString("]\n")
	out["surface.json"] = js.Bytes()

	var md bytes.Buffer
	md.WriteString("# API surface audit\n\n")
	md.WriteString("Generated by `go run ./tools/surface` (#2623) from [the API coverage](../coverage/README.md) and the\n" +
		"compat tests' code. Do not edit by hand. Every method of Google's surface for each service CloudBurrow\n" +
		"serves is one of:\n\n" +
		"- **tested**: a compat test that drives an official Google SDK of the method's API claims it (`// covers:`).\n" +
		"  *call*: a call named for the method was found in the test or a helper it reaches; *sdk*: the SDK is a\n" +
		"  handwritten client whose calls are not named for the RPC, so the claim pins the call.\n" +
		"- **501**: CloudBurrow answers `UNIMPLEMENTED` (proven in-process), or an official-SDK test proves the\n" +
		"  upstream emulator refuses it.\n" +
		"- **missing**: neither. *untested*: served, with no official-SDK test; *unknown*: an upstream emulator's\n" +
		"  method no test covers; *unbacked*: a `covers:` claim on a test that reaches no official SDK of the\n" +
		"  method's API; *not-served*: on no port.\n\n" +
		"Machine-readable: [surface.tsv](surface.tsv), [surface.json](surface.json). CI runs\n" +
		"`go run ./tools/surface -check`, which fails when a method is missing that\n" +
		"[`tools/surface/baseline.tsv`](../../tools/surface/baseline.tsv) does not list, and when the baseline\n" +
		"lists a method that is no longer missing or gained one: the baseline only shrinks.\n\n")
	var tot [4]int
	for _, s := range svcs {
		tot[0] += len(s.Rows)
		tot[1] += s.count(StatusTested)
		tot[2] += s.count(Status501)
		tot[3] += s.count(StatusMissing)
	}
	fmt.Fprintf(&md, "**%d methods: %d tested, %d 501, %d missing.**\n\n", tot[0], tot[1], tot[2], tot[3])
	md.WriteString("| Service | Methods | Tested | 501 | Missing |\n|---|---|---|---|---|\n")
	for _, s := range svcs {
		fmt.Fprintf(&md, "| [%s](../coverage/%s.md) | %d | %d | %d | %d |\n", s.Title, s.Key, len(s.Rows), s.count(StatusTested), s.count(Status501), s.count(StatusMissing))
	}
	md.WriteString("\n## Missing methods\n")
	for _, s := range svcs {
		if s.count(StatusMissing) == 0 {
			continue
		}
		fmt.Fprintf(&md, "\n### %s\n\n| Method | Why |\n|---|---|\n", s.Title)
		for _, r := range s.Rows {
			if r.Status != StatusMissing {
				continue
			}
			why := r.Evidence
			if len(r.Tests) > 0 {
				why += ": " + strings.Join(r.Tests, ", ")
			}
			fmt.Fprintf(&md, "| `%s` | %s |\n", r.Method, why)
		}
	}
	out["README.md"] = md.Bytes()
	return out
}
