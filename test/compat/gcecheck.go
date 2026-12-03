//go:build compat

package compat

import (
	"context"
	"net/http"
	"sync"
	_ "unsafe" // go:linkname

	_ "cloud.google.com/go/compute/metadata"
)

// The metadata package's GCE check (metadata.OnGCE), which Google's Go auth
// libraries run whenever they look for Application Default Credentials and
// find no file (credentials.DetectDefault, google.FindDefaultCredentials),
// probes the metadata server: an HTTP request to 169.254.169.254 and a
// lookup of metadata.google.internal, from this process, on the host. On a
// Google Cloud VM that is Google's own metadata server; on a CI runner,
// the cloud's. compat.test made that probe once a run, the first time a
// test looked for ADC with the guard on (TestApplicationDefaultCredentials
// CannotBeFoundDuringClientConstruction), and the cage round compat.test
// counted it as an escape (#2389, 2026-12-02).
//
// TestMain replaces both probes with ones that answer "not on GCE" and
// touch nothing, before any test runs, so no client in this process ever
// probes. GCE_METADATA_HOST still works as it does for every client: the
// check returns true when it is set, before either probe. The escape probe
// (TestGoClientsBlockedAtTheNetworkLayer2389) puts the library's own back
// for its window, in the cage, where they are counted.
//
// The two variables are the package's own test hooks (metadata.go: "assigned
// to a variable for test stubbing purposes"); a release that renames them
// fails this package's build, not a run.

//go:linkname gceHTTPProbe cloud.google.com/go/compute/metadata.metadataRequestStrategy
var gceHTTPProbe func(ctx context.Context, httpClient *http.Client, resc chan bool)

//go:linkname gceDNSProbe cloud.google.com/go/compute/metadata.dnsRequestStrategy
var gceDNSProbe func(ctx context.Context, resc chan bool)

var (
	gceProbesMu                       sync.Mutex
	realGCEHTTPProbe, realGCEDNSProbe = gceHTTPProbe, gceDNSProbe
)

// noGCEProbes makes the metadata package's GCE check answer false with no
// request and no lookup.
func noGCEProbes() {
	gceProbesMu.Lock()
	defer gceProbesMu.Unlock()
	gceHTTPProbe = func(_ context.Context, _ *http.Client, resc chan bool) { resc <- false }
	gceDNSProbe = func(_ context.Context, resc chan bool) { resc <- false }
}

// withRealGCEProbes runs fn with the library's own probes.
func withRealGCEProbes(fn func()) {
	gceProbesMu.Lock()
	h, d := gceHTTPProbe, gceDNSProbe
	gceHTTPProbe, gceDNSProbe = realGCEHTTPProbe, realGCEDNSProbe
	gceProbesMu.Unlock()
	defer func() {
		gceProbesMu.Lock()
		gceHTTPProbe, gceDNSProbe = h, d
		gceProbesMu.Unlock()
	}()
	fn()
}
