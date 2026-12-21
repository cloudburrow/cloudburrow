package repo

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestEgressCheckStepsFailTheirJob2641 (#2641): every workflow step that runs
// scripts/kind-egress-block.sh check fails when the check fails. The check
// used to run as `check | tee kindblock-check.log` under GitHub's default
// shell (`bash -e {0}`, no pipefail), so tee's status was the step's and
// every shard passed with attempts at Google's hosts in its log. Each step's
// own script is run here, as GitHub runs it, with the check replaced by a
// stub that prints a GOOGLE line and exits 1: the step must exit non-zero.
// With a stub that passes, the step must pass, so a step that fails for a
// reason of its own does not hide a masked check.
func TestEgressCheckStepsFailTheirJob2641(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}
	type step struct {
		Name  string `yaml:"name"`
		Run   string `yaml:"run"`
		Shell string `yaml:"shell"`
	}
	type job struct {
		Defaults struct {
			Run struct {
				Shell string `yaml:"shell"`
			} `yaml:"run"`
		} `yaml:"defaults"`
		Steps []step `yaml:"steps"`
	}
	type workflow struct {
		Defaults struct {
			Run struct {
				Shell string `yaml:"shell"`
			} `yaml:"run"`
		} `yaml:"defaults"`
		Jobs map[string]job `yaml:"jobs"`
	}
	files, err := filepath.Glob(filepath.Join(workflowsDir, "*.yml"))
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var w workflow
		if err := yaml.Unmarshal(raw, &w); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		for name, j := range w.Jobs {
			for _, s := range j.Steps {
				if !strings.Contains(s.Run, "scripts/kind-egress-block.sh check ") {
					continue
				}
				seen++
				where := filepath.Base(f) + "'s " + name + " step " + s.Name
				shell := s.Shell
				if shell == "" {
					shell = j.Defaults.Run.Shell
				}
				if shell == "" {
					shell = w.Defaults.Run.Shell
				}
				// GitHub's commands for a run step on Linux: bash -e {0}
				// by default, and with pipefail only for an explicit
				// `shell: bash`.
				args := []string{"--noprofile", "--norc", "-e"}
				switch shell {
				case "", "bash":
					if shell == "bash" {
						args = append(args, "-o", "pipefail")
					}
				default:
					t.Errorf("%s runs under shell %q, which this test does not model", where, shell)
					continue
				}
				for _, c := range []struct {
					stub    string
					wantErr bool
				}{
					{"echo 'GOOGLE 1 cloudburrow-ci-control-plane EGRESS dns metadata.google.internal type 1'; echo 'kindblock: 1 GOOGLE' >&2; exit 1", true},
					{"echo 'kindblock: the kind nodes of cloudburrow-ci: no attempt'", false},
				} {
					dir := t.TempDir()
					if err := os.MkdirAll(filepath.Join(dir, "scripts"), 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(dir, "scripts", "kind-egress-block.sh"), []byte("#!/bin/sh\n"+c.stub+"\n"), 0o755); err != nil {
						t.Fatal(err)
					}
					script := filepath.Join(dir, "step.sh")
					if err := os.WriteFile(script, []byte(s.Run), 0o644); err != nil {
						t.Fatal(err)
					}
					cmd := exec.Command("bash", append(args, script)...)
					cmd.Dir = dir
					cmd.Env = []string{
						"PATH=" + os.Getenv("PATH"),
						"HOME=" + dir,
						"RUNNER_TEMP=" + dir,
						"SHARD=storage",
						"REMOTEHOST_DOCKER=unix://" + filepath.Join(dir, "none.sock"),
					}
					out, err := cmd.CombinedOutput()
					switch {
					case c.wantErr && err == nil:
						t.Errorf("%s passes when kind-egress-block.sh check fails (its output piped without pipefail?):\n%s", where, out)
					case !c.wantErr && err != nil:
						t.Errorf("%s fails when kind-egress-block.sh check passes: %v\n%s", where, err, out)
					}
				}
			}
		}
	}
	// ci.yml's compat job, functions.yml, arm64.yml and the nightly's
	// three instance jobs at least: a guard that sees none guards nothing.
	if seen < 6 {
		t.Errorf("found %d workflow steps running kind-egress-block.sh check, want at least 6", seen)
	}
}

// TestNightlyBrowserOnlySparkPartsArePrefetched2641 (#2641): a nightly spark
// part with console tests alone starts its instance only in the browser
// step, which runs no `cloudburrow prefetch`; the compat step's prefetch
// fills the state directory's cache for it too. Without it the part's node
// pulled gcloud's image (Pub/Sub's emulator) from gcr.io behind the egress
// block: 798 Google lookups and an instance that never started (nightly run
// 49036253171, spark 28/30).
func TestNightlyBrowserOnlySparkPartsArePrefetched2641(t *testing.T) {
	wf := readWorkflow(t, "nightly-sql-ephemeral.yml")
	b := strings.Index(wf, "- name: Console in a headless browser\n        if: steps.part.outputs.browser == 'true'")
	if b < 0 {
		t.Fatal("nightly-sql-ephemeral.yml has no spark browser step; update this test")
	}
	// The compat step's prefetch, the last before the browser step, runs
	// for every part, or under a condition that names the part's browser
	// tests.
	i := strings.LastIndex(wf[:b], `./bin/cloudburrow prefetch "${CB[@]}" "$CI_PREFETCH_ON_DEMAND" > prefetch.log 2>&1 || { tail -40 prefetch.log; exit 1; }`)
	if i < 0 {
		t.Fatal("nightly-sql-ephemeral.yml's spark compat step no longer prefetches before its browser step; update this test")
	}
	ls := strings.LastIndex(wf[:i], "\n") + 1
	if wf[ls:i] != "          " {
		cond := wf[strings.LastIndex(wf[:ls-1], "\n")+1 : ls]
		if !strings.Contains(cond, `[ -s "$PART_DIR/b" ]`) {
			t.Errorf("the spark compat step prefetches only for parts with compat tests or steps (%s): a part of browser tests alone starts its instance unprefetched", strings.TrimSpace(cond))
		}
	}
}
