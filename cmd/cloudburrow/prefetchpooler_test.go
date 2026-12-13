package main

import (
	"context"
	"io"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/config"
)

// The managed connection pooler is stored with the backends and imported
// before anything starts, not on demand: a pooled instance of the default
// version runs it too, and as an on-demand image of the postgres group,
// main run 49089741994's sqlreplicas 8/21 (CI_PREFETCH_ON_DEMAND without
// postgres) had its node wait for the run's node-images-postgres artifact,
// whose download the API refused (403): TestCloudSQLManagedConnectionPooling's
// instance never served.
func TestPoolerIsPrefetchedWithTheBackends(t *testing.T) {
	for _, tc := range []struct {
		services string
		want     bool
	}{{"cloudsql", true}, {"alloydb", true}, {"cloudsql-mysql", false}, {"storage", false}} {
		cfg, err := config.Load(config.Options{Args: []string{"--state-dir", t.TempDir(), "--name", "pooler", "--services", tc.services},
			Output: io.Discard})
		if err != nil {
			t.Fatal(err)
		}
		plan := offlinePlan(context.Background(), cfg, fixedArchRunner("amd64"))
		if _, got := plan.Images[components.PgBouncerImage]; got != tc.want {
			t.Errorf("--services %s: PgBouncer among the prefetched images %v, want %v", tc.services, got, tc.want)
		}
		for g, refs := range plan.OnDemand {
			for _, ref := range refs {
				if ref == components.PgBouncerImage {
					t.Errorf("--services %s: PgBouncer is in the on-demand group %s too", tc.services, g)
				}
			}
		}
	}
}
