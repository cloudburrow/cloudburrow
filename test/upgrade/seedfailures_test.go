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

	if core := seedFailures(promised, "core", seeded); core != nil {
		t.Errorf("core from %s: %q, want none (core serves no alloydb, gke or compute)", promised, core)
	}
	alloy := seedFailures(promised, "alloydb", seeded)
	if len(alloy) != 1 || !strings.HasPrefix(alloy[0], "alloydb: boom") {
		t.Errorf("alloydb from %s: %q, want alloydb's failure alone", promised, alloy)
	}
	infra := seedFailures(promised, "infra", seeded)
	if len(infra) != 2 || !strings.HasPrefix(infra[0], "compute: ") || !strings.HasPrefix(infra[1], "gke: ") {
		t.Errorf("infra from %s: %q, want compute's and gke's failures", promised, infra)
	}
	if got := seedFailures("v0.1.0", "alloydb", seeded); got != nil {
		t.Errorf("v0.1.0, before the promise: %q, want none", got)
	}
	if got := seedFailures(promised, "alloydb", map[string]error{"storage": nil, "alloydb": nil}); got != nil {
		t.Errorf("all seeded: %q", got)
	}
	for _, s := range []string{"projects", "storage", "spanner", "cloudsql"} {
		if !servedBy("core")[s] {
			t.Errorf("core does not serve %s", s)
		}
	}
	for _, s := range []string{"projects", "alloydb", "storage"} {
		if !servedBy("alloydb")[s] {
			t.Errorf("the alloydb part does not serve %s", s)
		}
	}
	for _, s := range []string{"alloydb", "gke", "compute"} {
		if servedBy("core")[s] {
			t.Errorf("core serves %s, which a part of its own runs", s)
		}
	}
	for _, s := range []string{"gke", "compute", "alloydb"} {
		if servedBy("infra")[s] != (s != "alloydb") {
			t.Errorf("infra serves %s: %v", s, servedBy("infra")[s])
		}
	}
}

// Splitting the test into parts drops no service from it (#3368): every
// service the test seeds is served by some CIParts part, the one that seeds it.
func TestSeedFailuresPartsSeedEveryService(t *testing.T) {
	in := strings.Fields(CIParts)
	all := map[string]bool{}
	for _, p := range in {
		if _, ok := parts[p]; !ok {
			t.Fatalf("CIParts names %s, which parts does not define", p)
		}
		for s := range servedBy(p) {
			if sd := parts[p].seeds; sd == nil || sd[s] {
				all[s] = true
			}
		}
	}
	for p := range parts {
		if !strings.Contains(" "+CIParts+" ", " "+p+" ") {
			t.Errorf("part %s is not in CIParts, so CI never runs it", p)
		}
	}
	for _, s := range []string{"storage", "pubsub", "tasks", "secretmanager", "projects", "firestore", "datastore",
		"bigtable", "spanner", "cloudsql", "bigquery", "memorystore", "cloudsql-mysql", "scheduler", "logging", "kms",
		"alloydb", "gke", "compute"} {
		if !all[s] {
			t.Errorf("no part of CIParts (%s) seeds %s", CIParts, s)
		}
	}
}
