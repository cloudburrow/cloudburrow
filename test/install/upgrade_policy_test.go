package install

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/statefmt"
)

// ciReleases reads test/upgrade's CIReleases, which is in a test file built
// only with the upgrade tag, so it cannot be imported.
func ciReleases(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "upgrade", "upgrade_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^const CIReleases = "([^"]*)"$`).FindAllStringSubmatch(string(raw), -1)
	if len(m) != 1 {
		t.Fatalf("test/upgrade/upgrade_test.go has %d CIReleases lines, want 1", len(m))
	}
	return m[0][1]
}

// policy runs scripts/upgrade-policy.sh, returning stdout and stderr apart.
func policy(t *testing.T, env []string, tag string) (stdout, stderr string, err error) {
	t.Helper()
	cmd := exec.Command("sh", scriptPath(t, "upgrade-policy.sh"), tag)
	cmd.Env = append(os.Environ(), env...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err = cmd.Run()
	return out.String(), errb.String(), err
}

// The release notes state the upgrade policy (#2624) the way docs/install.md
// does, from this tree: the releases test/upgrade's CIReleases names (the
// ones the Upgrade test workflow checks), the state format this build
// writes, and that a newer format is refused.
func TestUpgradePolicyNamesTheTestedReleasesAndTheStateFormat(t *testing.T) {
	const next = "v99.0.0"
	out, stderr, err := policy(t, []string{"RELEASE_NOTES_LINK_BASE=https://github.com/o/r/blob/" + next}, next)
	if err != nil {
		t.Fatalf("upgrade-policy.sh: %v\n%s", err, stderr)
	}
	if !strings.HasPrefix(out, "### Upgrading\n") {
		t.Errorf("the section does not start with its heading:\n%s", out)
	}
	ci := ciReleases(t)
	for _, r := range strings.Fields(ci) {
		if !strings.Contains(out, "`"+r+"`") {
			t.Errorf("the policy does not name %s, which CIReleases (%q) has:\n%s", r, ci, out)
		}
	}
	for _, want := range []string{
		fmt.Sprintf("This release writes state format %d,", statefmt.Current),
		"`state-format.json`",
		"refuses one in a newer format, written by a newer release: downgrading is not supported.",
		"written by " + statefmt.LegacyReleases + ", format 0",
		"Before 1.0 the promise covers only these releases",
		"(https://github.com/o/r/blob/" + next + "/docs/install.md#upgrading)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the policy lacks %q:\n%s", want, out)
		}
	}
	// One line per paragraph: a release body shows every newline.
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if line != "" && strings.HasPrefix(line, " ") {
			t.Errorf("a wrapped line: %q", line)
		}
	}
}

// A release does not promise an upgrade from itself: CIReleases may already
// name the tag being released.
func TestUpgradePolicyLeavesOutTheTagItself(t *testing.T) {
	rs := strings.Fields(ciReleases(t))
	if len(rs) < 2 {
		t.Fatalf("CIReleases %q names fewer than two releases; the promise covers the latest three", rs)
	}
	out, stderr, err := policy(t, nil, rs[0])
	if err != nil {
		t.Fatalf("upgrade-policy.sh: %v\n%s", err, stderr)
	}
	if strings.Contains(out, "`"+rs[0]+"`") {
		t.Errorf("the notes for %s promise an upgrade from %s itself:\n%s", rs[0], rs[0], out)
	}
	if !strings.Contains(out, "(docs/install.md#upgrading)") {
		t.Errorf("without RELEASE_NOTES_LINK_BASE the link is not the relative docs path:\n%s", out)
	}
}

// A tree the script cannot read fails, with no notes: the release must not
// ship an empty or wrong policy.
func TestUpgradePolicyRefusesATreeItCannotRead(t *testing.T) {
	write := func(root, rel, body string) {
		t.Helper()
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const goodFmt = "const (\n\tLegacy = 0\n\tCurrent = 3\n)\n\nconst LegacyReleases = \"v0.15.0 or earlier\"\n"
	const goodUp = "const CIReleases = \"v1.2.0 v1.1.0\"\n"
	for _, c := range []struct{ name, fmtGo, upGo, tag, want string }{
		{"no Current", "const LegacyReleases = \"v0.15.0 or earlier\"\n", goodUp, "v2.0.0", "Current"},
		{"two Currents", goodFmt + "\tCurrent = 4\n", goodUp, "v2.0.0", "Current"},
		{"no LegacyReleases", "\tCurrent = 3\n", goodUp, "v2.0.0", "LegacyReleases"},
		{"no CIReleases", goodFmt, "const Other = 1\n", "v2.0.0", "CIReleases"},
		{"only the tag", goodFmt, "const CIReleases = \"v2.0.0\"\n", "v2.0.0", "no release before v2.0.0"},
	} {
		t.Run(c.name, func(t *testing.T) {
			root := t.TempDir()
			write(root, "internal/statefmt/statefmt.go", c.fmtGo)
			write(root, "test/upgrade/upgrade_test.go", c.upGo)
			out, stderr, err := policy(t, []string{"UPGRADE_POLICY_ROOT=" + root}, c.tag)
			if err == nil {
				t.Fatalf("upgrade-policy.sh succeeded:\n%s", out)
			}
			if out != "" {
				t.Errorf("it printed notes on failure:\n%s", out)
			}
			if !strings.Contains(stderr, c.want) {
				t.Errorf("stderr %q does not name %q", stderr, c.want)
			}
		})
	}
	t.Run("a good tree", func(t *testing.T) {
		root := t.TempDir()
		write(root, "internal/statefmt/statefmt.go", goodFmt)
		write(root, "test/upgrade/upgrade_test.go", goodUp)
		out, stderr, err := policy(t, []string{"UPGRADE_POLICY_ROOT=" + root}, "v2.0.0")
		if err != nil {
			t.Fatalf("upgrade-policy.sh: %v\n%s", err, stderr)
		}
		for _, want := range []string{"State written by `v1.2.0` and `v1.1.0` upgrades in place", "state format 3,"} {
			if !strings.Contains(out, want) {
				t.Errorf("lacks %q:\n%s", want, out)
			}
		}
	})
}

// release.yml puts the policy in the published notes, and renders it in
// release-notes too (which verify needs), so a tree it cannot read fails
// before anything is built.
func TestReleaseNotesCarryTheUpgradePolicy(t *testing.T) {
	jobs := releaseJobs(t)
	for _, name := range []string{"release-notes", "publish"} {
		j := job(t, jobs, name)
		if !strings.Contains(j, "sh scripts/upgrade-policy.sh") || !strings.Contains(j, "> upgrade.md") {
			t.Errorf("release.yml's %s job does not render scripts/upgrade-policy.sh into upgrade.md", name)
		}
	}
	pub := job(t, jobs, "publish")
	cat := strings.Index(pub, "cat upgrade.md")
	notes := strings.Index(pub, "} > notes.md")
	if cat < 0 || notes < 0 || cat > notes {
		t.Error("release.yml's publish job does not put upgrade.md into notes.md")
	}
}
