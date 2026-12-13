package components

import (
	"sort"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/modelgarden"
)

// OnDemandNodeImages are the images an instance's cluster nodes pull only
// when a resource asks for one, in groups by what asks: the Cloud SQL
// databaseVersion servers other than each engine's default
// (CloudSQLVersionImages) (postgres) with the physical sync's XtraBackup
// jobs (mysql); Memorystore's other
// Redis and Valkey versions, VALKEY_9_1, Google's default engine_version,
// among them, and the previous maintenance releases' servers (memorystore); and Managed Service for Apache Kafka's
// brokers, which run per cluster (managedkafka); and the Model Garden
// engines a deployment on the instance's cluster runs on an amd64 node
// (modelgarden): Text Embeddings Inference, llama.cpp's server, and the
// Python image the PyTorch, TimesFM and TabFM runtimes start from (PR
// #2456's localai, bqforecast and mgtimesfm1 parts); and the kubeadm
// images a Kubernetes Engine node of one served version needs and its node
// image lacks, kubeadm's upgrade health check among them (gke,
// GKENodeImages); and the Apache Spark image a Dataproc on GKE virtual
// cluster's driver pod runs on a Kubernetes Engine node (dataprocgke,
// DataprocGKESparkImage). vLLM's images and the
// CUDA and arm64 builds are not here: no CI part deploys them
// (TestModelGardenDeploysHuggingFaceModels is opt-in), nor is the R
// variant a SparkR job's driver runs on GKE: no CI part runs one. `cloudburrow prefetch`
// stores what an instance runs as it starts (its backends) and, of these,
// the managedkafka and memorystore groups (#2695); the others are #2696's
// (TestEveryOnDemandImageIsPrefetched2695 holds offlinePlan to them). A
// harness that blocks its nodes' egress (test/tools/kindblock, #2390)
// caches them beforehand (tools/sampleimage -store-only -on-demand) and
// imports one into a node when its containerd asks for it.
//
// The images no test or CI run may pull are not here: SQL Server's
// (Microsoft's EULA, which only the end user accepts) and AlloyDB Omni's
// (Google's terms, likewise). TestEveryPinnedNodeImageIsPrefetchedOrOnDemand
// holds every image constant of this package to one of the lists.
// The images kubeadm runs on a Kubernetes Engine cluster's nodes that a
// node of another version than the control plane's does not hold, for
// each version a node can be made at or upgraded to: config.DefaultNodeImage's
// (v1.36.4) and config.GKEPreviousNodeImage's (v1.35.8), the versions
// cmd/cloudburrow's gkeVersions serves (#2069). A kind node image preloads
// its own version's kube-proxy, CoreDNS and sandbox pause (3.10) only:
//
//   - kube-proxy is a DaemonSet of the control plane's version, so a node
//     of the other version (a pool made at the previous version once the
//     control plane is upgraded, or the reverse after a rollback) runs a
//     kube-proxy it does not hold (PR #2456's run 47181621262, gkeupgrade 4:
//     a new pool node asked for registry.k8s.io/kube-proxy:v1.36.4);
//   - CoreDNS is a Deployment of the control plane's version whose pods
//     may be scheduled on any node;
//   - kubeadm's pause (GKEUpgradeHealthCheckImage for v1.36.4) is the image
//     `kubeadm upgrade apply` runs its health check Job from, which no
//     kind node image holds (run 47181621262, gkeupgrade 2: "Job
//     upgrade-health-check did not complete in 1m0s").
//
// A harness behind an egress block imports them (the gke group).
// TestGKENodeImagesAreKubeadms holds the constants to what kubeadm of
// each served version names, so a new GKE version cannot miss them.
const (
	GKEKubeProxy136Image       = "registry.k8s.io/kube-proxy:v1.36.4@sha256:b33fcdd8319290736e566f5fc2225ca07d3c2dfc025fb006342791aa31be4603"
	GKECoreDNS136Image         = "registry.k8s.io/coredns/coredns:v1.14.2@sha256:e7e6440cfd1e919280958f5b5a6ab2b184d385bba774c12ad2a9e1e4183f90d9"
	GKEUpgradeHealthCheckImage = "registry.k8s.io/pause:3.10.2@sha256:f548e0e8e3dc1896ca956272154dde3314e8cc4fde0a57577ee9fa1c63f5baf4"

	GKEKubeProxy135Image = "registry.k8s.io/kube-proxy:v1.35.8@sha256:5d641d163114b212229b8bceba9f859cff1265ba40e02a2bb0ec8743f56c1033"
	GKECoreDNS135Image   = "registry.k8s.io/coredns/coredns:v1.13.1@sha256:9b9128672209474da07c91439bf15ed704ae05ad918dd6454e5b6ae14e35fee6"
	GKEPause135Image     = "registry.k8s.io/pause:3.10.1@sha256:278fb9dbcca9518083ad1e11276933a2e96f23de604a3a08cc3c80002767d24c"
)

// DataprocGKESparkImage is runtime 2.2's Apache Spark 3.5 image
// (apache/spark 3.5.9-scala2.12-java17-python3-ubuntu, by its index
// digest): the Spark runner's batches and Dataproc clusters run it on the
// host's Docker (cmd/cloudburrow's spark35Runtime), and a Dataproc on GKE
// virtual cluster's driver and executor pods on the Kubernetes Engine
// cluster's nodes (cmd/cloudburrow/dataprocgke.go, #2162), which pull it
// on the cluster's first job. Behind the harness's egress block a node
// pulls nothing (nightly run 47583681463, spark 13:
// TestDataprocOnGKEThroughThePage's job never ran, the node's pulls of
// registry-1.docker.io BLOCKED), so it is the dataprocgke group.
const DataprocGKESparkImage = "apache/spark@sha256:f3d6eaa8bab8ec2e38f3c3918a5b2f8b253c95bcb19f9e87ad0e0cdacf9df2d5"

// GKENodeImages are those images by the Kubernetes version (vX.Y.Z) of
// the kind node image they go with.
var GKENodeImages = map[string][]string{
	"v1.36.4": {GKEKubeProxy136Image, GKECoreDNS136Image, GKEUpgradeHealthCheckImage},
	"v1.35.8": {GKEKubeProxy135Image, GKECoreDNS135Image, GKEPause135Image},
}

func OnDemandNodeImages() map[string][]string {
	// Not the managed connection pooler (PgBouncerImage): a pooled
	// instance of the default version runs it too, so prefetch stores it
	// with the backends and up imports it before anything starts
	// (offlinePlan; main run 49089741994).
	postgres := map[string]bool{}
	mysql := map[string]bool{XtraBackup80Image: true, XtraBackup24Image: true}
	add := func(version, ref string) {
		if ref == CloudSQLImage || ref == CloudSQLMySQLImage {
			return // each engine's default: a backend
		}
		if strings.HasPrefix(version, "MYSQL_") {
			mysql[ref] = true
		} else {
			postgres[ref] = true
		}
	}
	for version, ref := range CloudSQLVersionImages {
		add(version, ref)
	}
	// The earlier maintenance releases a self-service maintenance moves
	// an instance from (#2416, #2432): an instance created on one, or
	// restored to one, runs its image.
	for version, releases := range CloudSQLMaintenanceReleases {
		for _, r := range releases {
			add(version, r.Image)
		}
	}
	memorystore := map[string]bool{
		MemorystoreRedis32Image: true, MemorystoreRedis40Image: true, MemorystoreRedis50Image: true,
		MemorystoreRedis62Image: true, MemorystoreRedis70Image: true,
		MemorystoreValkey72Image: true, MemorystoreValkey90Image: true, MemorystoreValkey91Image: true,
	}
	// The previous maintenance releases' servers (#2446, #2458, #2472):
	// `cloudburrow prefetch` keeps them, and a harness behind an egress
	// block imports one when a server is put on it.
	for _, ref := range MemorystorePreviousImages {
		memorystore[ref] = true
	}
	return map[string][]string{
		"postgres":     sorted(postgres),
		"mysql":        sorted(mysql),
		"memorystore":  sorted(memorystore),
		"managedkafka": {ManagedKafkaImage},
		"modelgarden":  sorted(map[string]bool{modelgarden.TEIImage: true, modelgarden.LlamaCppImage: true, modelgarden.PythonImage: true}),
		"gke":          gkeNodeImages(),
		"dataprocgke":  {DataprocGKESparkImage},
	}
}

func gkeNodeImages() []string {
	set := map[string]bool{}
	for _, refs := range GKENodeImages {
		for _, r := range refs {
			set[r] = true
		}
	}
	return sorted(set)
}

func sorted(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
