package run

import (
	"os"
	"os/exec"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/apiauth/apiauthtest"
)

// withGitCredential has a git command present a credential the instance
// issued on its HTTP requests, as git's credential helper for Secure
// Source Manager does over http.extraHeader (#3413: a repository's git URL
// takes one). A command naming its own extraHeader (a Developer Connect
// token) is left to send that one alone.
func withGitCredential(cmd *exec.Cmd) *exec.Cmd {
	for _, a := range cmd.Args {
		if strings.Contains(a, "http.extraHeader") {
			return cmd
		}
	}
	if cmd.Env == nil {
		cmd.Env = os.Environ()
	}
	cmd.Env = append(cmd.Env, "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.extraHeader",
		"GIT_CONFIG_VALUE_0=Authorization: "+apiauthtest.Bearer())
	return cmd
}
