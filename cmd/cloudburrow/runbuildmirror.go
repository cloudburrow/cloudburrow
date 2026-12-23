package main

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/buildpacks"
	"github.com/cloudburrow/cloudburrow/internal/dockergc"
	"github.com/cloudburrow/cloudburrow/internal/hostdocker"
	"github.com/cloudburrow/cloudburrow/internal/prefetch"
)

// buildMirror is an offline build's download mirror (#2775, #2776,
// buildpacks.MirrorImage): nginx in the build registry's network
// namespace, answering https://rubygems.org, getcomposer.org, ... from
// the offline cache with a certificate the build's own CA signs.
type buildMirror struct {
	name  string
	caDir string
}

// mirrorAddHosts are the build registry's --add-host flags that send the
// mirror's hosts to the mirror: the build's containers share the
// registry's /etc/hosts.
func mirrorAddHosts() []string {
	var out []string
	for _, h := range buildpacks.MirrorHosts() {
		out = append(out, "--add-host", h+":127.0.0.1")
	}
	return out
}

// startBuildMirror loads the mirror's image from the offline cache, and
// starts it as name in registry's network namespace with a certificate
// made for this build; the CA that signs it is in m.caDir, for the build
// to trust.
func startBuildMirror(ctx context.Context, instance, registry, name string) (*buildMirror, error) {
	image := buildpacks.MirrorImage()
	if err := prefetch.EnsureHostImage(ctx, image); err != nil {
		return nil, err
	}
	if !dockerHasImage(ctx, image) {
		return nil, fmt.Errorf("up --offline: the buildpacks download mirror image (%s) is not in the offline cache: "+
			"run `cloudburrow prefetch --on-demand=buildpacks` online first", image)
	}
	caPEM, certPEM, keyPEM, err := buildpacks.MirrorTLS(time.Now())
	if err != nil {
		return nil, fmt.Errorf("the build mirror's certificate: %w", err)
	}
	caDir, err := os.MkdirTemp("", "cloudburrow-mirror-")
	if err != nil {
		return nil, err
	}
	m := &buildMirror{name: name, caDir: caDir}
	if err := os.Chmod(caDir, 0o755); err != nil {
		m.stop()
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(caDir, filepath.Base(buildpacks.MirrorCAFile)), caPEM, 0o644); err != nil {
		m.stop()
		return nil, err
	}
	args := append([]string{"create", "--name", name, "--network", "container:" + registry}, dockergc.LabelArgs(instance)...)
	if out, err := hostdocker.CommandContext(ctx, "docker", append(args, image)...).CombinedOutput(); err != nil {
		m.stop()
		return nil, fmt.Errorf("create the build mirror: %v\n%s", err, out)
	}
	tls, err := mirrorTLSTar(certPEM, keyPEM)
	if err != nil {
		m.stop()
		return nil, err
	}
	cp := hostdocker.CommandContext(ctx, "docker", "cp", "-", name+":"+filepath.Dir(buildpacks.MirrorTLSDir))
	cp.Stdin = bytes.NewReader(tls)
	if out, err := cp.CombinedOutput(); err != nil {
		m.stop()
		return nil, fmt.Errorf("give the build mirror its certificate: %v\n%s", err, out)
	}
	if out, err := hostdocker.CommandContext(ctx, "docker", "start", name).CombinedOutput(); err != nil {
		m.stop()
		return nil, fmt.Errorf("start the build mirror: %v\n%s", err, out)
	}
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		if hostdocker.CommandContext(ctx, "docker", "exec", name, "sh", "-c", "netstat -ltn | grep -q ':443 '").Run() == nil {
			return m, nil
		}
		if time.Now().After(deadline) {
			logs := m.logs()
			m.stop()
			return nil, fmt.Errorf("the build mirror never listened on 443:\n%s", logs)
		}
	}
}

// mirrorTLSTar is the mirror's certificate and key as a tarball for
// docker cp: MirrorTLSDir's base name, holding tls.crt and tls.key.
func mirrorTLSTar(certPEM, keyPEM []byte) ([]byte, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	dir := filepath.Base(buildpacks.MirrorTLSDir)
	if err := tw.WriteHeader(&tar.Header{Name: dir + "/", Typeflag: tar.TypeDir, Mode: 0o755}); err != nil {
		return nil, err
	}
	for _, f := range []struct {
		name string
		data []byte
		mode int64
	}{{"tls.crt", certPEM, 0o644}, {"tls.key", keyPEM, 0o600}} {
		if err := tw.WriteHeader(&tar.Header{Name: dir + "/" + f.name, Mode: f.mode, Size: int64(len(f.data))}); err != nil {
			return nil, err
		}
		if _, err := tw.Write(f.data); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// logs are the mirror's request log: a line per request, with its status.
func (m *buildMirror) logs() string {
	out, _ := hostdocker.Command("docker", "logs", m.name).CombinedOutput()
	var lines []string
	for _, l := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(l, "mirror: ") || strings.Contains(l, "[error]") {
			lines = append(lines, l)
		}
	}
	return strings.Join(lines, "\n")
}

// stop removes the mirror's container and the CA's directory.
func (m *buildMirror) stop() {
	_ = hostdocker.Command("docker", "rm", "-f", "-v", m.name).Run()
	_ = os.RemoveAll(m.caDir)
}
