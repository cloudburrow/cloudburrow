package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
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
	// Event is the Event object's name ("" names a new one as client-go's
	// recorder does: the object's name, a dot and the time in hexadecimal
	// nanoseconds). Count above 1 makes this a repeat of that Event, as
	// client-go's EventCorrelator counts one (#2492): the Event's count,
	// lastTimestamp and message are patched, and no Event is made.
	Event string
	Count int
	// Create makes the Event e.Event with e.Count even when Count is above
	// 1: client-go's recordEvent does when a repeat's patch finds its Event
	// gone (#2496).
	Create bool
	// First and Last are the Event's firstTimestamp and lastTimestamp
	// (zero: now), as client-go's EventCorrelator sets them (#2496).
	First, Last time.Time
}

// CreateServiceEvent records e in the cluster kind, a new Event from a
// file in the cluster's directory that is removed after, or for a repeat
// (Count above 1) the count of the Event e.Event.
func (g *GKE) CreateServiceEvent(ctx context.Context, kind string, e ServiceEvent) error {
	if !strings.HasPrefix(kind, OwnerPrefix) {
		return fmt.Errorf("%w: %q", ErrNotOwned, kind)
	}
	now := time.Now().UTC()
	ts := now.Format(time.RFC3339)
	if !e.Last.IsZero() {
		ts = e.Last.UTC().Format(time.RFC3339)
	}
	first := ts
	if !e.First.IsZero() {
		first = e.First.UTC().Format(time.RFC3339)
	}
	if e.Count > 1 && e.Event != "" && !e.Create {
		b, err := json.Marshal(map[string]any{"count": e.Count, "lastTimestamp": ts, "message": e.Message})
		if err != nil {
			return err
		}
		_, err = g.runner().Run(ctx, "kubectl", "--kubeconfig", g.kubeconfig(kind), "-n", e.Namespace, "patch", "event", e.Event, "--type=merge", "-p", string(b))
		return err
	}
	name := e.Event
	if name == "" {
		name = fmt.Sprintf("%s.%x", e.Name, now.UnixNano())
	}
	b, err := json.Marshal(map[string]any{"apiVersion": "v1", "kind": "Event",
		"metadata":       map[string]any{"name": name, "namespace": e.Namespace},
		"involvedObject": map[string]any{"apiVersion": "v1", "kind": "Service", "namespace": e.Namespace, "name": e.Name, "uid": e.UID},
		"type":           e.Type, "reason": e.Reason, "message": e.Message, "source": map[string]any{"component": e.Component},
		"firstTimestamp": first, "lastTimestamp": ts, "count": max(e.Count, 1), "reportingComponent": e.Component})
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

// Streamer is a Runner that can also stream a command's output, as a
// watch's is. A Runner that is not one streams through os/exec.
type Streamer interface {
	Stream(ctx context.Context, name string, args ...string) (io.ReadCloser, error)
}

// WatchServices streams the cluster's Services' watch events from
// resourceVersion (#2438), as ingress-gce's informers watch them: one
// JSON watch event ({"type":..., "object":...}) after another, until ctx
// ends or the API server closes the watch. Closing the stream ends the
// kubectl that reads it.
func (g *GKE) WatchServices(ctx context.Context, kind, resourceVersion string) (io.ReadCloser, error) {
	if !strings.HasPrefix(kind, OwnerPrefix) {
		return nil, fmt.Errorf("%w: %q", ErrNotOwned, kind)
	}
	path := "/api/v1/services?watch=1&allowWatchBookmarks=true&resourceVersion=" + url.QueryEscape(resourceVersion)
	args := []string{"--kubeconfig", g.kubeconfig(kind), "get", "--raw", path, "--request-timeout=0"}
	if s, ok := g.Runner.(Streamer); ok {
		return s.Stream(ctx, "kubectl", args...)
	}
	ctx, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(ctx, "kubectl", args...)
	out, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, err
	}
	return &cmdStream{ReadCloser: out, cmd: cmd, cancel: cancel}, nil
}

// cmdStream is a running command's stdout; Close stops the command.
type cmdStream struct {
	io.ReadCloser
	cmd    *exec.Cmd
	cancel context.CancelFunc
}

func (c *cmdStream) Close() error {
	c.cancel()
	_ = c.ReadCloser.Close()
	_ = c.cmd.Wait()
	return nil
}
