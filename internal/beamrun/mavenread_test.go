package beamrun

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/mavenflags"
)

// TestMavenScriptsBoundReads (#2555): every Maven run of a template build
// and a prefetch goes through mvnr, with mavenflags.Flags (Maven 3.9's
// native transport waits 30 minutes on a stalled read by default) and
// without -q, which would hide the transfers that name a stalled download.
func TestMavenScriptsBoundReads(t *testing.T) {
	if !strings.HasPrefix(MavenImage, "maven:3.9.") {
		t.Errorf("MavenImage %s is no longer Maven 3.9: check which properties bound its reads", MavenImage)
	}
	for _, f := range strings.Fields(mavenflags.Flags) {
		if !strings.Contains(mavenPrelude+" ", " "+f+" ") {
			t.Errorf("mavenPrelude lacks %s: %s", f, mavenPrelude)
		}
	}
	if !strings.Contains(mavenPrelude, " timeout 900 mvn -B -Dmaven.repo.local=/m2 ") {
		t.Errorf("mavenPrelude does not cut an attempt at 15 minutes: %s", mavenPrelude)
	}
	for name, script := range map[string]string{"build": buildScript("v2/googlecloud-to-googlecloud"), "prefetch": prefetchScript("v1")} {
		if !strings.HasPrefix(script, "set -e; "+mavenPrelude+"; ") {
			t.Errorf("%s script does not define mvnr first: %s", name, script)
		}
		rest := strings.TrimPrefix(script, "set -e; "+mavenPrelude)
		if strings.Contains(rest, "mvn ") || strings.Contains(script, " -q ") {
			t.Errorf("%s script runs mvn other than through mvnr, or with -q: %s", name, rest)
		}
		if !strings.Contains(rest, "; mvnr -pl ") {
			t.Errorf("%s script runs no mvnr: %s", name, rest)
		}
	}
}

// TestMavenPreludeRetries (#2555): mvnr runs mvn again while it fails, up
// to mavenAttempts times in all, each under timeout, and every attempt
// after the first with -U, so a miss Maven recorded in /m2 is asked for
// again; a failed mvnr fails the script (set -e). mvn, timeout and sleep
// are fakes on PATH.
func TestMavenPreludeRetries(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	for _, tc := range []struct {
		name     string
		failures int
		wantOK   bool
		wantRuns int
	}{
		{"first", 0, true, 1},
		{"third", 2, true, 3},
		{"never", 99, false, mavenAttempts},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			log := filepath.Join(dir, "log")
			write := func(name, body string) {
				if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			// timeout drops its duration, as coreutils' runs the rest.
			write("timeout", `echo "timeout $1" >> "$LOG"; shift; exec "$@"`+"\n")
			write("mvn", `n=$(grep -c '^mvn' "$LOG"); echo "mvn $*" >> "$LOG"; [ "$n" -ge "$FAILURES" ]`+"\n")
			write("sleep", "exit 0\n")
			cmd := exec.Command("sh", "-c", "set -e; "+mavenPrelude+"; mvnr -pl v1 install; echo after > \"$LOG.after\"")
			cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "LOG="+log, "FAILURES="+strconv.Itoa(tc.failures))
			out, err := cmd.CombinedOutput()
			if (err == nil) != tc.wantOK {
				t.Fatalf("script err %v, want ok %v: %s", err, tc.wantOK, out)
			}
			b, _ := os.ReadFile(log)
			lines := strings.Split(strings.TrimSpace(string(b)), "\n")
			runs := 0
			for _, l := range lines {
				if strings.HasPrefix(l, "mvn ") {
					runs++
					want := "mvn -B -Dmaven.repo.local=/m2" + mavenflags.Flags + " -pl v1 install"
					if runs > 1 {
						want = "mvn -B -Dmaven.repo.local=/m2" + mavenflags.Flags + " -U -pl v1 install"
					}
					if l != want {
						t.Errorf("mvn run %d ran as %q, want %q", runs, l, want)
					}
				} else if l != "timeout 900" {
					t.Errorf("log line %q, want timeout 900", l)
				}
			}
			if runs != tc.wantRuns {
				t.Errorf("mvn ran %d times, want %d: %s", runs, tc.wantRuns, b)
			}
			if _, err := os.Stat(log + ".after"); (err == nil) != tc.wantOK {
				t.Errorf("the script went on after mvnr: %v, want %v", err == nil, tc.wantOK)
			}
			if tc.failures > 0 && !strings.Contains(string(out), "cloudburrow: Maven attempt 1 of 3 failed, retrying") {
				t.Errorf("output lacks the retry: %s", out)
			}
		})
	}
}

// TestMavenFailureNamesTheStalledDownload (#2555): a failed run's error
// names the download Maven never finished and its first error, not only
// the help text Maven ends with. The output is Maven 3.9.9's in the
// sealed reproduction (a server that accepts and never answers).
func TestMavenFailureNamesTheStalledDownload(t *testing.T) {
	const url = "http://stall:8080/maven2/org/apache/maven/plugins/maven-deploy-plugin/3.1.4/maven-deploy-plugin-3.1.4.pom"
	out := "[INFO] Downloading from stall: " + url + "\n" +
		"[ERROR] Plugin org.apache.maven.plugins:maven-deploy-plugin:3.1.4 or one of its dependencies could not be resolved:\n" +
		"[ERROR] \tThe following artifacts could not be resolved: org.apache.maven.plugins:maven-deploy-plugin:pom:3.1.4 (absent): Could not transfer artifact org.apache.maven.plugins:maven-deploy-plugin:pom:3.1.4 from/to stall (http://stall:8080/maven2): Read timed out\n" +
		"[ERROR] -> [Help 1]\n[ERROR] \n[ERROR] To see the full stack trace of the errors, re-run Maven with the -e switch.\n" +
		"[ERROR] Re-run Maven using the -X switch to enable full debug logging.\n[ERROR] \n" +
		"[ERROR] For more information about the errors and possible solutions, please read the following articles:\n" +
		"[ERROR] [Help 1] http://cwiki.apache.org/confluence/display/MAVEN/PluginResolutionException\n"
	got := mavenFailure(out)
	for _, want := range []string{"Maven downloads not finished: " + url, "Read timed out", "could not be resolved"} {
		if !strings.Contains(got, want) {
			t.Errorf("mavenFailure = %q, lacks %q", got, want)
		}
	}
}
