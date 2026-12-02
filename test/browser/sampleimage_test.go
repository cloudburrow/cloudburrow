//go:build browser

package browser

import "github.com/cloudburrow/cloudburrow/test/sampleimage"

// sampleImage is the helloworld-go sample the pages deploy: test/compat's
// sampleImage, test/sampleimage's Ref, which CI imports into the
// instance's nodes before the suites (tools/sampleimage, #2339).
const sampleImage = sampleimage.Ref
