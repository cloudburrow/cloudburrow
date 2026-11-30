package remotecompute

import (
	"strings"
	"testing"
)

// A volume goes compressed only when both helpers can (gzipProbe): the
// source's tar writes through gzip -1 and the target's reads with -z,
// whose gzip checks the stream's CRC-32 and length, so a cut stream fails
// the move as it does uncompressed; otherwise both sides use plain tar.
func TestVolumeTarArgsCompressBothSidesOrNeither(t *testing.T) {
	read, write := volumeTarArgs(true)
	if r, w := strings.Join(read, " "), strings.Join(write, " "); !strings.Contains(r, "--use-compress-program gzip -1") || !strings.Contains(w, "-xpzf") {
		t.Errorf("compressed: read %q, write %q", r, w)
	}
	read, write = volumeTarArgs(false)
	if r, w := strings.Join(read, " "), strings.Join(write, " "); strings.Contains(r, "gzip") || w != "-C /v -xpf -" {
		t.Errorf("plain: read %q, write %q", r, w)
	}
	for _, want := range []string{"gzip -1", "tar -tzf -", "GNU tar"} {
		if !strings.Contains(gzipProbe, want) {
			t.Errorf("the probe does not check %q: %s", want, gzipProbe)
		}
	}
}
