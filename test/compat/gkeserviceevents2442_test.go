//go:build compat

package compat

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/container/apiv1/containerpb"
)

// TestGKEServiceEventOrderAndL4LBConfig2442 (#2442): on a cluster made
// with the Go container client whose controllers run, a backend service
// based external LoadBalancer Service created with kubectl and changed
// straight away
// records ingress-gce's ADD before its change's ExternalTrafficPolicy
// Event (the add handler runs before the update handler), read through
// the Events API; and removing its L4LBConfig annotation records the
// external controller's L4LBConfigAnnotationRemoved warning, then the
// Annotations change (l4netlbcontroller.go's shouldProcessService and
// needsUpdate).
//
// covers: google.container.v1.ClusterManager/CreateCluster, google.container.v1.ClusterManager/GetCluster
func TestGKEServiceEventOrderAndL4LBConfig2442(t *testing.T) {
	h := New(t)
	_ = h.Endpoint(EnvCompute) // skips without it
	cg, _ := gkeClients(t, h)
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl is required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	t.Cleanup(cancel)
	const zone = "us-central1-c"
	czone := "projects/" + h.Project() + "/locations/" + zone
	cname := fmt.Sprintf("gev-%d", time.Now().UnixNano()%1e6)
	t.Cleanup(func() { gkeDeleteCluster(t, cg, h.Project(), zone, cname) })
	op, err := cg.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: czone, Cluster: &containerpb.Cluster{Name: cname, InitialNodeCount: 1,
		MasterAuth: &containerpb.MasterAuth{ClientCertificateConfig: &containerpb.ClientCertificateConfig{IssueClientCertificate: true}}}})
	if err != nil {
		t.Fatalf("CreateCluster: %v", err)
	}
	gkeWait(t, cg, h.Project(), zone, op)
	cluster, err := cg.GetCluster(ctx, &containerpb.GetClusterRequest{Name: czone + "/clusters/" + cname})
	if err != nil {
		t.Fatal(err)
	}
	kc := gkeKubeconfig(t, cluster)

	// The cluster's controllers run first: a Service's ADD shows its
	// Service watch runs, as ingress-gce's informer runs from the
	// cluster's start.
	svc := func(name string) string {
		return `apiVersion: v1
kind: Service
metadata:
  name: ` + name + `
  annotations:
    cloud.google.com/l4-rbs: enabled
    networking.gke.io/l4lb-config: cfg
spec:
  type: LoadBalancer
  selector: {app: none}
  ports:
  - {name: t, protocol: TCP, port: 80, targetPort: 8080}
`
	}
	if out, err := kubectlRun(kc, svc("first"), time.Minute, "create", "-f", "-"); err != nil {
		t.Fatalf("kubectl create: %v\n%s", err, out)
	}
	lb5Eventually(t, "the first Service's ADD", func() string {
		out, _ := kubectlRun(kc, "", time.Minute, "get", "events", "--field-selector", "involvedObject.kind=Service,involvedObject.name=first",
			"-o", `go-template={{range .items}}{{.reason}}{{"\n"}}{{end}}`)
		return out
	}, func(s string) bool { return strings.Contains(s, "ADD") })

	// Created and changed in one go, well within the load balancer
	// loop's 3 s.
	if out, err := kubectlRun(kc, svc("evt"), time.Minute, "create", "-f", "-"); err != nil {
		t.Fatalf("kubectl create: %v\n%s", err, out)
	}
	if out, err := kubectlRun(kc, "", time.Minute, "patch", "service", "evt", "-p", `{"spec":{"externalTrafficPolicy":"Local"}}`); err != nil {
		t.Fatalf("kubectl patch: %v\n%s", err, out)
	}
	// The Events in the order the API server stored them.
	events := func() string {
		out, _ := kubectlRun(kc, "", time.Minute, "get", "events", "--field-selector", "involvedObject.kind=Service,involvedObject.name=evt",
			"-o", `go-template={{range .items}}{{.metadata.resourceVersion}} {{.type}} {{.reason}} {{.source.component}}: {{.message}}{{"\n"}}{{end}}`)
		return out
	}
	// rvOf is the resourceVersion of the first Event line match takes,
	// -1 for none.
	rvOf := func(out string, match func(string) bool) int64 {
		for _, line := range strings.Split(out, "\n") {
			if match(line) {
				var rv int64
				if _, err := fmt.Sscan(line, &rv); err == nil {
					return rv
				}
			}
		}
		return -1
	}
	has := func(s string) func(string) bool { return func(line string) bool { return strings.Contains(line, s) } }
	const add = "Normal ADD loadbalancer-controller: default/evt"
	const etp = "Normal ExternalTrafficPolicy loadbalancer-controller: Cluster -> Local"
	out := lb5Eventually(t, "the ADD and ExternalTrafficPolicy Events", events, func(s string) bool {
		return rvOf(s, has(add)) > 0 && rvOf(s, has(etp)) > 0
	})
	if a, e := rvOf(out, has(add)), rvOf(out, has(etp)); a > e {
		t.Errorf("ADD (%d) recorded after the change's Event (%d):\n%s", a, e, out)
	}
	if n := strings.Count(out, " ADD "); n != 1 {
		t.Errorf("%d ADD Events, want 1:\n%s", n, out)
	}

	if out, err := kubectlRun(kc, "", time.Minute, "annotate", "service", "evt", "networking.gke.io/l4lb-config-"); err != nil {
		t.Fatalf("kubectl annotate: %v\n%s", err, out)
	}
	const warn = "Warning L4LBConfigAnnotationRemoved loadbalancer-controller: L4LBConfig annotation has been removed"
	// The removal's Annotations Event: the annotation before, not after
	// (the controller's own annotations' Event has it on both sides).
	removal := func(line string) bool {
		before, after, ok := strings.Cut(line, " -> ")
		return ok && strings.Contains(before, "Normal Annotations loadbalancer-controller: map[") &&
			strings.Contains(before, "networking.gke.io/l4lb-config:cfg") && !strings.Contains(after, "l4lb-config")
	}
	out = lb5Eventually(t, "the L4LBConfig warning and the Annotations change", events, func(s string) bool {
		return rvOf(s, has(warn)) > 0 && rvOf(s, removal) > 0
	})
	if w, a := rvOf(out, has(warn)), rvOf(out, removal); w > a {
		t.Errorf("the warning (%d) after the Annotations change (%d):\n%s", w, a, out)
	}
}
