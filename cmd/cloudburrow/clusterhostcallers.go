package main

import (
	"fmt"

	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/config"
)

// hostCallerServices are the services whose in-cluster pods ask the host's
// Resource Manager, through cloudburrow-host, for their own reasons, with
// or without any other service (#2393): BigQuery's front a project's
// ancestry (#1392), the storage server a project's and a folder's parents
// (#1532), Pub/Sub's front organization policies (#1890) and push tokens
// (#2341), and the call fronts of Firestore, Datastore, Spanner and
// Bigtable organization policies (#1890) and disabled APIs (#1914). With
// --iam-enforcement=on each of them, and Kourier for Cloud Run, also asks
// the host's evaluator there (#1879).
var hostCallerServices = []config.Service{config.ServiceBigQuery, config.ServiceStorage, config.ServicePubSub,
	config.ServiceFirestore, config.ServiceDatastore, config.ServiceSpanner, config.ServiceBigtable}

// clusterAsksHost reports whether a pod of cfg's enabled services asks the
// host's Resource Manager (and, with enforcement on, its IAM evaluator),
// so its address is given to the components and published to the cluster.
// Each service is enough alone: before #2393 only BigQuery, Cloud Storage
// and Pub/Sub were, so a Spanner, Bigtable, Firestore or Datastore
// instance without one of them was never checked under
// --iam-enforcement=on.
func clusterAsksHost(cfg config.Config) bool {
	for _, s := range hostCallerServices {
		if serviceEnabled(cfg, s) {
			return true
		}
	}
	return cfg.IAMEnforced() && serviceEnabled(cfg, config.ServiceRun)
}

// hostResourceManager is Resource Manager's in-cluster address, through
// cloudburrow-host.
func hostResourceManager(cfg config.Config) string {
	return fmt.Sprintf("%s.%s.svc.cluster.local:%d", ClusterHostService, cfg.Cluster.Namespace, cfg.Endpoints.ResourceManager)
}

// useHostCallers gives comps the host's address when a pod of cfg's asks
// it (clusterAsksHost), and pushTokenKey, the key Pub/Sub's front mints
// push subscriptions' OIDC tokens with there (#2341).
func useHostCallers(comps *components.LifecycleComponent, cfg config.Config, pushTokenKey string) {
	if !clusterAsksHost(cfg) {
		return
	}
	// BigQuery's front reads a project's folders and organization from
	// Resource Manager, through cloudburrow-host (#1392,
	// INFORMATION_SCHEMA.JOBS_BY_FOLDER and JOBS_BY_ORGANIZATION), the
	// storage server a project's and a folder's parents, for Storage
	// Intelligence inheritance (#1532), and the fronts of Pub/Sub,
	// Firestore, Datastore, Spanner and Bigtable their organization
	// policies (#1890), each whatever else is enabled (#2393).
	comps.SetResourceManager(hostResourceManager(cfg))
	// With --iam-enforcement=on the storage server and those fronts ask
	// the host's evaluator there (#1879), as Kourier does for
	// run.routes.invoke.
	comps.SetIAMCheck(cfg.IAMEnforced())
	comps.SetPubSubPushTokenKey(pushTokenKey)
}
