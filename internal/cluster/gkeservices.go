package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// A Kubernetes Engine cluster's LoadBalancer Services, which CloudBurrow's
// load balancer controller (#2365, internal/gkelb) gives Compute Engine
// load balancers: it reads the Services and the kube-system namespace's
// UID (which GKE's load balancers' names carry) with Get, and writes a
// Service's status and finalizers with PatchService.

// KubeSystemUID is the kube-system namespace's UID.
func (g *GKE) KubeSystemUID(ctx context.Context, kind string) (string, error) {
	b, err := g.Get(ctx, kind, "/api/v1/namespaces/kube-system")
	if err != nil {
		return "", err
	}
	var ns struct {
		Metadata struct {
			UID string `json:"uid"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(b, &ns); err != nil || ns.Metadata.UID == "" {
		return "", fmt.Errorf("kube-system has no UID: %v", err)
	}
	return ns.Metadata.UID, nil
}

// PatchService applies a JSON merge patch to the Service namespace/name of
// the cluster, to its status when status is true.
func (g *GKE) PatchService(ctx context.Context, kind, namespace, name string, status bool, patch string) error {
	if !strings.HasPrefix(kind, OwnerPrefix) {
		return fmt.Errorf("%w: %q", ErrNotOwned, kind)
	}
	args := []string{"--kubeconfig", g.kubeconfig(kind), "-n", namespace, "patch", "service", name, "--type=merge", "-p", patch}
	if status {
		args = append(args, "--subresource=status")
	}
	_, err := g.runner().Run(ctx, "kubectl", args...)
	return err
}
