//go:build compat

package compat

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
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

// TestGKEServiceUserErrorQueue2587 (#2587): ingress-gce's L4 controllers
// forget a Service whose sync failed with a user error (skipUserError,
// pkg/l4/controllers/l4lbcommon.go:111-117, and the work queue's Forget,
// pkg/utils/taskqueue.go:84, kubernetes/ingress-gce v1.44.2), and sync it
// again only at its next enqueue: an update their handlers take, or the
// informer's resync. On a cluster made with the Go container client,
// backend service based external Services made, changed and read with
// client-go, their rules read with the Go compute client:
//   - the issue's case: the network tier annotation changed from Premium
//     to Standard fails the sync with the user's "address not found"
//     IPConfigurationError, once; for the next passes nothing syncs it
//     again: the Premium rule stays torn down (no Standard rule is made)
//     and the warning's count stays 1, a label change (which the handlers
//     do not take) included; an annotation change syncs it, and makes
//     the Standard rule;
//   - an empty service.beta.kubernetes.io/load-balancer-source-ranges
//     annotation, which the API server takes, is the user's
//     InvalidLoadBalancerSourceRangesAnnotationError
//     (pkg/l4/utils/sourceranges.go): recorded once, again (count 2) on an
//     annotation change that leaves it empty, then nothing more; the fix
//     (a range) syncs it, the warning's count unchanged, and it gets its
//     address and SyncLoadBalancerSuccessful.
//
// The informer's resync (10 minutes) is covered by the unit tests
// (cmd/cloudburrow/gkesyncqueue2587_test.go).
//
// covers: google.container.v1.ClusterManager/CreateCluster, google.container.v1.ClusterManager/GetCluster, compute.forwardingRules.get, compute.firewalls.get
func TestGKEServiceUserErrorQueue2587(t *testing.T) {
	h := New(t)
	opts := computeOpts(t, h) // skips without Compute Engine
	cg, _ := gkeClients(t, h)
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl is required") // gkeDeleteCluster's
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	t.Cleanup(cancel)
	const zone, region = "us-central1-c", "us-central1"
	p := h.Project()
	czone := "projects/" + p + "/locations/" + zone
	cname := fmt.Sprintf("guq-%d", time.Now().UnixNano()%1e6)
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
	fws, err := computeapi.NewFirewallsRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fws.Close() })

	svcs := kc.CoreV1().Services("default")
	mk := func(name string, ann map[string]string, port int32) {
		t.Helper()
		ann["cloud.google.com/l4-rbs"] = "enabled"
		s := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: ann}, Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeLoadBalancer,
			Selector: map[string]string{"app": "none"}, Ports: []corev1.ServicePort{{Name: "t", Protocol: corev1.ProtocolTCP, Port: port}}}}
		if _, err := svcs.Create(ctx, s, metav1.CreateOptions{}); err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
	}
	patch := func(name, p string) {
		t.Helper()
		if _, err := svcs.Patch(ctx, name, types.MergePatchType, []byte(p), metav1.PatchOptions{}); err != nil {
			t.Fatalf("patch %s %s: %v", name, p, err)
		}
	}
	// warning is the count of the Service's warning with message want, 0
	// for none; others its other warnings.
	warning := func(name, want string) (int32, []string) {
		t.Helper()
		ev, err := kc.CoreV1().Events("default").List(ctx, metav1.ListOptions{FieldSelector: "involvedObject.kind=Service,involvedObject.name=" + name})
		if err != nil {
			t.Fatalf("events of %s: %v", name, err)
		}
		var n int32
		var others []string
		for _, e := range ev.Items {
			switch {
			case e.Type != corev1.EventTypeWarning:
			case e.Reason == "SyncExternalLoadBalancerFailed" && e.Source.Component == "loadbalancer-controller" && e.Message == want:
				n += e.Count
			default:
				others = append(others, e.Reason+": "+e.Message)
			}
		}
		return n, others
	}
	normal := func(name, reason string) int32 {
		t.Helper()
		ev, err := kc.CoreV1().Events("default").List(ctx, metav1.ListOptions{FieldSelector: "involvedObject.kind=Service,involvedObject.name=" + name})
		if err != nil {
			t.Fatalf("events of %s: %v", name, err)
		}
		var n int32
		for _, e := range ev.Items {
			if e.Type == corev1.EventTypeNormal && e.Reason == reason {
				n += e.Count
			}
		}
		return n
	}
	ingress := func(name string) string {
		s, err := svcs.Get(ctx, name, metav1.GetOptions{})
		if err != nil || len(s.Status.LoadBalancer.Ingress) == 0 {
			return ""
		}
		return s.Status.LoadBalancer.Ingress[0].IP
	}
	// stays checks for d (the loop passes each 3 s) that the warning's
	// count stays want and check holds.
	stays := func(what, name, msg string, want int32, d time.Duration, check func() error) {
		t.Helper()
		for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(3 * time.Second) {
			if n, others := warning(name, msg); n != want || len(others) != 0 {
				t.Fatalf("%s: the warning's count %d (want %d), other warnings %v", what, n, want, others)
			}
			if check != nil {
				if err := check(); err != nil {
					t.Fatalf("%s: %v", what, err)
				}
			}
		}
	}
	const sourceRangesAnn = "service.beta.kubernetes.io/load-balancer-source-ranges"
	mk("tier", map[string]string{"cloud.google.com/network-tier": "Premium"}, 84)
	mk("ranges", map[string]string{sourceRangesAnn: ""}, 85)

	// The issue's case: the tier change.
	old := lb5Eventually(t, "tier's address", func() string { return ingress("tier") }, func(s string) bool { return s != "" })
	s, err := svcs.Get(ctx, "tier", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	tierRule := s.Annotations["service.kubernetes.io/tcp-forwarding-rule"]
	premium, err := frs.Get(ctx, &computepb.GetForwardingRuleRequest{Project: p, Region: region, ForwardingRule: tierRule})
	if err != nil || premium.GetNetworkTier() != "PREMIUM" {
		t.Fatalf("tier's rule %q: %v, %v; want a PREMIUM one", tierRule, premium, err)
	}
	patch("tier", `{"metadata":{"annotations":{"cloud.google.com/network-tier":"Standard"}}}`)
	tierMsg := `Error ensuring Resource for L4 External LoadBalancer, err: IP configuration error: "` + old + `" address not found. Check if the IP is valid and is reserved in your VPC.`
	lb5Eventually(t, "tier's warning", func() string { n, _ := warning("tier", tierMsg); return fmt.Sprint(n) }, func(s string) bool { return s == "1" })
	ruleGone := func() error {
		fr, err := frs.Get(ctx, &computepb.GetForwardingRuleRequest{Project: p, Region: region, ForwardingRule: tierRule})
		if computeCode(err) != 404 {
			return fmt.Errorf("tier's rule %s: %v, %v; want 404: nothing syncs the forgotten Service", tierRule, fr, err)
		}
		return nil
	}
	stays("tier after its user error", "tier", tierMsg, 1, 15*time.Second, ruleGone)
	// A label: the handlers' needsUpdate does not take it.
	patch("tier", `{"metadata":{"labels":{"example.com/l":"1"}}}`)
	stays("tier after a label change", "tier", tierMsg, 1, 9*time.Second, ruleGone)
	// An annotation change syncs it (needsUpdate): the Standard rule.
	patch("tier", `{"metadata":{"annotations":{"example.com/resync":"1"}}}`)
	std := lb5Eventually(t, "tier's Standard rule", func() string {
		fr, err := frs.Get(ctx, &computepb.GetForwardingRuleRequest{Project: p, Region: region, ForwardingRule: tierRule})
		if err != nil {
			return ""
		}
		return fr.GetNetworkTier() + " " + fr.GetIPAddress()
	}, func(s string) bool { return strings.HasPrefix(s, "STANDARD ") })
	t.Logf("tier: %s, then %s", old, std)
	if n, _ := warning("tier", tierMsg); n != 1 {
		t.Errorf("tier's warning count %d after the fix, want 1", n)
	}

	// The empty source ranges annotation.
	rangesMsg := "Error ensuring Resource for L4 External LoadBalancer, err: Service annotation " + sourceRangesAnn +
		":  is not valid. Expecting a comma-separated list of source IP ranges. For example, 10.0.0.0/24,192.168.2.0/24"
	lb5Eventually(t, "ranges' warning", func() string { n, _ := warning("ranges", rangesMsg); return fmt.Sprint(n) }, func(s string) bool { return s == "1" })
	stays("ranges after its user error", "ranges", rangesMsg, 1, 9*time.Second, nil)
	patch("ranges", `{"metadata":{"annotations":{"example.com/touch":"1"}}}`)
	lb5Eventually(t, "ranges' warning after an update", func() string { n, _ := warning("ranges", rangesMsg); return fmt.Sprint(n) }, func(s string) bool { return s == "2" })
	stays("ranges after the update's user error", "ranges", rangesMsg, 2, 9*time.Second, nil)
	if ingress("ranges") != "" || normal("ranges", "SyncLoadBalancerSuccessful") != 0 {
		t.Fatalf("ranges has an address (%q) or a success before the fix", ingress("ranges"))
	}
	// The fix.
	patch("ranges", `{"metadata":{"annotations":{"`+sourceRangesAnn+`":"10.20.0.0/16"}}}`)
	ip := lb5Eventually(t, "ranges' address after the fix", func() string { return ingress("ranges") }, func(s string) bool { return s != "" })
	lb5Eventually(t, "ranges' success", func() string { return fmt.Sprint(normal("ranges", "SyncLoadBalancerSuccessful")) }, func(s string) bool { return s != "0" })
	s, err = svcs.Get(ctx, "ranges", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	fw, err := fws.Get(ctx, &computepb.GetFirewallRequest{Project: p, Firewall: s.Annotations["service.kubernetes.io/firewall-rule"]})
	if err != nil || strings.Join(fw.GetSourceRanges(), ",") != "10.20.0.0/16" || strings.Join(fw.GetDestinationRanges(), ",") != ip {
		t.Errorf("ranges' allow rule %v, %v; want from 10.20.0.0/16 to %s", fw, err, ip)
	}
	if n, _ := warning("ranges", rangesMsg); n != 2 {
		t.Errorf("ranges' warning count %d after the fix, want 2", n)
	}
}
