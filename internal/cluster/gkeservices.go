package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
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

// ServiceEvent is one Event of a Service, as a controller's recorder
// writes it.
type ServiceEvent struct {
	Namespace, Name, UID string
	// Type is Normal or Warning; Component the recorder's source.
	Type, Reason, Message, Component string
}

// CreateServiceEvent records e in the cluster kind, named as client-go's
// recorder names an Event (the object's name, a dot and a unique
// suffix), from a file in the cluster's directory that is removed after.
func (g *GKE) CreateServiceEvent(ctx context.Context, kind string, e ServiceEvent) error {
	if !strings.HasPrefix(kind, OwnerPrefix) {
		return fmt.Errorf("%w: %q", ErrNotOwned, kind)
	}
	now := time.Now().UTC()
	name := fmt.Sprintf("%s.%x", e.Name, now.UnixNano())
	ts := now.Format(time.RFC3339)
	b, err := json.Marshal(map[string]any{"apiVersion": "v1", "kind": "Event",
		"metadata":       map[string]any{"name": name, "namespace": e.Namespace},
		"involvedObject": map[string]any{"apiVersion": "v1", "kind": "Service", "namespace": e.Namespace, "name": e.Name, "uid": e.UID},
		"type":           e.Type, "reason": e.Reason, "message": e.Message, "source": map[string]any{"component": e.Component},
		"firstTimestamp": ts, "lastTimestamp": ts, "count": 1, "reportingComponent": e.Component})
	if err != nil {
		return err
	}
	path := filepath.Join(g.Dir, kind, "event-"+name+".json")
	if err := os.WriteFile(path, b, 0o600); err != nil {
		return err
	}
	defer os.Remove(path)
	_, err = g.runner().Run(ctx, "kubectl", "--kubeconfig", g.kubeconfig(kind), "create", "-f", path)
	return err
}
