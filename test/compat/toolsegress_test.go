//go:build compat

package compat

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestToolsContainerBlocksGoogleAtTheNetworkLayer is the tools container's
// self-test (#2174). On a stack of its own, so the escapes it makes on
// purpose fail no other test, it checks that:
//
//   - Docker reports the network as --internal;
//   - a bare container on it, with no nat table and no resolver, cannot
//     reach a documentation address or the metadata server, and resolves
//     storage.googleapis.com to nothing: the block is the network's own;
//   - in the tools container, with no proxy variable set, curl to
//     https://storage.googleapis.com, http://169.254.169.254 and
//     http://metadata.google.internal, and gcloud with no endpoint override,
//     all fail, and each attempt is logged as an escape, the one way the
//     harness fails a test;
//   - through the shim, the path every compat test's gcloud and Terraform
//     take, with the caller's environment naming a proxy the run inherited
//     (HTTPS_PROXY and the rest, and gcloud's CLOUDSDK_PROXY_*, at a
//     recording server on the host's loopback): gcloud with no endpoint
//     override, and a Terraform plan reading a bucket with no custom
//     endpoint, fail; the proxy sees nothing, since the shim passes none of
//     it on; and the lookup of storage.googleapis.com and the connection to
//     its answer are logged as escapes. The containment is the network's,
//     not a proxy's (#2174);
//   - and the relay still reaches the host's loopback, where the instance
//     listens.
//
// Nothing leaves the machine: the DNS answer is 198.18.0.1, routed nowhere,
// and every connection off the loopback ends at the sink.
func TestToolsContainerBlocksGoogleAtTheNetworkLayer(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvStorage) // the storage shard, which runs gcloud's and Terraform's tests
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	work := t.TempDir()
	mounts := []string{work}
	if r, err := filepath.EvalSymlinks(work); err == nil && r != work {
		mounts = append(mounts, r) // as toolsMounts adds both
	}
	s, err := startTools(ctx, mounts)
	if err != nil {
		if toolsRequired() || !errors.Is(err, errNoDocker) {
			t.Fatal(err)
		}
		t.Skip(err)
	}
	defer s.stop()

	if err := checkInternal(ctx, s.network); err != nil {
		t.Fatal(err)
	}

	t.Run("the network itself has no route out", func(t *testing.T) {
		out, _ := exec.CommandContext(ctx, "docker", "run", "--pull=never", "--rm", "--platform", "linux/amd64", "--network", s.network,
			"--dns", "127.0.0.1", "--entrypoint", "bash", s.image, "-c", `
for a in 192.0.2.1/443 169.254.169.254/80; do
  if timeout 10 bash -c "exec 3<>/dev/tcp/$a" 2>/dev/null; then echo "REACHED $a"; else echo "BLOCKED $a"; fi
done
if timeout 10 getent hosts storage.googleapis.com; then echo "RESOLVED"; else echo "UNRESOLVED"; fi`).CombinedOutput()
		got := string(out)
		for _, want := range []string{"BLOCKED 192.0.2.1/443", "BLOCKED 169.254.169.254/80", "UNRESOLVED"} {
			if !strings.Contains(got, want) {
				t.Errorf("a bare container on the internal network: want %q:\n%s", want, got)
			}
		}
	})

	// exec runs a command in the tools container as the test's uid, with
	// nothing but a home: no proxy variable, no configuration.
	run := func(t *testing.T, args ...string) (string, error) {
		t.Helper()
		cmd := exec.CommandContext(ctx, "docker", append([]string{"exec", "-u", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()),
			s.container, "env", "-i", "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "HOME=/home/tools",
			"CLOUDSDK_CONFIG=" + filepath.Join(work, "gcloud"), "CLOUDSDK_CORE_DISABLE_PROMPTS=1"}, args...)...)
		b, err := cmd.CombinedOutput()
		return string(b), err
	}
	escaped := func(t *testing.T, before int, want ...string) {
		t.Helper()
		lines := s.escapesSince(before)
		for _, w := range want {
			found := false
			for _, l := range lines {
				if strings.HasPrefix(l, "EGRESS "+w) {
					found = true
				}
			}
			if !found {
				t.Errorf("no escape %q was logged; the log has %v", w, lines)
			}
		}
		t.Logf("stopped and reported: %v", lines)
	}

	for _, c := range []struct{ name, url, dns, tcp string }{
		{"storage.googleapis.com", "https://storage.googleapis.com/storage/v1/b?project=p", "dns storage.googleapis.com ", "tcp 198.18.0.1:443"},
		{"the metadata server's address", "http://169.254.169.254/computeMetadata/v1/", "", "tcp 169.254.169.254:80"},
		{"metadata.google.internal", "http://metadata.google.internal/computeMetadata/v1/", "dns metadata.google.internal ", "tcp 198.18.0.1:80"},
	} {
		t.Run("curl "+c.name, func(t *testing.T) {
			before := s.escapeCount()
			out, err := run(t, "curl", "-sS", "-m", "15", "-H", "Metadata-Flavor: Google", c.url)
			if err == nil {
				t.Fatalf("curl %s succeeded in the tools container:\n%s", c.url, out)
			}
			want := []string{c.tcp}
			if c.dns != "" {
				want = append(want, c.dns)
			}
			escaped(t, before, want...)
		})
	}

	t.Run("gcloud with no endpoint override", func(t *testing.T) {
		if err := os.WriteFile(filepath.Join(work, "token"), []byte("not-a-token\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		before := s.escapeCount()
		out, err := run(t, "timeout", "180", "gcloud", "storage", "buckets", "list", "--project", "p",
			"--access-token-file", filepath.Join(work, "token"), "--verbosity", "error")
		if err == nil {
			t.Fatalf("gcloud reached a bucket list with no override:\n%s", out)
		}
		escaped(t, before, "dns storage.googleapis.com ", "tcp 198.18.0.1:443")
	})

	// The shim, as setupToolShims builds it, beside a shim.json naming this
	// stack, with the recording proxy as an inherited one.
	var mu sync.Mutex
	var proxied []string
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		proxied = append(proxied, r.Method+" "+r.Host)
		mu.Unlock()
		http.Error(w, "CloudBurrow compat: a proxy request reached the host", http.StatusForbidden)
	}))
	defer proxy.Close()
	shimDir := filepath.Join(work, "shim")
	if err := os.Mkdir(shimDir, 0o755); err != nil {
		t.Fatal(err)
	}
	build := exec.CommandContext(ctx, "go", "build", "-o", filepath.Join(shimDir, "toolshim"), "./testdata/tools/shim")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if b, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the tools shim: %v\n%s", err, b)
	}
	for _, n := range []string{"gcloud", "terraform"} {
		if err := os.Symlink("toolshim", filepath.Join(shimDir, n)); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.writeShimConfigTo(shimDir, mounts, []string{proxy.URL}); err != nil {
		t.Fatal(err)
	}
	_, proxyPort, _ := net.SplitHostPort(strings.TrimPrefix(proxy.URL, "http://"))
	shimmed := func(t *testing.T, dir, tool string, args ...string) (string, error) {
		t.Helper()
		tctx, cancel := context.WithTimeout(ctx, 6*time.Minute)
		defer cancel()
		cmd := exec.CommandContext(tctx, filepath.Join(shimDir, tool), args...)
		cmd.Dir = dir
		cmd.Env = append(withoutProxy(os.Environ()),
			"HTTPS_PROXY="+proxy.URL, "https_proxy="+proxy.URL, "HTTP_PROXY="+proxy.URL, "http_proxy="+proxy.URL,
			"ALL_PROXY="+proxy.URL, "GRPC_PROXY="+proxy.URL,
			"CLOUDSDK_PROXY_TYPE=http", "CLOUDSDK_PROXY_ADDRESS=127.0.0.1", "CLOUDSDK_PROXY_PORT="+proxyPort,
			"CLOUDSDK_CONFIG="+filepath.Join(work, "gcloud-shim"), "CLOUDSDK_CORE_DISABLE_PROMPTS=1",
			"CLOUDSDK_CORE_CHECK_GCE_METADATA=false", "CHECKPOINT_DISABLE=1", "PWD="+dir)
		b, err := cmd.CombinedOutput()
		return string(b), err
	}
	noneProxied := func(t *testing.T) {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		if len(proxied) > 0 {
			t.Errorf("the inherited proxy reached the tool: it was sent %v; the shim must pass no proxy the run inherited", proxied)
		}
	}

	t.Run("gcloud through the shim, with an inherited proxy", func(t *testing.T) {
		if err := os.WriteFile(filepath.Join(work, "token"), []byte("not-a-token\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		before := s.escapeCount()
		out, err := shimmed(t, work, "gcloud", "storage", "buckets", "list", "--project", "p",
			"--access-token-file", filepath.Join(work, "token"), "--verbosity", "error")
		if err == nil {
			t.Fatalf("gcloud reached a bucket list with no override:\n%s", out)
		}
		if strings.Contains(out, "compat tools shim") {
			t.Fatalf("the shim refused to run gcloud:\n%s", out)
		}
		noneProxied(t)
		escaped(t, before, "dns storage.googleapis.com ", "tcp 198.18.0.1:443")
	})

	t.Run("terraform through the shim, with an inherited proxy", func(t *testing.T) {
		dir := filepath.Join(work, "tf")
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		module := googleProviderRequirement + `
provider "google" {
  project      = "p"
  access_token = "not-a-token"
}
data "google_storage_bucket" "b" {
  name = "cloudburrow-egress-control"
}
`
		if err := os.WriteFile(filepath.Join(dir, "main.tf"), []byte(module), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, ".terraform.lock.hcl"), googleProviderLock, 0o644); err != nil {
			t.Fatal(err)
		}
		if out, err := shimmed(t, dir, "terraform", "init", "-input=false", "-no-color"); err != nil {
			t.Fatalf("terraform init from the image's mirror: %v\n%s", err, lastLines(out, 20))
		}
		before := s.escapeCount()
		out, err := shimmed(t, dir, "terraform", "plan", "-input=false", "-no-color")
		if err == nil {
			t.Fatalf("a plan reading a bucket with no custom endpoint succeeded:\n%s", lastLines(out, 20))
		}
		if strings.Contains(out, "compat tools shim") {
			t.Fatalf("the shim refused to run terraform:\n%s", out)
		}
		t.Logf("terraform plan:\n%s", lastLines(out, 10))
		noneProxied(t)
		escaped(t, before, "dns storage.googleapis.com ", "tcp 198.18.0.1:443")
	})

	t.Run("the relay reaches the host's loopback", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("local " + r.URL.Path))
		}))
		defer srv.Close()
		before := s.escapeCount()
		out, err := run(t, "curl", "-sS", "-m", "15", srv.URL+"/ok")
		if err != nil || out != "local /ok" {
			t.Fatalf("curl %s/ok from the tools container = %q, %v; want the host's loopback server", srv.URL, out, err)
		}
		if l := s.escapesSince(before); len(l) > 0 {
			t.Errorf("a loopback request was logged as an escape: %v", l)
		}
	})
}
