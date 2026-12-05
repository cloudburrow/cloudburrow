// Package sampleimage names the helloworld-go images the compat, browser
// and test/k8s suites deploy, so the image CI preloads into an instance's
// nodes (tools/sampleimage, #2339) and the image a test deploys are one
// constant, not two copies of a digest.
//
// Each is pinned by its multi-platform index digest. A digest spares a
// deployment Knative's tag resolution, which asks the registry on every
// revision as Cloud Run does ("If you deploy from a container image tag,
// it will be resolved to a digest",
// https://docs.cloud.google.com/run/docs/deploying); main run 46411429005
// failed two tests when ghcr.io did not answer Knative's HEAD for :latest
// within its 10s. A digest still leaves the node's kubelet to pull the
// image on first use, which a slow ghcr.io failed in the same run's part
// 19 of 20. CI therefore imports both images into the instance's nodes
// from an archive cached per digest before the suites run, and nothing
// pulls them at test time.
package sampleimage

import (
	"fmt"
	"sort"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/components"
)

// Ref is the sample every test that deploys a Cloud Run service runs
// (ghcr.io/knative/helloworld-go:latest on 2026-11-30; amd64 and arm64
// among its platforms).
const Ref = "ghcr.io/knative/helloworld-go@sha256:16e82c48967efd6f537c6a4ecdf2bc68702871b0eb03c7eaf9fb47eab9b4a96b"

// UpdateRef is the same helloworld image under another digest, which a
// test switches a service to so an update changes the image reference as
// a redeploy of a new build does.
const UpdateRef = "ghcr.io/knative/helloworld-go@sha256:a97656c57f547d668318eb45c4c44c4cb0667892c055b40355b37859918c5c18"

// Refs are the helloworld images CI preloads, in that order.
var Refs = []string{Ref, UpdateRef}

// Busybox is the image the tests run in a Kubernetes Engine pod
// ("busybox:1.36", which a node resolves to this) and as a Cloud Run job's
// or service's container (runjobs_test.go's jobImage).
const Busybox = "docker.io/library/busybox:1.36"

// BusyboxPinned is Busybox pinned by its index digest (busybox:1.36's on
// 2026-12-03, every platform), for a Cloud Run service's container: a
// service's revision resolves a tag to a digest at the registry as Cloud
// Run does, which a node behind the harness's egress block cannot reach
// (PR #2456's run 47207823942, crossservice 5/22:
// TestRunCloudStorageFUSEVolumes' revision failed "Unable to fetch image
// docker.io/library/busybox:1.36"). A job's container is not resolved and
// runs Busybox.
const BusyboxPinned = "docker.io/library/busybox@sha256:73aaf090f3d85aa34ee199857f03fa3a95c8ede2ffd4cc2cdb5b94e566b11662"

// Workloads are the other images the tests deploy into a kind node, which
// the node would pull from Docker Hub at test time. Behind the harness's
// egress block (test/tools/kindblock, #2390) a node pulls nothing from
// outside the machine, so CI preloads them with Refs into the instance's
// nodes, and the block imports them into each Kubernetes Engine node as it
// starts. An image a test runs with docker on the host, or one the instance
// runs itself (cloudburrow prefetch's), is not one of them.
var Workloads = []string{Busybox, BusyboxPinned}

// All are Refs and then Workloads: every image tools/sampleimage preloads.
func All() []string { return append(append([]string{}, Refs...), Workloads...) }

// Agnhost is Kubernetes' own e2e agnhost 2.53, pinned by its index
// digest: the Kubernetes Engine tests' echo workload (netexec, #2365),
// which their node pools pull from registry.k8s.io when a test deploys it.
const Agnhost = "registry.k8s.io/e2e-test-images/agnhost:2.53@sha256:99c6b4bb4a1e1df3f0b3752168c89358794d02258ebebc26bf21c29399011a85"

// NFSServer is the NFS server Kubernetes' own e2e volume tests run
// (kubernetes/kubernetes test/images/volume/nfs), pinned by its digest:
// kernel nfsd in a privileged pod of the instance's cluster, which the
// Cloud Run NFS volume tests (test/compat's runNFSServer) mount.
const NFSServer = "registry.k8s.io/e2e-test-images/volume/nfs@sha256:c3e380bb5a92095288b4dd586a250c560612afbabf53fb2a057e99fff75f038f"

// PipelineTaskImage is the pipeline task image (dependencies.json's
// realTools.pipelineTaskImage, python:3.15.2-alpine3.24 by its index
// digest), which ci.yml pulls into the host's Docker as
// CLOUDBURROW_TEST_PIPELINE_IMAGE. The training tests run it on the
// host's Docker, but a batch prediction or an endpoint of a model whose
// container it is runs it as a revision in the instance's cluster, whose
// node pulls it (main run 47239808392, crossservice 6/22:
// TestVertexAITrainingThroughThePages' batch prediction failed "Back-off
// pulling image docker.io/library/python@sha256:0f95...", UNPREFETCHED).
const PipelineTaskImage = "docker.io/library/python@sha256:0f9552bb28711333da16915ec146f5e6bb44a7fdac9ced15dc17c2e0206346dd"

// onDemandTestImages are the test workloads each on-demand group carries
// besides components.OnDemandNodeImages' product images: the gke group,
// which a Kubernetes Engine cluster's nodes import, has Agnhost (PR
// #2456's run 47181621262, gke 5, 8, 12 and 18: UNPREFETCHED agnhost:2.53);
// the workloads group, which no product image is in, has the images a
// few tests run in the instance's own cluster, which only the parts that
// run those tests download (NFSServer: PR #2456's run 47207823942, run 13
// and crossservice 3, 6 and 16, UNPREFETCHED volume/nfs; PipelineTaskImage:
// main run 47239808392, crossservice 6).
var onDemandTestImages = map[string][]string{"gke": {Agnhost}, "workloads": {NFSServer, PipelineTaskImage}}

// TestOnlyGroups are OnDemandGroups' groups that only onDemandTestImages
// has: ci.yml's node-images matrix lists them after
// components.OnDemandNodeImages' groups.
func TestOnlyGroups() []string {
	product := components.OnDemandNodeImages()
	var out []string
	for g := range onDemandTestImages {
		if _, ok := product[g]; !ok {
			out = append(out, g)
		}
	}
	sort.Strings(out)
	return out
}

// OnDemandGroups are components.OnDemandNodeImages' groups with
// onDemandTestImages added to theirs.
func OnDemandGroups() map[string][]string {
	out := components.OnDemandNodeImages()
	for g, refs := range onDemandTestImages {
		out[g] = append(append([]string{}, out[g]...), refs...)
	}
	return out
}

// OnDemand are the images of OnDemandGroups' groups, by
// group name: the database and cache versions an instance's nodes pull
// only when a test creates an instance of one (#2390). CI caches them
// (tools/sampleimage -store-only -on-demand) before the egress block is
// up, and the block imports one into a node when its containerd asks for
// it (test/tools/kindblock -images).
func OnDemand(groups ...string) ([]string, error) {
	all := OnDemandGroups()
	seen := map[string]bool{}
	var out []string
	for _, g := range groups {
		refs, ok := all[g]
		if !ok {
			names := make([]string, 0, len(all))
			for n := range all {
				names = append(names, n)
			}
			sort.Strings(names)
			return nil, fmt.Errorf("no on-demand node image group %q (there are %s)", g, strings.Join(names, ", "))
		}
		for _, r := range refs {
			if !seen[r] {
				seen[r] = true
				out = append(out, r)
			}
		}
	}
	return out, nil
}
