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
	"google.golang.org/api/iterator"
)

// TestGKESplitMixedProtocolServiceAnnotationsAndEvents2365 (#2365, round
// 6): on a cluster of the version served below 1.36.2-gke.1498000 (from
// 1.34.1-gke.2190000), an external mixed-protocol Service
// (cloud.google.com/l4-rbs) gets ingress-gce's split form, seen through
// the Go compute client: a k8s2-tcp- and a k8s2-udp- forwarding rule on
// one address of their own ports, the address reservation released;
// kubectl shows the service.kubernetes.io/ resource annotations with
// those names and the loadbalancer-controller's ADD and
// SyncLoadBalancerSuccessful Events; this machine reaches the pods over
// TCP through the one rule and over UDP through the other; deleting the
// Service removes both rules and records DeletingLoadBalancer and
// DeletedLoadBalancer.
//
// covers: compute.forwardingRules.list, compute.addresses.get
func TestGKESplitMixedProtocolServiceAnnotationsAndEvents2365(t *testing.T) {
	h := New(t)
	addr := h.Endpoint(EnvCompute) // skips without it
	cg, _ := gkeClients(t, h)
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl is required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	t.Cleanup(cancel)
	const zone, region = "us-central1-c", "us-central1"
	czone := "projects/" + h.Project() + "/locations/" + zone
	sc, err := cg.GetServerConfig(ctx, &containerpb.GetServerConfigRequest{Name: czone})
	if err != nil {
		t.Fatal(err)
	}
	version := ""
	for _, v := range sc.GetValidMasterVersions() {
		if !gkeMinorAtLeast(v, 36) && gkeMinorAtLeast(v, 35) {
			version = v
		}
	}
	if version == "" {
		t.Skipf("no version served from 1.34.1-gke.2190000 below 1.36.2-gke.1498000: %v", sc.GetValidMasterVersions())
	}
	cname := fmt.Sprintf("glb6-%d", time.Now().UnixNano()%1e6)
	t.Cleanup(func() {
		if op, err := cg.DeleteCluster(context.Background(), &containerpb.DeleteClusterRequest{Name: czone + "/clusters/" + cname}); err == nil {
			gkeWait(t, cg, h.Project(), zone, op)
		}
	})
	op, err := cg.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: czone, Cluster: &containerpb.Cluster{Name: cname, InitialNodeCount: 1,
		InitialClusterVersion: version,
		MasterAuth:            &containerpb.MasterAuth{ClientCertificateConfig: &containerpb.ClientCertificateConfig{IssueClientCertificate: true}}}})
	if err != nil {
		t.Fatalf("CreateCluster: %v", err)
	}
	gkeWait(t, cg, h.Project(), zone, op)
	cluster, err := cg.GetCluster(ctx, &containerpb.GetClusterRequest{Name: czone + "/clusters/" + cname})
	if err != nil {
		t.Fatal(err)
	}
	if v := cluster.GetCurrentMasterVersion(); gkeMinorAtLeast(v, 36) {
		t.Fatalf("the cluster is %s, not %s", v, version)
	}
	kc := gkeKubeconfig(t, cluster)
	if out, err := kubectlRun(kc, gkeMixedExternal(", annotations: {cloud.google.com/l4-rbs: enabled}}\nspec:\n  type: LoadBalancer"),
		time.Minute, "apply", "--server-side", "-f", "-"); err != nil {
		t.Fatalf("kubectl apply: %v\n%s", err, out)
	}
	ip := gkeServiceAddress(t, kc, "mix")

	fr, err := computeapi.NewForwardingRulesRESTClient(ctx, computeOpts(t, h)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { fr.Close() })
	rules := map[string]*computepb.ForwardingRule{}
	it := fr.List(ctx, &computepb.ListForwardingRulesRequest{Project: h.Project(), Region: region})
	for {
		r, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(r.GetName(), "-default-mix-") && strings.HasPrefix(r.GetName(), "k8s2-") {
			rules[r.GetIPProtocol()] = r
		}
	}
	tcp, udp := rules["TCP"], rules["UDP"]
	if len(rules) != 2 || tcp == nil || udp == nil {
		t.Fatalf("forwarding rules %v", rules)
	}
	if !strings.HasPrefix(tcp.GetName(), "k8s2-tcp-") || !strings.HasPrefix(udp.GetName(), "k8s2-udp-") ||
		tcp.GetIPAddress() != ip || udp.GetIPAddress() != ip || !strings.HasPrefix(ip, "203.0.113.") ||
		fmt.Sprint(tcp.GetPorts()) != "[80]" || fmt.Sprint(udp.GetPorts()) != "[80]" ||
		tcp.GetLoadBalancingScheme() != "EXTERNAL" || tcp.GetBackendService() != udp.GetBackendService() {
		t.Fatalf("rules:\n%v\n%v", tcp, udp)
	}
	if !strings.Contains(tcp.GetDescription(), `"networking.gke.io/service-ip":"`+ip+`"`) {
		t.Errorf("description %q", tcp.GetDescription())
	}
	ad, err := computeapi.NewAddressesRESTClient(ctx, computeOpts(t, h)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ad.Close() })
	uid, _ := kubectlRun(kc, "", time.Minute, "get", "service", "mix", "-o", "jsonpath={.metadata.uid}")
	reserved := "a" + strings.ReplaceAll(strings.TrimSpace(uid), "-", "")
	if len(reserved) > 32 {
		reserved = reserved[:32]
	}
	if _, err := ad.Get(ctx, &computepb.GetAddressRequest{Project: h.Project(), Region: region, Address: reserved}); err == nil {
		t.Errorf("the reservation %s was not released", reserved)
	}

	// The resource annotations, with ingress-gce's keys.
	ann := lb5Eventually(t, "the resource annotations", func() string {
		out, _ := kubectlRun(kc, "", time.Minute, "get", "service", "mix", "-o",
			`go-template={{range $k, $v := .metadata.annotations}}{{$k}}={{$v}};{{end}}`)
		return out
	}, func(s string) bool { return strings.Contains(s, "service.kubernetes.io/udp-forwarding-rule=") })
	bs := tcp.GetBackendService()[strings.LastIndex(tcp.GetBackendService(), "/")+1:]
	for _, want := range []string{
		"service.kubernetes.io/tcp-forwarding-rule=" + tcp.GetName() + ";",
		"service.kubernetes.io/udp-forwarding-rule=" + udp.GetName() + ";",
		"service.kubernetes.io/backend-service=" + bs + ";",
		"service.kubernetes.io/firewall-rule=" + bs + ";",
		"service.kubernetes.io/firewall-rule-deny=" + bs + "-deny;",
		"service.kubernetes.io/healthcheck=",
		"service.kubernetes.io/firewall-rule-for-hc=",
	} {
		if !strings.Contains(ann, want) {
			t.Errorf("annotations lack %q: %s", want, ann)
		}
	}
	if strings.Contains(ann, "l3-forwarding-rule") {
		t.Errorf("an l3-forwarding-rule annotation: %s", ann)
	}
	events := func() string {
		out, _ := kubectlRun(kc, "", time.Minute, "get", "events", "--field-selector", "involvedObject.kind=Service,involvedObject.name=mix",
			"-o", `go-template={{range .items}}{{.type}} {{.reason}} {{.source.component}}: {{.message}}{{"\n"}}{{end}}`)
		return out
	}
	lb5Eventually(t, "the Service's Events", events, func(s string) bool {
		return strings.Contains(s, "Normal ADD loadbalancer-controller: default/mix") &&
			strings.Contains(s, "Normal SyncLoadBalancerSuccessful loadbalancer-controller: Successfully ensured IPv4 External LoadBalancer resources")
	})

	at := ruleAddress(t, addr, h.Project(), "regions/"+region+"/forwardingRules/"+tcp.GetName())
	uat := ruleAddress(t, addr, h.Project(), "regions/"+region+"/forwardingRules/"+udp.GetName())
	lb5Eventually(t, "TCP through the TCP rule", func() string { return lb5HostTCP(at, "/hostname") }, func(s string) bool { return strings.Contains(s, "echo-") })
	lb5Eventually(t, "UDP through the UDP rule", func() string { return lb5HostUDP(uat, "hostname") }, func(s string) bool { return strings.Contains(s, "echo-") })

	if out, err := kubectlRun(kc, "", 3*time.Minute, "delete", "service", "mix", "--wait=true"); err != nil {
		t.Fatalf("deleting the Service: %v\n%s", err, out)
	}
	for _, r := range []string{tcp.GetName(), udp.GetName()} {
		if _, err := fr.Get(ctx, &computepb.GetForwardingRuleRequest{Project: h.Project(), Region: region, ForwardingRule: r}); err == nil {
			t.Errorf("%s is still there", r)
		}
	}
	lb5Eventually(t, "the deletion Events", events, func(s string) bool {
		return strings.Contains(s, "Normal DeletingLoadBalancer loadbalancer-controller: Deleting L4 External LoadBalancer for default/mix") &&
			strings.Contains(s, "Normal DeletedLoadBalancer loadbalancer-controller: Deleted L4 External LoadBalancer")
	})
}
