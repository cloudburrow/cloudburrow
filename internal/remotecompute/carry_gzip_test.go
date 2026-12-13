package remotecompute

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// A volume goes compressed only when both helpers can (gzipProbe): the
// source's tar writes through gzip -1 and the target's reads with -z,
// whose gzip checks the stream's CRC-32 and length, so a cut stream fails
// the move as it does uncompressed; otherwise both sides use plain tar.
// Each side uses pigz instead when its own helper has it (pigzProbe):
// pigz writes and reads gzip's format and checks the same CRC and length.
func TestVolumeTarArgsCompressBothSidesOrNeither(t *testing.T) {
	read, write := volumeTarArgs(tarCodec{gzip: true})
	if r, w := strings.Join(read, " "), strings.Join(write, " "); !strings.Contains(r, "--use-compress-program gzip -1") || !strings.Contains(w, "-xpzf") {
		t.Errorf("compressed: read %q, write %q", r, w)
	}
	read, write = volumeTarArgs(tarCodec{})
	if r, w := strings.Join(read, " "), strings.Join(write, " "); strings.Contains(r, "gzip") || w != "-C /v -xpf -" {
		t.Errorf("plain: read %q, write %q", r, w)
	}
	// pigz without gzip on both sides is no compression at all.
	read, write = volumeTarArgs(tarCodec{pigzRead: true, pigzWrite: true})
	if r, w := strings.Join(read, " "), strings.Join(write, " "); strings.Contains(r, "pigz") || w != "-C /v -xpf -" {
		t.Errorf("pigz without gzip: read %q, write %q", r, w)
	}
	read, write = volumeTarArgs(tarCodec{gzip: true, pigzRead: true})
	if r, w := strings.Join(read, " "), strings.Join(write, " "); !strings.Contains(r, "--use-compress-program pigz -1") || !strings.Contains(w, "-xpzf") {
		t.Errorf("pigz on the source: read %q, write %q", r, w)
	}
	read, write = volumeTarArgs(tarCodec{gzip: true, pigzWrite: true})
	if r, w := strings.Join(read, " "), strings.Join(write, " "); !strings.Contains(r, "--use-compress-program gzip -1") || w != "-C /v --use-compress-program pigz -xpf -" {
		t.Errorf("pigz on the target: read %q, write %q", r, w)
	}
	for _, want := range []string{"gzip -1", "tar -tzf -", "GNU tar"} {
		if !strings.Contains(gzipProbe, want) {
			t.Errorf("the probe does not check %q: %s", want, gzipProbe)
		}
	}
	for _, want := range []string{"pigz -1 | gzip -dc", "gzip -1 | pigz -dc", "--use-compress-program='pigz -1'", "--use-compress-program=pigz -tf"} {
		if !strings.Contains(pigzProbe, want) {
			t.Errorf("the pigz probe does not check %q: %s", want, pigzProbe)
		}
	}
}

// The node's quiesce stops the kubelet first, so nothing is restarted,
// then every container with a bounded grace period, then the sandboxes.
func TestQuiesceScriptStopsKubeletThenPods(t *testing.T) {
	k := strings.Index(quiesceScript, "systemctl stop kubelet")
	c := strings.Index(quiesceScript, "crictl stop --timeout 10")
	p := strings.Index(quiesceScript, "crictl stopp")
	if k < 0 || c < k || p < c {
		t.Errorf("quiesce order: kubelet %d, containers %d, sandboxes %d:\n%s", k, c, p, quiesceScript)
	}
}

// A helper container logs nothing (#2858): its stdout is a volume's tar
// stream or an image, which Docker's default json-file driver would also
// encode into a log file on the host as it went, the move's bottleneck.
func TestHelpersLogNothing2858(t *testing.T) {
	got := strings.Join(helperRun("-i", "img", "tar"), " ")
	if !strings.HasPrefix(got, "run --rm --log-driver none ") {
		t.Errorf("a helper runs as %q, not with --log-driver none", got)
	}
}

// A direct copy sends an image from a Docker with containerd's image store
// as docker save writes it (its layers are compressed already), and
// compresses a classic store's; the answer is asked once per endpoint
// (#2858).
func TestImagesFromTheContainerdStoreGoUncompressed2858(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake docker is a shell script")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "docker")
	script := `#!/bin/sh
echo "${DOCKER_HOST:-local} $*" >> "` + dir + `/calls"
case "${DOCKER_HOST:-local}" in
  *containerd*) echo '[["driver-type","io.containerd.snapshotter.v1"]]' ;;
  *classic*) echo '[["Backing Filesystem","extfs"],["Supports d_type","true"]]' ;;
  *) exit 1 ;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	c := &Carry{o: CarryOptions{Docker: bin}}
	ctx := context.Background()
	for _, tc := range []struct {
		host string
		want bool
	}{{"ssh://containerd", true}, {"ssh://classic", false}, {"ssh://broken", false}, {"ssh://containerd", true}} {
		if got := c.savesCompressed(ctx, DockerEndpoint{Host: tc.host}); got != tc.want {
			t.Errorf("savesCompressed(%s) = %v, want %v", tc.host, got, tc.want)
		}
	}
	b, err := os.ReadFile(filepath.Join(dir, "calls"))
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(b), "ssh://containerd info"); n != 1 {
		t.Errorf("docker info was asked %d times of one endpoint, want once:\n%s", n, b)
	}
}
