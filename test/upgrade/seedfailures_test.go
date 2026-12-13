//go:build upgrade

package upgrade

import (
	"errors"
	"strings"
	"testing"
)

// A failed seed of a service the part serves fails a run from a release the
// promise covers; it no longer only drops that service from the checks
// (#2624). Needs no instance: go test -tags upgrade -run TestSeedFailures ./test/upgrade/
func TestSeedFailuresFailThePromisedReleases(t *testing.T) {
	promised := strings.Fields(CIReleases)[0]
	boom := errors.New("boom")
	seeded := map[string]error{"storage": nil, "alloydb": boom, "gke": boom, "compute": boom}

	core := seedFailures(promised, "core", seeded)
	if len(core) != 1 || !strings.HasPrefix(core[0], "alloydb: boom") {
		t.Errorf("core from %s: %q, want alloydb's failure alone (core serves no gke or compute)", promised, core)
	}
	infra := seedFailures(promised, "infra", seeded)
	if len(infra) != 2 || !strings.HasPrefix(infra[0], "compute: ") || !strings.HasPrefix(infra[1], "gke: ") {
		t.Errorf("infra from %s: %q, want compute's and gke's failures", promised, infra)
	}
	if got := seedFailures("v0.1.0", "core", seeded); got != nil {
		t.Errorf("v0.1.0, before the promise: %q, want none", got)
	}
	if got := seedFailures(promised, "core", map[string]error{"storage": nil, "alloydb": nil}); got != nil {
		t.Errorf("all seeded: %q", got)
	}
	for _, s := range []string{"projects", "alloydb", "storage"} {
		if !servedBy("core")[s] {
			t.Errorf("core does not serve %s", s)
		}
	}
	for _, s := range []string{"gke", "compute", "alloydb"} {
		if servedBy("infra")[s] != (s != "alloydb") {
			t.Errorf("infra serves %s: %v", s, servedBy("infra")[s])
		}
	}
}
