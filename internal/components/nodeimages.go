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
// #2456's localai, bqforecast and mgtimesfm1 parts). vLLM's images and the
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
