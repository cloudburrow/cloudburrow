//go:build compat

package compat

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// covers: google.cloud.securesourcemanager.v1.SecureSourceManager/GetRepository
//
// TestGcloudGitCredentialHelperSecureSourceManager (#3435): git clones and
// pushes a Secure Source Manager repository as Google documents it, with
// gcloud's own credential helper (`gcloud auth git-helper`, gcloud.sh;
// https://docs.cloud.google.com/secure-source-manager/docs/use-git) and
// the configuration `cloudburrow gcloud-setup` writes and prints: the
// helper answers for the Run port because the configuration names it in
// core/credentialed_hosted_repo_domains, over https alone. Without the
// helper git is refused for want of a credential.
func TestGcloudGitCredentialHelperSecureSourceManager(t *testing.T) {
	h := New(t)
	ssm := ssmClient(t, h)
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is required")
	}
	g := newGcloudSession(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)
	_, repo := ssmInstanceAndRepo(t, h, ssm, strings.ReplaceAll(uuid.NewString(), "-", "")[:8])
	url := repo.GetUris().GetGitHttps()
	hostport, _, _ := strings.Cut(strings.TrimPrefix(url, "http://"), "/")
	ca := filepath.Join(filepath.Dir(os.Getenv(EnvCredentials)), "local-tls", "ca.pem")

	home, work := t.TempDir(), t.TempDir()
	conf := filepath.Join(home, "gitconfig")
	env := append(append([]string{}, g.env...), "HOME="+home, "GIT_CONFIG_GLOBAL="+conf, "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
	git := func(args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", work}, args...)...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	must := func(args ...string) string {
		t.Helper()
		out, err := git(args...)
		if err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return out
	}
	if out, err := git("ls-remote", url); err == nil || !strings.Contains(out, "could not read Username") {
		t.Fatalf("git ls-remote with no credential = %v\n%s\nwant it refused", err, out)
	}
	for _, kv := range [][2]string{{"user.name", "t"}, {"user.email", "t@example.com"},
		// gcloud.sh, git-credential-gcloud.sh, is this command.
		{"credential.https://" + hostport + ".helper", "!'" + g.bin + "' auth git-helper --ignore-unknown"},
		{"http.https://" + hostport + "/.sslCAInfo", ca},
		{"url.https://" + hostport + "/.insteadOf", "http://" + hostport + "/"}} {
		must("config", "--global", kv[0], kv[1])
	}
	must("clone", "--quiet", url, ".")
	must("checkout", "--quiet", "-B", "main")
	must("commit", "--quiet", "--allow-empty", "-m", "with gcloud's helper")
	must("push", "--quiet", "origin", "main")
	if head, out := must("rev-parse", "HEAD"), must("ls-remote", "origin", "refs/heads/main"); !strings.HasPrefix(out, head) {
		t.Errorf("main after the push = %q; want %s", out, head)
	}
}
