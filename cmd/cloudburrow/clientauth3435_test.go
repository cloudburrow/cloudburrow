package main

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/localtls"
)

func clientAuthConfig(t *testing.T) config.Config {
	t.Helper()
	cfg, err := config.Load(config.Options{Args: []string{"--name", "ca3435", "--state-dir", t.TempDir()}, Output: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// The commands gcloud-setup and the console print make git sign in to the
// Run port: an http URL the API gave is fetched over https with the
// instance's authority trusted, and the credential is gcloud's helper's
// (here a stand-in on PATH, asked for https and the host with its port).
// Plain HTTP is still served on the port.
func TestGitSetupSignsGitIn3435(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is required")
	}
	cfg := clientAuthConfig(t)
	a, err := loadLocalTLS(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		if !ok || u != "me@example.com" || p != "minted" {
			w.Header().Set("WWW-Authenticate", `Basic realm="Secure Source Manager"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.TLS == nil {
			t.Error("the credential came in the clear")
		}
		w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
		pkt := func(s string) { fmt.Fprintf(w, "%04x%s", len(s)+4, s) }
		pkt("# service=git-upload-pack\n")
		_, _ = io.WriteString(w, "0000")
		pkt(strings.Repeat("a", 40) + " refs/heads/main\x00\n")
		_, _ = io.WriteString(w, "0000")
	})}
	go func() { _ = srv.Serve(serveTLSToo(a)(ln)) }()
	t.Cleanup(func() { _ = srv.Close() })
	host := ln.Addr().String()

	if resp, err := http.Get("http://" + host + "/"); err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("plain HTTP on the port = %v, %v", resp, err)
	} else {
		resp.Body.Close()
	}

	home, bin := t.TempDir(), t.TempDir()
	asked := filepath.Join(home, "asked")
	if err := os.WriteFile(filepath.Join(bin, "git-credential-gcloud.sh"),
		[]byte("#!/bin/sh\n[ \"$1\" = get ] || exit 0\ncat > '"+asked+"'\nprintf 'username=me@example.com\\npassword=minted\\n'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	env := []string{"PATH=" + bin + ":" + os.Getenv("PATH"), "HOME=" + home, "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0"}
	sh := func(line string) (string, error) {
		cmd := exec.Command("sh", "-c", line)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	for _, line := range gitSetup(host, filepath.Join(localTLSDir(cfg), localtls.CAFile)) {
		if out, err := sh(line); err != nil {
			t.Fatalf("%s: %v\n%s", line, err, out)
		}
	}
	out, err := sh("git ls-remote http://" + host + "/p/r.git")
	if err != nil || !strings.Contains(out, "refs/heads/main") {
		t.Fatalf("git ls-remote after gitSetup = %v\n%s", err, out)
	}
	got, _ := os.ReadFile(asked)
	if !strings.Contains(string(got), "protocol=https\n") || !strings.Contains(string(got), "host="+host+"\n") {
		t.Errorf("git asked the helper for %q; want https and %s", got, host)
	}
}

// gcloud-setup's configuration and env name the Run port to gcloud's git
// credential helper, with its port, as git names it; an instance without
// Cloud Run names none.
func TestGitCredentialHosts3435(t *testing.T) {
	cfg := clientAuthConfig(t)
	want := fmt.Sprintf("127.0.0.1:%d,localhost:%d", cfg.Endpoints.Run, cfg.Endpoints.Run)
	if got := gitCredentialHosts(cfg); got != want {
		t.Errorf("gitCredentialHosts = %q; want %q", got, want)
	}
	if c := gcloudConfiguration(cfg, "/x/cred.json"); !strings.Contains(c, "\ncredentialed_hosted_repo_domains = "+want+"\n") {
		t.Errorf("the gcloud configuration:\n%s", c)
	}
	if h := gitHint(cfg); !strings.Contains(h, "helper gcloud.sh") || strings.Contains(h, "password") {
		t.Errorf("gitHint = %q", h)
	}
	cfg.Services = []config.Service{config.ServiceStorage}
	if got := gitCredentialHosts(cfg); got != "" || gitHint(cfg) != "" {
		t.Errorf("without Cloud Run, gitCredentialHosts = %q", got)
	}
}
