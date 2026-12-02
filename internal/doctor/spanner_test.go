package doctor

import (
	"strings"
	"testing"
)

// Without the patched Spanner emulator for the node, doctor warns, naming
// the archive and the fetch command, and does not block (#2392): `up`
// runs Google's image then.
func TestEmbeddedSpanner(t *testing.T) {
	none := map[string]string{"amd64": "no linux/amd64 build of v", "arm64": "no linux/arm64 build of v"}
	r := EmbeddedSpanner(true, "arm64", "v", "internal/spannerimage/bin/x-arm64.tar.gz", "sh scripts/spanner-emulator-fetch.sh -arch arm64", none)
	if r.Level != LevelWarn || !strings.Contains(r.Detail, "no patched build embedded") || !strings.Contains(r.Detail, "stock emulator") ||
		!strings.Contains(r.Remedy, "sh scripts/spanner-emulator-fetch.sh -arch arm64") || !strings.Contains(r.Remedy, "x-arm64.tar.gz") {
		t.Errorf("none embedded: %+v", r)
	}
	if (Report{Results: []Result{r}}).Blocking() {
		t.Error("a missing Spanner emulator blocks")
	}
	if r := EmbeddedSpanner(false, "arm64", "v", "a", "f", none); r.Level != LevelOK || !strings.Contains(r.Detail, "Spanner is not enabled") {
		t.Errorf("not enabled: %+v", r)
	}
	both := map[string]string{"amd64": "", "arm64": ""}
	if r := EmbeddedSpanner(true, "arm64", "v", "a", "f", both); r.Level != LevelOK || r.Detail != "patched v embedded for linux/amd64, linux/arm64, matching the node (linux/arm64)" {
		t.Errorf("both embedded: %+v", r)
	}
	if r := EmbeddedSpanner(true, "riscv64", "v", "a", "f", both); r.Level != LevelWarn {
		t.Errorf("another architecture: %+v", r)
	}
}
