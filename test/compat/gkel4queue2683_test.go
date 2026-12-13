//go:build compat

package compat

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"cloud.google.com/go/container/apiv1/containerpb"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

// TestGKEL4SyncOnlyWhenEnqueued2683 (#2683): ingress-gce's L4
// controllers' work queue forgets a Service whose sync succeeded
// (pkg/utils/taskqueue.go runInternal, kubernetes/ingress-gce v1.44.2)
// and syncs it again only when enqueued: an update their handlers take,
// or the informer's 10-minute resync. On a cluster made with the Go
// container client, a backend service based external Service made and
// changed with client-go, its forwarding rule deleted with the Go compute
// client:
//   - the deleted rule is not made again by the loop's passes (3 s apart)
//     for 15 s, a label change (which the handlers do not take)
//     included, and the Service records no new SyncLoadBalancerSuccessful
//     meanwhile;
//   - an annotation change (needsUpdate) syncs it: the rule is made
//     again, and SyncLoadBalancerSuccessful is counted once more.
//
// The resync and the retries' backoff are covered by the unit tests
// (cmd/cloudburrow/gkesyncqueue2683_test.go).
//
// covers: google.container.v1.ClusterManager/CreateCluster, google.container.v1.ClusterManager/GetCluster, compute.forwardingRules.get, compute.forwardingRules.delete
func TestGKEL4SyncOnlyWhenEnqueued2683(t *testing.T) {
	h := New(t)
	opts := computeOpts(t, h) // skips without Compute Engine
	cg, _ := gkeClients(t, h)
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl is required") // gkeDeleteCluster's
	}
	ctx, cancel := context.WithTimeout(context.Background(), 7*time.Minute)
	t.Cleanup(cancel)
	const zone, region = "us-central1-c", "us-central1"
	p := h.Project()
	czone := "projects/" + p + "/locations/" + zone
	cname := fmt.Sprintf("gq-%d", time.Now().UnixNano()%1e6)
	t.Cleanup(func() { gkeDeleteCluster(t, cg, p, zone, cname) })
	cop, err := cg.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: czone, Cluster: &containerpb.Cluster{Name: cname, InitialNodeCount: 1,
		MasterAuth: &containerpb.MasterAuth{ClientCertificateConfig: &containerpb.ClientCertificateConfig{IssueClientCertificate: true}}}})
	if err != nil {
		t.Fatalf("CreateCluster: %v", err)
	}
	gkeWait(t, cg, p, zone, cop)
	cluster, err := cg.GetCluster(ctx, &containerpb.GetClusterRequest{Name: czone + "/clusters/" + cname})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := clientcmd.BuildConfigFromFlags("", gkeKubeconfig(t, cluster))
	if err != nil {
		t.Fatal(err)
	}
	kc, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	frs, err := computeapi.NewForwardingRulesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = frs.Close() })

	svcs := kc.CoreV1().Services("default")
	s := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "queued", Annotations: map[string]string{"cloud.google.com/l4-rbs": "enabled"}},
		Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeLoadBalancer, Selector: map[string]string{"app": "none"},
			Ports: []corev1.ServicePort{{Name: "t", Protocol: corev1.ProtocolTCP, Port: 86}}}}
	if _, err := svcs.Create(ctx, s, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create: %v", err)
	}
	patch := func(p string) {
		t.Helper()
		if _, err := svcs.Patch(ctx, "queued", types.MergePatchType, []byte(p), metav1.PatchOptions{}); err != nil {
			t.Fatalf("patch %s: %v", p, err)
		}
	}
	successes := func() int32 {
		t.Helper()
		ev, err := kc.CoreV1().Events("default").List(ctx, metav1.ListOptions{FieldSelector: "involvedObject.kind=Service,involvedObject.name=queued"})
		if err != nil {
			t.Fatalf("events: %v", err)
		}
		var n int32
		for _, e := range ev.Items {
			if e.Type == corev1.EventTypeNormal && e.Reason == "SyncLoadBalancerSuccessful" && e.Source.Component == "loadbalancer-controller" {
				n += e.Count
			}
		}
		return n
	}
	rule := lb5Eventually(t, "the Service's rule", func() string {
		s, err := svcs.Get(ctx, "queued", metav1.GetOptions{})
		if err != nil || len(s.Status.LoadBalancer.Ingress) == 0 {
			return ""
		}
		return s.Annotations["service.kubernetes.io/tcp-forwarding-rule"]
	}, func(s string) bool { return s != "" })
	if _, err := frs.Get(ctx, &computepb.GetForwardingRuleRequest{Project: p, Region: region, ForwardingRule: rule}); err != nil {
		t.Fatalf("the rule %s: %v", rule, err)
	}
	// The syncs its own patches (finalizer, annotations, status) enqueue
	// settle first.
	before, _ := strconv.Atoi(lb5Eventually(t, "the first SyncLoadBalancerSuccessful", func() string { return fmt.Sprint(successes()) },
		func(s string) bool { return s != "0" }))
	for end, stop := time.Now().Add(9*time.Second), time.Now().Add(time.Minute); time.Now().Before(end); time.Sleep(3 * time.Second) {
		if n := int(successes()); n != before {
			before, end = n, time.Now().Add(9*time.Second)
		}
		if time.Now().After(stop) {
			t.Fatalf("the syncs do not settle: SyncLoadBalancerSuccessful counted %d", before)
		}
	}
	t.Logf("%s made, SyncLoadBalancerSuccessful counted %d", rule, before)

	op, err := frs.Delete(ctx, &computepb.DeleteForwardingRuleRequest{Project: p, Region: region, ForwardingRule: rule})
	if err != nil {
		t.Fatalf("delete %s: %v", rule, err)
	}
	if err := op.Wait(ctx); err != nil {
		t.Fatalf("delete %s: %v", rule, err)
	}
	gone := func(what string, d time.Duration) {
		t.Helper()
		for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(3 * time.Second) {
			fr, err := frs.Get(ctx, &computepb.GetForwardingRuleRequest{Project: p, Region: region, ForwardingRule: rule})
			if computeCode(err) != 404 {
				t.Fatalf("%s: the rule %s: %v, %v; want 404 until an enqueue", what, rule, fr, err)
			}
			if n := int(successes()); n != before {
				t.Fatalf("%s: SyncLoadBalancerSuccessful counted %d, want %d: synced without an enqueue", what, n, before)
			}
		}
	}
	gone("after its deletion", 15*time.Second)
	// A label: the handlers' needsUpdate does not take it.
	patch(`{"metadata":{"labels":{"example.com/l":"1"}}}`)
	gone("after a label change", 9*time.Second)
	// An annotation change syncs it (needsUpdate): the rule comes back.
	patch(`{"metadata":{"annotations":{"example.com/resync":"1"}}}`)
	lb5Eventually(t, "the rule made again", func() string {
		_, err := frs.Get(ctx, &computepb.GetForwardingRuleRequest{Project: p, Region: region, ForwardingRule: rule})
		return fmt.Sprint(computeCode(err))
	}, func(s string) bool { return s == "0" || s == "200" })
	lb5Eventually(t, "the update's SyncLoadBalancerSuccessful", func() string { return fmt.Sprint(successes()) },
		func(s string) bool { return s != fmt.Sprint(before) })
}
