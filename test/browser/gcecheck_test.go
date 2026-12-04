//go:build browser

package browser

import (
	"context"
	"net/http"
	_ "unsafe" // go:linkname

	_ "cloud.google.com/go/compute/metadata"
)

// The metadata package's GCE check (metadata.OnGCE), which Google's Go auth
// libraries run when they look for Application Default Credentials and find
// no file, probes the metadata server from this process: an HTTP request
// to 169.254.169.254 and a lookup of metadata.google.internal. browser.test
// links those libraries (the tests that read back through the official
// clients), and the cage round it (test/tools/gocage, #2389) counted the
// probe as an escape: `EGRESS tcp 169.254.169.254:80` in the emulators
// parts of PR #2456's run 47148810910. As compat.test's TestMain does
// (test/compat/gcecheck.go), both probes answer "not on GCE" and touch
// nothing, before any test runs. GCE_METADATA_HOST still short-circuits
// the check as it does for every client.
//
// The two variables are the package's own test hooks; a release that
// renames them fails this package's build, not a run.

//go:linkname gceHTTPProbe cloud.google.com/go/compute/metadata.metadataRequestStrategy
var gceHTTPProbe func(ctx context.Context, httpClient *http.Client, resc chan bool)

//go:linkname gceDNSProbe cloud.google.com/go/compute/metadata.dnsRequestStrategy
var gceDNSProbe func(ctx context.Context, resc chan bool)

func init() {
	gceHTTPProbe = func(_ context.Context, _ *http.Client, resc chan bool) { resc <- false }
	gceDNSProbe = func(_ context.Context, resc chan bool) { resc <- false }
}
