package main

import (
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/localtls"
	"github.com/cloudburrow/cloudburrow/internal/workloadca"
)

// How git, docker and the package managers sign in to this instance's
// Secure Source Manager and Artifact Registry (#3435): each as Google
// documents it for that client, with the instance's address in place of
// Google's. Every one needs a credential the instance issued (#3413), and
// `gcloud auth print-access-token`, under gcloud-setup's configuration or
// `env`, prints one.
//
// git and the go command send theirs to an https URL only: gcloud's git
// credential helper refuses any other protocol, and the go command adds a
// .netrc's credentials to no other request. So the Run port speaks TLS
// beside plain HTTP (internal/localtls), with a certificate authority of
// the instance's own that each is told to trust.

// localTLSDir is where the authority of the Run port's certificates is
// kept, in the instance's directory.
func localTLSDir(cfg config.Config) string { return filepath.Join(cfg.InstanceDir(), "local-tls") }

// loadLocalTLS reads or makes the authority, with the file of it and the
// public roots Go's SSL_CERT_FILE takes.
func loadLocalTLS(cfg config.Config) (*localtls.Authority, error) {
	return localtls.Load(localTLSDir(cfg), workloadca.Bundle)
}

// serveTLSToo has a listener serve TLS beside what it serves, with a's
// certificates.
func serveTLSToo(a *localtls.Authority) func(net.Listener) net.Listener {
	return func(ln net.Listener) net.Listener { return newTLSSniffListener(ln, a.Config()) }
}

// gitCredentialHosts are the hosts gcloud's git credential helper is to
// answer besides Google's (core/credentialed_hosted_repo_domains): the Run
// port's, as git names a host, its port included. "" when the instance
// serves no Secure Source Manager.
func gitCredentialHosts(cfg config.Config) string {
	if !serviceEnabled(cfg, config.ServiceRun) || cfg.Endpoints.Run == 0 {
		return ""
	}
	port := strconv.Itoa(cfg.Endpoints.Run)
	hosts := []string{net.JoinHostPort(cfg.BindAddress, port)}
	if ip := net.ParseIP(cfg.BindAddress); ip != nil && (ip.IsLoopback() || ip.IsUnspecified()) {
		hosts = []string{net.JoinHostPort("127.0.0.1", port), net.JoinHostPort("localhost", port)}
	}
	return strings.Join(hosts, ",")
}

// gitSetup are the git commands that have git sign in to the Run port at
// host (127.0.0.1:port) with gcloud's credential helper, as Secure Source
// Manager's documentation configures it for sourcemanager.dev
// (https://docs.cloud.google.com/secure-source-manager/docs/use-git):
// the helper for the host, the authority of its certificate, and https in
// place of http in the URLs the API and the console give.
func gitSetup(host, caFile string) []string {
	return []string{
		"git config --global credential.https://" + host + ".helper gcloud.sh",
		"git config --global http.https://" + host + "/.sslCAInfo " + shellPath(caFile),
		"git config --global url.https://" + host + "/.insteadOf http://" + host + "/",
	}
}

// dockerSignIn is docker's login to the registry at host with an access
// token on its stdin, as Artifact Registry's documentation has it
// (https://docs.cloud.google.com/artifact-registry/docs/docker/authentication#token).
func dockerSignIn(host string) string {
	return "gcloud auth print-access-token | docker login -u oauth2accesstoken --password-stdin " + host
}

// netrcSetup writes a netrc only its owner reads, of the instance's own,
// and names it to pip and the go command: hosts are the machine names,
// since pip looks one up without its port and the go command with it.
func netrcSetup(hosts ...string) string {
	var b strings.Builder
	b.WriteString("(umask 077; t=$(gcloud auth print-access-token); printf 'machine %s login oauth2accesstoken password %s\\n'")
	for _, h := range hosts {
		b.WriteString(" " + h + ` "$t"`)
	}
	b.WriteString(" > ~/.cloudburrow-netrc)\nexport NETRC=~/.cloudburrow-netrc\n")
	return b.String()
}

// shellPath is a path as a shell word, quoted only when it must be.
func shellPath(p string) string {
	if home, err := os.UserHomeDir(); err == nil && home != "" && strings.HasPrefix(p, home+"/") && !strings.ContainsAny(p, " '\"$`\\") {
		return "~" + strings.TrimPrefix(p, home)
	}
	if strings.ContainsAny(p, " '\"$`\\()&;*?<>|") {
		return "'" + strings.ReplaceAll(p, "'", `'\''`) + "'"
	}
	return p
}
