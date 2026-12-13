package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/beamrun"
	"github.com/cloudburrow/cloudburrow/internal/cluster"
	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/modelgarden"
	"github.com/cloudburrow/cloudburrow/internal/prefetch"
	"github.com/cloudburrow/cloudburrow/internal/service/compute"
	"github.com/cloudburrow/cloudburrow/internal/vmimages"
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
	onDemandCompute     = "compute"
	onDemandDataproc    = "dataproc"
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
var defaultOnDemand = []string{onDemandPostgres, onDemandMySQL, onDemandGKE, onDemandDataflow, onDemandDataform, onDemandCompute}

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
	// Compute Engine's public images' systemd containers, which this CLI
	// builds from the pinned bases with packages from the distributions'
	// mirrors: stored built, as a VM boots from one.
	if enabled(config.ServiceCompute) {
		for _, img := range compute.PublicImages {
			host[onDemandCompute] = append(host[onDemandCompute], img.ImageRef())
		}
	}
	// Dataproc's (opt-in, over 10 GB): each runtime's and image
	// version's Spark image, the optional components' images and the
	// DOCKER component's daemon, and Ranger's MySQL.
	if enabled(config.ServiceDataproc) {
		host[onDemandDataproc] = dataprocImages()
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
	return []string{onDemandCompute, onDemandDataflow, onDemandDataform, onDemandDataproc, onDemandGKE, onDemandGPU,
		onDemandModelGarden, onDemandMySQL, onDemandPostgres}
}

// dataprocImages are the images Dataproc's runner runs in Docker, sorted.
func dataprocImages() []string {
	set := map[string]bool{dataprocHiveImage: true, dataprocTrinoImage: true, dataprocFlinkImage: true,
		dataprocZookeeperImage: true, dataprocSolrImage: true, dataprocZeppelinImage: true, dataprocZeppelin30Image: true,
		dataprocMetastore42Image: true, dataprocDocker24Image: true, dataprocDocker28Image: true,
		components.CloudSQLMySQL80Image: true}
	for _, rts := range []map[string]sparkRuntime{sparkRuntimes, sparkClusters} {
		for _, rt := range rts {
			for _, ref := range []string{rt.image, rt.rImage} {
				if ref != "" {
					set[ref] = true
				}
			}
		}
	}
	out := make([]string, 0, len(set))
	for ref := range set {
		out = append(out, ref)
	}
	sort.Strings(out)
	return out
}

// buildOnDemand builds a Compute Engine public image's container for
// prefetch (#2696), and reports false for any other reference.
func buildOnDemand(ctx context.Context, ref string, out io.Writer) (bool, error) {
	for _, img := range compute.PublicImages {
		if img.ImageRef() != ref {
			continue
		}
		if vmimages.Built(ctx, img) {
			return true, nil
		}
		_, err := vmimages.Build(ctx, img, nil, out)
		return true, err
	}
	return false, nil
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

// parseTemplateModules reads --dataflow-templates' value: DataflowTemplates
// modules (beamrun.ProvidedModules), comma-separated, or all.
func parseTemplateModules(v string, found bool) ([]string, error) {
	if !found {
		return nil, nil
	}
	known := beamrun.ProvidedModules()
	var out []string
	for _, m := range strings.Split(v, ",") {
		switch m = strings.TrimSpace(m); {
		case m == "":
		case m == "all":
			return known, nil
		case slices.Contains(known, m):
			out = append(out, m)
		default:
			return nil, fmt.Errorf("--dataflow-templates: %q is not a DataflowTemplates module a Google-provided template is built in; they are %s, or all",
				m, strings.Join(known, ", "))
		}
	}
	if len(out) == 0 {
		return nil, errors.New("--dataflow-templates: name a module, or all")
	}
	return out, nil
}
