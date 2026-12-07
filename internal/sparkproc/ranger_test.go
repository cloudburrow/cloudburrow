package sparkproc

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/mavenflags"
)

// fakeRangerDocker makes RangerImage run script (sh -c) in docker build's
// place, attempt n with $N set to n and the build context on its stdin,
// and finds no image already built; it returns each attempt's arguments.
func fakeRangerDocker(t *testing.T, script string) *[][]string {
	t.Helper()
	var calls [][]string
	oldDocker, oldWait, oldTimeout, oldDelay := rangerDocker, rangerRetryWait, RangerAttemptTimeout, rangerWaitDelay
	t.Cleanup(func() {
		rangerDocker, rangerRetryWait, RangerAttemptTimeout, rangerWaitDelay = oldDocker, oldWait, oldTimeout, oldDelay
	})
	rangerDocker = func(ctx context.Context, args ...string) *exec.Cmd {
		// No image before a build; after one, the image built, which
		// the instance then references (#2597).
		if args[0] == "image" {
			if len(calls) == 0 {
				return exec.CommandContext(ctx, "false")
			}
			return exec.CommandContext(ctx, "echo", "sha256:0123")
		}
		if args[0] == "tag" {
			return exec.CommandContext(ctx, "true")
		}
		calls = append(calls, args)
		cmd := exec.CommandContext(ctx, "sh", "-c", script)
		cmd.Env = append(os.Environ(), fmt.Sprintf("N=%d", len(calls)))
		return cmd
	}
	rangerRetryWait = func(int) time.Duration { return 0 }
	rangerWaitDelay = time.Second
	return &calls
}

// TestRangerImageStopsAHungAttemptAndRetries (#2338): an attempt that runs
// past RangerAttemptTimeout is stopped and run again with the whole build
// context, and the build succeeds when a later attempt does; its output,
// step by step, reaches RangerImageStreaming's writer as it runs.
func TestRangerImageStopsAHungAttemptAndRetries(t *testing.T) {
	// Each attempt reports the build context's size it read; the first
	// ignores the stop (SIGINT) and is killed rangerWaitDelay later.
	calls := fakeRangerDocker(t, `trap '' INT; echo "#15 attempt $N context $(wc -c | tr -d ' ') apt-get update"; if [ "$N" = 1 ]; then sleep 30; fi; echo "#20 DONE"`)
	RangerAttemptTimeout = 500 * time.Millisecond
	var out bytes.Buffer
	start := time.Now()
	tag, err := RangerImageStreaming(context.Background(), "inst", &out)
	if err != nil {
		t.Fatalf("RangerImageStreaming: %v", err)
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Fatalf("took %s: the hung attempt was not stopped", took)
	}
	if tag != RangerTag() || len(*calls) != 2 {
		t.Fatalf("tag %q after %d attempts, want %q after 2", tag, len(*calls), RangerTag())
	}
	ctxLine := regexpFind(t, out.String(), `#15 attempt 1 context (\d+) `)
	if ctxLine == "0" {
		t.Fatalf("the first attempt read no build context:\n%s", out.String())
	}
	for _, want := range []string{"did not finish in 500ms", "attempt 1 of 3 failed, retrying", "#15 attempt 2 context " + ctxLine + " apt-get update", "#20 DONE"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
	args := (*calls)[0]
	if !slices.Contains(args, "--progress=plain") || !slices.Contains(args, InstanceLabel+"=inst") || args[len(args)-1] != "-" {
		t.Errorf("docker %v: want --progress=plain, the instance label and the context on stdin", args)
	}
}

// TestRangerImageFailsAfterTheLastAttempt (#2338): when every attempt
// hangs or fails, RangerImage stops after RangerAttempts and returns an
// error naming the attempt count and why: the step running when stopped,
// or Maven's and apt's errors.
func TestRangerImageFailsAfterTheLastAttempt(t *testing.T) {
	for _, tc := range []struct{ name, script, want string }{
		// The sleep outlives sh holding the output, as docker's buildx
		// plugin can: rangerWaitDelay ends the wait.
		{"hung", `trap 'echo "#18 CANCELED"; exit 1' INT; echo "#18 attempt $N mvn -B -C -q"; sleep 5; true`, "did not finish in 300ms, stopped: #18 attempt 3 mvn -B -C -q"},
		{"maven", `echo "#18 [ERROR] attempt $N: Could not transfer artifact"; i=0; while [ $i -lt 2000 ]; do echo "#18 filler $i"; i=$((i+1)); done; echo "#18 ERROR: process did not complete successfully: exit code: 1"; exit 1`,
			"exit status 1: #18 [ERROR] attempt 3: Could not transfer artifact"},
		{"apt", `echo "#13 E: attempt $N Failed to fetch https://snapshot.ubuntu.com/x 503" >&2; exit 100`, "exit status 100: #13 E: attempt 3 Failed to fetch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := fakeRangerDocker(t, tc.script)
			RangerAttemptTimeout = 300 * time.Millisecond
			var out bytes.Buffer
			_, err := RangerImageStreaming(context.Background(), "", &out)
			if err == nil {
				t.Fatal("RangerImage succeeded")
			}
			if len(*calls) != RangerAttempts {
				t.Fatalf("%d attempts, want %d", len(*calls), RangerAttempts)
			}
			for _, want := range []string{tc.want, fmt.Sprintf("attempt %d of %d", RangerAttempts, RangerAttempts)} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q lacks %q", err, want)
				}
			}
			if got := strings.Count(out.String(), "failed, retrying"); got != RangerAttempts-1 {
				t.Errorf("output has %d retries, want %d", got, RangerAttempts-1)
			}
		})
	}
}

// TestRangerImageStopsAtTheCallersDeadline (#2338): the caller's deadline
// (tools/prebuild ranger -timeout, inside the nightly job's timeout) stops
// the attempt running and the build fails at once, with where it was,
// without trying again.
func TestRangerImageStopsAtTheCallersDeadline(t *testing.T) {
	calls := fakeRangerDocker(t, `echo "#13 attempt $N noble-updates InRelease"; exec sleep 30`)
	RangerAttemptTimeout = time.Minute
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_, err := RangerImage(ctx, "")
	if err == nil || len(*calls) != 1 {
		t.Fatalf("err %v after %d attempts, want an error after 1", err, len(*calls))
	}
	if want := "stopped (context deadline exceeded): #13 attempt 1 noble-updates InRelease"; !strings.Contains(err.Error(), want) {
		t.Fatalf("error %q lacks %q", err, want)
	}
}

// TestRangerOutputKeepsHeadAndTail: a long build's output is not all
// kept, only its start (Maven's errors) and its end (BuildKit's summary).
func TestRangerOutputKeepsHeadAndTail(t *testing.T) {
	var o rangerOutput
	for i := 0; i < 60000; i++ {
		if n, err := fmt.Fprintf(&o, "line %d\n", i); err != nil || n != len(fmt.Sprintf("line %d\n", i)) {
			t.Fatalf("Write: %d %v", n, err)
		}
	}
	s := o.String()
	if len(s) > 320<<10 {
		t.Fatalf("kept %d bytes", len(s))
	}
	if !strings.HasPrefix(s, "line 0\nline 1\n") || !strings.HasSuffix(s, "line 59998\nline 59999\n") {
		t.Fatalf("kept %q ... %q", s[:20], s[len(s)-30:])
	}
}

// TestRangerDockerfileFetchesPackagesFromTheLiveArchive (#2338): the
// image's apt sources read the indexes from the pinned snapshot alone and
// the packages from the live archive first, the snapshot second; every
// apt run reads apt's lists and packages from the cache mounts, through
// apt-install, which is in the build context (and so in RangerTag).
func TestRangerDockerfileFetchesPackagesFromTheLiveArchive(t *testing.T) {
	b, err := rangerFS.ReadFile("ranger/Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	df := string(b)
	for _, want := range []string{
		`'%s\tpriority:1\ttype:index\n%s\tpriority:1\ttype:deb\n%s\tpriority:2\ttype:deb\n' "$snapshot" "$live" "$snapshot"`,
		`snapshot="https://snapshot.ubuntu.com/ubuntu/${APT_SNAPSHOT}"`,
		"amd64|i386) live=http://archive.ubuntu.com/ubuntu",
		"*) live=http://ports.ubuntu.com/ubuntu-ports",
		"'URIs: mirror+file:/etc/apt/cloudburrow-ubuntu.mirrors'",
		"'Check-Valid-Until: no'",
		"rm -f /etc/apt/apt.conf.d/docker-clean",
		`Binary::apt::APT::Keep-Downloaded-Packages "true";`,
	} {
		if !strings.Contains(df, want) {
			t.Errorf("ranger/Dockerfile lacks %q", want)
		}
	}
	for _, l := range strings.Split(df, "\n") {
		if !strings.HasPrefix(l, "#") && strings.Contains(l, "apt-get") {
			t.Errorf("ranger/Dockerfile runs apt-get itself, not through apt-install and its cache mounts: %s", l)
		}
	}
	installs := strings.Count(df, "sh /cloudburrow/apt-install ")
	for _, mount := range []string{
		"--mount=type=cache,id=cloudburrow-ranger-apt-lists,target=/var/lib/apt/lists,sharing=locked",
		"--mount=type=cache,id=cloudburrow-ranger-apt-cache,target=/var/cache/apt,sharing=locked",
		"--mount=type=bind,source=apt-install,target=/cloudburrow/apt-install",
	} {
		if got := strings.Count(df, mount); installs != 2 || got != installs {
			t.Errorf("%d apt-install runs, %d with %s; want 2 and 2", installs, got, mount)
		}
	}
	if !slices.Contains(rangerFiles, "apt-install") {
		t.Error("apt-install is not in the build context")
	}
}

// regexpFind is re's first submatch in s.
func regexpFind(t *testing.T, s, re string) string {
	t.Helper()
	m := regexp.MustCompile(re).FindStringSubmatch(s)
	if m == nil {
		t.Fatalf("no %s in:\n%s", re, s)
	}
	return m[1]
}

// TestRangerDockerfileBoundsMavenReads (#2555): the image's Maven build
// (Maven 3.9, its native transport) runs with mavenflags.Flags: a read
// stalled 30 s fails the attempt, which RangerImage runs again, instead of
// waiting the 30 minutes of aether.connector.requestTimeout's default; and
// not -q, which would hide the transfers that name a stalled download.
func TestRangerDockerfileBoundsMavenReads(t *testing.T) {
	b, err := rangerFS.ReadFile("ranger/Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	// The mvn command, its continuation lines joined.
	s := strings.ReplaceAll(string(b), "\\\n", " ")
	var mvn string
	for _, l := range strings.Split(s, "\n") {
		if strings.Contains(l, " mvn -B ") {
			mvn = strings.Join(strings.Fields(l), " ")
		}
	}
	if mvn == "" {
		t.Fatal("the Dockerfile runs no mvn -B")
	}
	if !strings.HasPrefix(s[strings.Index(s, "FROM maven:"):], "FROM maven:3.9.") {
		t.Errorf("the build image is no longer Maven 3.9: check which properties bound its reads")
	}
	for _, f := range strings.Fields(mavenflags.Flags) {
		if !strings.Contains(mvn+" ", " "+f+" ") {
			t.Errorf("mvn lacks %s: %s", f, mvn)
		}
	}
	if strings.Contains(mvn+" ", " -q ") {
		t.Errorf("mvn runs with -q, which hides the transfers: %s", mvn)
	}
}

// TestRangerImageNamesTheStalledDownload (#2555): an attempt stopped while
// Maven waits on a download names that download (and not one that
// finished), though the output's middle, where it started, is not kept.
func TestRangerImageNamesTheStalledDownload(t *testing.T) {
	const repo = "https://repo.maven.apache.org/maven2/"
	script := `echo "#18 1.0 [INFO] Downloading from central: ` + repo + `a/a/1/a-1.jar"` +
		`; echo "#18 1.1 [INFO] Downloading from central: ` + repo + `b/b/1/b-1.pom"` +
		`; echo "#18 1.2 [INFO] Downloaded from central: ` + repo + `a/a/1/a-1.jar (1 MB at 2 MB/s)"` +
		`; i=0; while [ $i -lt 40000 ]; do echo "#18 2.0 [WARNING] filler line $i"; i=$((i+1)); done` +
		`; exec sleep 30`
	fakeRangerDocker(t, script)
	RangerAttemptTimeout = 2 * time.Second
	_, err := RangerImage(context.Background(), "")
	if err == nil {
		t.Fatal("RangerImage succeeded")
	}
	if want := "Maven downloads not finished: " + repo + "b/b/1/b-1.pom; "; !strings.Contains(err.Error(), want) {
		t.Errorf("error %q lacks %q", err, want)
	}
	if strings.Contains(err.Error(), "a-1.jar") {
		t.Errorf("error %q names a finished download", err)
	}
	if !strings.Contains(err.Error(), "did not finish in 2s") {
		t.Errorf("error %q: want the attempt's timeout", err)
	}
}
