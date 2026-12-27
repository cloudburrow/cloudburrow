package components

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

// EndpointsSyncedAnnotation is set on a Service and removed again to have
// Kubernetes sync its EndpointSlices at once (#3455).
const EndpointsSyncedAnnotation = "cloudburrow.dev/endpoints-synced-at"

var (
	// endpointsEvery spaces WaitEndpoints' reads of the cluster.
	endpointsEvery = 500 * time.Millisecond
	// endpointsNudgeAfter is how long a Service may miss a Ready pod
	// before it is updated, and spaces the updates: a healthy cluster
	// lists a pod well within it.
	endpointsNudgeAfter = 2 * time.Second
	// userEndpointsWait bounds up's wait for the user's own Services.
	userEndpointsWait = 30 * time.Second
)

// WaitEndpoints waits until every Service of namespaces (none: of the whole
// cluster) that selects pods
// lists its Ready ones in its EndpointSlices, and has Kubernetes sync at
// once a Service that does not (#3455).
//
// A Ready pod is not yet one its Service reaches. While the API server is
// away, as when up changes its manifest, kube-controller-manager's syncs of
// each Service fail, and go on failing with "EndpointSlice informer cache
// is out of date" until its watch is back, up to some 30 s after the API
// server is. It doubles the wait after each failure, from 1 s up to 1000 s,
// so a Service that failed 13 times is next looked at some 17 minutes
// later, and its clients are refused until then: Kourier's gateway, without
// its configuration server, was killed for failing its liveness probe over
// and over (Upgrade run 52036487107). An update of the Service has it
// synced at once; the annotation is removed in turn, so it leaves nothing.
func (i *Installer) WaitEndpoints(ctx context.Context, timeout time.Duration, namespaces ...string) error {
	deadline := time.Now().Add(timeout)
	since := map[string]time.Time{} // when a Service was first seen, or last updated, missing a pod
	for {
		missing, err := i.missingEndpoints(ctx, namespaces)
		if err == nil && len(missing) == 0 {
			return nil
		}
		now := time.Now()
		if now.After(deadline) {
			if err == nil {
				err = fmt.Errorf("no endpoint for the Ready pods of %s", strings.Join(missing, ", "))
			}
			return fmt.Errorf("%w: the cluster's Services were not ready within %s: %w", ErrInstallFailed, timeout, err)
		}
		if err == nil {
			for svc := range since {
				if !slices.Contains(missing, svc) {
					delete(since, svc)
				}
			}
		}
		for _, svc := range missing {
			seen, ok := since[svc]
			switch {
			case !ok:
				since[svc] = now
			case now.Sub(seen) >= endpointsNudgeAfter:
				i.logf("  %s does not list its Ready pods yet; having Kubernetes look again\n", svc)
				i.syncEndpoints(ctx, svc, now)
				since[svc] = time.Now()
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(endpointsEvery):
		}
	}
}

// syncEndpoints updates the Service svc (namespace/name) twice, leaving it
// as it was. A failure is WaitEndpoints' next look's to see.
func (i *Installer) syncEndpoints(ctx context.Context, svc string, now time.Time) {
	ns, name, _ := strings.Cut(svc, "/")
	for _, a := range []string{EndpointsSyncedAnnotation + "=" + now.UTC().Format(time.RFC3339Nano), EndpointsSyncedAnnotation + "-"} {
		_, _ = i.kubectl(ctx, "", "-n", ns, "annotate", "service", name, a, "--overwrite")
	}
}

// clusterObject is what missingEndpoints reads of a Service, a Pod and an
// EndpointSlice.
type clusterObject struct {
	Kind     string `json:"kind"`
	Metadata struct {
		Namespace         string            `json:"namespace"`
		Name              string            `json:"name"`
		Labels            map[string]string `json:"labels"`
		DeletionTimestamp string            `json:"deletionTimestamp"`
	} `json:"metadata"`
	Spec struct {
		// A Service's selector is a map; a Pod has none.
		Selector map[string]string `json:"selector"`
		Type     string            `json:"type"`
	} `json:"spec"`
	Status struct {
		Conditions []struct {
			Type   string `json:"type"`
			Status string `json:"status"`
		} `json:"conditions"`
	} `json:"status"`
	Endpoints []struct {
		Conditions struct {
			Ready *bool `json:"ready"`
		} `json:"conditions"`
		TargetRef struct {
			Kind string `json:"kind"`
			Name string `json:"name"`
		} `json:"targetRef"`
	} `json:"endpoints"`
}

func (o *clusterObject) ready() bool {
	for _, c := range o.Status.Conditions {
		if c.Type == "Ready" {
			return c.Status == "True" && o.Metadata.DeletionTimestamp == ""
		}
	}
	return false
}

func (o *clusterObject) selects(labels map[string]string) bool {
	for k, v := range o.Spec.Selector {
		if got, ok := labels[k]; !ok || got != v {
			return false
		}
	}
	return true
}

// missingEndpoints returns, as namespace/name, the Services of namespaces
// (none: of every one) whose EndpointSlices do not list as ready a Ready
// pod they select.
func (i *Installer) missingEndpoints(ctx context.Context, namespaces []string) ([]string, error) {
	const kinds = "services,pods,endpointslices.discovery.k8s.io"
	scopes := [][]string{{"get", kinds, "-A", "-o", "json"}}
	if len(namespaces) > 0 {
		scopes = nil
		for _, ns := range namespaces {
			scopes = append(scopes, []string{"-n", ns, "get", kinds, "-o", "json"})
		}
	}
	var missing []string
	for _, scope := range scopes {
		out, err := i.kubectl(ctx, "", scope...)
		if err != nil {
			return nil, err
		}
		var list struct {
			Items []clusterObject `json:"items"`
		}
		if strings.TrimSpace(out) != "" {
			if err := json.Unmarshal([]byte(out), &list); err != nil {
				return nil, fmt.Errorf("read the cluster's services: %w", err)
			}
		}
		pods := map[string][]*clusterObject{} // by namespace, the Ready ones
		listed := map[string]bool{}           // namespace/service/pod
		for k := range list.Items {
			switch o := &list.Items[k]; o.Kind {
			case "Pod":
				if o.ready() {
					pods[o.Metadata.Namespace] = append(pods[o.Metadata.Namespace], o)
				}
			case "EndpointSlice":
				for _, e := range o.Endpoints {
					if e.TargetRef.Kind == "Pod" && (e.Conditions.Ready == nil || *e.Conditions.Ready) {
						listed[o.Metadata.Namespace+"/"+o.Metadata.Labels["kubernetes.io/service-name"]+"/"+e.TargetRef.Name] = true
					}
				}
			}
		}
		for k := range list.Items {
			svc := &list.Items[k]
			if svc.Kind != "Service" || len(svc.Spec.Selector) == 0 || svc.Spec.Type == "ExternalName" {
				continue
			}
			name := svc.Metadata.Namespace + "/" + svc.Metadata.Name
			if slices.ContainsFunc(pods[svc.Metadata.Namespace], func(p *clusterObject) bool {
				return svc.selects(p.Metadata.Labels) && !listed[name+"/"+p.Metadata.Name]
			}) {
				missing = append(missing, name)
			}
		}
	}
	return missing, nil
}
