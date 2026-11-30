//go:build compat

package compat

// sampleImage is the helloworld-go sample every test that deploys a Cloud
// Run service runs, pinned by its multi-platform index digest (amd64 and
// arm64 among its platforms; ghcr.io/knative/helloworld-go:latest on
// 2026-11-30).
//
// It is a digest, not :latest, so a test's deployment does not depend on a
// public registry answering. Knative resolves a tag to a digest by asking
// the registry on every revision, as Cloud Run does ("If you deploy from a
// container image tag, it will be resolved to a digest",
// https://docs.cloud.google.com/run/docs/deploying), and it skips that for
// a digest; the node pulls the image once and keeps it. Main run
// 46411429005 failed two tests when ghcr.io did not answer Knative's HEAD
// for :latest within its 10s. A test of tag resolution itself names a tag.
const sampleImage = "ghcr.io/knative/helloworld-go@sha256:16e82c48967efd6f537c6a4ecdf2bc68702871b0eb03c7eaf9fb47eab9b4a96b"
