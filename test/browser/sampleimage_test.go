//go:build browser

package browser

// sampleImage is the helloworld-go sample the pages deploy, pinned by its
// multi-platform index digest as test/compat's sampleImage is, and for
// the same reason: Knative resolves a tag by asking the registry on every
// revision, which made a slow ghcr.io fail compat tests (main run
// 46411429005), and resolves nothing for a digest.
const sampleImage = "ghcr.io/knative/helloworld-go@sha256:16e82c48967efd6f537c6a4ecdf2bc68702871b0eb03c7eaf9fb47eab9b4a96b"
