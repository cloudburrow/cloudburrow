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

// TestGKEServiceEventAggregationAndSpamFilter2496 (#2496): on a cluster
// made with the Go container client, the Events of ingress-gce's
// external L4 controller go through client-go's EventCorrelator
// (tools/record/events_cache.go), read through the Events API with
// kubectl:
//   - each change of an annotation records Annotations with the old and
//     new annotations (needsUpdate), so each message differs: with the
//     first, the controller's own resource annotations, nine are Events
//     of their own, and from the tenth within 600 s the EventAggregator
//     writes one "(combined from similar events): ..." Event, counted;
//   - the EventSourceObjectSpamFilter lets 25 Normal Events of the
//     controller on the Service through, then one each 300 s: the
//     SyncLoadBalancerSuccessful of the later changes' syncs are not
//     written, while a Warning, whose bucket is its own, still is.
//
// A failed sync's warning on each of its work queue's retries is left to
// the unit tests: no API error is made to fail on demand.
//
// covers: google.container.v1.ClusterManager/CreateCluster, google.container.v1.ClusterManager/GetCluster
func TestGKEServiceEventAggregationAndSpamFilter2496(t *testing.T) {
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
	cname := fmt.Sprintf("gag-%d", time.Now().UnixNano()%1e6)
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

	const service = `apiVersion: v1
kind: Service
metadata:
  name: td
  annotations:
    cloud.google.com/l4-rbs: enabled
spec:
  type: LoadBalancer
  selector: {app: none}
  ports:
  - {name: t, protocol: TCP, port: 80, targetPort: 8080}
`
	if out, err := kubectlRun(kc, service, time.Minute, "create", "-f", "-"); err != nil {
		t.Fatalf("kubectl create: %v\n%s", err, out)
	}
	events := func() string {
		out, _ := kubectlRun(kc, "", time.Minute, "get", "events", "--field-selector", "involvedObject.kind=Service,involvedObject.name=td",
			"-o", `go-template={{range .items}}{{.count}} {{.type}} {{.reason}} {{.source.component}}: {{.message}}{{"\n"}}{{end}}`)
		return out
	}
	// lines are the Event lines (count stripped) with prefix, and their
	// counts.
	lines := func(out, prefix string) (n, total int) {
		for _, l := range strings.Split(out, "\n") {
			c, rest, ok := strings.Cut(l, " ")
			if ok && strings.HasPrefix(rest, prefix) {
				v, _ := strconv.Atoi(c)
				n, total = n+1, total+v
			}
		}
		return n, total
	}
	const synced = "Normal SyncLoadBalancerSuccessful loadbalancer-controller: Successfully ensured IPv4 External LoadBalancer resources"
	lb5Eventually(t, "td's first sync", func() string { return events() }, func(s string) bool { _, c := lines(s, synced); return c > 0 })
	var before int
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(3 * time.Second) {
		_, n := lines(events(), synced)
		if n == before {
			break
		}
		before = n
	}

	// 16 changes of an annotation, each an Annotations Event and a sync:
	// more than the 25 Normal Events the spam filter lets through.
	const changes = 16
	for i := 0; i < changes; i++ {
		p := fmt.Sprintf(`{"metadata":{"annotations":{"example.com/round":"%d"}}}`, i)
		if out, err := kubectlRun(kc, "", time.Minute, "patch", "service", "td", "-p", p); err != nil {
			t.Fatalf("kubectl patch %d: %v\n%s", i, err, out)
		}
		time.Sleep(300 * time.Millisecond)
	}
	const td = "Normal Annotations loadbalancer-controller: "
	const combined = td + "(combined from similar events): "
	out := lb5Eventually(t, "the combined Annotations Event", func() string { return events() }, func(s string) bool {
		n, _ := lines(s, combined)
		return n == 1
	})
	// Settle: the loop has handled every change.
	for end, last := time.Now().Add(20*time.Second), ""; time.Now().Before(end); time.Sleep(3 * time.Second) {
		if out = events(); out == last {
			break
		}
		last = out
	}
	all, _ := lines(out, td)
	comb, combCount := lines(out, combined)
	if all-comb != 9 || comb != 1 || combCount < 1 {
		t.Errorf("%d Annotations Events of their own and %d combined (count %d), want 9 and 1:\n%s", all-comb, comb, combCount, out)
	}
	if _, n := lines(out, synced); n >= before+changes {
		t.Errorf("SyncLoadBalancerSuccessful counted %d times, want fewer than %d: the spam filter writes no more than 25 Normal Events:\n%s",
			n, before+changes, out)
	}
	normal, _ := lines(out, "Normal ")
	if normal > 25 {
		t.Errorf("%d Normal Events, want at most 25:\n%s", normal, out)
	}

	// A Warning has its own bucket: removing the controller's finalizer
	// still records UnexpectedlyRemovedFinalizer.
	if out, err := kubectlRun(kc, "", time.Minute, "patch", "service", "td", "--type=json",
		"-p", `[{"op":"remove","path":"/metadata/finalizers"}]`); err != nil {
		t.Fatalf("kubectl patch: %v\n%s", err, out)
	}
	const removed = "Warning UnexpectedlyRemovedFinalizer loadbalancer-controller: Finalizer gke.networking.io/l4-netlb-v2 was unexpectedly removed from the service."
	lb5Eventually(t, "the finalizer warning", func() string { return events() }, func(s string) bool { n, _ := lines(s, removed); return n > 0 })
}
