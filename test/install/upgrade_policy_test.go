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
// Its environment is the test's without PUBLISHED_RELEASES, then env.
func policy(t *testing.T, env []string, tag string) (stdout, stderr string, err error) {
	t.Helper()
	cmd := exec.Command("sh", scriptPath(t, "upgrade-policy.sh"), tag)
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "PUBLISHED_RELEASES=") {
			cmd.Env = append(cmd.Env, e)
		}
	}
	cmd.Env = append(cmd.Env, env...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err = cmd.Run()
	return out.String(), errb.String(), err
}

// nextPatch is the patch release after vX.Y.Z r.
func nextPatch(t *testing.T, r string) string {
	t.Helper()
	var x, y, z int
	if _, err := fmt.Sscanf(r, "v%d.%d.%d", &x, &y, &z); err != nil {
		t.Fatalf("%s is not vX.Y.Z: %v", r, err)
	}
	return fmt.Sprintf("v%d.%d.%d", x, y, z+1)
}

// The release notes state the upgrade policy (#2624) the way docs/install.md
// and the summary line scheduled-release.sh writes do ("state from the two
// releases before this one comes up on it"), from this tree: the two
// published releases before the tag, each of them one test/upgrade's
// CIReleases names (the ones the Upgrade test workflow checks), the state
// format this build writes, and that a newer format is refused. This tree
// can release the next patch release after its newest CIReleases entry with
// CIReleases' releases published.
func TestUpgradePolicyNamesTheTestedReleasesAndTheStateFormat(t *testing.T) {
	ci := strings.Fields(ciReleases(t))
	if len(ci) != 3 {
		t.Fatalf("CIReleases %q: want the latest release and the two before it", ci)
	}
	next := nextPatch(t, ci[0])
	out, stderr, err := policy(t, []string{
		"RELEASE_NOTES_LINK_BASE=https://github.com/o/r/blob/" + next,
		"PUBLISHED_RELEASES=" + strings.Join(ci, "\n"),
	}, next)
	if err != nil {
		t.Fatalf("upgrade-policy.sh: %v\n%s", err, stderr)
	}
	if !strings.HasPrefix(out, "### Upgrading\n") {
		t.Errorf("the section does not start with its heading:\n%s", out)
	}
	for _, want := range []string{
		"State written by `" + ci[0] + "` and `" + ci[1] + "`, the two releases before this one, upgrades in place",
		"The Upgrade test workflow checks each of them. The promise covers the two releases before this one: from an older one, upgrade through each release in between",
		fmt.Sprintf("This release writes state format %d,", statefmt.Current),
		"`state-format.json`",
		"refuses one in a newer format, written by a newer release: downgrading is not supported.",
		"written by " + statefmt.LegacyReleases + ", format 0",
		"(https://github.com/o/r/blob/" + next + "/docs/install.md#upgrading)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the policy lacks %q:\n%s", want, out)
		}
	}
	for _, not := range []string{"Before 1.0", "`" + ci[2] + "`"} {
		if strings.Contains(out, not) {
			t.Errorf("the policy says %q:\n%s", not, out)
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
// name the tag being released, and a dry run renders a published tag's.
func TestUpgradePolicyLeavesOutTheTagItself(t *testing.T) {
	rs := strings.Fields(ciReleases(t))
	if len(rs) < 3 {
		t.Fatalf("CIReleases %q names fewer than three releases; the promise covers the latest three", rs)
	}
	out, stderr, err := policy(t, []string{"PUBLISHED_RELEASES=" + strings.Join(rs, " ")}, rs[0])
	if err != nil {
		t.Fatalf("upgrade-policy.sh: %v\n%s", err, stderr)
	}
	if strings.Contains(out, "`"+rs[0]+"`") {
		t.Errorf("the notes for %s promise an upgrade from %s itself:\n%s", rs[0], rs[0], out)
	}
	if !strings.Contains(out, "State written by `"+rs[1]+"` and `"+rs[2]+"`, the two releases before this one,") {
		t.Errorf("the notes for %s do not promise %s and %s:\n%s", rs[0], rs[1], rs[2], out)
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
		{"only the tag", goodFmt, "const CIReleases = \"v2.0.0\"\n", "v1.1.0", "no published release before v1.1.0"},
		{"not a tag", goodFmt, goodUp, "2.0.0", "2.0.0 is not a vX.Y.Z tag"},
	} {
		t.Run(c.name, func(t *testing.T) {
			root := t.TempDir()
			write(root, "internal/statefmt/statefmt.go", c.fmtGo)
			write(root, "test/upgrade/upgrade_test.go", c.upGo)
			out, stderr, err := policy(t, []string{"UPGRADE_POLICY_ROOT=" + root, "PUBLISHED_RELEASES=v1.2.0 v1.1.0"}, c.tag)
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
		out, stderr, err := policy(t, []string{"UPGRADE_POLICY_ROOT=" + root, "PUBLISHED_RELEASES=v1.2.0 v1.1.0"}, "v2.0.0")
		if err != nil {
			t.Fatalf("upgrade-policy.sh: %v\n%s", err, stderr)
		}
		for _, want := range []string{"State written by `v1.2.0` and `v1.1.0`, the two releases before this one, upgrades in place", "state format 3,"} {
			if !strings.Contains(out, want) {
				t.Errorf("lacks %q:\n%s", want, out)
			}
		}
	})
}

// A release refuses while test/upgrade's CIReleases lags behind the
// published releases (#3368): v1.0.0 to v1.0.3 shipped with CIReleases still
// "v0.16.0 v0.15.0 v0.14.0", so their notes promised an upgrade from those,
// said "Before 1.0", and the Upgrade test workflow never upgraded from a 1.0
// release. The two published releases before the tag, the ones its notes
// promise, must each be in CIReleases; tags never published are not
// promised.
func TestUpgradePolicyRefusesWhileCIReleasesLags(t *testing.T) {
	const goodFmt = "const (\n\tLegacy = 0\n\tCurrent = 1\n)\n\nconst LegacyReleases = \"v0.15.0 or earlier\"\n"
	const published = "v1.0.3\nv1.0.2\nv1.0.1\nv1.0.0\nv0.15.0\nv0.14.0\nspanner-emulator-1.5.58-cb.0687dfa9b699"
	render := func(t *testing.T, ci, pub, tag string, unset bool) (string, string, error) {
		t.Helper()
		root := t.TempDir()
		for rel, body := range map[string]string{
			"internal/statefmt/statefmt.go": goodFmt,
			"test/upgrade/upgrade_test.go":  "const CIReleases = \"" + ci + "\"\n",
		} {
			p := filepath.Join(root, rel)
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		env := []string{"UPGRADE_POLICY_ROOT=" + root}
		if !unset {
			env = append(env, "PUBLISHED_RELEASES="+pub)
		}
		return policy(t, env, tag)
	}
	for _, c := range []struct{ name, ci, pub, tag, want string }{
		// What v1.0.4 would have met: CIReleases never moved past 0.16.
		{"CIReleases from before 1.0", "v0.16.0 v0.15.0 v0.14.0", published, "v1.0.4", "v1.0.3, a published release before v1.0.4 that its notes promise an upgrade from, is not in test/upgrade's CIReleases"},
		// The newest is there, the one before it is not.
		{"the second missing", "v1.0.3 v1.0.1 v1.0.0", published, "v1.0.4", "v1.0.2, a published release before v1.0.4"},
		// A release after the next: CIReleases was not moved at v1.0.4.
		{"one release behind", "v1.0.3 v1.0.2 v1.0.1", "v1.0.4 " + published, "v1.0.5", "v1.0.4, a published release before v1.0.5"},
		// Versions sort as numbers: v1.0.10 is newer than v1.0.9.
		{"by version", "v1.0.9 v1.0.8 v1.0.7", "v1.0.10 v1.0.9 v1.0.8 v1.0.7", "v1.0.11", "v1.0.10, a published release before v1.0.11"},
		{"PUBLISHED_RELEASES unset", "v1.0.3 v1.0.2 v1.0.1", "", "v1.0.4", "PUBLISHED_RELEASES is not set"},
		{"nothing published before the tag", "v1.0.3 v1.0.2 v1.0.1", "v1.0.3 v1.0.2", "v1.0.0", "no published release before v1.0.0"},
	} {
		t.Run(c.name, func(t *testing.T) {
			out, stderr, err := render(t, c.ci, c.pub, c.tag, c.name == "PUBLISHED_RELEASES unset")
			if err == nil {
				t.Fatalf("upgrade-policy.sh succeeded:\n%s", out)
			}
			if out != "" {
				t.Errorf("it printed notes on failure:\n%s", out)
			}
			if !strings.Contains(stderr, c.want) {
				t.Errorf("stderr %q does not say %q", stderr, c.want)
			}
		})
	}
	for _, c := range []struct{ name, ci, pub, tag, want, not string }{
		// CIReleases moved forward after v1.0.3: the next release promises
		// the two before it; the third CIReleases names is tested only.
		{"moved forward", "v1.0.3 v1.0.2 v1.0.1", published, "v1.0.4", "State written by `v1.0.3` and `v1.0.2`, the two releases before this one,", "`v1.0.1`"},
		// CIReleases already naming the tag being released.
		{"naming the tag", "v1.0.4 v1.0.3 v1.0.2", published, "v1.0.4", "State written by `v1.0.3` and `v1.0.2`, the two releases before this one,", "`v1.0.4`"},
		// A tag never published (v0.16.0's case, #3062) is not promised.
		{"a skipped tag", "v1.0.4 v1.0.3 v1.0.2", published, "v1.0.5", "State written by `v1.0.3` and `v1.0.2`, the two releases before this one,", "`v1.0.4`"},
		// Only one release before the tag.
		{"one before", "v1.0.0", "v1.0.0", "v1.0.1", "State written by `v1.0.0`, the release before this one, upgrades in place", "two releases"},
	} {
		t.Run(c.name, func(t *testing.T) {
			out, stderr, err := render(t, c.ci, c.pub, c.tag, false)
			if err != nil {
				t.Fatalf("upgrade-policy.sh: %v\n%s", err, stderr)
			}
			if !strings.Contains(out, c.want) {
				t.Errorf("lacks %q:\n%s", c.want, out)
			}
			if strings.Contains(out, c.not) {
				t.Errorf("says %q:\n%s", c.not, out)
			}
		})
	}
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
		// With the repository's published releases, which the policy
		// checks CIReleases against (#3368), read with the run's token.
		for _, want := range []string{
			"PUBLISHED_RELEASES=\"$(.github/scripts/bounded.sh",
			"gh release list --repo \"${GITHUB_REPOSITORY}\" --exclude-drafts --exclude-pre-releases",
			"export PUBLISHED_RELEASES",
			"GH_TOKEN: ${{ github.token }}",
		} {
			if !strings.Contains(j, want) {
				t.Errorf("release.yml's %s job lacks %q", name, want)
			}
		}
	}
	pub := job(t, jobs, "publish")
	cat := strings.Index(pub, "cat upgrade.md")
	notes := strings.Index(pub, "} > notes.md")
	if cat < 0 || notes < 0 || cat > notes {
		t.Error("release.yml's publish job does not put upgrade.md into notes.md")
	}
}
