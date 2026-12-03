package components

import (
	"sort"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/modelgarden"
)

// OnDemandNodeImages are the images an instance's cluster nodes pull only
// when a resource asks for one, in groups by what asks: the Cloud SQL
// databaseVersion servers other than each engine's default
// (CloudSQLVersionImages) with the managed connection pooler (postgres)
// and the physical sync's XtraBackup jobs (mysql); Memorystore's other
// Redis and Valkey versions, VALKEY_9_1, Google's default engine_version,
// among them (memorystore); and Managed Service for Apache Kafka's
// brokers, which run per cluster (managedkafka); and the Model Garden
// engines a deployment on the instance's cluster runs on an amd64 node
// (modelgarden): Text Embeddings Inference, llama.cpp's server, and the
// Python image the PyTorch, TimesFM and TabFM runtimes start from (PR
// #2456's localai, bqforecast and mgtimesfm1 parts); and the image
// kubeadm's control-plane upgrade runs its health check Job from, which a
// Kubernetes Engine cluster's upgrade to the instance's version asks for
// (gke, GKEUpgradeHealthCheckImage). vLLM's images and the
// CUDA and arm64 builds are not here: no CI part deploys them
// (TestModelGardenDeploysHuggingFaceModels is opt-in). `cloudburrow prefetch`
// stores what an instance runs as it starts (its backends), not these. A
// harness that blocks its nodes' egress (test/tools/kindblock, #2390)
// caches them beforehand (tools/sampleimage -store-only -on-demand) and
// imports one into a node when its containerd asks for it.
//
// The images no test or CI run may pull are not here: SQL Server's
// (Microsoft's EULA, which only the end user accepts) and AlloyDB Omni's
// (Google's terms, likewise). TestEveryPinnedNodeImageIsPrefetchedOrOnDemand
// holds every image constant of this package to one of the lists.
// GKEUpgradeHealthCheckImage is the image `kubeadm upgrade apply` runs its
// health check Job from (kubeadm's pause image) when a Kubernetes Engine
// control plane is upgraded to the instance's version, config.DefaultNodeImage's
// v1.36.4 (internal/cluster's UpgradeControlPlane, #2069). The kind node
// image preloads only its sandbox pause (3.10), and the upgrade carries
// over the control-plane images the newer node image holds, which do not
// include it: the node pulls it at upgrade time, and behind the CI's
// egress block could not (PR #2456's run 47181621262, gkeupgrade 2:
// "Job upgrade-health-check did not complete in 1m0s", UNPREFETCHED
// registry.k8s.io/pause:3.10.2). TestGKEUpgradeHealthCheckImageIsKubeadms
// holds it to the version kubeadm of DefaultNodeImage's minor names.
const GKEUpgradeHealthCheckImage = "registry.k8s.io/pause:3.10.2@sha256:f548e0e8e3dc1896ca956272154dde3314e8cc4fde0a57577ee9fa1c63f5baf4"

func OnDemandNodeImages() map[string][]string {
	postgres := map[string]bool{PgBouncerImage: true}
	mysql := map[string]bool{XtraBackup80Image: true, XtraBackup24Image: true}
	for version, ref := range CloudSQLVersionImages {
		if ref == CloudSQLImage || ref == CloudSQLMySQLImage {
			continue // each engine's default: a backend
		}
		if strings.HasPrefix(version, "MYSQL_") {
			mysql[ref] = true
		} else {
			postgres[ref] = true
		}
	}
	return map[string][]string{
		"postgres": sorted(postgres),
		"mysql":    sorted(mysql),
		"memorystore": sorted(map[string]bool{
			MemorystoreRedis32Image: true, MemorystoreRedis40Image: true, MemorystoreRedis50Image: true,
			MemorystoreRedis62Image: true, MemorystoreRedis70Image: true,
			MemorystoreValkey72Image: true, MemorystoreValkey90Image: true, MemorystoreValkey91Image: true,
		}),
		"managedkafka": {ManagedKafkaImage},
		"modelgarden":  sorted(map[string]bool{modelgarden.TEIImage: true, modelgarden.LlamaCppImage: true, modelgarden.PythonImage: true}),
		"gke":          {GKEUpgradeHealthCheckImage},
	}
}

func sorted(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
