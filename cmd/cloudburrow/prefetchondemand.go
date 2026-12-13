package main

import (
	"fmt"
	"sort"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/beamrun"
	"github.com/cloudburrow/cloudburrow/internal/cluster"
	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/modelgarden"
	"github.com/cloudburrow/cloudburrow/internal/prefetch"
)

// The on-demand image groups `cloudburrow prefetch --on-demand` chooses
// from (#2696): images nothing `up` starts runs, which a resource asks for
// when it is made (a Cloud SQL instance of a non-default databaseVersion, a
// Kubernetes Engine cluster at the previous version, a Model Garden
// deployment). Each group is of an enabled service; Model Garden's is
// served with every configuration.
const (
	onDemandPostgres    = "postgres"
	onDemandMySQL       = "mysql"
	onDemandGKE         = "gke"
	onDemandModelGarden = "modelgarden"
	onDemandGPU         = "gpu"
	onDemandDataflow    = "dataflow"
	onDemandDataform    = "dataform"
)

// defaultOnDemand are the groups `prefetch` stores without --on-demand:
// what an offline user of the enabled services needs to make any resource
// they serve (every Cloud SQL databaseVersion and maintenance release with
// the managed connection pooler and XtraBackup, about 2 GB for PostgreSQL
// and 1.5 GB for MySQL; Kubernetes Engine's previous version, under 1 GB;
// Dataflow's Beam job server and SDK harnesses, about 5 GB; Dataform's
// compiler's Node.js image).
// Model Garden's engines (modelgarden) and the GPU node's images (gpu)
// are stored only when asked for: vLLM's CPU build and Text Embeddings
// Inference are GBs each, the CUDA builds tens of GB, and a deployment
// also needs its model's weights, which no prefetch stores.
var defaultOnDemand = []string{onDemandPostgres, onDemandMySQL, onDemandGKE, onDemandDataflow, onDemandDataform}

// onDemandGroups are the on-demand images of the enabled services, by
// group: the nodes' (OnDemandNodeImages' groups but Memorystore's and
// Managed Kafka's, which offlinePlan stores otherwise) and Docker's (a
// Kubernetes Engine cluster's previous version's kind node image).
func onDemandGroups(cfg config.Config, arch string) (nodes, host map[string][]string) {
	nodes, host = map[string][]string{}, map[string][]string{}
	groups := components.OnDemandNodeImages()
	enabled := func(ss ...config.Service) bool {
		for _, s := range ss {
			if serviceEnabled(cfg, s) {
				return true
			}
		}
		return false
	}
	if enabled(config.ServiceCloudSQL, config.ServiceAlloyDB, config.ServiceDataMigration) {
		nodes[onDemandPostgres] = groups[onDemandPostgres]
	}
	if enabled(config.ServiceCloudSQLMySQL, config.ServiceDataMigration) {
		nodes[onDemandMySQL] = groups[onDemandMySQL]
	}
	if enabled(config.ServiceGKE) {
		nodes[onDemandGKE] = groups[onDemandGKE]
		for _, v := range gkeVersions(cfg.Cluster.NodeImage) {
			if v.Image != cfg.Cluster.NodeImage {
				host[onDemandGKE] = append(host[onDemandGKE], v.Image)
			}
		}
	}
	// Docker's: Dataflow's Flink job server and Beam SDK harnesses
	// (internal/beamrun), and Dataform's compiler's Node.js image.
	if enabled(config.ServiceDataflow) {
		refs := []string{beamrun.JobServerImage, beamrun.GoImage}
		for _, m := range []map[string]string{beamrun.PythonImages, beamrun.JavaImages} {
			for _, ref := range m {
				refs = append(refs, ref)
			}
		}
		sort.Strings(refs)
		host[onDemandDataflow] = refs
	}
	if enabled(config.ServiceDataform) {
		host[onDemandDataform] = []string{dataformNodeImage}
	}
	// The engines' images for the nodes' architecture: Text Embeddings
	// Inference's CPU build is amd64's only, and arm64 has its own.
	for _, ref := range groups[onDemandModelGarden] {
		if ref == modelgarden.TEIImage {
			ref = modelgarden.Engine{Name: modelgarden.EngineTEI, Image: ref}.ImageFor(arch)
		}
		nodes[onDemandModelGarden] = append(nodes[onDemandModelGarden], ref)
	}
	// vLLM's CPU build, which no CI part deploys (an opt-in test's).
	nodes[onDemandModelGarden] = append(nodes[onDemandModelGarden], modelgarden.VLLMImage)
	// An instance whose node has NVIDIA GPUs (#2209): NVIDIA's device
	// plugin, which advertises them, and the engines' CUDA builds.
	nodes[onDemandGPU] = append([]string{cluster.DevicePluginImage}, modelgarden.CUDAImages(arch)...)
	return nodes, host
}

// onDemandNames are every group's names, sorted.
func onDemandNames() []string {
	return []string{onDemandDataflow, onDemandDataform, onDemandGKE, onDemandGPU, onDemandModelGarden, onDemandMySQL, onDemandPostgres}
}

// parseOnDemand reads --on-demand's value: a comma-separated list of
// groups, "default" (defaultOnDemand), "all" or "none".
func parseOnDemand(v string, found bool) (map[string]bool, error) {
	out := map[string]bool{}
	if !found {
		for _, g := range defaultOnDemand {
			out[g] = true
		}
		return out, nil
	}
	known := map[string]bool{}
	for _, g := range onDemandNames() {
		known[g] = true
	}
	for _, g := range strings.Split(v, ",") {
		switch g = strings.TrimSpace(g); {
		case g == "" || g == "none":
		case g == "all":
			for k := range known {
				out[k] = true
			}
		case g == "default":
			for _, d := range defaultOnDemand {
				out[d] = true
			}
		case known[g]:
			out[g] = true
		default:
			return nil, fmt.Errorf("--on-demand: unknown group %q; the groups are %s, or all, default or none",
				g, strings.Join(onDemandNames(), ", "))
		}
	}
	return out, nil
}

// chooseOnDemand keeps the plan's on-demand groups that want names, and
// says which enabled services' groups it leaves out.
func chooseOnDemand(plan *prefetch.Plan, want map[string]bool) (skipped []string) {
	keep := func(groups map[string][]string) {
		for g := range groups {
			if !want[g] {
				delete(groups, g)
				skipped = append(skipped, g)
			}
		}
	}
	keep(plan.OnDemand)
	keep(plan.OnDemandHost)
	sort.Strings(skipped)
	out := skipped[:0]
	for i, g := range skipped {
		if i == 0 || skipped[i-1] != g {
			out = append(out, g)
		}
	}
	return out
}
