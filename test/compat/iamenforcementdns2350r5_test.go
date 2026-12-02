//go:build compat

package compat

import (
	"context"
	"net/http"
	"strings"
	"testing"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	rmpb "cloud.google.com/go/resourcemanager/apiv3/resourcemanagerpb"
	dnsv1 "google.golang.org/api/dns/v1"
	"google.golang.org/api/option"
	"google.golang.org/protobuf/proto"
)

// dnsNetworkIn makes a custom-mode network in project for a test and
// deletes it after: its full URL.
func dnsNetworkIn(ctx context.Context, t *testing.T, h *Harness, project, name string) string {
	t.Helper()
	nets, err := computeapi.NewNetworksRESTClient(ctx, computeOpts(t, h)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = nets.Close() })
	op, err := nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: project, NetworkResource: &computepb.Network{
		Name: proto.String(name), AutoCreateSubnetworks: proto.Bool(false)}})
	if err == nil {
		err = op.Wait(ctx)
	}
	if err != nil {
		t.Fatalf("a network of %s: %v", project, err)
	}
	t.Cleanup(func() {
		if op, err := nets.Delete(context.Background(), &computepb.DeleteNetworkRequest{Project: project, Network: name}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	return "https://www.googleapis.com/compute/v1/projects/" + project + "/global/networks/" + name
}

// TestIAMEnforcementDNSCrossProject2350 (#2350, round 5), with the
// official dns/v1, compute/apiv1 and resourcemanager/apiv3 clients against
// an instance started with --iam-enforcement=on: a principal that is DNS
// Administrator of a service project only
// (dns/docs/zones/cross-project-binding, .../peering-zones,
// .../access-control):
//   - cannot bind a private zone, a server policy or a response policy to
//     a host project's network (dns.networks.bindPrivateDNSZone,
//     bindPrivateDNSPolicy, bindDNSResponsePolicy on the host project),
//     nor make a peering zone of it (dns.networks.targetWithPeeringZone);
//   - DNS Peer on the host project makes the peering zone, and still not
//     the bindings;
//   - DNS Administrator on the host project makes them all;
//   - a zone of the service project (no organization) bound to a network
//     of a project in the organization is refused, the projects being in
//     different organizations.
func TestIAMEnforcementDNSCrossProject2350(t *testing.T) {
	h := New(t)
	endpoint := h.Endpoint(EnvCompute)
	rmEndpoint := h.Endpoint(EnvResourceManager)
	h.Endpoint(EnvMetadata)
	requireIAMEnforcement(t)
	ctx := h.Context()
	svcProject := iamProject(t, h, "iednss-")
	hostProject := iamProject(t, h, "iednsh-")
	p := newIAMPrincipal(t, h, svcProject, "iednsx", "roles/dns.admin")
	hostRoles := projectRoles(t, h, hostProject, "serviceAccount:"+p.email)
	owner, err := dnsv1.NewService(ctx, option.WithEndpoint("http://"+stripScheme(endpoint)+"/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	as, err := dnsv1.NewService(ctx, restAs(endpoint, p.token)...)
	if err != nil {
		t.Fatal(err)
	}
	snet := dnsNetworkIn(ctx, t, h, svcProject, "svc-net")
	hnet := dnsNetworkIn(ctx, t, h, hostProject, "shared-net")
	t.Cleanup(func() {
		for _, z := range []string{"bound", "peer"} {
			dnsDeleteZone(owner, svcProject, z)
		}
		_ = owner.Policies.Delete(svcProject, "pol").Do()
		_ = owner.ResponsePolicies.Delete(svcProject, "rp").Do()
	})
	bound := func() error {
		_, err := as.ManagedZones.Create(svcProject, &dnsv1.ManagedZone{Name: "bound", DnsName: "bound.internal.", Description: "", Visibility: "private",
			PrivateVisibilityConfig: &dnsv1.ManagedZonePrivateVisibilityConfig{Networks: []*dnsv1.ManagedZonePrivateVisibilityConfigNetwork{
				{NetworkUrl: snet}, {NetworkUrl: hnet}}}}).Do()
		return err
	}
	peer := func() error {
		_, err := as.ManagedZones.Create(svcProject, &dnsv1.ManagedZone{Name: "peer", DnsName: "peer.internal.", Description: "", Visibility: "private",
			PrivateVisibilityConfig: &dnsv1.ManagedZonePrivateVisibilityConfig{Networks: []*dnsv1.ManagedZonePrivateVisibilityConfigNetwork{{NetworkUrl: snet}}},
			PeeringConfig:           &dnsv1.ManagedZonePeeringConfig{TargetNetwork: &dnsv1.ManagedZonePeeringConfigTargetNetwork{NetworkUrl: hnet}}}).Do()
		return err
	}
	policy := func() error {
		_, err := as.Policies.Create(svcProject, &dnsv1.Policy{Name: "pol", Description: "", EnableLogging: true,
			Networks: []*dnsv1.PolicyNetwork{{NetworkUrl: hnet}}}).Do()
		return err
	}
	rp := func() error {
		_, err := as.ResponsePolicies.Create(svcProject, &dnsv1.ResponsePolicy{ResponsePolicyName: "rp", Description: "",
			Networks: []*dnsv1.ResponsePolicyNetwork{{NetworkUrl: hnet}}}).Do()
		return err
	}
	// Each refusal names the bind permission the host project lacks.
	forbidden := func(what, permission string, err error) {
		t.Helper()
		if c := dnsCode(err); c != http.StatusForbidden || !strings.Contains(err.Error(), permission) {
			t.Fatalf("%s = %v; want 403 for %s", what, err, permission)
		}
	}
	// The principal's own project's network alone is its to bind.
	waitHTTPGranted(t, "a private zone on the service project's network", func() error {
		_, err := as.ManagedZones.Create(svcProject, &dnsv1.ManagedZone{Name: "own", DnsName: "own.internal.", Description: "", Visibility: "private",
			PrivateVisibilityConfig: &dnsv1.ManagedZonePrivateVisibilityConfig{Networks: []*dnsv1.ManagedZonePrivateVisibilityConfigNetwork{{NetworkUrl: snet}}}}).Do()
		return err
	})
	dnsDeleteZone(owner, svcProject, "own")
	forbidden("a private zone on the host project's network without a role there", "dns.networks.bindPrivateDNSZone", bound())
	forbidden("a peering zone of the host project's network without a role there", "dns.networks.targetWithPeeringZone", peer())
	forbidden("a server policy on the host project's network without a role there", "dns.networks.bindPrivateDNSPolicy", policy())
	forbidden("a response policy on the host project's network without a role there", "dns.networks.bindDNSResponsePolicy", rp())

	hostRoles("roles/dns.peer", true)
	t.Cleanup(func() { hostRoles("roles/dns.peer", false) })
	waitHTTPGranted(t, "a peering zone as the host project's DNS Peer", peer)
	if _, err := owner.ManagedZones.Get(svcProject, "peer").Do(); err != nil {
		t.Fatalf("the peering zone: %v", err)
	}
	forbidden("a private zone on the host project's network as its DNS Peer", "dns.networks.bindPrivateDNSZone", bound())
	forbidden("a server policy on the host project's network as its DNS Peer", "dns.networks.bindPrivateDNSPolicy", policy())

	hostRoles("roles/dns.admin", true)
	t.Cleanup(func() { hostRoles("roles/dns.admin", false) })
	waitHTTPGranted(t, "a private zone on the host project's network as its DNS Administrator", bound)
	if err := policy(); err != nil {
		t.Errorf("a server policy on the host project's network as its DNS Administrator: %v", err)
	}
	if err := rp(); err != nil {
		t.Errorf("a response policy on the host project's network as its DNS Administrator: %v", err)
	}
	z, err := owner.ManagedZones.Get(svcProject, "bound").Do()
	if err != nil || len(z.PrivateVisibilityConfig.Networks) != 2 {
		t.Fatalf("the bound zone: %+v %v", z, err)
	}

	// A project of the organization: a zone of the service project, which
	// has none, may not bind its network.
	_, _, pc := foldersClientsAt(t, h, rmOptionsAt(rmEndpoint))
	orgProject := v1ID(h, "iednso-")
	op, err := pc.CreateProject(ctx, &rmpb.CreateProjectRequest{Project: &rmpb.Project{ProjectId: orgProject, Parent: assetOrg}})
	if err == nil {
		_, err = waitLRO(ctx, op)
	}
	if err != nil {
		t.Fatalf("CreateProject %s: %v", orgProject, err)
	}
	t.Cleanup(func() {
		_, _ = pc.DeleteProject(context.Background(), &rmpb.DeleteProjectRequest{Name: "projects/" + orgProject})
	})
	onet := dnsNetworkIn(ctx, t, h, orgProject, "org-net")
	_, err = owner.ManagedZones.Create(svcProject, &dnsv1.ManagedZone{Name: "other-org", DnsName: "other-org.internal.", Description: "",
		Visibility: "private", PrivateVisibilityConfig: &dnsv1.ManagedZonePrivateVisibilityConfig{Networks: []*dnsv1.ManagedZonePrivateVisibilityConfigNetwork{
			{NetworkUrl: onet}}}}).Do()
	if c := dnsCode(err); c != http.StatusBadRequest {
		dnsDeleteZone(owner, svcProject, "other-org")
		t.Errorf("a zone bound to a network of another organization's project = %v; want 400", err)
	}
}
