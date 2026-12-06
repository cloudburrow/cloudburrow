//go:build compat

package compat

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/container/apiv1/containerpb"
)

// TestGKEServiceSyncEventsAndWarnings2492 (#2492): on a cluster made with
// the Go container client, ingress-gce's L4 controllers' Events read
// through the Events API with kubectl:
//   - SyncLoadBalancerSuccessful on each sync, not once: a change the
//     external controller's needsUpdate takes syncs the Service again,
//     which counts the same Event again (client-go's EventCorrelator);
//   - UnexpectedlyRemovedFinalizer when an update removes the
//     controller's finalizer from a Service not being deleted
//     (l4lbcommon.go's warnL4FinalizerRemoved);
//   - ConflictingConfiguration for a Service of GKE's external class with
//     the internal type annotation (l4netlbcontroller.go's
//     shouldProcessService), which still gets an external load balancer.
//
// The 10-minute resync's syncs are left to the unit tests.
//
// covers: google.container.v1.ClusterManager/CreateCluster, google.container.v1.ClusterManager/GetCluster
func TestGKEServiceSyncEventsAndWarnings2492(t *testing.T) {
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
	cname := fmt.Sprintf("gsy-%d", time.Now().UnixNano()%1e6)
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

	const services = `apiVersion: v1
kind: Service
metadata:
  name: rbs
  annotations:
    cloud.google.com/l4-rbs: enabled
spec:
  type: LoadBalancer
  selector: {app: none}
  ports:
  - {name: t, protocol: TCP, port: 80, targetPort: 8080}
---
apiVersion: v1
kind: Service
metadata:
  name: conflict
  annotations:
    networking.gke.io/load-balancer-type: Internal
spec:
  type: LoadBalancer
  loadBalancerClass: networking.gke.io/l4-regional-external
  selector: {app: none}
  ports:
  - {name: t, protocol: TCP, port: 80, targetPort: 8080}
`
	if out, err := kubectlRun(kc, services, time.Minute, "create", "-f", "-"); err != nil {
		t.Fatalf("kubectl create: %v\n%s", err, out)
	}
	// events are a Service's Events: count, type, reason, source and
	// message, one a line.
	events := func(name string) func() string {
		return func() string {
			out, _ := kubectlRun(kc, "", time.Minute, "get", "events", "--field-selector", "involvedObject.kind=Service,involvedObject.name="+name,
				"-o", `go-template={{range .items}}{{.count}} {{.type}} {{.reason}} {{.source.component}}: {{.message}}{{"\n"}}{{end}}`)
			return out
		}
	}
	// count is the count of the Event line has, 0 for none.
	count := func(out, line string) int {
		n := 0
		for _, l := range strings.Split(out, "\n") {
			c, rest, ok := strings.Cut(l, " ")
			if ok && rest == line {
				v, _ := strconv.Atoi(c)
				n += v
			}
		}
		return n
	}
	const synced = "Normal SyncLoadBalancerSuccessful loadbalancer-controller: Successfully ensured IPv4 External LoadBalancer resources"

	// The external class with the internal type annotation: the warning,
	// and an external load balancer.
	const conflict = `Warning ConflictingConfiguration loadbalancer-controller: loadBalancerClass conflicts with networking.gke.io/load-balancer-type: "Internal" annotation. External LoadBalancer Service provisioned.`
	out := lb5Eventually(t, "the conflict's warning and sync", events("conflict"), func(s string) bool {
		return count(s, conflict) > 0 && count(s, synced) > 0
	})
	if !strings.Contains(out, "Normal ADD loadbalancer-controller: default/conflict") {
		t.Errorf("conflict's Events have no ADD:\n%s", out)
	}

	// The first syncs, until they settle: the add's, and the one after
	// the controller's own resource annotations (needsUpdate's
	// Annotations).
	out = lb5Eventually(t, "rbs's first sync", events("rbs"), func(s string) bool { return count(s, synced) > 0 })
	var before int
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(3 * time.Second) {
		n := count(events("rbs")(), synced)
		if n == before {
			break
		}
		before = n
	}
	if before < 1 {
		t.Fatalf("no SyncLoadBalancerSuccessful:\n%s", out)
	}
	// A change the controller takes: another sync, the same Event
	// counted again.
	if out, err := kubectlRun(kc, "", time.Minute, "patch", "service", "rbs", "-p", `{"spec":{"externalTrafficPolicy":"Local"}}`); err != nil {
		t.Fatalf("kubectl patch: %v\n%s", err, out)
	}
	out = lb5Eventually(t, "the change's sync", events("rbs"), func(s string) bool {
		return count(s, synced) > before && strings.Contains(s, "Normal ExternalTrafficPolicy loadbalancer-controller: Cluster -> Local")
	})
	if n := strings.Count(out, "SyncLoadBalancerSuccessful"); n != 1 {
		t.Errorf("%d SyncLoadBalancerSuccessful Events, want one counted:\n%s", n, out)
	}

	// Removing the controller's finalizer from a Service not being
	// deleted: the warning.
	if out, err := kubectlRun(kc, "", time.Minute, "patch", "service", "rbs", "--type=json",
		"-p", `[{"op":"remove","path":"/metadata/finalizers"}]`); err != nil {
		t.Fatalf("kubectl patch: %v\n%s", err, out)
	}
	const removed = "Warning UnexpectedlyRemovedFinalizer loadbalancer-controller: Finalizer gke.networking.io/l4-netlb-v2 was unexpectedly removed from the service."
	lb5Eventually(t, "the finalizer warning", events("rbs"), func(s string) bool { return count(s, removed) > 0 })
}
