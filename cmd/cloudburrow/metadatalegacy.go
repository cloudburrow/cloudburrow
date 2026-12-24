package main

import (
	"context"
	"encoding/json"
	"fmt"

	runadapter "github.com/cloudburrow/cloudburrow/internal/adapter/run"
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
		out, err := r.Run(ctx, "kubectl", "--kubeconfig", kubeconfig, "get", "services", "--all-namespaces",
			"-l", k.label+"=true", "-o", "json")
		if err != nil {
			return found, fmt.Errorf("list the metadata server's aliases: %w %s", err, out)
		}
		var list struct {
			Items []struct {
				Metadata struct {
					Name        string            `json:"name"`
					Namespace   string            `json:"namespace"`
					Annotations map[string]string `json:"annotations"`
				} `json:"metadata"`
				Spec struct {
					ExternalName string `json:"externalName"`
				} `json:"spec"`
			} `json:"items"`
		}
		if err := json.Unmarshal([]byte(out), &list); err != nil {
			return found, fmt.Errorf("the metadata server's aliases: %w", err)
		}
		for _, it := range list.Items {
			if !metadata.RegisterLegacyAccountHost(it.Metadata.Name, it.Metadata.Annotations[k.annotation]) {
				// A current alias, keyed (#3388), or not an alias of ours.
				continue
			}
			found++
			if it.Spec.ExternalName == legacyAliasTarget {
				continue
			}
			patch := fmt.Sprintf(`{"spec":{"externalName":%q}}`, legacyAliasTarget)
			if out, err := r.Run(ctx, "kubectl", "--kubeconfig", kubeconfig, "-n", it.Metadata.Namespace,
				"patch", "service", it.Metadata.Name, "--type", "merge", "-p", patch); err != nil {
				return found, fmt.Errorf("point %s/%s at the node relay: %w %s", it.Metadata.Namespace, it.Metadata.Name, err, out)
			}
		}
	}
	return found, nil
}
