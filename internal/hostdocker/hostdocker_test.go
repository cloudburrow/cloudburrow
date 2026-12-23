package hostdocker

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// registry is a registry no test ever reaches: port 1 on loopback.
const registry = "127.0.0.1:1"

// hostWithGcloudHelper makes a fake host: a DOCKER_CONFIG whose config.json
// maps registry to the gcloud credential helper (as `gcloud auth
// configure-docker` writes), sets a credsStore, carries inline auths and
// selects a context; and a fake docker-credential-gcloud on PATH that
// records each run in a marker file. Nothing here reads the real host's
// Docker or gcloud configuration.
func hostWithGcloudHelper(t *testing.T) (marker string) {
	t.Helper()
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	host := filepath.Join(root, "host-docker")
	for _, d := range []string{bin, filepath.Join(host, "contexts", "meta", "abc"), filepath.Join(host, "cli-plugins")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	marker = filepath.Join(root, "credential-helper-ran")
	for _, h := range []string{"gcloud", "ecr-login", "acr-env", "desktop", "osxkeychain"} {
		helper := "#!/bin/sh\necho \"" + h + " $*\" >>" + marker + "\necho '{\"ServerURL\":\"\",\"Username\":\"u\",\"Secret\":\"s\"}'\n"
		if err := os.WriteFile(filepath.Join(bin, "docker-credential-"+h), []byte(helper), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cfg := `{
	"auths": {"` + registry + `": {"auth": "dXNlcjpzZWNyZXQ="}},
	"credsStore": "desktop",
	"credHelpers": {"` + registry + `": "gcloud", "gcr.io": "gcloud", "1.dkr.ecr.us-east-1.amazonaws.com": "ecr-login"},
	"currentContext": "colima",
	"cliPluginsExtraDirs": ["/opt/docker/cli-plugins"],
	"proxies": {"default": {"httpProxy": "http://proxy.invalid:3128"}}
}`
	if err := os.WriteFile(filepath.Join(host, "config.json"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv(configEnv, host)
	t.Setenv(authConfigEnv, `{"auths":{"`+registry+`":{"auth":"dXNlcjpzZWNyZXQ="}}}`)
	reset()
	UseDir(filepath.Join(root, "instance", "docker-config"))
	t.Cleanup(reset)
	return marker
}

func ran(t *testing.T, marker string) string {
	t.Helper()
	b, err := os.ReadFile(marker)
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// fakeDocker is a docker CLI that resolves registry credentials the way the
// real one does: credHelpers[registry], else credsStore, through
// docker-credential-<name> on PATH, read from $DOCKER_CONFIG/config.json.
const fakeDocker = `#!/bin/sh
cfg="${DOCKER_CONFIG:-$HOME/.docker}/config.json"
reg=127.0.0.1:1
c=$(tr -d '\n\t ' <"$cfg" 2>/dev/null)
helper=$(echo "$c" | sed -n 's/.*"credHelpers":{[^}]*"'"$reg"'":"\([^"]*\)".*/\1/p')
[ -n "$helper" ] || helper=$(echo "$c" | sed -n 's/.*"credsStore":"\([^"]*\)".*/\1/p')
# credentials.DetectDefaultStore: no auths, store or helpers at all picks
# the platform's store when its helper is on PATH.
if [ -z "$helper" ] && ! echo "$c" | grep -q '"auths":{"' && command -v docker-credential-osxkeychain >/dev/null; then helper=osxkeychain; fi
if [ -n "$helper" ]; then echo "$reg" | docker-credential-"$helper" get >/dev/null; fi
echo "$c" | grep -q '"auth":"' && echo "inline-auths" >>"$MARK"
[ -n "$DOCKER_AUTH_CONFIG" ] && echo "env-auths" >>"$MARK"
exit 0
`

// TestHelperNeverRunsCredentialHelpers3377 (#3377): with the host's
// config.json mapping a registry to docker-credential-gcloud, a docker pull
// through the helper never executes it, nor any other credential helper,
// and carries no inline credentials. The control run, the same fake docker
// without the helper, does run it: the fake is a faithful test.
func TestHelperNeverRunsCredentialHelpers3377(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fakes")
	}
	marker := hostWithGcloudHelper(t)
	t.Setenv("MARK", marker)
	docker := filepath.Join(t.TempDir(), "docker")
	if err := os.WriteFile(docker, []byte(fakeDocker), 0o755); err != nil {
		t.Fatal(err)
	}

	if out, err := exec.Command(docker, "pull", registry+"/p/r/i:t").CombinedOutput(); err != nil {
		t.Fatalf("control: %v\n%s", err, out)
	}
	if got := ran(t, marker); !strings.Contains(got, "gcloud get") {
		t.Fatalf("control: the fake docker did not run docker-credential-gcloud (marker %q): the test proves nothing", got)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	for _, cmd := range []*exec.Cmd{
		CommandContext(ctx, docker, "pull", registry+"/p/r/i:t"),
		Command(docker, "pull", registry+"/p/r/i:t"),
	} {
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
	}
	if got := ran(t, marker); got != "" {
		t.Fatalf("a docker invocation through the helper used host credentials:\n%s", got)
	}
}

// TestRealDockerCLINeverRunsCredentialHelpers3377 (#3377) is the same proof
// with the real Docker CLI, when one is installed. DOCKER_HOST names a
// socket that does not exist and the registry is 127.0.0.1:1, so nothing is
// contacted: the CLI resolves credentials before it talks to the daemon.
func TestRealDockerCLINeverRunsCredentialHelpers3377(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fakes")
	}
	docker, err := exec.LookPath("docker")
	if err != nil {
		t.Skip("no docker CLI on PATH")
	}
	marker := hostWithGcloudHelper(t)
	t.Setenv("DOCKER_HOST", "unix://"+filepath.Join(t.TempDir(), "no-daemon.sock"))
	t.Setenv("DOCKER_CONTEXT", "")
	// Docker CLI 28+ would answer from these inline credentials and never
	// ask the helper; the control needs the helper path.
	t.Setenv(authConfigEnv, "")
	pull := func(cmd *exec.Cmd) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		c := exec.CommandContext(ctx, cmd.Path, cmd.Args[1:]...)
		c.Env = cmd.Env
		_ = c.Run() // fails: no daemon
	}

	pull(exec.Command(docker, "pull", registry+"/p/r/i:t"))
	if !strings.Contains(ran(t, marker), "gcloud get") {
		t.Skip("this Docker CLI did not consult the credential helper before the daemon; the fake-docker test covers the helper")
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}

	pull(Command(docker, "pull", registry+"/p/r/i:t"))
	if got := ran(t, marker); got != "" {
		t.Fatalf("docker pull through the helper ran a credential helper:\n%s", got)
	}
}

// TestConfigKeepsContextOnly3377: the written config.json has the host's
// currentContext and cliPluginsExtraDirs and nothing else, contexts/ and
// cli-plugins/ link to the host's, and the environment names it.
func TestConfigKeepsContextOnly3377(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks")
	}
	hostWithGcloudHelper(t)
	host := os.Getenv(configEnv)
	dir, err := ConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got["currentContext"] != "colima" || got["cliPluginsExtraDirs"] == nil {
		t.Fatalf("config.json = %s; want only the placeholder auths, currentContext and cliPluginsExtraDirs", raw)
	}
	if a, _ := json.Marshal(got["auths"]); string(a) != `{"`+placeholder+`":{}}` {
		t.Fatalf("auths = %s; want only the empty placeholder", a)
	}
	for _, k := range []string{registry, "dXNlcjpzZWNyZXQ=", "credsStore", "credHelpers", "proxies", "desktop", "gcloud"} {
		if strings.Contains(string(raw), k) {
			t.Fatalf("config.json carries %s: %s", k, raw)
		}
	}
	if fi, err := os.Stat(filepath.Join(dir, "config.json")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("config.json mode: %v %v", fi, err)
	}
	for _, sub := range []string{"contexts", "cli-plugins"} {
		want, _ := filepath.EvalSymlinks(filepath.Join(host, sub))
		if target, err := os.Readlink(filepath.Join(dir, sub)); err != nil || target != want {
			t.Fatalf("%s links to %q (%v); want %q", sub, target, err, want)
		}
	}

	env := Env([]string{"PATH=/bin", "DOCKER_CONFIG=/elsewhere", "DOCKER_AUTH_CONFIG={}", "DOCKER_HOST=unix:///x.sock", "DOCKER_CONTEXT=colima"})
	want := []string{"PATH=/bin", "DOCKER_HOST=unix:///x.sock", "DOCKER_CONTEXT=colima", "DOCKER_CONFIG=" + dir}
	if strings.Join(env, "\n") != strings.Join(want, "\n") {
		t.Fatalf("Env = %q; want %q", env, want)
	}

	// A child CloudBurrow started with DOCKER_CONFIG at this directory
	// keeps the host's context and links.
	t.Setenv(configEnv, dir)
	child := filepath.Join(t.TempDir(), "child")
	reset()
	UseDir(child)
	if _, err := ConfigDir(); err != nil {
		t.Fatal(err)
	}
	raw2, _ := os.ReadFile(filepath.Join(child, "config.json"))
	if string(raw2) != string(raw) {
		t.Fatalf("child config.json = %s; want %s", raw2, raw)
	}
	wantCtx, _ := filepath.EvalSymlinks(filepath.Join(host, "contexts"))
	if target, _ := os.Readlink(filepath.Join(child, "contexts")); target != wantCtx {
		t.Fatalf("child contexts links to %q; want %q", target, wantCtx)
	}
}

// TestNoHostConfig3377: a host without ~/.docker gets an empty config and
// no links, and Env never falls back to the host's DOCKER_CONFIG.
func TestNoHostConfig3377(t *testing.T) {
	t.Setenv(configEnv, filepath.Join(t.TempDir(), "absent"))
	reset()
	t.Cleanup(reset)
	dir := filepath.Join(t.TempDir(), "dc")
	UseDir(dir)
	got, err := ConfigDir()
	if err != nil || got != dir {
		t.Fatalf("ConfigDir = %q, %v", got, err)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "config.json"))
	if strings.Join(strings.Fields(string(raw)), "") != `{"auths":{"`+placeholder+`":{}}}` {
		t.Fatalf("config.json = %s", raw)
	}
	if _, err := os.Lstat(filepath.Join(dir, "contexts")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("contexts: %v", err)
	}
}
