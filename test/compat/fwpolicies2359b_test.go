//go:build compat

package compat

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	pb "cloud.google.com/go/cloudquotas/apiv1/cloudquotaspb"
	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"cloud.google.com/go/logging/logadmin"
	resourcemanager "cloud.google.com/go/resourcemanager/apiv3"
	rmpb "cloud.google.com/go/resourcemanager/apiv3/resourcemanagerpb"
	"golang.org/x/crypto/ssh"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
)

// TestFirewallPolicyRuleFieldsThroughTheGoClient2359 drives #2359's rule
// fields with the official Go client, in a project of its own: network
// contexts (srcNetworkContext, srcNetworkType, destNetworkContext,
// srcNetworks) and Google's errors for them; INTERNAL_MANAGED_LB targets
// and theirs (not in a hierarchical policy, TCP without ports); the
// policy quotas, lowered by Cloud Quotas preferences, refusing with 413
// quotaExceeded (an address group's capacity counting in the rule's
// attributes); and a hierarchical policy's own IAM policy.
//
// covers: compute.firewallPolicies.getIamPolicy, compute.firewallPolicies.setIamPolicy, compute.firewallPolicies.testIamPermissions, compute.networkFirewallPolicies.addRule, compute.networkFirewallPolicies.getRule, compute.networkFirewallPolicies.insert, compute.firewallPolicies.addRule, google.api.cloudquotas.v1.CloudQuotas/CreateQuotaPreference
func TestFirewallPolicyRuleFieldsThroughTheGoClient2359(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvCompute) // skips without it
	rmEndpoint := h.Endpoint(EnvResourceManager)
	opts := computeOpts(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)
	sfx := time.Now().UnixNano() % 1e6
	n := func(s string) string { return fmt.Sprintf("fwf-%s-%d", s, sfx) }
	wait := func(what string) func(*computeapi.Operation, error) {
		return func(op *computeapi.Operation, err error) {
			t.Helper()
			if err == nil {
				err = op.Wait(ctx)
			}
			if err != nil {
				t.Fatalf("%s: %v", what, err)
			}
		}
	}
	fc, _, pc := foldersClientsAt(t, h, rmOptionsAt(rmEndpoint))
	fop, err := fc.CreateFolder(ctx, &rmpb.CreateFolderRequest{Folder: &rmpb.Folder{Parent: localOrg, DisplayName: folderLabel(h, "fwf-")}})
	if err != nil {
		t.Fatal(err)
	}
	folder, err := fop.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	p := v1ID(h, "fwf-")
	pop, err := pc.CreateProject(ctx, &rmpb.CreateProjectRequest{Project: &rmpb.Project{ProjectId: p, Parent: folder.GetName()}})
	if err == nil {
		_, err = waitLRO(ctx, pop)
	}
	if err != nil {
		t.Fatalf("CreateProject %s: %v", p, err)
	}
	t.Cleanup(func() {
		_, _ = pc.DeleteProject(context.Background(), &rmpb.DeleteProjectRequest{Name: "projects/" + p})
		_, _ = fc.DeleteFolder(context.Background(), &rmpb.DeleteFolderRequest{Name: folder.GetName()})
	})
	nets, _ := computeapi.NewNetworksRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = nets.Close() })
	gfp, _ := computeapi.NewNetworkFirewallPoliciesRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = gfp.Close() })
	ofp, _ := computeapi.NewFirewallPoliciesRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = ofp.Close() })
	for _, x := range []string{"net", "peer"} {
		wait("the network " + x)(nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: p, NetworkResource: &computepb.Network{
			Name: proto.String(n(x)), AutoCreateSubnetworks: proto.Bool(false)}}))
		later(t, func(c context.Context) (*computeapi.Operation, error) {
			return nets.Delete(c, &computepb.DeleteNetworkRequest{Project: p, Network: n(x)})
		})
	}
	peerRel := "projects/" + p + "/global/networks/" + n("peer")
	wait("the policy")(gfp.Insert(ctx, &computepb.InsertNetworkFirewallPolicyRequest{Project: p, FirewallPolicyResource: &computepb.FirewallPolicy{Name: proto.String(n("g"))}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return gfp.Delete(c, &computepb.DeleteNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: n("g")})
	})
	add := func(r *computepb.FirewallPolicyRule) error {
		op, err := gfp.AddRule(ctx, &computepb.AddRuleNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: n("g"), FirewallPolicyRuleResource: r})
		if err == nil {
			err = op.Wait(ctx)
		}
		return err
	}
	ctxRule := func(prio int32, dir string, m func(*computepb.FirewallPolicyRuleMatcher)) *computepb.FirewallPolicyRule {
		r := fwpRule(prio, dir, "allow", nil, "22")
		m(r.Match)
		return r
	}

	// Network contexts.
	for _, c := range []struct {
		what string
		r    *computepb.FirewallPolicyRule
		want string
	}{
		{"VPC_NETWORKS without srcNetworks", ctxRule(10, "INGRESS", func(m *computepb.FirewallPolicyRuleMatcher) {
			m.SrcIpRanges, m.SrcNetworkContext = []string{"10.0.0.0/8"}, proto.String("VPC_NETWORKS")
		}), "srcNetworks"},
		{"INTRA_VPC alone", ctxRule(10, "INGRESS", func(m *computepb.FirewallPolicyRuleMatcher) { m.SrcNetworkContext = proto.String("INTRA_VPC") }),
			"other than the network context"},
		{"a VPC_NETWORKS destination", ctxRule(10, "EGRESS", func(m *computepb.FirewallPolicyRuleMatcher) {
			m.DestIpRanges, m.DestNetworkContext = []string{"0.0.0.0/0"}, proto.String("VPC_NETWORKS")
		}), "destNetworkContext"},
		{"srcNetworks without VPC_NETWORKS", ctxRule(10, "INGRESS", func(m *computepb.FirewallPolicyRuleMatcher) {
			m.SrcIpRanges, m.SrcNetworkContext, m.SrcNetworks = []string{"10.0.0.0/8"}, proto.String("INTRA_VPC"), []string{peerRel}
		}), "srcNetworks"},
	} {
		if err := add(c.r); computeCode(err) != 400 || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want 400 naming %s", c.what, err, c.want)
		}
	}
	if err := add(ctxRule(11, "INGRESS", func(m *computepb.FirewallPolicyRuleMatcher) {
		m.SrcIpRanges, m.SrcNetworkContext, m.SrcNetworks = []string{"10.0.0.0/8"}, proto.String("VPC_NETWORKS"), []string{peerRel}
	})); err != nil {
		t.Fatal(err)
	}
	if err := add(ctxRule(12, "INGRESS", func(m *computepb.FirewallPolicyRuleMatcher) { m.SrcNetworkType = proto.String("INTERNET") })); err != nil {
		t.Fatal(err)
	}
	if err := add(ctxRule(13, "EGRESS", func(m *computepb.FirewallPolicyRuleMatcher) { m.DestNetworkContext = proto.String("NON_INTERNET") })); err != nil {
		t.Fatal(err)
	}
	get := func(prio int32) *computepb.FirewallPolicyRule {
		r, err := gfp.GetRule(ctx, &computepb.GetRuleNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: n("g"), Priority: proto.Int32(prio)})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	if r := get(11); r.GetMatch().GetSrcNetworkContext() != "VPC_NETWORKS" || len(r.GetMatch().GetSrcNetworks()) != 1 || r.GetRuleTupleCount() != 3 {
		t.Errorf("the VPC_NETWORKS rule: %v", r)
	}
	if r := get(12); r.GetMatch().GetSrcNetworkType() != "INTERNET" {
		t.Errorf("the srcNetworkType rule: %v", r)
	}
	if r := get(13); r.GetMatch().GetDestNetworkContext() != "NON_INTERNET" {
		t.Errorf("the destNetworkContext rule: %v", r)
	}

	// INTERNAL_MANAGED_LB targets.
	lb := fwpRule(20, "INGRESS", "deny", []string{"10.1.0.0/16"})
	lb.Match.Layer4Configs[0].Ports = nil
	lb.TargetType = proto.String("INTERNAL_MANAGED_LB")
	if err := add(lb); err != nil {
		t.Fatal(err)
	}
	if r := get(20); r.GetTargetType() != "INTERNAL_MANAGED_LB" {
		t.Errorf("the INTERNAL_MANAGED_LB rule: %v", r)
	}
	withPorts := fwpRule(21, "INGRESS", "deny", []string{"10.1.0.0/16"}, "80")
	withPorts.TargetType = proto.String("INTERNAL_MANAGED_LB")
	if err := add(withPorts); computeCode(err) != 400 {
		t.Errorf("an INTERNAL_MANAGED_LB rule with ports: %v", err)
	}
	withRule := fwpRule(22, "INGRESS", "deny", []string{"10.1.0.0/16"})
	withRule.Match.Layer4Configs[0].Ports = nil
	withRule.TargetType = proto.String("INTERNAL_MANAGED_LB")
	withRule.TargetForwardingRules = []string{"projects/" + p + "/regions/us-central1/forwardingRules/" + n("none")}
	if err := add(withRule); computeCode(err) != 404 {
		t.Errorf("a missing target forwarding rule: %v", err)
	}
	wait("the hierarchical policy")(ofp.Insert(ctx, &computepb.InsertFirewallPolicyRequest{ParentId: proto.String(folder.GetName()),
		FirewallPolicyResource: &computepb.FirewallPolicy{ShortName: proto.String(n("h"))}}))
	hp, err := ofp.List(ctx, &computepb.ListFirewallPoliciesRequest{ParentId: proto.String(folder.GetName())}).Next()
	if err != nil {
		t.Fatal(err)
	}
	hid := hp.GetName()
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return ofp.Delete(c, &computepb.DeleteFirewallPolicyRequest{FirewallPolicy: hid})
	})
	if _, err := ofp.AddRule(ctx, &computepb.AddRuleFirewallPolicyRequest{FirewallPolicy: hid, FirewallPolicyRuleResource: lb}); computeCode(err) != 400 {
		t.Errorf("an INTERNAL_MANAGED_LB rule in a hierarchical policy: %v", err)
	}

	// The hierarchical policy's own IAM policy.
	ip, err := ofp.SetIamPolicy(ctx, &computepb.SetIamPolicyFirewallPolicyRequest{Resource: hid,
		GlobalOrganizationSetPolicyRequestResource: &computepb.GlobalOrganizationSetPolicyRequest{Policy: &computepb.Policy{
			Bindings: []*computepb.Binding{{Role: proto.String("roles/compute.orgFirewallPolicyUser"), Members: []string{"user:fw@example.com"}}}}}})
	if err != nil {
		t.Fatalf("setIamPolicy: %v", err)
	}
	if got, err := ofp.GetIamPolicy(ctx, &computepb.GetIamPolicyFirewallPolicyRequest{Resource: hid}); err != nil || got.GetEtag() != ip.GetEtag() ||
		len(got.GetBindings()) != 1 || got.GetBindings()[0].GetMembers()[0] != "user:fw@example.com" {
		t.Errorf("getIamPolicy: %v, %v", got, err)
	}
	if tp, err := ofp.TestIamPermissions(ctx, &computepb.TestIamPermissionsFirewallPolicyRequest{Resource: hid,
		TestPermissionsRequestResource: &computepb.TestPermissionsRequest{Permissions: []string{"compute.firewallPolicies.get"}}}); err != nil || len(tp.GetPermissions()) != 1 {
		t.Errorf("testIamPermissions: %v, %v", tp, err)
	}

	// The quotas, lowered by preferences.
	quotas, _ := cloudQuotasClients(t, h)
	q := quotas["grpc"]
	ignore := []pb.QuotaSafetyCheck{pb.QuotaSafetyCheck_QUOTA_DECREASE_PERCENTAGE_TOO_HIGH, pb.QuotaSafetyCheck_QUOTA_DECREASE_BELOW_USAGE}
	prefer := func(id string, v int64) {
		t.Helper()
		if _, err := q.CreateQuotaPreference(ctx, &pb.CreateQuotaPreferenceRequest{Parent: "projects/" + p + "/locations/global",
			QuotaPreferenceId: strings.ToLower(id[:20]) + strconv.FormatInt(sfx, 10),
			QuotaPreference: &pb.QuotaPreference{Service: "compute.googleapis.com", QuotaId: id, Dimensions: map[string]string{},
				Justification: "compat test", QuotaConfig: &pb.QuotaConfig{PreferredValue: v}}, IgnoreSafetyChecks: ignore}); err != nil {
			t.Fatalf("CreateQuotaPreference %s: %v", id, err)
		}
	}
	g, _ := gfp.Get(ctx, &computepb.GetNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: n("g")})
	prefer("RULE-ATTRIBUTES-PER-GLOBAL-NETWORK-FIREWALL-POLICY-per-project", int64(g.GetRuleTupleCount())+5)
	many := fwpRule(30, "INGRESS", "allow", []string{"10.2.0.0/24", "10.2.1.0/24", "10.2.2.0/24", "10.2.3.0/24", "10.2.4.0/24"}, "22")
	if err := add(many); computeCode(err) != 413 || !strings.Contains(err.Error(), "RULE_ATTRIBUTES_PER_GLOBAL_NETWORK_FIREWALL_POLICY") {
		t.Errorf("a rule past the attribute quota: %v, want 413 quotaExceeded", err)
	}
	if err := add(fwpRule(31, "INGRESS", "allow", []string{"10.3.0.0/24"}, "22")); err != nil {
		t.Errorf("a rule within the attribute quota: %v", err)
	}
	prefer("NETWORK-FIREWALL-POLICIES-per-project", 1)
	if _, err := gfp.Insert(ctx, &computepb.InsertNetworkFirewallPolicyRequest{Project: p, FirewallPolicyResource: &computepb.FirewallPolicy{Name: proto.String(n("g2"))}}); computeCode(err) != 413 ||
		!strings.Contains(err.Error(), "NETWORK_FIREWALL_POLICIES") {
		t.Errorf("a policy past the policy quota: %v, want 413 quotaExceeded", err)
	}
}

// TestFirewallPolicyContextsTagsLogsAndLBOnVMs2359 runs three VMs: srv and
// cli on one network and peer on a network peered with it, with an
// internal Application Load Balancer on the first, and checks each guest's
// firewall and the relay enforce #2359's rule fields (VM traffic):
//   - a VPC_NETWORKS source context of the peer network admits peer's
//     connection to srv:9001 and not cli's; an INTRA_VPC one admits cli's
//     to srv:9002 and not peer's;
//   - an organization secure tag on peer is a source on srv's network
//     (srv:9003), a peered network's VM;
//   - a NON_INTERNET destination context denies cli's egress to srv:9004;
//   - the logged allow of 9002 and deny of 9004 write Cloud Logging
//     entries in the firewall policy log format (rule_details.reference
//     network:NET/firewallPolicy:ID), ALLOWED and DENIED;
//   - an INTERNAL_MANAGED_LB rule on the load balancer's forwarding rule
//     denies cli's requests to it and not srv's, and logs the denial.
//
// covers: compute.networks.addPeering, compute.networkFirewallPolicies.addRule, google.logging.v2.LoggingServiceV2/ListLogEntries
func TestFirewallPolicyContextsTagsLogsAndLBOnVMs2359(t *testing.T) {
	h := New(t)
	addr := h.Endpoint(EnvCompute) // skips without it
	rmEndpoint := h.Endpoint(EnvResourceManager)
	logAddr := h.Endpoint(EnvLogging)
	opts := computeOpts(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	t.Cleanup(cancel)
	p := h.Project()
	const zone, region = "us-central1-a", "us-central1"
	sfx := time.Now().UnixNano() % 1e6
	n := func(s string) string { return fmt.Sprintf("fwc-%s-%d", s, sfx) }
	start := time.Now()
	wait := func(what string) func(*computeapi.Operation, error) {
		return func(op *computeapi.Operation, err error) {
			t.Helper()
			if err == nil {
				err = op.Wait(ctx)
			}
			if err != nil {
				t.Fatalf("%s: %v", what, err)
			}
		}
	}
	nets, _ := computeapi.NewNetworksRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = nets.Close() })
	subs, _ := computeapi.NewSubnetworksRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = subs.Close() })
	insts, _ := computeapi.NewInstancesRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = insts.Close() })
	gfp, _ := computeapi.NewNetworkFirewallPoliciesRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = gfp.Close() })

	// The networks, peered, and their subnets (with the first's
	// proxy-only subnet).
	netRel := func(x string) string { return "projects/" + p + "/global/networks/" + n(x) }
	subRel := func(x string) string { return "projects/" + p + "/regions/" + region + "/subnetworks/" + n(x) }
	for _, x := range []string{"a", "b"} {
		wait("the network " + x)(nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: p, NetworkResource: &computepb.Network{
			Name: proto.String(n(x)), AutoCreateSubnetworks: proto.Bool(false)}}))
		later(t, func(c context.Context) (*computeapi.Operation, error) {
			return nets.Delete(c, &computepb.DeleteNetworkRequest{Project: p, Network: n(x)})
		})
	}
	for _, sn := range []*computepb.Subnetwork{
		{Name: proto.String(n("sa")), IpCidrRange: proto.String("10.71.0.0/24"), Network: proto.String(netRel("a"))},
		{Name: proto.String(n("sb")), IpCidrRange: proto.String("10.72.0.0/24"), Network: proto.String(netRel("b"))},
		{Name: proto.String(n("proxy")), IpCidrRange: proto.String("10.73.0.0/23"), Network: proto.String(netRel("a")),
			Purpose: proto.String("REGIONAL_MANAGED_PROXY"), Role: proto.String("ACTIVE")},
	} {
		wait("the subnetwork " + sn.GetName())(subs.Insert(ctx, &computepb.InsertSubnetworkRequest{Project: p, Region: region, SubnetworkResource: sn}))
		name := sn.GetName()
		later(t, func(c context.Context) (*computeapi.Operation, error) {
			return subs.Delete(c, &computepb.DeleteSubnetworkRequest{Project: p, Region: region, Subnetwork: name})
		})
	}
	for _, pr := range [][2]string{{"a", "b"}, {"b", "a"}} {
		wait("the peering " + pr[0])(nets.AddPeering(ctx, &computepb.AddPeeringNetworkRequest{Project: p, Network: n(pr[0]),
			NetworksAddPeeringRequestResource: &computepb.NetworksAddPeeringRequest{NetworkPeering: &computepb.NetworkPeering{
				Name: proto.String(n("to-" + pr[1])), Network: proto.String(netRel(pr[1])), ExchangeSubnetRoutes: proto.Bool(true)}}}))
		later(t, func(c context.Context) (*computeapi.Operation, error) {
			return nets.RemovePeering(c, &computepb.RemovePeeringNetworkRequest{Project: p, Network: n(pr[0]),
				NetworksRemovePeeringRequestResource: &computepb.NetworksRemovePeeringRequest{Name: proto.String(n("to-" + pr[1]))}})
		})
	}

	// The internal Application Load Balancer, to an origin on this host.
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "origin "+r.URL.Path) }))
	t.Cleanup(origin.Close)
	oHost, oPortS, _ := net.SplitHostPort(origin.Listener.Addr().String())
	oPort, _ := strconv.Atoi(oPortS)
	negs, _ := computeapi.NewNetworkEndpointGroupsRESTClient(ctx, opts...)
	rhcs, _ := computeapi.NewRegionHealthChecksRESTClient(ctx, opts...)
	rbss, _ := computeapi.NewRegionBackendServicesRESTClient(ctx, opts...)
	rums, _ := computeapi.NewRegionUrlMapsRESTClient(ctx, opts...)
	rthps, _ := computeapi.NewRegionTargetHttpProxiesRESTClient(ctx, opts...)
	frs, _ := computeapi.NewForwardingRulesRESTClient(ctx, opts...)
	t.Cleanup(func() {
		_ = negs.Close()
		_ = rhcs.Close()
		_ = rbss.Close()
		_ = rums.Close()
		_ = rthps.Close()
		_ = frs.Close()
	})
	wait("the hybrid NEG")(negs.Insert(ctx, &computepb.InsertNetworkEndpointGroupRequest{Project: p, Zone: zone,
		NetworkEndpointGroupResource: &computepb.NetworkEndpointGroup{Name: proto.String(n("neg")),
			NetworkEndpointType: proto.String("NON_GCP_PRIVATE_IP_PORT"), Network: proto.String(netRel("a")), DefaultPort: proto.Int32(int32(oPort))}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return negs.Delete(c, &computepb.DeleteNetworkEndpointGroupRequest{Project: p, Zone: zone, NetworkEndpointGroup: n("neg")})
	})
	wait("the origin's endpoint")(negs.AttachNetworkEndpoints(ctx, &computepb.AttachNetworkEndpointsNetworkEndpointGroupRequest{Project: p, Zone: zone,
		NetworkEndpointGroup: n("neg"), NetworkEndpointGroupsAttachEndpointsRequestResource: &computepb.NetworkEndpointGroupsAttachEndpointsRequest{
			NetworkEndpoints: []*computepb.NetworkEndpoint{{IpAddress: proto.String(oHost), Port: proto.Int32(int32(oPort))}}}}))
	wait("the health check")(rhcs.Insert(ctx, &computepb.InsertRegionHealthCheckRequest{Project: p, Region: region, HealthCheckResource: &computepb.HealthCheck{
		Name: proto.String(n("hc")), Type: proto.String("HTTP"), CheckIntervalSec: proto.Int32(2), TimeoutSec: proto.Int32(2),
		HttpHealthCheck: &computepb.HTTPHealthCheck{PortSpecification: proto.String("USE_SERVING_PORT"), RequestPath: proto.String("/healthz")}}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return rhcs.Delete(c, &computepb.DeleteRegionHealthCheckRequest{Project: p, Region: region, HealthCheck: n("hc")})
	})
	wait("the backend service")(rbss.Insert(ctx, &computepb.InsertRegionBackendServiceRequest{Project: p, Region: region, BackendServiceResource: &computepb.BackendService{
		Name: proto.String(n("bs")), Protocol: proto.String("HTTP"), LoadBalancingScheme: proto.String("INTERNAL_MANAGED"),
		HealthChecks: []string{"regions/" + region + "/healthChecks/" + n("hc")},
		Backends: []*computepb.Backend{{Group: proto.String("zones/" + zone + "/networkEndpointGroups/" + n("neg")),
			BalancingMode: proto.String("RATE"), MaxRatePerEndpoint: proto.Float32(100)}}}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return rbss.Delete(c, &computepb.DeleteRegionBackendServiceRequest{Project: p, Region: region, BackendService: n("bs")})
	})
	wait("the URL map")(rums.Insert(ctx, &computepb.InsertRegionUrlMapRequest{Project: p, Region: region, UrlMapResource: &computepb.UrlMap{
		Name: proto.String(n("map")), DefaultService: proto.String("regions/" + region + "/backendServices/" + n("bs"))}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return rums.Delete(c, &computepb.DeleteRegionUrlMapRequest{Project: p, Region: region, UrlMap: n("map")})
	})
	wait("the target HTTP proxy")(rthps.Insert(ctx, &computepb.InsertRegionTargetHttpProxyRequest{Project: p, Region: region, TargetHttpProxyResource: &computepb.TargetHttpProxy{
		Name: proto.String(n("proxy")), UrlMap: proto.String("regions/" + region + "/urlMaps/" + n("map"))}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return rthps.Delete(c, &computepb.DeleteRegionTargetHttpProxyRequest{Project: p, Region: region, TargetHttpProxy: n("proxy")})
	})
	wait("the forwarding rule")(frs.Insert(ctx, &computepb.InsertForwardingRuleRequest{Project: p, Region: region, ForwardingRuleResource: &computepb.ForwardingRule{
		Name: proto.String(n("rule")), LoadBalancingScheme: proto.String("INTERNAL_MANAGED"), IPProtocol: proto.String("TCP"), PortRange: proto.String("80"),
		Network: proto.String(netRel("a")), Subnetwork: proto.String(subRel("sa")), Target: proto.String("regions/" + region + "/targetHttpProxies/" + n("proxy"))}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return frs.Delete(c, &computepb.DeleteForwardingRuleRequest{Project: p, Region: region, ForwardingRule: n("rule")})
	})
	fr, err := frs.Get(ctx, &computepb.GetForwardingRuleRequest{Project: p, Region: region, ForwardingRule: n("rule")})
	if err != nil {
		t.Fatal(err)
	}
	vip := fr.GetIPAddress()
	frRel := "projects/" + p + "/regions/" + region + "/forwardingRules/" + n("rule")

	// The organization's secure tag, which peer carries.
	keys, err := resourcemanager.NewTagKeysClient(ctx, rmOptionsAt(rmEndpoint)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = keys.Close() })
	values, _ := resourcemanager.NewTagValuesClient(ctx, rmOptionsAt(rmEndpoint)...)
	t.Cleanup(func() { _ = values.Close() })
	bindings, _ := resourcemanager.NewTagBindingsClient(ctx, rmOptionsAt(rmEndpoint)...)
	t.Cleanup(func() { _ = bindings.Close() })
	kop, err := keys.CreateTagKey(ctx, &rmpb.CreateTagKeyRequest{TagKey: &rmpb.TagKey{Parent: localOrg, ShortName: n("peer"),
		Purpose: rmpb.Purpose_GCE_FIREWALL, PurposeData: map[string]string{"organization": "auto"}}})
	if err != nil {
		t.Fatal(err)
	}
	key, err := kop.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	vop, err := values.CreateTagValue(ctx, &rmpb.CreateTagValueRequest{TagValue: &rmpb.TagValue{Parent: key.GetName(), ShortName: "peer"}})
	if err != nil {
		t.Fatal(err)
	}
	tag, err := vop.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// The global policy on the first network.
	wait("the policy")(gfp.Insert(ctx, &computepb.InsertNetworkFirewallPolicyRequest{Project: p, FirewallPolicyResource: &computepb.FirewallPolicy{Name: proto.String(n("g"))}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return gfp.Delete(c, &computepb.DeleteNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: n("g")})
	})
	vpcNets := fwpRule(100, "INGRESS", "allow", []string{"10.0.0.0/8"}, "9001")
	vpcNets.Match.SrcNetworkContext, vpcNets.Match.SrcNetworks = proto.String("VPC_NETWORKS"), []string{netRel("b")}
	intra := fwpRule(101, "INGRESS", "allow", []string{"10.0.0.0/8"}, "9002")
	intra.Match.SrcNetworkContext, intra.EnableLogging = proto.String("INTRA_VPC"), proto.Bool(true)
	tagged := fwpRule(102, "INGRESS", "allow", nil, "9003")
	tagged.Match.SrcSecureTags = []*computepb.FirewallPolicyRuleSecureTag{{Name: proto.String(tag.GetName())}}
	egress := fwpRule(104, "EGRESS", "deny", nil, "9004")
	egress.Match.DestNetworkContext, egress.EnableLogging = proto.String("NON_INTERNET"), proto.Bool(true)
	for _, r := range []*computepb.FirewallPolicyRule{vpcNets, intra, tagged, fwpRule(103, "INGRESS", "allow", []string{"10.0.0.0/8"}, "9004"), egress} {
		wait(fmt.Sprintf("the rule %d", r.GetPriority()))(gfp.AddRule(ctx, &computepb.AddRuleNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: n("g"), FirewallPolicyRuleResource: r}))
	}
	wait("the association")(gfp.AddAssociation(ctx, &computepb.AddAssociationNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: n("g"),
		FirewallPolicyAssociationResource: &computepb.FirewallPolicyAssociation{Name: proto.String("a"), AttachmentTarget: proto.String(netRel("a"))}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return gfp.RemoveAssociation(c, &computepb.RemoveAssociationNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: n("g"), Name: proto.String("a")})
	})
	pol, err := gfp.Get(ctx, &computepb.GetNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: n("g")})
	if err != nil {
		t.Fatal(err)
	}

	// The VMs: srv listens on 9001 to 9004.
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	sshPub, _ := ssh.NewPublicKey(pub)
	signer, _ := ssh.NewSignerFromKey(priv)
	keyLine := "tester:" + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub))) + " tester"
	ports := []string{"9001", "9002", "9003", "9004"}
	script := "#!/bin/bash\nfor p in " + strings.Join(ports, " ") + "; do systemd-run --unit=listen-$p nc -lk $p; done\n"
	vms := map[string]string{n("srv"): "sa", n("cli"): "sa", n("peer"): "sb"}
	t.Cleanup(func() {
		var wg sync.WaitGroup
		for v := range vms {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if op, err := insts.Delete(context.Background(), &computepb.DeleteInstanceRequest{Project: p, Zone: zone, Instance: v}); err == nil {
					_ = op.Wait(context.Background())
				}
			}()
		}
		wg.Wait()
	})
	var wg sync.WaitGroup
	for v, sub := range vms {
		wg.Add(1)
		go func() {
			defer wg.Done()
			o, err := insts.Insert(ctx, &computepb.InsertInstanceRequest{Project: p, Zone: zone, InstanceResource: &computepb.Instance{
				Name:        proto.String(v),
				MachineType: proto.String("zones/" + zone + "/machineTypes/e2-small"),
				Disks: []*computepb.AttachedDisk{{Boot: proto.Bool(true), AutoDelete: proto.Bool(true),
					InitializeParams: &computepb.AttachedDiskInitializeParams{SourceImage: proto.String("projects/debian-cloud/global/images/family/debian-12")}}},
				NetworkInterfaces: []*computepb.NetworkInterface{{Subnetwork: proto.String(subRel(sub))}},
				Metadata: &computepb.Metadata{Items: []*computepb.Items{{Key: proto.String("startup-script"), Value: proto.String(script)},
					{Key: proto.String("ssh-keys"), Value: proto.String(keyLine)}}},
			}})
			if err == nil {
				err = o.Wait(ctx)
			}
			if err != nil {
				t.Errorf("the instance %s: %v", v, err)
			}
		}()
	}
	wg.Wait()
	if t.Failed() {
		t.FailNow()
	}
	srv, cli, peer := n("srv"), n("cli"), n("peer")
	ip := map[string]string{}
	for v := range vms {
		in, err := insts.Get(ctx, &computepb.GetInstanceRequest{Project: p, Zone: zone, Instance: v})
		if err != nil {
			t.Fatal(err)
		}
		ip[v] = in.GetNetworkInterfaces()[0].GetNetworkIP()
		if v != peer {
			continue
		}
		bop, err := bindings.CreateTagBinding(ctx, &rmpb.CreateTagBindingRequest{TagBinding: &rmpb.TagBinding{
			Parent: "//compute.googleapis.com/projects/" + p + "/zones/" + zone + "/instances/" + strconv.FormatUint(in.GetId(), 10), TagValue: tag.GetName()}})
		if err != nil {
			t.Fatal(err)
		}
		b, err := bop.Wait(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if o, err := bindings.DeleteTagBinding(context.Background(), &rmpb.DeleteTagBindingRequest{Name: b.GetName()}); err == nil {
				_ = o.Wait(context.Background())
			}
		})
	}
	// The load balancer's rule, now that cli's address is known.
	lbRule := fwpRule(110, "INGRESS", "deny", []string{ip[cli] + "/32"})
	lbRule.Match.Layer4Configs[0].Ports = nil
	lbRule.TargetType, lbRule.TargetForwardingRules, lbRule.EnableLogging = proto.String("INTERNAL_MANAGED_LB"), []string{frRel}, proto.Bool(true)
	wait("the load balancer's rule")(gfp.AddRule(ctx, &computepb.AddRuleNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: n("g"), FirewallPolicyRuleResource: lbRule}))

	run := func(vm, cmd string) string {
		t.Helper()
		sshAddr := vmSSHAddress(t, addr, p, zone, vm)
		var out string
		deadline := time.Now().Add(3 * time.Minute)
		for {
			c, err := ssh.Dial("tcp", sshAddr, &ssh.ClientConfig{User: "tester", Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)},
				HostKeyCallback: ssh.InsecureIgnoreHostKey(), Timeout: 10 * time.Second})
			if err == nil {
				s, err2 := c.NewSession()
				if err2 == nil {
					b, err3 := s.CombinedOutput(cmd)
					out, err = string(b), err3
				} else {
					err = err2
				}
				c.Close()
				if err == nil {
					return out
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("ssh %s %q: %v: %s", vm, cmd, err, out)
			}
			time.Sleep(2 * time.Second)
		}
	}
	deadline := time.Now().Add(3 * time.Minute)
	for {
		out := run(srv, "ss -ltn")
		missing := ""
		for _, port := range ports {
			if !strings.Contains(out, ":"+port+" ") {
				missing += " " + port
			}
		}
		if missing == "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("srv never listened on%s: %s", missing, out)
		}
		time.Sleep(3 * time.Second)
	}
	probe := func(from, port string) bool {
		t.Helper()
		return strings.Contains(run(from, "nc -z -w 3 "+ip[srv]+" "+port+" && echo OPEN || echo CLOSED"), "OPEN")
	}
	eventually := func(what, from, port string, want bool) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Minute)
		for probe(from, port) != want {
			if time.Now().After(deadline) {
				t.Fatalf("%s: %s -> srv:%s open=%v, want %v\nsrv:\n%s\n%s:\n%s", what, from, port, !want, want, run(srv, "sudo nft list ruleset"), from, run(from, "sudo nft list ruleset"))
			}
			time.Sleep(3 * time.Second)
		}
	}
	eventually("the peer's VPC_NETWORKS source", peer, "9001", true)
	eventually("the peered network's VM's organization tag (the guests read tag bindings as they are made)", peer, "9003", true)
	for _, c := range []struct {
		what string
		from string
		port string
		open bool
	}{
		{"cli is not of the VPC_NETWORKS source's network", cli, "9001", false},
		{"INTRA_VPC admits cli", cli, "9002", true},
		{"INTRA_VPC refuses the peer", peer, "9002", false},
		{"cli has not the peer's tag", cli, "9003", false},
		{"the NON_INTERNET egress deny", cli, "9004", false},
		{"the peer's egress has no such deny", peer, "9004", true},
	} {
		if got := probe(c.from, c.port); got != c.open {
			t.Errorf("%s: %s -> srv:%s open=%v, want %v", c.what, c.from, c.port, got, c.open)
		}
	}

	// The load balancer: srv through, cli denied at the proxy.
	curl := func(vm string) string {
		return run(vm, "curl -s -m 10 -o /dev/null -w '%{http_code}' http://"+vip+"/x || true")
	}
	deadline = time.Now().Add(2 * time.Minute)
	for strings.TrimSpace(curl(srv)) != "200" {
		if time.Now().After(deadline) {
			t.Fatalf("srv never reached the load balancer: %s", curl(srv))
		}
		time.Sleep(3 * time.Second)
	}
	if got := strings.TrimSpace(curl(cli)); got == "200" {
		t.Errorf("cli reached the load balancer its INTERNAL_MANAGED_LB rule denies: %s", got)
	}

	// The logs.
	ac, err := logadmin.NewClient(ctx, "projects/"+p, option.WithEndpoint(logAddr), option.WithoutAuthentication(), instanceGRPC(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ac.Close() })
	ref := "network:" + n("a") + "/firewallPolicy:" + strconv.FormatUint(pol.GetId(), 10)
	read := func(prio int, disposition string) []map[string]any {
		filter := `logName = "projects/` + p + `/logs/compute.googleapis.com%2Ffirewall" AND resource.type = "gce_subnetwork" AND ` +
			`jsonPayload.rule_details.reference = "` + ref + `" AND jsonPayload.rule_details.priority = ` + strconv.Itoa(prio) +
			` AND jsonPayload.disposition = "` + disposition + `" AND timestamp >= "` + start.Add(-time.Minute).UTC().Format(time.RFC3339) + `"`
		var out []map[string]any
		it := ac.Entries(ctx, logadmin.Filter(filter))
		for {
			e, err := it.Next()
			if err == iterator.Done {
				return out
			}
			if err != nil {
				t.Fatalf("the firewall log: %v", err)
			}
			switch v := e.Payload.(type) {
			case map[string]any:
				out = append(out, v)
			case *structpb.Struct:
				out = append(out, v.AsMap())
			}
		}
	}
	for _, c := range []struct {
		prio        int
		disposition string
		src, dst    string
	}{
		{101, "ALLOWED", ip[cli], ip[srv]},
		{104, "DENIED", ip[cli], ip[srv]},
		{110, "DENIED", ip[cli], vip},
	} {
		var got []map[string]any
		deadline := time.Now().Add(time.Minute)
		for got = read(c.prio, c.disposition); len(got) == 0 && time.Now().Before(deadline); got = read(c.prio, c.disposition) {
			time.Sleep(3 * time.Second)
		}
		if len(got) == 0 {
			t.Errorf("no %s entry of the rule %d (%s)", c.disposition, c.prio, ref)
			continue
		}
		e := got[0]
		conn, _ := e["connection"].(map[string]any)
		rd, _ := e["rule_details"].(map[string]any)
		if conn["src_ip"] != c.src || conn["dest_ip"] != c.dst || rd["action"] == nil || rd["direction"] == nil {
			t.Errorf("the rule %d's entry: %v", c.prio, e)
		}
	}
	if got := read(101, "ALLOWED"); len(got) > 0 {
		if rd, _ := got[0]["rule_details"].(map[string]any); rd["source_network_context"] != "INTRA_VPC" {
			t.Errorf("the INTRA_VPC rule's rule_details: %v", rd)
		}
	}
}
