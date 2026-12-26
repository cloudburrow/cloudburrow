//go:build compat

package compat

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The package managers sign in to this instance's Artifact Registry with
// an access token in a file only the user reads, as Google documents for
// each beside its credential helper (#3435): pip and the go command from a
// netrc file, npm from an .npmrc. Each runs in a home of its own, so none
// reads the machine's configuration or credentials.

// pkgEnv is a package manager's environment: PATH and an empty home, and
// extra.
func pkgEnv(t *testing.T, extra ...string) []string {
	t.Helper()
	return append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "TMPDIR=" + os.TempDir(), "PIP_CONFIG_FILE=" + os.DevNull,
		"PYTHON_KEYRING_BACKEND=keyring.backends.null.Keyring", "NPM_CONFIG_UPDATE_NOTIFIER=false",
		"NPM_CONFIG_GLOBALCONFIG=" + os.DevNull}, extra...)
}

// instanceSecretFile writes body, with %s the instance's token, to a file
// only its owner reads.
func instanceSecretFile(t *testing.T, name, body string) string {
	t.Helper()
	tok, err := theInstanceToken(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(fmt.Sprintf(body, tok)), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// pipNetrc is the environment's NETRC for pip: it looks a host up without
// its port.
func pipNetrc(t *testing.T) string {
	return "NETRC=" + instanceSecretFile(t, "netrc", "machine 127.0.0.1 login oauth2accesstoken password %s\n")
}

// npmrc is an .npmrc that signs in to the repository at base, an http URL.
func npmrc(t *testing.T, base string) string {
	return instanceSecretFile(t, ".npmrc", strings.TrimSuffix(strings.TrimPrefix(base, "http:"), "/")+"/:_authToken=%s\n")
}

// goProxyEnv is the go command's environment for a GO repository, path
// after the host: GOPROXY over https on the Run port, since the go command
// sends a netrc's credentials to no other scheme, the instance's
// certificate authority (Go on Linux, and since 1.27 on every system,
// reads SSL_CERT_FILE), and the netrc, whose host has its port.
func goProxyEnv(t *testing.T, h *Harness, path string) []string {
	t.Helper()
	_, port, err := net.SplitHostPort(strings.TrimPrefix(h.Endpoint(EnvRun), "http://"))
	if err != nil {
		t.Fatal(err)
	}
	roots := filepath.Join(filepath.Dir(os.Getenv(EnvCredentials)), "local-tls", "roots.pem")
	if _, err := os.Stat(roots); err != nil {
		t.Fatalf("the Run port's certificate authority: %v", err)
	}
	host := "127.0.0.1:" + port
	return []string{"GOPROXY=https://" + host + "/" + path, "SSL_CERT_FILE=" + roots,
		"NETRC=" + instanceSecretFile(t, "netrc", "machine "+host+" login oauth2accesstoken password %s\n")}
}
