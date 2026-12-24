package cluster

import (
	"context"
	"encoding/json"
	"fmt"
)

// The metadata server's kubectl lookups (#3388): the account alias
// Services up migrates from an earlier release, and the pod a node relay
// names by its IP. kubectl is exec'd here and in internal/k8s alone
// (docs/architecture.md §3 rule 2).

// AliasService is what MetadataAliases reads of an alias Service.
type AliasService struct {
	Name, Namespace string
	Annotations     map[string]string
	ExternalName    string
}

// MetadataAliases lists the Services in every namespace labelled
// label=true.
func MetadataAliases(ctx context.Context, r Runner, kubeconfig, label string) ([]AliasService, error) {
	out, err := r.Run(ctx, "kubectl", "--kubeconfig", kubeconfig, "get", "services", "--all-namespaces",
		"-l", label+"=true", "-o", "json")
	if err != nil {
		return nil, fmt.Errorf("%w %s", err, out)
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
		return nil, err
	}
	svcs := make([]AliasService, 0, len(list.Items))
	for _, it := range list.Items {
		svcs = append(svcs, AliasService{
			Name: it.Metadata.Name, Namespace: it.Metadata.Namespace,
			Annotations: it.Metadata.Annotations, ExternalName: it.Spec.ExternalName,
		})
	}
	return svcs, nil
}

// SetExternalName points the ExternalName Service namespace/name at target.
func SetExternalName(ctx context.Context, r Runner, kubeconfig, namespace, name, target string) error {
	patch := fmt.Sprintf(`{"spec":{"externalName":%q}}`, target)
	if out, err := r.Run(ctx, "kubectl", "--kubeconfig", kubeconfig, "-n", namespace,
		"patch", "service", name, "--type", "merge", "-p", patch); err != nil {
		return fmt.Errorf("%w %s", err, out)
	}
	return nil
}

// PodsWithIP returns `kubectl get pods -o json` of the pods in every
// namespace whose status.podIP is ip.
func PodsWithIP(ctx context.Context, r Runner, kubeconfig, ip string) (string, error) {
	return r.Run(ctx, "kubectl", "--kubeconfig", kubeconfig, "get", "pods", "--all-namespaces",
		"--field-selector", "status.podIP="+ip, "-o", "json")
}
