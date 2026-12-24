package cluster

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/workloadca"
)

// GoogleAPIsCA is what SetGoogleAPIsCA has put in a Kubernetes Engine
// cluster: the namespaces (by name and UID, so a namespace deleted and
// made again gets the ConfigMap again) holding the relay CA's ConfigMap,
// and whether the policy that mounts it is in force.
type GoogleAPIsCA struct {
	Namespaces map[string]bool
	Policy     bool
	// NoPolicy is set when the cluster does not serve
	// admissionregistration.k8s.io/v1 MutatingAdmissionPolicy (a 1.35
	// node image): the ConfigMap is still in every namespace, for a pod
	// that mounts it itself, but nothing mounts it for the pod.
	NoPolicy bool
}

// mapResource is the MutatingAdmissionPolicy resource in the
// admissionregistration.k8s.io/v1 discovery document.
const mapResource = `"name":"mutatingadmissionpolicies"`

// SetGoogleAPIsCA gives Kubernetes Engine cluster kind's pods the trust of
// the shared relay's CA (#2689, internal/workloadca): the CA's ConfigMap in
// each namespace but the kube-* ones not already in st, then, where the
// cluster serves MutatingAdmissionPolicy v1 (1.36 and later), the policy
// that mounts it into every pod created there (workloadca.Policy). st is
// updated as each step succeeds, so a failure retries only what is left.
func (g *GKE) SetGoogleAPIsCA(ctx context.Context, kind string, caPEM []byte, st *GoogleAPIsCA) error {
	if !strings.HasPrefix(kind, OwnerPrefix) {
		return fmt.Errorf("%w: %q", ErrNotOwned, kind)
	}
	if st.Namespaces == nil {
		st.Namespaces = map[string]bool{}
	}
	r := g.runner()
	kc := []string{"--kubeconfig", g.kubeconfig(kind)}
	out, err := r.Run(ctx, "kubectl", append(kc, "get", "namespaces", "-o",
		`jsonpath={range .items[*]}{.metadata.name}/{.metadata.uid}{"\n"}{end}`)...)
	if err != nil {
		return fmt.Errorf("list the namespaces: %w", err)
	}
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		ns, _, ok := strings.Cut(l, "/")
		if !ok || ns == "" || workloadca.IsSystemNamespace(ns) || st.Namespaces[l] {
			continue
		}
		manifest, err := workloadca.ConfigMap(ns, caPEM)
		if err != nil {
			return err
		}
		file := filepath.Join(g.Dir, kind, workloadca.ConfigMapName+".yaml")
		if err := os.WriteFile(file, []byte(manifest), 0o600); err != nil {
			return err
		}
		// Server-side, as the instance's own (googleAPIsCA): a client-side
		// apply's annotation copy would pass the 256 KiB limit.
		if _, err := r.Run(ctx, "kubectl", append(kc, "-n", ns, "apply", "--server-side", "--force-conflicts",
			"--field-manager", "cloudburrow", "-f", file)...); err != nil {
			// A namespace being deleted refuses new objects; the next
			// round lists it again, or not.
			return fmt.Errorf("apply the relay CA's ConfigMap in %s: %w", ns, err)
		}
		st.Namespaces[l] = true
	}
	if st.Policy || st.NoPolicy {
		return nil
	}
	disc, err := r.Run(ctx, "kubectl", append(kc, "get", "--raw", "/apis/admissionregistration.k8s.io/v1")...)
	if err != nil {
		return fmt.Errorf("read admissionregistration.k8s.io/v1: %w", err)
	}
	if !strings.Contains(strings.ReplaceAll(disc, " ", ""), mapResource) {
		st.NoPolicy = true
		return nil
	}
	file := filepath.Join(g.Dir, kind, workloadca.PolicyName+"-policy.yaml")
	if err := os.WriteFile(file, []byte(workloadca.Policy()), 0o600); err != nil {
		return err
	}
	if _, err := r.Run(ctx, "kubectl", append(kc, "apply", "-f", file)...); err != nil {
		return fmt.Errorf("apply the relay CA's admission policy: %w", err)
	}
	st.Policy = true
	return nil
}

// ServeMetadata makes each node of Kubernetes Engine cluster kind not in
// done serve the metadata server at 169.254.169.254:80, as a GKE node
// does for its pods (MetadataNodeScript, #2641's for the instance's own
// nodes): the address held on the node and its port 80 sent to dest, the
// instance's metadata server as the cluster's nodes reach this machine.
// The cluster's DNS answers metadata.google.internal with the address
// (gkeGoogleAPIs) only once its nodes serve it. done gains each node set.
// tokenFile is the cluster's node relay token (#3388,
// ServeMetadataOnNode), a file on this machine.
func (g *GKE) ServeMetadata(ctx context.Context, kind, dest, tokenFile string, done map[string]bool) error {
	if !strings.HasPrefix(kind, OwnerPrefix) {
		return fmt.Errorf("%w: %q", ErrNotOwned, kind)
	}
	r := g.runner()
	out, err := r.Run(ctx, "kind", "get", "nodes", "--name", kind)
	if err != nil {
		return fmt.Errorf("list the cluster's nodes: %w", err)
	}
	for _, n := range strings.Fields(out) {
		if done[n] {
			continue
		}
		if err := ServeMetadataOnNode(ctx, r, n, dest, tokenFile, 0); err != nil {
			return fmt.Errorf("serve the metadata server at %s on node %s: %w", MetadataIP, n, err)
		}
		done[n] = true
	}
	return nil
}
