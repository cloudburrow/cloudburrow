//go:build browser

package browser

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestInvokeOnNodeRequestsTheService (main run 49301631734, remotehosts
// 4/6): the walk-through's request of a scaled-to-zero Cloud Run service
// on a kind node finds the service's Knative Service among others (not one
// whose name only starts the same) and requests it through the Kourier
// gateway's cluster IP with its host; a service with no Knative Service is
// an error. kubectl and curl are fakes on PATH: no node, no network.
func TestInvokeOnNodeRequestsTheService(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	dir := t.TempDir()
	calls := filepath.Join(dir, "curl.args")
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write("kubectl", `case "$*" in
*"get ksvc -A"*) printf 'http://walk-12-other.default.cloudburrow.localhost\nhttp://walk-1-0ad0b904.default.cloudburrow.localhost\n' ;;
*"-n kourier-system get svc kourier"*) printf '10.96.12.34' ;;
*) echo "unexpected kubectl $*" >&2; exit 2 ;;
esac
`)
	write("curl", `printf '%s\n' "$@" > `+calls+`
printf 200
`)
	run := func(service string) (string, error) {
		cmd := exec.Command(sh, "-c", invokeOnNode, "sh", service)
		cmd.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
		out, err := cmd.CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	out, err := run("walk-1")
	if err != nil || out != "200" {
		t.Fatalf("invokeOnNode walk-1 = %q, %v; want 200", out, err)
	}
	b, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Split(strings.TrimSpace(string(b)), "\n")
	if got := strings.Join(args, " "); !strings.Contains(got, "-H Host: walk-1-0ad0b904.default.cloudburrow.localhost") ||
		args[len(args)-1] != "http://10.96.12.34/" {
		t.Errorf("curl %q; want the walk-1 service's host through the gateway's cluster IP", args)
	}
	if out, err := run("walk-9"); err == nil || !strings.Contains(out, "no Knative service for walk-9") {
		t.Errorf("invokeOnNode walk-9 = %q, %v; want an error naming the missing service", out, err)
	}
}
