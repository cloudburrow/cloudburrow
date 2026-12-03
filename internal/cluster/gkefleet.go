package cluster

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Service Directory for GKE (#2357 round 5): a fleet member cluster gets
// the ServiceDirectoryRegistrationPolicy CustomResourceDefinition, and
// its policies, Services, EndpointSlices and Nodes are read for the
// registrations.

// ApplyManifest applies manifest (YAML) to the Kubernetes Engine cluster
// kind, from a file of that name in the cluster's directory.
func (g *GKE) ApplyManifest(ctx context.Context, kind, name, manifest string) error {
	if !strings.HasPrefix(kind, OwnerPrefix) {
		return fmt.Errorf("%w: %q", ErrNotOwned, kind)
	}
	if strings.ContainsAny(name, `/\`) || name == "" || name[0] == '.' {
		return fmt.Errorf("manifest name %q is not a file name", name)
	}
	path := filepath.Join(g.Dir, kind, name)
	if err := os.WriteFile(path, []byte(manifest), 0o600); err != nil {
		return err
	}
	_, err := g.runner().Run(ctx, "kubectl", "--kubeconfig", g.kubeconfig(kind), "apply", "-f", path)
	return err
}

// GetAllJSON is a kubectl get of kinds (comma-separated) across every
// namespace of the Kubernetes Engine cluster kind, as a JSON List.
func (g *GKE) GetAllJSON(ctx context.Context, kind, kinds string) (string, error) {
	if !strings.HasPrefix(kind, OwnerPrefix) {
		return "", fmt.Errorf("%w: %q", ErrNotOwned, kind)
	}
	return g.runner().Run(ctx, "kubectl", "--kubeconfig", g.kubeconfig(kind), "get", kinds, "--all-namespaces", "-o", "json")
}
