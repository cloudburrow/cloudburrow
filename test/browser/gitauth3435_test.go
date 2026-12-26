//go:build browser

package browser

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// gitEnv is the environment of a git command that signs in to this
// instance's git server with the access token tok (#3435), the instance's
// own when it is "", as `cloudburrow gcloud-setup` has a developer's git do
// it: over https on the Run port, whose certificate authority git is told
// to trust, with a credential helper that answers as gcloud's does (an
// account's name and its access token). The token is in a file only this
// user reads, never on a command line or in a URL, and git reads neither
// the machine's configuration nor the user's.
func gitEnv(t testing.TB, tok string) []string {
	t.Helper()
	if tok == "" {
		var err error
		if tok, err = ownerToken(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	return gitEnvAs(t, "oauth2accesstoken", tok)
}

// gitEnvAs is gitEnv for a user name and password the instance gave, such
// as a Developer Connect link's token.
func gitEnvAs(t testing.TB, user, password string) []string {
	t.Helper()
	run := strings.TrimSpace(os.Getenv(envRun))
	if run == "" {
		t.Skipf("%s is not set: the git server is on the Run port", envRun)
	}
	_, port, err := net.SplitHostPort(strings.TrimSuffix(strings.TrimPrefix(run, "http://"), "/"))
	if err != nil {
		t.Fatalf("the Run port's address %q: %v", run, err)
	}
	ca := filepath.Join(filepath.Dir(os.Getenv("CLOUDBURROW_TEST_CREDENTIALS")), "local-tls", "ca.pem")
	if _, err := os.Stat(ca); err != nil {
		t.Fatalf("the Run port's certificate authority: %v", err)
	}
	home := t.TempDir()
	write := func(name, body string, mode os.FileMode) string {
		p := filepath.Join(home, name)
		if err := os.WriteFile(p, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	secret := write("credential", "username="+user+"\npassword="+password+"\n", 0o600)
	helper := write("git-credential-instance", "#!/bin/sh\n[ \"$1\" = get ] || exit 0\nexec cat '"+secret+"'\n", 0o700)
	var conf strings.Builder
	conf.WriteString("[user]\n\tname = t\n\temail = t@example.com\n")
	for _, host := range []string{"127.0.0.1:" + port, "localhost:" + port} {
		fmt.Fprintf(&conf, "[credential \"https://%s\"]\n\thelper = %s\n[http \"https://%s/\"]\n\tsslCAInfo = %s\n[url \"https://%s/\"]\n\tinsteadOf = http://%s/\n",
			host, helper, host, ca, host, host)
	}
	return []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "TMPDIR=" + os.TempDir(), "GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + write("gitconfig", conf.String(), 0o600)}
}
