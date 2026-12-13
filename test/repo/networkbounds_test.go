package repo

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Every network call in CI's scripts, composite actions and workflow run:
// blocks has a bound on its time and gives up with an ::error naming what
// it fetched (#2620). Main's run 47796761772 lost crossservice 13/27 to
// .github/scripts/fetch-artifact.sh's GitHub API curl, which retried but
// had no --max-time: a stalled connection printed nothing for 8 minutes,
// until the job's 15-minute limit cancelled it in "Restore the shard's
// instance images" (docs/ci.md, "Bounded network calls").
//
// A curl needs --max-time (-m), or goes through .github/scripts/fetch-url.sh,
// which sets it. A gh, docker pull, git fetch/clone/push/ls-remote or wget
// goes through .github/scripts/bounded.sh, or `timeout <seconds>` in a job
// with no checkout, where the script is not on disk, or gh-api.sh's
// gh_api_bounded <seconds>.

// networkBoundFiles are the files the check reads: CI's scripts, composite
// actions and workflows, and the setup scripts the compat parts run.
func networkBoundFiles(t *testing.T) []string {
	t.Helper()
	root := filepath.Join("..", "..")
	var files []string
	for _, glob := range []string{
		".github/scripts/*.sh",
		".github/actions/*/action.yml",
		".github/workflows/*.yml",
		"scripts/localai-models.sh",
		"scripts/oci-tools.sh",
	} {
		m, err := filepath.Glob(filepath.Join(root, glob))
		if err != nil {
			t.Fatal(err)
		}
		if len(m) == 0 {
			t.Fatalf("no file matches %s", glob)
		}
		files = append(files, m...)
	}
	return files
}

// logicalLines joins a file's backslash-continued lines, numbered by their
// first line, and drops comment lines.
func logicalLines(body string) (lines []string, nums []int) {
	raw := strings.Split(body, "\n")
	for i := 0; i < len(raw); i++ {
		if strings.HasPrefix(strings.TrimSpace(raw[i]), "#") {
			continue
		}
		start, l := i, raw[i]
		for strings.HasSuffix(strings.TrimRight(l, " "), `\`) && i+1 < len(raw) {
			i++
			l = strings.TrimSuffix(strings.TrimRight(l, " "), `\`) + " " + strings.TrimSpace(raw[i])
		}
		lines = append(lines, l)
		nums = append(nums, start+1)
	}
	return lines, nums
}

var (
	// A command, not a word in text: at the start of a line or after a
	// shell operator, a $( or an if/then/do.
	cmdStart  = `(?:^|[;&|(!]\s*|\$\(\s*|\b(?:if|then|do|else|while|until)\s+|^\s*(?:run:\s*)?)`
	curlCall  = regexp.MustCompile(cmdStart + `curl\s`)
	otherCall = regexp.MustCompile(`(?:^|[\s;&|(!]|\$\()(gh\s+(?:api|release|issue|label|pr|run|workflow|cache|attestation)\b|docker\s+pull\b|git\s+(?:fetch|clone|push|ls-remote)\b|wget\s)`)
	curlBound = regexp.MustCompile(`(?:--max-time|\s-m)\s*[0-9"$]`)
	wrapped   = regexp.MustCompile(`(?:bounded\.sh\b.*|\btimeout\s+(?:-[a-z]+\s+\S+\s+)*[0-9"$][^\s]*\s+|\bgh_api_bounded\s+[0-9"$]\S*\s+)$`)
)

func TestNetworkCallsAreBounded(t *testing.T) {
	for _, f := range networkBoundFiles(t) {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		rel, _ := filepath.Rel(filepath.Join("..", ".."), f)
		lines, nums := logicalLines(string(raw))
		for i, l := range lines {
			if loc := curlCall.FindStringIndex(l); loc != nil {
				if !curlBound.MatchString(l[loc[0]:]) {
					t.Errorf("%s:%d: curl without --max-time (use .github/scripts/fetch-url.sh, or --max-time, --speed-limit/--speed-time and an ::error on giving up): %s", rel, nums[i], strings.TrimSpace(l))
				}
			}
			for _, m := range otherCall.FindAllStringSubmatchIndex(l, -1) {
				if !wrapped.MatchString(l[:m[2]]) {
					t.Errorf("%s:%d: %s without a bound (run it through .github/scripts/bounded.sh, or `timeout <seconds>` and an ::error where there is no checkout): %s", rel, nums[i], l[m[2]:m[3]], strings.TrimSpace(l))
				}
			}
		}
	}
}

// The check finds what it is meant to: an unbounded curl and gh fail it, a
// bounded one, a comment and an echoed command line pass.
func TestNetworkCallsAreBoundedCheck(t *testing.T) {
	for _, c := range []struct {
		line  string
		curl  bool // matched as a curl call
		bound bool
	}{
		{`  curl -fsSL --retry 5 --retry-all-errors -H "x" "$1"`, true, false},
		{`  url=$(curl -fsS --retry 5 -o /dev/null -w '%{redirect_url}' "$u")`, true, false},
		{`  if curl -fsS --connect-timeout 20 --max-time "$left" -o f "$u"; then`, true, true},
		{`  for _ in 1 2; do curl -s -m 2 -o /dev/null http://127.0.0.1:1/ && break; done`, true, true},
		{`  echo "curl -fsSL https://example/install.sh | sh"`, false, false},
	} {
		got := curlCall.MatchString(c.line)
		if got != c.curl {
			t.Errorf("curlCall(%q) = %v, want %v", c.line, got, c.curl)
		}
		if got && curlBound.MatchString(c.line) != c.bound {
			t.Errorf("curlBound(%q) = %v, want %v", c.line, !c.bound, c.bound)
		}
	}
	for _, c := range []struct {
		line  string
		bound bool
	}{
		{`  tag=$(gh release view -R "$R" --json tagName -q .tagName)`, false},
		{`  tag=$(.github/scripts/bounded.sh -m 60 -t 3 "the latest release" -- gh release view -R "$R")`, true},
		{`  timeout 60 gh issue close "$n" --repo "$REPO" || { echo "::error::x"; exit 1; }`, true},
		{`  r=$(gh_api_bounded 20 gh api rate_limit --jq .resources)`, true},
		{`  docker pull -q "$image"`, false},
		{`  git fetch -q --depth=1 origin "$BASE"`, false},
	} {
		m := otherCall.FindStringSubmatchIndex(c.line)
		if m == nil {
			t.Errorf("otherCall did not match %q", c.line)
			continue
		}
		if got := wrapped.MatchString(c.line[:m[2]]); got != c.bound {
			t.Errorf("wrapped(%q) = %v, want %v", c.line, got, c.bound)
		}
	}
}
