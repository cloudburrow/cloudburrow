package repo

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// v1.0.0's release run built, signed and notarized everything, then GitHub
// refused the release: "body is too long (maximum is 125000 characters)".
// Its CHANGELOG.md section had 300 entries. release.yml now fits the section
// with scripts/fit-release-notes.sh (#3259).

func fitNotes(t *testing.T, max int, in string) string {
	t.Helper()
	cmd := exec.Command("sh", filepath.Join(repoRoot(t), "scripts", "fit-release-notes.sh"),
		fmt.Sprint(max), "https://example.test/CHANGELOG.md")
	cmd.Stdin = strings.NewReader(in)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("fit-release-notes.sh: %v\n%s", err, stderr.String())
	}
	return string(out)
}

func TestFitReleaseNotesCopiesNotesThatFit3259(t *testing.T) {
	in := "### Added\n\n- one\n- two\n\n### Fixed\n\n- three\n"
	if got := fitNotes(t, 1000, in); got != in {
		t.Fatalf("notes within the budget changed:\n%q\nwant\n%q", got, in)
	}
}

func TestFitReleaseNotesKeepsEntriesInOrderAndCountsTheRest3259(t *testing.T) {
	var b strings.Builder
	b.WriteString("### Added\n\n")
	for i := 0; i < 50; i++ {
		fmt.Fprintf(&b, "- added entry %02d %s\n", i, strings.Repeat("x", 80))
	}
	b.WriteString("\n### Fixed\n\n")
	for i := 0; i < 50; i++ {
		fmt.Fprintf(&b, "- fixed entry %02d %s\n", i, strings.Repeat("y", 80))
	}
	const max = 3000
	got := fitNotes(t, max, b.String())
	if len(got) > max {
		t.Fatalf("fitted notes are %d bytes, over the budget %d", len(got), max)
	}
	kept := regexp.MustCompile(`(?m)^- added entry (\d\d) `).FindAllStringSubmatch(got, -1)
	if len(kept) == 0 {
		t.Fatalf("no entries kept:\n%s", got)
	}
	for i, m := range kept {
		if m[1] != fmt.Sprintf("%02d", i) {
			t.Fatalf("entry %d is %s: entries must be kept in order, from the first", i, m[1])
		}
	}
	if strings.Contains(got, "### Fixed") {
		t.Fatalf("a heading with no entry under it was kept:\n%s", got)
	}
	want := fmt.Sprintf("This release has %d more entries than fit in a GitHub release's notes; [CHANGELOG.md](https://example.test/CHANGELOG.md) has them all.", 100-len(kept))
	if !strings.HasSuffix(strings.TrimSpace(got), want) {
		t.Fatalf("fitted notes do not end with %q:\n%s", want, got)
	}
}

// The real failure: v1.0.0's section, unwrapped, fitted into the budget
// release.yml gives it, is within GitHub's limit.
func TestFitReleaseNotesFitsTheOneZeroSection3259(t *testing.T) {
	root := repoRoot(t)
	cl, err := os.ReadFile(filepath.Join(root, "CHANGELOG.md"))
	if err != nil {
		t.Fatal(err)
	}
	start := strings.Index(string(cl), "\n## [1.0.0]")
	if start < 0 {
		t.Skip("CHANGELOG.md has no 1.0.0 section")
	}
	section := string(cl)[start+1:]
	section = section[strings.Index(section, "\n")+1:]
	if end := strings.Index(section, "\n## ["); end >= 0 {
		section = section[:end]
	}
	unwrap := exec.Command("sh", filepath.Join(root, "scripts", "unwrap-markdown.sh"))
	unwrap.Stdin = strings.NewReader(section)
	unwrapped, err := unwrap.Output()
	if err != nil {
		t.Fatal(err)
	}
	// release.yml: NOTES_BODY_MAX 120000 less what it puts around the
	// section, under 3 KB in every release so far; 5 KB here.
	got := fitNotes(t, 115000, string(unwrapped))
	if len(got)+5000 > 125000 {
		t.Fatalf("fitted 1.0.0 notes are %d bytes; with the rest of the body over GitHub's 125,000", len(got))
	}
	if len(unwrapped) > 115000 && !strings.Contains(got, "more entries than fit") {
		t.Fatalf("1.0.0's %d-byte section was cut without saying so", len(unwrapped))
	}
}

// release.yml must run the fit, from the workflow's commit, before creating
// the release.
func TestReleaseWorkflowFitsTheNotes3259(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(repoRoot(t), ".github", "workflows", "release.yml"))
	if err != nil {
		t.Fatal(err)
	}
	y := string(b)
	fit := strings.Index(y, `git show "${GITHUB_SHA}:scripts/fit-release-notes.sh"`)
	create := strings.Index(y, `-- gh release create "${VERSION}"`)
	if fit < 0 || create < 0 || fit > create {
		t.Fatalf("release.yml must fit the notes with fit-release-notes.sh from GITHUB_SHA before gh release create (fit at %d, create at %d)", fit, create)
	}
	if !strings.Contains(y, "NOTES_BODY_MAX=120000") {
		t.Fatal("release.yml lost NOTES_BODY_MAX=120000, the bound under GitHub's 125,000 characters")
	}
}
