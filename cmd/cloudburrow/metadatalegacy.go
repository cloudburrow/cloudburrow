package main

import (
	"context"
	"fmt"

	runadapter "github.com/cloudburrow/cloudburrow/internal/adapter/run"
	"github.com/cloudburrow/cloudburrow/internal/cluster"
	"github.com/cloudburrow/cloudburrow/internal/metadata"
)

// The account hosts of releases before #3388.
//
// A workload of an earlier release (a Cloud Run revision, a Managed Kafka
// Connect worker) reaches the metadata server at its account's alias
// Service, cloudburrow-sa-<hash>, an ExternalName of cloudburrow-host,
// under a label anyone could compute (metadata.LegacyAccountHostLabel),
// which the server no longer answers as Host. The workload keeps it: a
// revision is never changed in place, on Cloud Run or here, and changing
// its pods' environment would be a new revision. So nothing of the
// workload changes. On every up, each such alias is pointed at
// metadata.google.internal, the node's relay (which also listens on the
// metadata server's port, cluster.ServeMetadataOnNode's legacyPort), so
// the workload's connections arrive through its node's relay, tagged with
// the pod's address, and its label is registered with the metadata
// package (RegisterLegacyAccountHost), which the pod resolver
// (newMetadataPods) answers only for a pod the relay vouched for. The
// pods are told their account and minted its token, with no redeploy.

// legacyAliasTarget is where a legacy alias points: the cluster's name of
// 169.254.169.254 (#2641), so its pods reach their node's relay.
const legacyAliasTarget = "metadata.google.internal"

// legacyAliasKinds are the labels and annotations of the aliases made by
// earlier releases: Cloud Run's (#1388) and Managed Kafka Connect's
// agents' (#2401).
var legacyAliasKinds = []struct{ label, annotation string }{
	{runadapter.MetadataAliasLabel, runadapter.MetadataAccountAnnotation},
	{labelManagedKafkaAgent, annManagedKafkaAgent},
}

// migrateLegacyAccountHosts registers every legacy alias of the cluster
// kubeconfig names and points it at the node relay, and reports how many
// it found.
func migrateLegacyAccountHosts(ctx context.Context, r dockerRunner, kubeconfig string) (int, error) {
	found := 0
	for _, k := range legacyAliasKinds {
		svcs, err := cluster.MetadataAliases(ctx, r, kubeconfig, k.label)
		if err != nil {
			return found, fmt.Errorf("list the metadata server's aliases: %w", err)
		}
		for _, it := range svcs {
			if !metadata.RegisterLegacyAccountHost(it.Name, it.Annotations[k.annotation]) {
				// A current alias, keyed (#3388), or not an alias of ours.
				continue
			}
			found++
			if it.ExternalName == legacyAliasTarget {
				continue
			}
			if err := cluster.SetExternalName(ctx, r, kubeconfig, it.Namespace, it.Name, legacyAliasTarget); err != nil {
				return found, fmt.Errorf("point %s/%s at the node relay: %w", it.Namespace, it.Name, err)
			}
		}
	}
	return found, nil
}
