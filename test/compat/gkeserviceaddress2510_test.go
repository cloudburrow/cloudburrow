//go:build compat

package compat

import (
	"context"
	"fmt"
	"net"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	pb "cloud.google.com/go/cloudquotas/apiv1/cloudquotaspb"
	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// TestGKEServiceLoadBalancerIPAndQuota2510 (#2510, #2511): on a cluster
// with GKE subsetting, made with the Go container client:
//   - an internal Service's loadBalancerIP, a free address of the
//     cluster's subnet that nobody reserved, is its forwarding rule's
//     address (read with the Go compute client); ingress-gce's address
//     manager reserves it under the rule's name for the sync and releases
//     it after (pkg/l4/address/manager.go), so no address is left;
//   - a loadBalancerIP outside the subnet cannot be reserved and is no
//     address of the user's: the controller's warning is the manager's
//     IPConfigurationError, "address not found. Check if the IP is valid
//     and is reserved in your VPC.";
//   - with the INTERNAL_FORWARDING_RULES_PER_NETWORK quota lowered by a
//     Cloud Quotas preference to the rules there are, one more internal
//     Service's rule is refused (403 QUOTA_EXCEEDED, which the Go compute
//     client also gets), and the controller records QuotaExceeded before
//     its warning (pkg/l4/resources/l4.go).
//
// covers: compute.forwardingRules.get, compute.forwardingRules.aggregatedList, compute.subnetworks.get
func TestGKEServiceLoadBalancerIPAndQuota2510(t *testing.T) {
	h := New(t)
	opts := computeOpts(t, h) // skips without Compute Engine
	cg, _ := gkeClients(t, h)
	// Cloud Quotas, on Resource Manager's port, as the gke shard's
	// LOGGING_RESOURCEMANAGER (main CI 47605371460: under RESOURCEMANAGER
	// alone, which the gke shard does not export, it ran in no shard).
	shardEndpoint(h, envLoggingResourceManager, EnvResourceManager)
	quotas, _ := cloudQuotasClients(t, h) // skips without Cloud Quotas
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl is required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	t.Cleanup(cancel)
	const zone, region = "us-central1-c", "us-central1"
	p := h.Project()
	czone := "projects/" + p + "/locations/" + zone
	n := time.Now().UnixNano() % 1e6
	cname := fmt.Sprintf("gla-%d", n)

	t.Cleanup(func() { gkeDeleteCluster(t, cg, p, zone, cname) })
	cop, err := cg.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: czone, Cluster: &containerpb.Cluster{Name: cname, InitialNodeCount: 1,
		NetworkConfig: &containerpb.NetworkConfig{EnableL4IlbSubsetting: true},
		MasterAuth:    &containerpb.MasterAuth{ClientCertificateConfig: &containerpb.ClientCertificateConfig{IssueClientCertificate: true}}}})
	if err != nil {
		t.Fatalf("CreateCluster: %v", err)
	}
	gkeWait(t, cg, p, zone, cop)
	cluster, err := cg.GetCluster(ctx, &containerpb.GetClusterRequest{Name: czone + "/clusters/" + cname})
	if err != nil {
		t.Fatal(err)
	}
	kc := gkeKubeconfig(t, cluster)
	t.Cleanup(func() {
		_, _ = kubectlRun(kc, "", 3*time.Minute, "delete", "service", "inside", "outside", "third", "--ignore-not-found", "--wait=true")
	})

	subnets, err := computeapi.NewSubnetworksRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { subnets.Close() })
	rules, err := computeapi.NewForwardingRulesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rules.Close() })
	addrs, err := computeapi.NewAddressesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { addrs.Close() })
	sn, err := subnets.Get(ctx, &computepb.GetSubnetworkRequest{Project: p, Region: region, Subnetwork: lastSeg2510(cluster.GetSubnetwork())})
	if err != nil {
		t.Fatalf("the cluster's subnet: %v", err)
	}
	_, cidr, err := net.ParseCIDR(sn.GetIpCidrRange())
	if err != nil {
		t.Fatal(err)
	}
	// A free address of the subnet: its 200th, far from the nodes'.
	base := cidr.IP.To4()
	inIP := net.IPv4(base[0], base[1], base[2]+byte(n%8), 200).String()
	if !cidr.Contains(net.ParseIP(inIP)) {
		inIP = net.IPv4(base[0], base[1], base[2], 200).String()
	}
	const outIP = "192.168.250.10"

	svc := func(name, ip string, port int) string {
		lbip := ""
		if ip != "" {
			lbip = "  loadBalancerIP: " + ip + "\n"
		}
		return "apiVersion: v1\nkind: Service\nmetadata:\n  name: " + name + "\n  annotations:\n    networking.gke.io/load-balancer-type: Internal\n" +
			"spec:\n  type: LoadBalancer\n" + lbip + "  selector: {app: none}\n  ports:\n  - {name: t, protocol: TCP, port: " + strconv.Itoa(port) + ", targetPort: 8080}\n"
	}
	events := func(name string) string {
		out, _ := kubectlRun(kc, "", time.Minute, "get", "events", "--field-selector", "involvedObject.kind=Service,involvedObject.name="+name,
			"-o", `go-template={{range .items}}{{.type}} {{.reason}} {{.source.component}}: {{.message}}{{"\n"}}{{end}}`)
		return out
	}

	// The unreserved internal address.
	if out, err := kubectlRun(kc, svc("inside", inIP, 80), time.Minute, "create", "-f", "-"); err != nil {
		t.Fatalf("kubectl create: %v\n%s", err, out)
	}
	if got := gkeServiceAddress(t, kc, "inside"); got != inIP {
		t.Fatalf("inside's address %s, want its loadBalancerIP %s", got, inIP)
	}
	frName, _ := kubectlRun(kc, "", time.Minute, "get", "service", "inside", "-o", `jsonpath={.metadata.annotations.service\.kubernetes\.io/tcp-forwarding-rule}`)
	frName = strings.TrimSpace(frName)
	fr, err := rules.Get(ctx, &computepb.GetForwardingRuleRequest{Project: p, Region: region, ForwardingRule: frName})
	if err != nil {
		t.Fatalf("inside's forwarding rule %q: %v", frName, err)
	}
	if fr.GetIPAddress() != inIP || fr.GetLoadBalancingScheme() != "INTERNAL" {
		t.Errorf("forwarding rule %s: %s %s, want INTERNAL %s", frName, fr.GetLoadBalancingScheme(), fr.GetIPAddress(), inIP)
	}
	// The manager's reservation is released: no address is named after
	// the rule.
	if _, err := addrs.Get(ctx, &computepb.GetAddressRequest{Project: p, Region: region, Address: frName}); computeCode(err) != 404 {
		t.Errorf("the address manager's reservation %s: %v, want 404 (released)", frName, err)
	}

	// An address outside the subnet.
	if out, err := kubectlRun(kc, svc("outside", outIP, 81), time.Minute, "create", "-f", "-"); err != nil {
		t.Fatalf("kubectl create: %v\n%s", err, out)
	}
	failed := `Warning SyncLoadBalancerFailed loadbalancer-controller: Error syncing load balancer: EnsureInternalLoadBalancer error: addrMgr.HoldAddress() returned error ` +
		`IP configuration error: "` + outIP + `" address not found. Check if the IP is valid and is reserved in your VPC.`
	lb5Eventually(t, "outside's warning", func() string { return events("outside") }, func(s string) bool { return strings.Contains(s, failed) })

	// The quota, lowered to the internal rules there are.
	var count int64
	it := rules.AggregatedList(ctx, &computepb.AggregatedListForwardingRulesRequest{Project: p})
	for {
		pair, err := it.Next()
		if err != nil {
			break
		}
		for _, r := range pair.Value.GetForwardingRules() {
			if r.GetLoadBalancingScheme() == "INTERNAL" && lastSeg2510(r.GetNetwork()) == lastSeg2510(fr.GetNetwork()) {
				count++
			}
		}
	}
	q := quotas["grpc"]
	ignore := []pb.QuotaSafetyCheck{pb.QuotaSafetyCheck_QUOTA_DECREASE_PERCENTAGE_TOO_HIGH, pb.QuotaSafetyCheck_QUOTA_DECREASE_BELOW_USAGE}
	const quotaID = "INTERNAL-FORWARDING-RULES-PER-NETWORK-per-project"
	pref, err := q.CreateQuotaPreference(ctx, &pb.CreateQuotaPreferenceRequest{Parent: "projects/" + p + "/locations/global",
		QuotaPreferenceId: fmt.Sprintf("ifr%d", n),
		QuotaPreference: &pb.QuotaPreference{Service: "compute.googleapis.com", QuotaId: quotaID, Dimensions: map[string]string{},
			Justification: "compat test", QuotaConfig: &pb.QuotaConfig{PreferredValue: count}}, IgnoreSafetyChecks: ignore})
	if err != nil {
		t.Fatalf("CreateQuotaPreference: %v", err)
	}
	t.Cleanup(func() {
		pref.QuotaConfig.PreferredValue = 500
		if _, err := q.UpdateQuotaPreference(context.Background(), &pb.UpdateQuotaPreferenceRequest{QuotaPreference: pref,
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"quota_config.preferred_value"}}, IgnoreSafetyChecks: ignore}); err != nil {
			t.Logf("restore the quota: %v", err)
		}
	})
	// The Go compute client gets the 403.
	_, err = rules.Insert(ctx, &computepb.InsertForwardingRuleRequest{Project: p, Region: region, ForwardingRuleResource: &computepb.ForwardingRule{
		Name: proto.String(fmt.Sprintf("gla-direct-%d", n)), LoadBalancingScheme: proto.String("INTERNAL"), BackendService: fr.BackendService,
		Network: fr.Network, Subnetwork: fr.Subnetwork, Ports: []string{"90"}, IPProtocol: proto.String("TCP")}})
	if computeCode(err) != 403 || !strings.Contains(err.Error(), "QUOTA_EXCEEDED - Quota 'INTERNAL_FORWARDING_RULES_PER_NETWORK' exceeded.  Limit: "+strconv.FormatInt(count, 10)+".0 globally.") {
		t.Errorf("an internal rule past the quota: %v, want 403 QUOTA_EXCEEDED", err)
	}
	if out, err := kubectlRun(kc, svc("third", "", 82), time.Minute, "create", "-f", "-"); err != nil {
		t.Fatalf("kubectl create: %v\n%s", err, out)
	}
	const quotaEvent = "Warning QuotaExceeded loadbalancer-controller: Quota 'INTERNAL_FORWARDING_RULES_PER_NETWORK' exceeded. Request a quota increase for the load balancer to be provisioned."
	lb5Eventually(t, "third's QuotaExceeded", func() string { return events("third") }, func(s string) bool {
		i := strings.Index(s, quotaEvent)
		return i >= 0 && strings.Contains(s[i:], "Warning SyncLoadBalancerFailed loadbalancer-controller: Error syncing load balancer: ") &&
			strings.Contains(s, "QUOTA_EXCEEDED")
	})
}

func lastSeg2510(s string) string { return s[strings.LastIndex(s, "/")+1:] }
