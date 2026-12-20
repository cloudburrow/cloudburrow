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
// Its CHANGELOG.md section had 300 entries. release.yml's publish step now
// fits the body under NOTES_BODY_MAX (#3259). These tests run that very
// shell, cut out of release.yml, on a notes.md built the way the step
// builds it.

// fitShell is the publish step's fitting code: from NOTES_BODY_MAX=120000
// to the end of its if, de-indented.
func fitShell(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(repoRoot(t), ".github", "workflows", "release.yml"))
	if err != nil {
		t.Fatal(err)
	}
	y := string(b)
	start := strings.Index(y, "          NOTES_BODY_MAX=120000\n")
	if start < 0 {
		t.Fatal("release.yml lost NOTES_BODY_MAX=120000, the bound under GitHub's 125,000 characters")
	}
	end := strings.Index(y[start:], "\n          fi\n")
	if end < 0 {
		t.Fatal("release.yml: no end to the notes fitting")
	}
	create := strings.Index(y, `-- gh release create "${VERSION}"`)
	if create < start {
		t.Fatal("release.yml creates the release before fitting the notes")
	}
	var out []string
	for _, line := range strings.Split(y[start:start+end+len("\n          fi")], "\n") {
		out = append(out, strings.TrimPrefix(line, "          "))
	}
	return strings.Join(out, "\n") + "\n"
}

const fitTail = "\nSee what works.\n\n### Install\n\nbrew install x\n"

// runFit writes section.unwrapped.md and notes.md as the publish step does,
// runs the fitting code with the given bound, and returns notes.md.
func runFit(t *testing.T, max int, section string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "section.unwrapped.md"), []byte(section), 0o644); err != nil {
		t.Fatal(err)
	}
	notes := "## CloudBurrow v1.0.0\n\n" + section + fitTail
	if err := os.WriteFile(filepath.Join(dir, "notes.md"), []byte(notes), 0o644); err != nil {
		t.Fatal(err)
	}
	script := strings.Replace(fitShell(t), "NOTES_BODY_MAX=120000", fmt.Sprintf("NOTES_BODY_MAX=%d", max), 1)
	cmd := exec.Command("sh", "-eu", "-c", script)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "VERSION=v1.0.0", "GITHUB_REPOSITORY=cloudburrow/cloudburrow")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("fitting: %v\n%s", err, out)
	}
	got, err := os.ReadFile(filepath.Join(dir, "notes.md"))
	if err != nil {
		t.Fatal(err)
	}
	return string(got)
}

func TestReleaseNotesThatFitAreUnchanged3259(t *testing.T) {
	section := "### Added\n\n- one\n- two\n\n### Fixed\n\n- three\n"
	want := "## CloudBurrow v1.0.0\n\n" + section + fitTail
	if got := runFit(t, 120000, section); got != want {
		t.Fatalf("notes within the bound changed:\n%q\nwant\n%q", got, want)
	}
}

func TestReleaseNotesKeepEntriesInOrderAndCountTheRest3259(t *testing.T) {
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
	got := runFit(t, max, b.String())
	if len(got) > max {
		t.Fatalf("fitted notes are %d bytes, over the bound %d", len(got), max)
	}
	if !strings.HasPrefix(got, "## CloudBurrow v1.0.0\n\n### Added\n\n- added entry 00 ") {
		t.Fatalf("the title or the first entry was lost:\n%s", got)
	}
	if !strings.HasSuffix(got, fitTail) {
		t.Fatalf("what follows the section was lost:\n%s", got)
	}
	kept := regexp.MustCompile(`(?m)^- added entry (\d\d) `).FindAllStringSubmatch(got, -1)
	for i, m := range kept {
		if m[1] != fmt.Sprintf("%02d", i) {
			t.Fatalf("entry %d is %s: entries are kept in order, from the first", i, m[1])
		}
	}
	if strings.Contains(got, "### Fixed") {
		t.Fatalf("a heading with no entry under it was kept:\n%s", got)
	}
	want := fmt.Sprintf("This release has %d more entries than fit in a GitHub release body; [CHANGELOG.md](https://github.com/cloudburrow/cloudburrow/blob/v1.0.0/CHANGELOG.md) has them all.\n", 100-len(kept))
	if !strings.Contains(got, want) {
		t.Fatalf("fitted notes do not say %q:\n%s", want, got)
	}
}

// The real failure: v1.0.0's section, unwrapped, with release.yml's bound.
func TestReleaseNotesFitTheOneZeroSection3259(t *testing.T) {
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
	got := runFit(t, 120000, string(unwrapped))
	if len(got) > 120000 {
		t.Fatalf("fitted 1.0.0 notes are %d bytes, over 120000", len(got))
	}
	if len(unwrapped) > 120000 && !strings.Contains(got, "more entries than fit") {
		t.Fatalf("1.0.0's %d-byte section was cut without saying so", len(unwrapped))
	}
}
