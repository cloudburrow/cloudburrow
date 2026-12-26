//go:build compat

package compat

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestMain checks, before any test runs, that CLOUDBURROW_TEST_CLI_ARGS
// names the instance the harness's endpoints do (#927), and fails the whole
// run if not: a CLI- or gcloud-driving test would otherwise create
// resources on whatever instance those flags resolve, such as a developer's
// own on the default ports.
//
// What it does before the first test is timed on stderr ("compat: ..."), and
// its time counts against -timeout: see chargeSetupToTimeout.
func TestMain(m *testing.M) {
	began := time.Now()
	// No client in this process probes the metadata server (gcecheck.go,
	// #2389).
	noGCEProbes()
	flag.Parse()
	if f := flag.Lookup("test.list"); f == nil || f.Value.String() == "" {
		if err := verifyCLITarget(); err != nil {
			fmt.Fprintf(os.Stderr, "compat: %v\n", err)
			os.Exit(1)
		}
		setupLogf("the CLI's target checked in %s", setupSince(began))
	}
	// An instance that enforces IAM: Cloud Run services are invoked as
	// the instance's own account (ownerinvoke1879_test.go).
	useOwnerInvokeTokens()
	// The console needs the browser session (#3392): the suite's calls to
	// it carry one, signed in through the admin API.
	useConsoleSession()
	// gcloud and Terraform run only in the tools container, on an internal
	// network (toolscontainer_test.go, #2174): PATH names the shim first.
	if f := flag.Lookup("test.list"); f == nil || f.Value.String() == "" {
		shim := time.Now()
		if err := setupToolShims(); err != nil {
			fmt.Fprintf(os.Stderr, "compat: %v\n", err)
			os.Exit(1)
		}
		setupLogf("the tools shim in %s", setupSince(shim))
		// A run that requires the tools starts their container here, not
		// in the first test to use one: building the image and starting
		// the container took about 35 s of that test's 60 s context
		// (TestCloudSQLReencrypt, first gcloud user of sql 1/14, CI run
		// 46333822489). An error is each tool-using test's, as before.
		if toolsRequired() {
			startToolsOnce()
		}
		setupLogf("set up in %s; the tests start", setupSince(began))
		chargeSetupToTimeout(setupSince(began))
	}
	os.Exit(teardownTools(m.Run()))
}

// chargeSetupToTimeout takes TestMain's setup from -timeout. testing starts
// the timeout's alarm in m.Run, after TestMain's setup, so without this the
// binary's deadline moved out by however long the setup took: in main run
// 46636109120's gke 4/9 the tools image took 3.7 of a slow runner's minutes,
// the alarm that ci.yml's PART_DEADLINE set for 12:12:52 would have fired at
// 12:16:36, and the job's 15 minutes cancelled it at 12:15:42 with no stack
// of the test that was running. A setup that used it all leaves a second,
// so the alarm fires at once with every goroutine's stack.
func chargeSetupToTimeout(setup time.Duration) {
	f := flag.Lookup("test.timeout")
	if f == nil {
		return
	}
	d, err := time.ParseDuration(f.Value.String())
	if err != nil || d <= 0 {
		return
	}
	left := max(d-setup, time.Second)
	if err := f.Value.Set(left.String()); err != nil {
		fmt.Fprintf(os.Stderr, "compat: -test.timeout %s: %v\n", left, err)
		return
	}
	setupLogf("-timeout %s, less the setup: %s", d, left)
}

// setupLogf prints a line about the run's setup on stderr, with the time:
// what happens before the first test is otherwise silent in the log.
func setupLogf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "compat: %s %s\n", time.Now().UTC().Format("15:04:05"), fmt.Sprintf(format, args...))
}

// setupSince is the time since t, to the tenth of a second.
func setupSince(t time.Time) time.Duration { return time.Since(t).Round(100 * time.Millisecond) }

// cliArgs are the flags naming the harness's instance, for every test that
// runs the CLI. TestMain has checked them against the harness's endpoints.
func cliArgs() []string { return strings.Fields(os.Getenv(EnvCLIArgs)) }

// harnessVars are the harness's variables the target check and the gcloud
// sessions read, by name without the CLOUDBURROW_TEST_ prefix.
func harnessVars() map[string]string {
	out := map[string]string{"CREDENTIALS": os.Getenv("CLOUDBURROW_TEST_CREDENTIALS")}
	for _, e := range targetEndpoints {
		out[e.harness] = os.Getenv("CLOUDBURROW_TEST_" + e.harness)
	}
	for _, o := range gcloudOverrides {
		for _, v := range o.harness {
			if _, ok := out[v]; !ok {
				out[v] = os.Getenv("CLOUDBURROW_TEST_" + v)
			}
		}
	}
	return out
}

// verifyCLITarget runs `cloudburrow env` and `status` with
// CLOUDBURROW_TEST_CLI_ARGS and compares what they report with the
// harness's endpoints (checkTarget). Without CLOUDBURROW_TEST_CLI no test
// runs the CLI or gcloud-setup, so there is nothing to check.
func verifyCLITarget() error {
	cli := os.Getenv(EnvCLI)
	if cli == "" {
		return nil
	}
	args := cliArgs()
	envJSON, err := exec.Command(cli, append([]string{"env", "--format", "json"}, args...)...).Output()
	if err != nil {
		return fmt.Errorf("`%s env --format json %s`: %v%s", cli, strings.Join(args, " "), err, stderrOf(err))
	}
	// status exits 3 when the instance is not running and 4 when it is not
	// ready, and prints its report either way.
	statusJSON, err := exec.Command(cli, append([]string{"status", "--format", "json"}, args...)...).Output()
	var ee *exec.ExitError
	if err != nil && !(errors.As(err, &ee) && (ee.ExitCode() == 3 || ee.ExitCode() == 4)) {
		return fmt.Errorf("`%s status --format json %s`: %v%s", cli, strings.Join(args, " "), err, stderrOf(err))
	}
	return checkTarget(harnessVars(), args, envJSON, statusJSON)
}

func stderrOf(err error) string {
	var ee *exec.ExitError
	if errors.As(err, &ee) && len(ee.Stderr) > 0 {
		return "\n" + strings.TrimSpace(string(ee.Stderr))
	}
	return ""
}

// gcloudSetup runs `cloudburrow gcloud-setup` for the harness's instance
// into the gcloud directory gdir, then restricts the configuration it wrote
// to the endpoint overrides the harness's endpoints vouch for
// (gcloudRestrictConfig), failing the test on one that names another
// endpoint. It returns the configuration's name.
func gcloudSetup(t *testing.T, cli, gdir string) string {
	t.Helper()
	cmd := exec.Command(cli, append([]string{"gcloud-setup"}, cliArgs()...)...)
	cmd.Env = append(gcloudTargetEnv(os.Environ()), "CLOUDSDK_CONFIG="+gdir)
	b, err := cmd.Output()
	if err != nil {
		t.Fatalf("cloudburrow gcloud-setup: %v%s", err, stderrOf(err))
	}
	first, _, _ := strings.Cut(strings.TrimSpace(string(b)), "\n")
	name, ok := strings.CutPrefix(first, "export CLOUDSDK_ACTIVE_CONFIG_NAME=")
	if !ok {
		t.Fatalf("gcloud-setup printed %q", b)
	}
	restrictGcloudConfig(t, gdir, name)
	return name
}

// restrictGcloudConfig applies gcloudRestrictConfig to the configuration
// name in gdir.
func restrictGcloudConfig(t *testing.T, gdir, name string) {
	t.Helper()
	path := filepath.Join(gdir, "configurations", "config_"+name)
	conf, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	kept, problems := gcloudRestrictConfig(string(conf), harnessVars())
	if len(problems) > 0 {
		t.Fatalf("gcloud-setup's configuration names another instance than the harness's; gcloud was not run:\n  %s",
			strings.Join(problems, "\n  "))
	}
	if err := os.WriteFile(path, []byte(kept), 0o644); err != nil {
		t.Fatal(err)
	}
}
