//go:build compat

package compat

import "github.com/cloudburrow/cloudburrow/test/sampleimage"

// sampleImage is the helloworld-go sample every test that deploys a Cloud
// Run service runs, pinned by its multi-platform index digest. It is
// test/sampleimage's Ref, the image CI imports into the instance's nodes
// before the suite (tools/sampleimage, #2339), so no test pulls it from
// ghcr.io; see that package for why it is a digest. A test of tag
// resolution itself names a tag.
const sampleImage = sampleimage.Ref
