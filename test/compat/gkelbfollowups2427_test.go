//go:build compat

package compat

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/api/iterator"
	"google.golang.org/protobuf/proto"
)

// ruleAddresses2427 are a rule's "PORT=HOST:HOSTPORT" listener entries,
// sorted.
func ruleAddresses2427(t *testing.T, computeAddr, project, rel string) []string {
	t.Helper()
	resp, err := http.Get("http://" + computeAddr + "/compute/v1/projects/" + project + "/" + rel)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var raw struct{ CloudburrowAddresses []string }
	_ = json.NewDecoder(resp.Body).Decode(&raw)
	sort.Strings(raw.CloudburrowAddresses)
	return raw.CloudburrowAddresses
}

// TestGKELoadBalancerFollowUps2427 (#2427): on a 1.35 cluster, an
// external mixed-protocol Service's split TCP and UDP rules, seen through
// the Go compute and container clients, listen on one host port for their
// shared port, as their one address takes both on Google; a change of
// the Service made with kubectl records ingress-gce's spec-change Event
// (ExternalTrafficPolicy, then Ports with its %v message); and an
// L3_DEFAULT rule made with the Go compute client, which no Service
// made, listens on the ports its network's ingress allow rule names.
//
// covers: compute.forwardingRules.insert, compute.regionBackendServices.insert, compute.firewalls.insert
func TestGKELoadBalancerFollowUps2427(t *testing.T) {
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
		t.Skipf("no 1.35 version served: %v", sc.GetValidMasterVersions())
	}
	cname := fmt.Sprintf("glb7-%d", time.Now().UnixNano()%1e6)
	t.Cleanup(func() { gkeDeleteCluster(t, cg, h.Project(), zone, cname) })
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
	kc := gkeKubeconfig(t, cluster)
	if out, err := kubectlRun(kc, gkeMixedExternal(", annotations: {cloud.google.com/l4-rbs: enabled}}\nspec:\n  type: LoadBalancer"),
		time.Minute, "apply", "--server-side", "-f", "-"); err != nil {
		t.Fatalf("kubectl apply: %v\n%s", err, out)
	}
	gkeServiceAddress(t, kc, "mix")

	fr, err := computeapi.NewForwardingRulesRESTClient(ctx, computeOpts(t, h)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { fr.Close() })
	rules := map[string]string{}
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
			rules[r.GetIPProtocol()] = r.GetName()
		}
	}
	if rules["TCP"] == "" || rules["UDP"] == "" {
		t.Fatalf("forwarding rules %v", rules)
	}
	// One host port for port 80 of both rules.
	tcpAt := ruleAddresses2427(t, addr, h.Project(), "regions/"+region+"/forwardingRules/"+rules["TCP"])
	udpAt := ruleAddresses2427(t, addr, h.Project(), "regions/"+region+"/forwardingRules/"+rules["UDP"])
	if len(tcpAt) != 1 || len(udpAt) != 1 || tcpAt[0] != udpAt[0] || !strings.HasPrefix(tcpAt[0], "80=127.0.0.1:") {
		t.Errorf("the TCP rule listens on %v, the UDP rule on %v: want one host port", tcpAt, udpAt)
	}
	hostAt := strings.TrimPrefix(tcpAt[0], "80=")
	lb5Eventually(t, "TCP at the shared host port", func() string { return lb5HostTCP(hostAt, "/hostname") }, func(s string) bool { return strings.Contains(s, "echo-") })
	lb5Eventually(t, "UDP at the shared host port", func() string { return lb5HostUDP(hostAt, "hostname") }, func(s string) bool { return strings.Contains(s, "echo-") })

	// The spec-change Events.
	events := func() string {
		out, _ := kubectlRun(kc, "", time.Minute, "get", "events", "--field-selector", "involvedObject.kind=Service,involvedObject.name=mix",
			"-o", `go-template={{range .items}}{{.type}} {{.reason}} {{.source.component}}: {{.message}}{{"\n"}}{{end}}`)
		return out
	}
	// The controller's own annotations are an update of their own, whose
	// Annotations Event comes first (l4netlbcontroller.go's needsUpdate
	// records every annotation change).
	lb5Eventually(t, "the sync and Annotations Events", events, func(s string) bool {
		return strings.Contains(s, "Normal SyncLoadBalancerSuccessful") &&
			strings.Contains(s, "Normal Annotations loadbalancer-controller: map[cloud.google.com/l4-rbs:enabled] -> map[cloud.google.com/l4-rbs:enabled service.kubernetes.io/backend-service:")
	})
	if out, err := kubectlRun(kc, "", time.Minute, "patch", "service", "mix", "-p", `{"spec":{"externalTrafficPolicy":"Local"}}`); err != nil {
		t.Fatalf("kubectl patch: %v\n%s", err, out)
	}
	lb5Eventually(t, "the ExternalTrafficPolicy Event", events, func(s string) bool {
		return strings.Contains(s, "Normal ExternalTrafficPolicy loadbalancer-controller: Cluster -> Local")
	})
	nodePorts, _ := kubectlRun(kc, "", time.Minute, "get", "service", "mix", "-o", `jsonpath={.spec.ports[0].nodePort} {.spec.ports[1].nodePort}`)
	np := strings.Fields(nodePorts)
	if len(np) != 2 {
		t.Fatalf("node ports %q", nodePorts)
	}
	if out, err := kubectlRun(kc, "", time.Minute, "patch", "service", "mix", "--type", "json", "-p",
		`[{"op":"replace","path":"/spec/ports/0/targetPort","value":8082}]`); err != nil {
		t.Fatalf("kubectl patch: %v\n%s", err, out)
	}
	wantPorts := fmt.Sprintf("Normal Ports loadbalancer-controller: [{t TCP <nil> 80 {0 8080 } %s} {u UDP <nil> 80 {0 8081 } %s}] -> [{t TCP <nil> 80 {0 8082 } %s} {u UDP <nil> 80 {0 8081 } %s}]",
		np[0], np[1], np[0], np[1])
	lb5Eventually(t, "the Ports Event", events, func(s string) bool { return strings.Contains(s, wantPorts) })

	// Two updates within one of the loop's reads each record their Event,
	// as ingress-gce's informer hands each to needsUpdate (#2438): the
	// session affinity (the API server sets its default
	// sessionAffinityConfig), then its timeout, whose Event is the
	// external controller's "old -> new " and cmp.Diff.
	for _, p := range []string{`{"spec":{"sessionAffinity":"ClientIP"}}`, `{"spec":{"sessionAffinityConfig":{"clientIP":{"timeoutSeconds":600}}}}`} {
		if out, err := kubectlRun(kc, "", time.Minute, "patch", "service", "mix", "-p", p); err != nil {
			t.Fatalf("kubectl patch: %v\n%s", err, out)
		}
	}
	affinityConfig := regexp.MustCompile(`Normal SessionAffinityConfig loadbalancer-controller: old -> new [\s\x{a0}]*&v1\.SessionAffinityConfig\{\n-[\s\x{a0}]*ClientIP: &v1\.ClientIPConfig\{TimeoutSeconds: &10800\},\n\+[\s\x{a0}]*ClientIP: &v1\.ClientIPConfig\{TimeoutSeconds: &600\},\n[\s\x{a0}]*\}`)
	lb5Eventually(t, "the SessionAffinity and SessionAffinityConfig Events of two quick updates", events, func(s string) bool {
		return strings.Contains(s, "Normal SessionAffinity loadbalancer-controller: None -> ClientIP") && affinityConfig.MatchString(s)
	})
	// A set appProtocol is a *string field, which %v prints as an address.
	if out, err := kubectlRun(kc, "", time.Minute, "patch", "service", "mix", "--type", "json", "-p",
		`[{"op":"replace","path":"/spec/ports/0/targetPort","value":8080},{"op":"add","path":"/spec/ports/0/appProtocol","value":"http"}]`); err != nil {
		t.Fatalf("kubectl patch: %v\n%s", err, out)
	}
	appPorts := regexp.MustCompile(regexp.QuoteMeta(fmt.Sprintf("Normal Ports loadbalancer-controller: [{t TCP <nil> 80 {0 8082 } %s} {u UDP <nil> 80 {0 8081 } %s}] -> [{t TCP ", np[0], np[1])) +
		`0x[0-9a-f]+` + regexp.QuoteMeta(fmt.Sprintf(" 80 {0 8080 } %s} {u UDP <nil> 80 {0 8081 } %s}]", np[0], np[1])))
	lb5Eventually(t, "the Ports Event with an appProtocol", events, func(s string) bool { return appPorts.MatchString(s) })

	// An L3_DEFAULT rule no Service made.
	hc, err := computeapi.NewRegionHealthChecksRESTClient(ctx, computeOpts(t, h)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { hc.Close() })
	bs, err := computeapi.NewRegionBackendServicesRESTClient(ctx, computeOpts(t, h)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { bs.Close() })
	fw, err := computeapi.NewFirewallsRESTClient(ctx, computeOpts(t, h)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { fw.Close() })
	sfx := fmt.Sprint(time.Now().UnixNano() % 1e6)
	wait := func(op *computeapi.Operation, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		if err := op.Wait(ctx); err != nil {
			t.Fatal(err)
		}
	}
	wait(hc.Insert(ctx, &computepb.InsertRegionHealthCheckRequest{Project: h.Project(), Region: region, HealthCheckResource: &computepb.HealthCheck{
		Name: proto.String("l3hc-" + sfx), Type: proto.String("TCP"), TcpHealthCheck: &computepb.TCPHealthCheck{Port: proto.Int32(80)}}}))
	t.Cleanup(func() {
		_, _ = hc.Delete(context.Background(), &computepb.DeleteRegionHealthCheckRequest{Project: h.Project(), Region: region, HealthCheck: "l3hc-" + sfx})
	})
	wait(bs.Insert(ctx, &computepb.InsertRegionBackendServiceRequest{Project: h.Project(), Region: region, BackendServiceResource: &computepb.BackendService{
		Name: proto.String("l3bs-" + sfx), Protocol: proto.String("UNSPECIFIED"), LoadBalancingScheme: proto.String("EXTERNAL"),
		HealthChecks: []string{"projects/" + h.Project() + "/regions/" + region + "/healthChecks/l3hc-" + sfx}}}))
	wait(fr.Insert(ctx, &computepb.InsertForwardingRuleRequest{Project: h.Project(), Region: region, ForwardingRuleResource: &computepb.ForwardingRule{
		Name: proto.String("l3fr-" + sfx), IPProtocol: proto.String("L3_DEFAULT"), AllPorts: proto.Bool(true), LoadBalancingScheme: proto.String("EXTERNAL"),
		BackendService: proto.String("projects/" + h.Project() + "/regions/" + region + "/backendServices/l3bs-" + sfx)}}))
	t.Cleanup(func() {
		if op, err := fr.Delete(context.Background(), &computepb.DeleteForwardingRuleRequest{Project: h.Project(), Region: region, ForwardingRule: "l3fr-" + sfx}); err == nil {
			_ = op.Wait(context.Background())
		}
		if op, err := bs.Delete(context.Background(), &computepb.DeleteRegionBackendServiceRequest{Project: h.Project(), Region: region, BackendService: "l3bs-" + sfx}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	l3, err := fr.Get(ctx, &computepb.GetForwardingRuleRequest{Project: h.Project(), Region: region, ForwardingRule: "l3fr-" + sfx})
	if err != nil {
		t.Fatal(err)
	}
	wait(fw.Insert(ctx, &computepb.InsertFirewallRequest{Project: h.Project(), FirewallResource: &computepb.Firewall{
		Name: proto.String("l3fw-" + sfx), Network: proto.String("global/networks/default"), DestinationRanges: []string{l3.GetIPAddress() + "/32"},
		Allowed: []*computepb.Allowed{{IPProtocol: proto.String("tcp"), Ports: []string{"7070-7071"}}, {IPProtocol: proto.String("udp"), Ports: []string{"7072"}}}}}))
	t.Cleanup(func() {
		_, _ = fw.Delete(context.Background(), &computepb.DeleteFirewallRequest{Project: h.Project(), Firewall: "l3fw-" + sfx})
	})
	got := lb5Eventually(t, "the L3_DEFAULT rule's listeners", func() string {
		return strings.Join(ruleAddresses2427(t, addr, h.Project(), "regions/"+region+"/forwardingRules/l3fr-"+sfx), " ")
	}, func(s string) bool {
		return strings.Contains(s, "7070=127.0.0.1:") && strings.Contains(s, "7071=127.0.0.1:") && strings.Contains(s, "7072=127.0.0.1:")
	})
	t.Logf("the L3_DEFAULT rule listens on %s", got)
}
