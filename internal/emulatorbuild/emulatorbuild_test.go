package emulatorbuild

import (
	"strings"
	"sync"
	"testing"
)

// Records from image components starting together are all kept, one per
// service, in service order; a nil Registry records nothing.
func TestRegistry(t *testing.T) {
	var r Registry
	var wg sync.WaitGroup
	for _, s := range []string{"spanner", "bigquery"} {
		wg.Add(1)
		go func() { defer wg.Done(); r.Record(Build{Service: s, Kind: Patched}) }()
	}
	wg.Wait()
	r.Record(Build{Service: "spanner", Kind: Stock, Image: "gcr.io/x"})
	got := r.All()
	if len(got) != 2 || got[0].Service != "bigquery" || got[1].Service != "spanner" || !got[1].IsStock() {
		t.Fatalf("All = %+v", got)
	}
	var none *Registry
	none.Record(Build{Service: "spanner"})
	if none.All() != nil {
		t.Error("a nil Registry recorded a build")
	}
}

// A stock build's summary says STOCK and names the missing archive; a
// patched one's, its version, architecture and image.
func TestSummary(t *testing.T) {
	s := Build{Service: "spanner", Kind: Stock, Image: "gcr.io/e", Archive: "internal/spannerimage/bin/a.tar.gz"}.Summary()
	if !strings.HasPrefix(s, "STOCK (Google's gcr.io/e") || !strings.HasSuffix(s, "missing internal/spannerimage/bin/a.tar.gz") {
		t.Errorf("stock summary = %q", s)
	}
	p := Build{Service: "spanner", Kind: Patched, Version: "1.5.58-cb.x", Arch: "arm64", Image: "dev.local/s:1"}.Summary()
	if p != "patched 1.5.58-cb.x (linux/arm64), image dev.local/s:1" {
		t.Errorf("patched summary = %q", p)
	}
}
