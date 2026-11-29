package main

import (
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/config"
)

// `cloudburrow node [flags] [--] args...` (#2040): Node with a per-process
// intercept for the one Google host Node's auth library posts to whatever
// the credentials say.
//
// google-auth-library 11.3.4 (the latest, and its main branch, re-read
// 2026-11-28) exchanges a service account key's signed JWT at the constant
// https://oauth2.googleapis.com/token (gtoken's getToken.ts), ignoring the
// file's token_uri; JWT.refreshTokenNoCache always goes through gtoken, in
// any universe, and neither it nor gaxios reads a variable that moves the
// host. So a program's own getAccessToken() for the ADC fixture sends the
// fixture's assertion to Google. Served clients are not affected: google-gax
// sets useJWTAccessWithScope, a self-signed JWT with no exchange.
//
// The wrapper runs the binary (node, or --binary npm, npx, tsx...) behind
// the shared intercept (intercept.go), which serves oauth2.googleapis.com's
// /token (and /revoke) from this instance's metadata server, the endpoint
// the fixture's token_uri names, and refuses and counts everything else.
// Only that process gets HTTPS_PROXY and HTTP_PROXY at the intercept's
// loopback proxy, NO_PROXY reset to loopback, NODE_USE_ENV_PROXY=1 (so
// Node's own fetch and http honour the proxy, which gaxios on fetch does
// not otherwise) and NODE_EXTRA_CA_CERTS naming only the ephemeral CA. Its
// children inherit them. Nothing system-wide changes: no hosts file, no
// resolver, no keychain or trust store. A Node process started any other
// way still sends the request (docs/security.md).
//
// The rest of the environment is the caller's: run it under
// `eval "$(cloudburrow env)"` for the fixture and the endpoints.

// nodeTokenHost is the host gtoken posts to.
const nodeTokenHost = "oauth2.googleapis.com"

// nodeTokenPaths are the paths of nodeTokenHost the metadata server serves
// as Google's token endpoint does: the exchange, and revocation.
var nodeTokenPaths = map[string]bool{"/token": true, "/revoke": true}

// nodeIntercept is a running intercept for a Node process.
type nodeIntercept struct{ *localIntercept }

// startNodeIntercept starts the intercept for cfg's instance, serving
// nodeTokenHost from its metadata server.
func startNodeIntercept(cfg config.Config, log io.Writer) (*nodeIntercept, error) {
	if cfg.Endpoints.Metadata == 0 {
		return nil, fmt.Errorf("cloudburrow node: this instance has no metadata server, whose token endpoint it would serve %s from", nodeTokenHost)
	}
	to := &url.URL{Scheme: "http", Host: net.JoinHostPort(cfg.BindAddress, strconv.Itoa(cfg.Endpoints.Metadata))}
	routes := map[string]interceptRoute{nodeTokenHost: {to: to, allow: func(p string) bool { return nodeTokenPaths[p] }}}
	ic, err := startLocalIntercept(cfg.InstanceDir(), "node-intercept-", "cloudburrow node", []string{nodeTokenHost}, routes, log)
	if err != nil {
		return nil, err
	}
	return &nodeIntercept{ic}, nil
}

// env is the binary's environment: base without any proxy or extra-CA
// setting of its own, plus the intercept's.
func (ic *nodeIntercept) env(base []string, bindAddress string) []string {
	return append(ic.proxyEnv(base, bindAddress, "NODE_USE_ENV_PROXY", "NODE_EXTRA_CA_CERTS"),
		"NODE_USE_ENV_PROXY=1", "NODE_EXTRA_CA_CERTS="+ic.caFile)
}

func runNode(args []string, stdout, stderr io.Writer) error {
	ours, theirs, binary, err := wrapperArgs(args, "node")
	if err != nil {
		fmt.Fprintln(stderr, err)
		return errUsage
	}
	cfg, err := config.Load(config.Options{Args: ours, Output: stderr})
	if err != nil {
		return err
	}
	if info, ok := running(cfg); ok {
		cfg = withLivePorts(cfg, info.Endpoints)
	}
	if w := nodeVersionWarning(binary); w != "" {
		fmt.Fprintln(stderr, w)
	}
	ic, err := startNodeIntercept(cfg, stderr)
	if err != nil {
		return err
	}
	defer ic.stop()
	cmd := exec.Command(binary, theirs...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, stdout, stderr
	cmd.Env = ic.env(os.Environ(), cfg.BindAddress)
	return runWrapped(cmd, binary)
}

// nodeVersionWarning names a node binary too old to honour
// NODE_USE_ENV_PROXY (added in 24.0.0 and 22.21.0), whose requests would
// not reach the intercept. "" when it is new enough, or binary is not node
// (npm, npx and the like run the node on PATH, which is checked instead).
func nodeVersionWarning(binary string) string {
	node := binary
	if b := strings.TrimSuffix(strings.ToLower(lastPathElem(binary)), ".exe"); b != "node" {
		node = "node"
	}
	cmd := exec.Command(node, "--version")
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	v := strings.TrimSpace(string(out))
	if nodeHonoursEnvProxy(v) {
		return ""
	}
	return fmt.Sprintf("cloudburrow node: %s is %s, which ignores NODE_USE_ENV_PROXY (Node 22.21 or 24.0 and later read it): "+
		"its request to %s will not reach the intercept and goes off the machine unless an egress block stops it", node, v, nodeTokenHost)
}

// nodeHonoursEnvProxy reports whether a "vN.M.P" Node version reads
// NODE_USE_ENV_PROXY: 22.21 and later 22s, and 24.0 and later. An
// unparsable version is given the benefit of the doubt.
func nodeHonoursEnvProxy(v string) bool {
	f := strings.SplitN(strings.TrimPrefix(v, "v"), ".", 3)
	if len(f) < 2 {
		return true
	}
	major, err1 := strconv.Atoi(f[0])
	minor, err2 := strconv.Atoi(f[1])
	if err1 != nil || err2 != nil {
		return true
	}
	switch {
	case major >= 24:
		return true
	case major == 23:
		return false
	case major == 22:
		return minor >= 21
	}
	return false
}

func lastPathElem(p string) string {
	if i := strings.LastIndexAny(p, `/\`); i >= 0 {
		return p[i+1:]
	}
	return p
}
