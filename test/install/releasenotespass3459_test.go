package install

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestScheduledReleaseSkipsATagWithoutNotes3459 (#3459): v1.0.5 was tagged
// with neither notes in its message nor a section in CHANGELOG.md, so
// release.yml refuses it every time. Whatever its age it is skipped, not
// retried, once a newer commit is green, and that commit's notes hold every
// entry since the last published release.
func TestScheduledReleaseSkipsATagWithoutNotes3459(t *testing.T) {
	r := skipRepo(t)
	// Tagged at the first landing, whose entry is in no published release.
	gitIn(t, r.dir, nil, "tag", "-a", "v0.3.1", "-m", "CloudBurrow v0.3.1", r.landing1)
	gitIn(t, r.dir, nil, "tag", "-d", "v0.3.0")
	for _, hours := range []int{1, 5, 50} {
		files := green(r.head)
		files["unreleased-v0.3.1"] = ""
		got, notes := r.plan(t, hours, files, "FORCE=true", "VERSION=v0.3.2")
		if got["release"] != "true" || got["retry"] == "true" || got["skipped"] != "v0.3.1" || got["tag"] != "v0.3.2" || got["sha"] != r.head {
			t.Fatalf("%d hours: want v0.3.2 at main's head with v0.3.1 skipped, got %v", hours, got)
		}
		if !strings.Contains(got["reason"], "without release notes") {
			t.Errorf("%d hours: the reason does not say why v0.3.1 was skipped: %q", hours, got["reason"])
		}
		for _, want := range []string{"(#11)", "(#21)", "compare/v0.2.0...v0.3.2"} {
			if strings.Count(notes, want) != 1 {
				t.Errorf("%d hours: the notes hold %q %d times, want once:\n%s", hours, want, strings.Count(notes, want), notes)
			}
		}
	}

	// With no newer green commit there is nothing to release, and no retry.
	files := green(r.landing1)
	files["unreleased-v0.3.1"] = ""
	if got, _ := r.plan(t, 5, files, "FORCE=true"); got["release"] != "false" || got["retry"] == "true" {
		t.Errorf("nothing newer: want no release and no retry, got %v", got)
	}
}

// TestScheduledReleaseNotesPassAsAFile3459 (#3459): GitHub drops a job output
// that looks as if it holds a secret, so the notes go as an artifact; a dry
// run checks that they arrive, and the tag job, run here, tags nothing
// without them.
func TestScheduledReleaseNotesPassAsAFile3459(t *testing.T) {
	jobs := workflowJobs(t, filepath.Join("..", "..", ".github", "workflows", "scheduled-release.yml"))
	plan, promise, tag := job(t, jobs, "plan"), job(t, jobs, "promise"), job(t, jobs, "tag")
	for name, j := range map[string]string{"plan": plan, "promise": promise, "tag": tag} {
		if !strings.Contains(j, "name: scheduled-release-notes") {
			t.Errorf("%s does not use the notes artifact", name)
		}
		if strings.Contains(j, "outputs.notes") || strings.Contains(j, "notes<<") {
			t.Errorf("%s passes the notes as an output", name)
		}
	}
	_, script, ok := strings.Cut(tag, "          set -eu\n")
	if !ok {
		t.Fatal("the tag job's script is gone")
	}
	script, _, ok = strings.Cut(script, "          deadline=")
	if !ok {
		t.Fatal("the tag job's script lost its message part")
	}
	run := func(notes string) (string, error) {
		tmp := t.TempDir()
		if err := os.Mkdir(filepath.Join(tmp, "release-notes"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(tmp, "release-notes", "notes.md"), []byte(notes), 0o644); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("sh", "-c", "set -eu\n"+script+"\nprintf '%s' \"${message}\"")
		cmd.Env = append(os.Environ(), "RUNNER_TEMP="+tmp, "TAG=v1.2.3", "SHA="+strings.Repeat("a", 40))
		out, err := cmd.Output()
		return string(out), err
	}
	const notes = "<!-- cloudburrow-release-notes: generated -->\n### Changed\n\n- A token such as `Bearer owner` gets 401."
	if got, err := run(notes + "\n"); err != nil || got != "CloudBurrow v1.2.3\n\n"+notes {
		t.Errorf("the tag message = %q, %v", got, err)
	}
	for _, bad := range []string{"", "\n", "<!-- cloudburrow-release-notes: generated -->\n", "words\n"} {
		if got, err := run(bad); err == nil {
			t.Errorf("notes %q were tagged: %q", bad, got)
		}
	}
}
