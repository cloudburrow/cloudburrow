package remotecompute

import (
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
