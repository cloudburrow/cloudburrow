//go:build compat

package compat

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	artifactregistry "cloud.google.com/go/artifactregistry/apiv1"
	arpb "cloud.google.com/go/artifactregistry/apiv1/artifactregistrypb"
	"cloud.google.com/go/bigquery"
	analyticshub "cloud.google.com/go/bigquery/analyticshub/apiv1"
	"cloud.google.com/go/bigquery/analyticshub/apiv1/analyticshubpb"
	"cloud.google.com/go/bigquery/datatransfer/apiv1/datatransferpb"
	certificatemanager "cloud.google.com/go/certificatemanager/apiv1"
	"cloud.google.com/go/certificatemanager/apiv1/certificatemanagerpb"
	cbpb "cloud.google.com/go/cloudbuild/apiv1/v2/cloudbuildpb"
	cloudbuildv2 "cloud.google.com/go/cloudbuild/apiv2"
	cb2pb "cloud.google.com/go/cloudbuild/apiv2/cloudbuildpb"
	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	eventarc "cloud.google.com/go/eventarc/apiv1"
	"cloud.google.com/go/eventarc/apiv1/eventarcpb"
	monitoring "cloud.google.com/go/monitoring/apiv3/v2"
	"cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
	dashboard "cloud.google.com/go/monitoring/dashboard/apiv1"
	"cloud.google.com/go/monitoring/dashboard/apiv1/dashboardpb"
	networksecurity "cloud.google.com/go/networksecurity/apiv1"
	"cloud.google.com/go/networksecurity/apiv1/networksecuritypb"
	networkservices "cloud.google.com/go/networkservices/apiv1"
	"cloud.google.com/go/networkservices/apiv1/networkservicespb"
	run "cloud.google.com/go/run/apiv2"
	"cloud.google.com/go/run/apiv2/runpb"
	securesourcemanager "cloud.google.com/go/securesourcemanager/apiv1"
	ssmpb "cloud.google.com/go/securesourcemanager/apiv1/securesourcemanagerpb"
	vpcaccess "cloud.google.com/go/vpcaccess/apiv1"
	"cloud.google.com/go/vpcaccess/apiv1/vpcaccesspb"
	gax "github.com/googleapis/gax-go/v2"
	ak "google.golang.org/api/apikeys/v2"
	"google.golang.org/api/option"
	su "google.golang.org/api/serviceusage/v1"
	mrpb "google.golang.org/genproto/googleapis/api/monitoredres"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Cloud Asset Inventory round 5 (#2366): the served products no source
// reported before, each made through its product's official client and
// found by ListAssets, SearchAllResources and QueryAssets, with its update
// and deletion read in BatchGetAssetsHistory and a feed
// (runInventoryCases).

// TestCloudAsset2366Round5 (crossservice): Certificate Manager's
// certificates, maps and map entries, DNS authorizations, issuance
// configs and trust configs; Network Security's address groups,
// authorization policies, client and server TLS policies, TLS inspection
// policies, gateway security policies and their rules, and URL lists;
// Network Services' gateways, authorization extensions and endpoint
// policies; Serverless VPC Access connectors; API keys; Service Usage's
// enabled services; Cloud Monitoring's notification channels, snoozes,
// uptime checks and dashboards; Cloud Build's private pools and 2nd-gen
// connections and repositories; Cloud Run's worker pools; Eventarc
// Advanced's message buses, pipelines, enrollments and Google API sources;
// and Artifact Registry's rules.
// covers: google.cloud.asset.v1.AssetService/ListAssets
// covers: google.cloud.asset.v1.AssetService/SearchAllResources
// covers: google.cloud.asset.v1.AssetService/QueryAssets
// covers: google.cloud.asset.v1.AssetService/BatchGetAssetsHistory
// covers: google.cloud.asset.v1.AssetService/CreateFeed
func TestCloudAsset2366Round5(t *testing.T) {
	h := New(t)
	runInventoryCases(t, h, "ar5-", []invCase{
		{"CertificateManager", invCertificateManager}, {"NetworkSecurity", invNetworkSecurity},
		{"VPCAccess", invVPCAccess}, {"APIKeys", invAPIKeys}, {"ServiceUsage", invServiceUsage},
		{"Monitoring", invMonitoring5}, {"CloudBuild", invCloudBuild5}, {"RunWorkerPool", invRunWorkerPool},
		{"EventarcAdvanced", invEventarcAdvanced}, {"ArtifactRegistryRule", invArtifactRegistryRule},
	})
}

// computeAt is the Compute Engine port the crossservice shard exports as
// its own name, else EnvCompute's.
func computeAt(t *testing.T, h *Harness) []option.ClientOption {
	t.Helper()
	addr := shardEndpoint(h, "CLOUDBURROW_TEST_RUN_COMPUTE", EnvCompute)
	return []option.ClientOption{option.WithEndpoint("http://" + addr), instanceREST()}
}

// invWait waits on a long-running operation's result.
func invWait[T any](t *testing.T, what string, op interface {
	Wait(context.Context, ...gax.CallOption) (T, error)
}, err error, ctx context.Context) T {
	t.Helper()
	var zero T
	if err != nil {
		t.Fatalf("%s: %v", what, err)
		return zero
	}
	v, err := op.Wait(ctx)
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
	return v
}

func invCertificateManager(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	c, err := certificatemanager.NewRESTClient(ctx, computeAt(t, h)...)
	if err != nil {
		t.Fatal(err)
	}
	keepClient(e, c.Close)
	g := "projects/" + e.project + "/locations/global"
	sfx := invSuffix()
	dop, err := c.CreateDnsAuthorization(ctx, &certificatemanagerpb.CreateDnsAuthorizationRequest{Parent: g, DnsAuthorizationId: "inv-dns",
		DnsAuthorization: &certificatemanagerpb.DnsAuthorization{Domain: "inv" + sfx + ".example.com"}})
	da := invWait[*certificatemanagerpb.DnsAuthorization](t, "CreateDnsAuthorization", dop, err, ctx)
	crt, key := compatSelfSigned(t, "www.inv"+sfx+".example.com")
	cop, err := c.CreateCertificate(ctx, &certificatemanagerpb.CreateCertificateRequest{Parent: g, CertificateId: "inv-cert",
		Certificate: &certificatemanagerpb.Certificate{Type: &certificatemanagerpb.Certificate_SelfManaged{
			SelfManaged: &certificatemanagerpb.Certificate_SelfManagedCertificate{PemCertificate: crt, PemPrivateKey: key}}}})
	cert := invWait[*certificatemanagerpb.Certificate](t, "CreateCertificate", cop, err, ctx)
	mop, err := c.CreateCertificateMap(ctx, &certificatemanagerpb.CreateCertificateMapRequest{Parent: g, CertificateMapId: "inv-map",
		CertificateMap: &certificatemanagerpb.CertificateMap{Description: "before"}})
	m := invWait[*certificatemanagerpb.CertificateMap](t, "CreateCertificateMap", mop, err, ctx)
	eop, err := c.CreateCertificateMapEntry(ctx, &certificatemanagerpb.CreateCertificateMapEntryRequest{Parent: m.GetName(),
		CertificateMapEntryId: "inv-entry", CertificateMapEntry: &certificatemanagerpb.CertificateMapEntry{
			Match:        &certificatemanagerpb.CertificateMapEntry_Hostname{Hostname: "www.inv" + sfx + ".example.com"},
			Certificates: []string{cert.GetName()}}})
	entry := invWait[*certificatemanagerpb.CertificateMapEntry](t, "CreateCertificateMapEntry", eop, err, ctx)
	top, err := c.CreateTrustConfig(ctx, &certificatemanagerpb.CreateTrustConfigRequest{Parent: g, TrustConfigId: "inv-trust",
		TrustConfig: &certificatemanagerpb.TrustConfig{TrustStores: []*certificatemanagerpb.TrustConfig_TrustStore{{
			TrustAnchors: []*certificatemanagerpb.TrustConfig_TrustAnchor{{Kind: &certificatemanagerpb.TrustConfig_TrustAnchor_PemCertificate{PemCertificate: crt}}}}}}})
	tc := invWait[*certificatemanagerpb.TrustConfig](t, "CreateTrustConfig", top, err, ctx)
	iop, err := c.CreateCertificateIssuanceConfig(ctx, &certificatemanagerpb.CreateCertificateIssuanceConfigRequest{Parent: g,
		CertificateIssuanceConfigId: "inv-issue", CertificateIssuanceConfig: &certificatemanagerpb.CertificateIssuanceConfig{
			CertificateAuthorityConfig: &certificatemanagerpb.CertificateIssuanceConfig_CertificateAuthorityConfig{
				Kind: &certificatemanagerpb.CertificateIssuanceConfig_CertificateAuthorityConfig_CertificateAuthorityServiceConfig_{
					CertificateAuthorityServiceConfig: &certificatemanagerpb.CertificateIssuanceConfig_CertificateAuthorityConfig_CertificateAuthorityServiceConfig{
						CaPool: "projects/" + e.project + "/locations/us-central1/caPools/inv-pool"}}},
			Lifetime: durationpb.New(21 * 24 * time.Hour), RotationWindowPercentage: 34,
			KeyAlgorithm: certificatemanagerpb.CertificateIssuanceConfig_ECDSA_P256}})
	issue := invWait[*certificatemanagerpb.CertificateIssuanceConfig](t, "CreateCertificateIssuanceConfig", iop, err, ctx)
	e.later(func() {
		bg := context.Background()
		if op, err := c.DeleteCertificateMapEntry(bg, &certificatemanagerpb.DeleteCertificateMapEntryRequest{Name: entry.GetName()}); err == nil {
			_ = op.Wait(bg)
		}
		if op, err := c.DeleteCertificateMap(bg, &certificatemanagerpb.DeleteCertificateMapRequest{Name: m.GetName()}); err == nil {
			_ = op.Wait(bg)
		}
		for _, del := range []func() error{
			func() error {
				op, err := c.DeleteCertificate(bg, &certificatemanagerpb.DeleteCertificateRequest{Name: cert.GetName()})
				if err == nil {
					err = op.Wait(bg)
				}
				return err
			},
			func() error {
				op, err := c.DeleteTrustConfig(bg, &certificatemanagerpb.DeleteTrustConfigRequest{Name: tc.GetName()})
				if err == nil {
					err = op.Wait(bg)
				}
				return err
			},
			func() error {
				op, err := c.DeleteDnsAuthorization(bg, &certificatemanagerpb.DeleteDnsAuthorizationRequest{Name: da.GetName()})
				if err == nil {
					err = op.Wait(bg)
				}
				return err
			},
		} {
			_ = del()
		}
	})
	n := func(s string) string { return "//certificatemanager.googleapis.com/" + s }
	return &invMade{
		assets: []invAsset{
			{n(da.GetName()), "certificatemanager.googleapis.com/DnsAuthorization", false, false},
			{n(cert.GetName()), "certificatemanager.googleapis.com/Certificate", false, false},
			{n(m.GetName()), "certificatemanager.googleapis.com/CertificateMap", false, false},
			{n(entry.GetName()), "certificatemanager.googleapis.com/CertificateMapEntry", false, false},
			{n(tc.GetName()), "certificatemanager.googleapis.com/TrustConfig", false, false},
			{n(issue.GetName()), "certificatemanager.googleapis.com/CertificateIssuanceConfig", false, false},
		},
		updated: []string{n(m.GetName())},
		update: func(ctx context.Context) error {
			op, err := c.UpdateCertificateMap(ctx, &certificatemanagerpb.UpdateCertificateMapRequest{
				CertificateMap: &certificatemanagerpb.CertificateMap{Name: m.GetName(), Description: "after"},
				UpdateMask:     &fieldmaskpb.FieldMask{Paths: []string{"description"}}})
			if err == nil {
				_, err = op.Wait(ctx)
			}
			return err
		},
		removed: []string{n(issue.GetName())},
		remove: func(ctx context.Context) error {
			op, err := c.DeleteCertificateIssuanceConfig(ctx, &certificatemanagerpb.DeleteCertificateIssuanceConfigRequest{Name: issue.GetName()})
			if err == nil {
				err = op.Wait(ctx)
			}
			return err
		},
	}
}

// invNetworkSecurity makes Network Security's and Network Services'
// resources together: a Secure Web Proxy gateway names a gateway
// security policy.
func invNetworkSecurity(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	opts := computeAt(t, h)
	project := e.project
	const region = "us-west2"
	parent := "projects/" + project + "/locations/" + region
	g := "projects/" + project + "/locations/global"

	nets, err := computeapi.NewNetworksRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	keepClient(e, nets.Close)
	subs, err := computeapi.NewSubnetworksRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	keepClient(e, subs.Close)
	rbs, err := computeapi.NewRegionBackendServicesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	keepClient(e, rbs.Close)
	cwait := func(what string, op *computeapi.Operation, err error) {
		t.Helper()
		if err == nil {
			err = op.Wait(ctx)
		}
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	op, err := nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: project, NetworkResource: &computepb.Network{
		Name: proto.String("inv-net"), AutoCreateSubnetworks: proto.Bool(false)}})
	cwait("the network", op, err)
	netRel := "projects/" + project + "/global/networks/inv-net"
	for _, sn := range []*computepb.Subnetwork{
		{Name: proto.String("inv-sub"), IpCidrRange: proto.String("10.77.0.0/24"), Network: proto.String(netRel)},
		{Name: proto.String("inv-proxy"), IpCidrRange: proto.String("10.78.0.0/23"), Network: proto.String(netRel),
			Purpose: proto.String("REGIONAL_MANAGED_PROXY"), Role: proto.String("ACTIVE")},
	} {
		op, err := subs.Insert(ctx, &computepb.InsertSubnetworkRequest{Project: project, Region: region, SubnetworkResource: sn})
		cwait("the subnetwork "+sn.GetName(), op, err)
	}
	op, err = rbs.Insert(ctx, &computepb.InsertRegionBackendServiceRequest{Project: project, Region: region, BackendServiceResource: &computepb.BackendService{
		Name: proto.String("inv-authz"), Protocol: proto.String("HTTP2"), LoadBalancingScheme: proto.String("INTERNAL_MANAGED")}})
	cwait("the callout backend service", op, err)

	cm, err := certificatemanager.NewRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	keepClient(e, cm.Close)
	ns, err := networksecurity.NewRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	keepClient(e, ns.Close)
	ags, err := networksecurity.NewAddressGroupRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	keepClient(e, ags.Close)
	nsv, err := networkservices.NewRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	keepClient(e, nsv.Close)
	dep, err := networkservices.NewDepRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	keepClient(e, dep.Close)

	agop, err := ags.CreateAddressGroup(ctx, &networksecuritypb.CreateAddressGroupRequest{Parent: parent, AddressGroupId: "inv-ag",
		AddressGroup: &networksecuritypb.AddressGroup{Type: networksecuritypb.AddressGroup_IPV4, Capacity: 10,
			Purpose: []networksecuritypb.AddressGroup_Purpose{networksecuritypb.AddressGroup_CLOUD_ARMOR}, Items: []string{"198.51.100.0/24"}}})
	ag := invWait[*networksecuritypb.AddressGroup](t, "CreateAddressGroup", agop, err, ctx)
	crt, _ := compatSelfSigned(t, "inv.example.com")
	top, err := cm.CreateTrustConfig(ctx, &certificatemanagerpb.CreateTrustConfigRequest{Parent: g, TrustConfigId: "inv-ns-trust",
		TrustConfig: &certificatemanagerpb.TrustConfig{TrustStores: []*certificatemanagerpb.TrustConfig_TrustStore{{
			TrustAnchors: []*certificatemanagerpb.TrustConfig_TrustAnchor{{Kind: &certificatemanagerpb.TrustConfig_TrustAnchor_PemCertificate{PemCertificate: crt}}}}}}})
	tc := invWait[*certificatemanagerpb.TrustConfig](t, "CreateTrustConfig", top, err, ctx)
	sop, err := ns.CreateServerTlsPolicy(ctx, &networksecuritypb.CreateServerTlsPolicyRequest{Parent: g, ServerTlsPolicyId: "inv-stp",
		ServerTlsPolicy: &networksecuritypb.ServerTlsPolicy{MtlsPolicy: &networksecuritypb.ServerTlsPolicy_MTLSPolicy{
			ClientValidationMode:        networksecuritypb.ServerTlsPolicy_MTLSPolicy_REJECT_INVALID,
			ClientValidationTrustConfig: tc.GetName()}}})
	stp := invWait[*networksecuritypb.ServerTlsPolicy](t, "CreateServerTlsPolicy", sop, err, ctx)
	ctop, err := ns.CreateClientTlsPolicy(ctx, &networksecuritypb.CreateClientTlsPolicyRequest{Parent: g, ClientTlsPolicyId: "inv-ctp",
		ClientTlsPolicy: &networksecuritypb.ClientTlsPolicy{Sni: "backend.example.com", ClientCertificate: &networksecuritypb.CertificateProvider{
			Type: &networksecuritypb.CertificateProvider_CertificateProviderInstance{CertificateProviderInstance: &networksecuritypb.CertificateProviderInstance{
				PluginInstance: "google_cloud_private_spiffe"}}}}})
	ctp := invWait[*networksecuritypb.ClientTlsPolicy](t, "CreateClientTlsPolicy", ctop, err, ctx)
	apop, err := ns.CreateAuthorizationPolicy(ctx, &networksecuritypb.CreateAuthorizationPolicyRequest{Parent: g, AuthorizationPolicyId: "inv-ap",
		AuthorizationPolicy: &networksecuritypb.AuthorizationPolicy{Action: networksecuritypb.AuthorizationPolicy_ALLOW,
			Rules: []*networksecuritypb.AuthorizationPolicy_Rule{{Sources: []*networksecuritypb.AuthorizationPolicy_Rule_Source{{Principals: []string{"spiffe://example.org/*"}}},
				Destinations: []*networksecuritypb.AuthorizationPolicy_Rule_Destination{{Hosts: []string{"*.example.com"}, Ports: []uint32{443}, Methods: []string{"GET"}}}}}}})
	ap := invWait[*networksecuritypb.AuthorizationPolicy](t, "CreateAuthorizationPolicy", apop, err, ctx)
	lop, err := ns.CreateUrlList(ctx, &networksecuritypb.CreateUrlListRequest{Parent: parent, UrlListId: "inv-list",
		UrlList: &networksecuritypb.UrlList{Values: []string{"example.com/allowed/*"}}})
	list := invWait[*networksecuritypb.UrlList](t, "CreateUrlList", lop, err, ctx)
	tiop, err := ns.CreateTlsInspectionPolicy(ctx, &networksecuritypb.CreateTlsInspectionPolicyRequest{Parent: parent, TlsInspectionPolicyId: "inv-tls",
		TlsInspectionPolicy: &networksecuritypb.TlsInspectionPolicy{CaPool: parent + "/caPools/inv-pool"}})
	tip := invWait[*networksecuritypb.TlsInspectionPolicy](t, "CreateTlsInspectionPolicy", tiop, err, ctx)
	pop, err := ns.CreateGatewaySecurityPolicy(ctx, &networksecuritypb.CreateGatewaySecurityPolicyRequest{Parent: parent, GatewaySecurityPolicyId: "inv-gsp",
		GatewaySecurityPolicy: &networksecuritypb.GatewaySecurityPolicy{Description: "inventory", TlsInspectionPolicy: tip.GetName()}})
	pol := invWait[*networksecuritypb.GatewaySecurityPolicy](t, "CreateGatewaySecurityPolicy", pop, err, ctx)
	rop, err := ns.CreateGatewaySecurityPolicyRule(ctx, &networksecuritypb.CreateGatewaySecurityPolicyRuleRequest{Parent: pol.GetName(),
		GatewaySecurityPolicyRuleId: "inv-rule", GatewaySecurityPolicyRule: &networksecuritypb.GatewaySecurityPolicyRule{Enabled: true, Priority: 1,
			Profile:        &networksecuritypb.GatewaySecurityPolicyRule_BasicProfile_{BasicProfile: networksecuritypb.GatewaySecurityPolicyRule_ALLOW},
			SessionMatcher: "host() == 'example.com'"}})
	rule := invWait[*networksecuritypb.GatewaySecurityPolicyRule](t, "CreateGatewaySecurityPolicyRule", rop, err, ctx)
	gop, err := nsv.CreateGateway(ctx, &networkservicespb.CreateGatewayRequest{Parent: parent, GatewayId: "inv-swp",
		Gateway: &networkservicespb.Gateway{Type: networkservicespb.Gateway_SECURE_WEB_GATEWAY, Ports: []int32{443},
			GatewaySecurityPolicy: pol.GetName(), Network: netRel, Subnetwork: "projects/" + project + "/regions/" + region + "/subnetworks/inv-sub",
			RoutingMode: networkservicespb.Gateway_EXPLICIT_ROUTING_MODE}})
	gw := invWait[*networkservicespb.Gateway](t, "CreateGateway", gop, err, ctx)
	xop, err := dep.CreateAuthzExtension(ctx, &networkservicespb.CreateAuthzExtensionRequest{Parent: parent, AuthzExtensionId: "inv-ext",
		AuthzExtension: &networkservicespb.AuthzExtension{Service: "https://www.googleapis.com/compute/v1/projects/" + project + "/regions/" + region + "/backendServices/inv-authz",
			Authority: "authz.example.com", LoadBalancingScheme: networkservicespb.LoadBalancingScheme_INTERNAL_MANAGED,
			Timeout: durationpb.New(100 * time.Millisecond)}})
	ext := invWait[*networkservicespb.AuthzExtension](t, "CreateAuthzExtension", xop, err, ctx)
	epop, err := nsv.CreateEndpointPolicy(ctx, &networkservicespb.CreateEndpointPolicyRequest{Parent: g, EndpointPolicyId: "inv-ep",
		EndpointPolicy: &networkservicespb.EndpointPolicy{Type: networkservicespb.EndpointPolicy_GRPC_SERVER,
			EndpointMatcher: &networkservicespb.EndpointMatcher{MatcherType: &networkservicespb.EndpointMatcher_MetadataLabelMatcher_{
				MetadataLabelMatcher: &networkservicespb.EndpointMatcher_MetadataLabelMatcher{
					MetadataLabelMatchCriteria: networkservicespb.EndpointMatcher_MetadataLabelMatcher_MATCH_ANY,
					MetadataLabels:             []*networkservicespb.EndpointMatcher_MetadataLabelMatcher_MetadataLabels{{LabelName: "app", LabelValue: "inv"}}}}},
			TrafficPortSelector: &networkservicespb.TrafficPortSelector{Ports: []string{"50051"}}}})
	ep := invWait[*networkservicespb.EndpointPolicy](t, "CreateEndpointPolicy", epop, err, ctx)

	e.later(func() {
		bg := context.Background()
		if op, err := nsv.DeleteGateway(bg, &networkservicespb.DeleteGatewayRequest{Name: gw.GetName()}); err == nil {
			_ = op.Wait(bg)
		}
		if op, err := dep.DeleteAuthzExtension(bg, &networkservicespb.DeleteAuthzExtensionRequest{Name: ext.GetName()}); err == nil {
			_ = op.Wait(bg)
		}
		if op, err := nsv.DeleteEndpointPolicy(bg, &networkservicespb.DeleteEndpointPolicyRequest{Name: ep.GetName()}); err == nil {
			_ = op.Wait(bg)
		}
		if op, err := ns.DeleteGatewaySecurityPolicyRule(bg, &networksecuritypb.DeleteGatewaySecurityPolicyRuleRequest{Name: rule.GetName()}); err == nil {
			_ = op.Wait(bg)
		}
		if op, err := ns.DeleteGatewaySecurityPolicy(bg, &networksecuritypb.DeleteGatewaySecurityPolicyRequest{Name: pol.GetName()}); err == nil {
			_ = op.Wait(bg)
		}
		if op, err := ns.DeleteTlsInspectionPolicy(bg, &networksecuritypb.DeleteTlsInspectionPolicyRequest{Name: tip.GetName()}); err == nil {
			_ = op.Wait(bg)
		}
		if op, err := ns.DeleteUrlList(bg, &networksecuritypb.DeleteUrlListRequest{Name: list.GetName()}); err == nil {
			_ = op.Wait(bg)
		}
		if op, err := ns.DeleteClientTlsPolicy(bg, &networksecuritypb.DeleteClientTlsPolicyRequest{Name: ctp.GetName()}); err == nil {
			_ = op.Wait(bg)
		}
		if op, err := ns.DeleteServerTlsPolicy(bg, &networksecuritypb.DeleteServerTlsPolicyRequest{Name: stp.GetName()}); err == nil {
			_ = op.Wait(bg)
		}
		if op, err := ags.DeleteAddressGroup(bg, &networksecuritypb.DeleteAddressGroupRequest{Name: ag.GetName()}); err == nil {
			_ = op.Wait(bg)
		}
		if op, err := cm.DeleteTrustConfig(bg, &certificatemanagerpb.DeleteTrustConfigRequest{Name: tc.GetName()}); err == nil {
			_ = op.Wait(bg)
		}
		if op, err := rbs.Delete(bg, &computepb.DeleteRegionBackendServiceRequest{Project: project, Region: region, BackendService: "inv-authz"}); err == nil {
			_ = op.Wait(bg)
		}
		for _, s := range []string{"inv-sub", "inv-proxy"} {
			if op, err := subs.Delete(bg, &computepb.DeleteSubnetworkRequest{Project: project, Region: region, Subnetwork: s}); err == nil {
				_ = op.Wait(bg)
			}
		}
		if op, err := nets.Delete(bg, &computepb.DeleteNetworkRequest{Project: project, Network: "inv-net"}); err == nil {
			_ = op.Wait(bg)
		}
	})
	sec := func(s string) string { return "//networksecurity.googleapis.com/" + s }
	svc := func(s string) string { return "//networkservices.googleapis.com/" + s }
	// Google names a project's address groups by project number.
	agName := sec("projects/" + e.number + "/locations/" + region + "/addressGroups/inv-ag")
	return &invMade{
		assets: []invAsset{
			{agName, "networksecurity.googleapis.com/AddressGroup", false, false},
			{sec(stp.GetName()), "networksecurity.googleapis.com/ServerTlsPolicy", false, false},
			{sec(ctp.GetName()), "networksecurity.googleapis.com/ClientTlsPolicy", false, false},
			{sec(ap.GetName()), "networksecurity.googleapis.com/AuthorizationPolicy", false, false},
			{sec(list.GetName()), "networksecurity.googleapis.com/UrlList", false, false},
			{sec(tip.GetName()), "networksecurity.googleapis.com/TlsInspectionPolicy", false, false},
			{sec(pol.GetName()), "networksecurity.googleapis.com/GatewaySecurityPolicy", false, false},
			{sec(rule.GetName()), "networksecurity.googleapis.com/GatewaySecurityPolicyRule", false, false},
			{svc(gw.GetName()), "networkservices.googleapis.com/Gateway", false, false},
			{svc(ext.GetName()), "networkservices.googleapis.com/AuthzExtension", false, false},
			{svc(ep.GetName()), "networkservices.googleapis.com/EndpointPolicy", false, false},
		},
		updated: []string{sec(list.GetName())},
		update: func(ctx context.Context) error {
			op, err := ns.UpdateUrlList(ctx, &networksecuritypb.UpdateUrlListRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"values"}},
				UrlList: &networksecuritypb.UrlList{Name: list.GetName(), Values: []string{"example.com/allowed/*", "*.example.org"}}})
			if err == nil {
				_, err = op.Wait(ctx)
			}
			return err
		},
		removed: []string{sec(ap.GetName())},
		remove: func(ctx context.Context) error {
			op, err := ns.DeleteAuthorizationPolicy(ctx, &networksecuritypb.DeleteAuthorizationPolicyRequest{Name: ap.GetName()})
			if err == nil {
				err = op.Wait(ctx)
			}
			return err
		},
	}
}

func invVPCAccess(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	c, err := vpcaccess.NewRESTClient(ctx, computeAt(t, h)...)
	if err != nil {
		t.Fatal(err)
	}
	keepClient(e, c.Close)
	op, err := c.CreateConnector(ctx, &vpcaccesspb.CreateConnectorRequest{Parent: "projects/" + e.project + "/locations/us-central1",
		ConnectorId: "inv-conn", Connector: &vpcaccesspb.Connector{Network: "default", IpCidrRange: "10.8.230.0/28"}})
	conn := invWait[*vpcaccesspb.Connector](t, "CreateConnector", op, err, ctx)
	// Google names connectors by project number.
	name := "//vpcaccess.googleapis.com/projects/" + e.number + "/locations/us-central1/connectors/inv-conn"
	return &invMade{
		assets:  []invAsset{{name, "vpcaccess.googleapis.com/Connector", false, false}},
		removed: []string{name},
		remove: func(ctx context.Context) error {
			op, err := c.DeleteConnector(ctx, &vpcaccesspb.DeleteConnectorRequest{Name: conn.GetName()})
			if err == nil {
				err = op.Wait(ctx)
			}
			return err
		},
	}
}

func invAPIKeys(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	addr := shardEndpoint(h, "CLOUDBURROW_TEST_RUN_APIKEYS", EnvAPIKeys)
	c, err := ak.NewService(ctx, option.WithEndpoint("http://"+addr+"/"), option.WithoutAuthentication(),
		option.WithHTTPClient(instanceHTTPClient(t, h))) // a key's string needs a credential (#3386)
	if err != nil {
		t.Fatal(err)
	}
	parent := "projects/" + e.project + "/locations/global"
	op, err := c.Projects.Locations.Keys.Create(parent, &ak.V2Key{DisplayName: "before"}).KeyId("inv-key").Context(ctx).Do()
	if err != nil {
		t.Fatalf("keys.create: %v", err)
	}
	if !op.Done {
		t.Fatalf("keys.create: operation %s not done", op.Name)
	}
	key := parent + "/keys/inv-key"
	e.later(func() { _, _ = c.Projects.Locations.Keys.Delete(key).Context(context.Background()).Do() })
	// Google names a key under its project's ID, though the API's name
	// has its number.
	name := "//apikeys.googleapis.com/" + key
	return &invMade{
		assets:  []invAsset{{name, "apikeys.googleapis.com/Key", false, false}},
		updated: []string{name},
		update: func(ctx context.Context) error {
			_, err := c.Projects.Locations.Keys.Patch(key, &ak.V2Key{DisplayName: "after"}).UpdateMask("displayName").Context(ctx).Do()
			return err
		},
		removed: []string{name},
		remove: func(ctx context.Context) error {
			_, err := c.Projects.Locations.Keys.Delete(key).Context(ctx).Do()
			return err
		},
	}
}

func invServiceUsage(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	addr := shardEndpoint(h, "CLOUDBURROW_TEST_RUN_SERVICEUSAGE", EnvServiceUsage)
	c, err := su.NewService(ctx, option.WithEndpoint("http://"+addr+"/"), instanceREST())
	if err != nil {
		t.Fatal(err)
	}
	const api = "secretmanager.googleapis.com"
	svc := "projects/" + e.project + "/services/" + api
	if _, err := c.Services.Enable(svc, &su.EnableServiceRequest{}).Context(ctx).Do(); err != nil {
		t.Fatalf("services.enable: %v", err)
	}
	// Google names an enabled service by its project's number.
	name := "//serviceusage.googleapis.com/projects/" + e.number + "/services/" + api
	return &invMade{
		assets:  []invAsset{{name, "serviceusage.googleapis.com/Service", false, false}},
		removed: []string{name},
		remove: func(ctx context.Context) error {
			_, err := c.Services.Disable(svc, &su.DisableServiceRequest{}).Context(ctx).Do()
			return err
		},
	}
}

func invMonitoring5(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	addr := shardEndpoint(h, "CLOUDBURROW_TEST_RUN_MONITORING", EnvMonitoring)
	opts := []option.ClientOption{option.WithEndpoint(addr), option.WithoutAuthentication(), instanceGRPC(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials()))}
	nc, err := monitoring.NewNotificationChannelClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	keepClient(e, nc.Close)
	ac, err := monitoring.NewAlertPolicyClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	keepClient(e, ac.Close)
	snc, err := monitoring.NewSnoozeClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	keepClient(e, snc.Close)
	uc, err := monitoring.NewUptimeCheckClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	keepClient(e, uc.Close)
	dc, err := dashboard.NewDashboardsClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	keepClient(e, dc.Close)
	parent := "projects/" + e.project
	ch, err := nc.CreateNotificationChannel(ctx, &monitoringpb.CreateNotificationChannelRequest{Name: parent,
		NotificationChannel: &monitoringpb.NotificationChannel{Type: "email", DisplayName: "before",
			Labels: map[string]string{"email_address": "inventory@example.com"}}})
	if err != nil {
		t.Fatalf("CreateNotificationChannel: %v", err)
	}
	pol, err := ac.CreateAlertPolicy(ctx, &monitoringpb.CreateAlertPolicyRequest{Name: parent, AlertPolicy: &monitoringpb.AlertPolicy{
		DisplayName: "inventory", Combiner: monitoringpb.AlertPolicy_OR, Conditions: []*monitoringpb.AlertPolicy_Condition{{DisplayName: "count",
			Condition: &monitoringpb.AlertPolicy_Condition_ConditionThreshold{ConditionThreshold: &monitoringpb.AlertPolicy_Condition_MetricThreshold{
				Filter:     `metric.type = "serviceruntime.googleapis.com/api/request_count" AND resource.type = "consumed_api"`,
				Comparison: monitoringpb.ComparisonType_COMPARISON_GT, ThresholdValue: 1e9, Duration: durationpb.New(time.Minute)}}}}}})
	if err != nil {
		t.Fatalf("CreateAlertPolicy: %v", err)
	}
	sn, err := snc.CreateSnooze(ctx, &monitoringpb.CreateSnoozeRequest{Parent: parent, Snooze: &monitoringpb.Snooze{DisplayName: "maintenance",
		Criteria: &monitoringpb.Snooze_Criteria{Policies: []string{pol.GetName()}},
		Interval: &monitoringpb.TimeInterval{StartTime: timestamppb.Now(), EndTime: timestamppb.New(time.Now().Add(time.Hour))}}})
	if err != nil {
		t.Fatalf("CreateSnooze: %v", err)
	}
	check, err := uc.CreateUptimeCheckConfig(ctx, &monitoringpb.CreateUptimeCheckConfigRequest{Parent: parent, UptimeCheckConfig: &monitoringpb.UptimeCheckConfig{
		DisplayName: "inventory page", Period: durationpb.New(15 * time.Minute), Timeout: durationpb.New(5 * time.Second),
		Resource: &monitoringpb.UptimeCheckConfig_MonitoredResource{MonitoredResource: &mrpb.MonitoredResource{Type: "uptime_url",
			Labels: map[string]string{"host": "127.0.0.1", "project_id": e.project}}},
		CheckRequestType: &monitoringpb.UptimeCheckConfig_TcpCheck_{TcpCheck: &monitoringpb.UptimeCheckConfig_TcpCheck{Port: 9}}}})
	if err != nil {
		t.Fatalf("CreateUptimeCheckConfig: %v", err)
	}
	d, err := dc.CreateDashboard(ctx, &dashboardpb.CreateDashboardRequest{Parent: parent, Dashboard: &dashboardpb.Dashboard{DisplayName: "Inventory",
		Layout: &dashboardpb.Dashboard_GridLayout{GridLayout: &dashboardpb.GridLayout{Widgets: []*dashboardpb.Widget{{Title: "note",
			Content: &dashboardpb.Widget_Text{Text: &dashboardpb.Text{Content: "inventory"}}}}}}}})
	if err != nil {
		t.Fatalf("CreateDashboard: %v", err)
	}
	e.later(func() {
		bg := context.Background()
		_ = snc // a snooze has no delete
		_ = uc.DeleteUptimeCheckConfig(bg, &monitoringpb.DeleteUptimeCheckConfigRequest{Name: check.GetName()})
		_ = ac.DeleteAlertPolicy(bg, &monitoringpb.DeleteAlertPolicyRequest{Name: pol.GetName()})
		_ = nc.DeleteNotificationChannel(bg, &monitoringpb.DeleteNotificationChannelRequest{Name: ch.GetName(), Force: true})
		_ = dc.DeleteDashboard(bg, &dashboardpb.DeleteDashboardRequest{Name: d.GetName()})
	})
	// Google names these by project number.
	n := func(name string) string { return "//monitoring.googleapis.com/" + invByNumber(name, e) }
	return &invMade{
		assets: []invAsset{
			{n(ch.GetName()), "monitoring.googleapis.com/NotificationChannel", false, false},
			{n(sn.GetName()), "monitoring.googleapis.com/Snooze", false, false},
			{n(check.GetName()), "monitoring.googleapis.com/UptimeCheckConfig", false, false},
			{n(d.GetName()), "monitoring.googleapis.com/Dashboard", false, false},
		},
		updated: []string{n(ch.GetName())},
		update: func(ctx context.Context) error {
			_, err := nc.UpdateNotificationChannel(ctx, &monitoringpb.UpdateNotificationChannelRequest{
				NotificationChannel: &monitoringpb.NotificationChannel{Name: ch.GetName(), DisplayName: "after"},
				UpdateMask:          &fieldmaskpb.FieldMask{Paths: []string{"display_name"}}})
			return err
		},
		removed: []string{n(d.GetName())},
		remove: func(ctx context.Context) error {
			return dc.DeleteDashboard(ctx, &dashboardpb.DeleteDashboardRequest{Name: d.GetName()})
		},
	}
}

// invByNumber is name with its leading projects/{id} by e's number.
func invByNumber(name string, e invEnv) string {
	if rest, ok := strings.CutPrefix(name, "projects/"+e.project+"/"); ok {
		return "projects/" + e.number + "/" + rest
	}
	return name
}

func invCloudBuild5(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	h.Endpoint(EnvRun)
	cb := cloudBuildClient(ctx, e.t, h)
	// A connection naming its tokens' secrets needs a credential this
	// instance issued (#3393).
	rm, err := cloudbuildv2.NewRepositoryManagerClient(ctx, append(runClientOptions(h), instanceCreds(t, h))...)
	if err != nil {
		t.Fatal(err)
	}
	keepClient(e, rm.Close)
	ssm, err := securesourcemanager.NewClient(ctx, runClientOptions(h)...)
	if err != nil {
		t.Fatal(err)
	}
	keepClient(e, ssm.Close)
	parent := "projects/" + e.project + "/locations/us-central1"
	pop, err := cb.CreateWorkerPool(ctx, &cbpb.CreateWorkerPoolRequest{Parent: parent, WorkerPoolId: "inv-pool",
		WorkerPool: &cbpb.WorkerPool{DisplayName: "before", Config: &cbpb.WorkerPool_PrivatePoolV1Config{
			PrivatePoolV1Config: &cbpb.PrivatePoolV1Config{WorkerConfig: &cbpb.PrivatePoolV1Config_WorkerConfig{
				MachineType: "e2-standard-2", DiskSizeGb: 100}}}}})
	pool := invWait[*cbpb.WorkerPool](t, "CreateWorkerPool", pop, err, ctx)

	// A 2nd-gen connection to this instance's git server (Secure Source
	// Manager's), with one linked repository.
	iop, err := ssm.CreateInstance(ctx, &ssmpb.CreateInstanceRequest{Parent: parent, InstanceId: "inv-cb-ssm"})
	inst := invWait[*ssmpb.Instance](t, "CreateInstance", iop, err, ctx)
	srop, err := ssm.CreateRepository(ctx, &ssmpb.CreateRepositoryRequest{Parent: parent, RepositoryId: "inv-cb-app",
		Repository: &ssmpb.Repository{Instance: inst.GetName()}})
	src := invWait[*ssmpb.Repository](t, "CreateRepository", srop, err, ctx)
	u, err := url.Parse(src.GetUris().GetGitHttps())
	if err != nil {
		t.Fatal(err)
	}
	secret := func(v string) string {
		return "projects/" + e.project + "/secrets/" + buildSecret(ctx, e.t, h, e.project, v) + "/versions/1"
	}
	cop, err := rm.CreateConnection(ctx, &cb2pb.CreateConnectionRequest{Parent: parent, ConnectionId: "inv-gl",
		Connection: &cb2pb.Connection{ConnectionConfig: &cb2pb.Connection_GitlabConfig{GitlabConfig: &cb2pb.GitLabConfig{
			HostUri: u.Scheme + "://" + u.Host, WebhookSecretSecretVersion: secret("webhook-secret"),
			ReadAuthorizerCredential: &cb2pb.UserCredential{UserTokenSecretVersion: secret("glpat-read")},
			AuthorizerCredential:     &cb2pb.UserCredential{UserTokenSecretVersion: secret("glpat-api")}}}}})
	conn := invWait[*cb2pb.Connection](t, "CreateConnection", cop, err, ctx)
	rop, err := rm.CreateRepository(ctx, &cb2pb.CreateRepositoryRequest{Parent: conn.GetName(), RepositoryId: "app",
		Repository: &cb2pb.Repository{RemoteUri: src.GetUris().GetGitHttps()}})
	repo := invWait[*cb2pb.Repository](t, "CreateRepository (2nd gen)", rop, err, ctx)
	e.later(func() {
		bg := context.Background()
		if op, err := rm.DeleteConnection(bg, &cb2pb.DeleteConnectionRequest{Name: conn.GetName()}); err == nil {
			_ = op.Wait(bg)
		}
		if op, err := cb.DeleteWorkerPool(bg, &cbpb.DeleteWorkerPoolRequest{Name: pool.GetName()}); err == nil {
			_ = op.Wait(bg)
		}
		if op, err := ssm.DeleteInstance(bg, &ssmpb.DeleteInstanceRequest{Name: inst.GetName(), Force: true}); err == nil {
			_ = op.Wait(bg)
		}
	})
	b := "//cloudbuild.googleapis.com/"
	// Google names private pools by project number, connections and
	// repositories by project ID.
	poolName := b + invByNumber(pool.GetName(), e)
	return &invMade{
		assets: []invAsset{
			{poolName, "cloudbuild.googleapis.com/WorkerPool", false, false},
			{b + conn.GetName(), "cloudbuild.googleapis.com/Connection", false, false},
			{b + repo.GetName(), "cloudbuild.googleapis.com/Repository", false, false},
		},
		updated: []string{poolName},
		update: func(ctx context.Context) error {
			op, err := cb.UpdateWorkerPool(ctx, &cbpb.UpdateWorkerPoolRequest{WorkerPool: &cbpb.WorkerPool{Name: pool.GetName(), DisplayName: "after"},
				UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"display_name"}}})
			if err == nil {
				_, err = op.Wait(ctx)
			}
			return err
		},
		removed: []string{b + repo.GetName()},
		remove: func(ctx context.Context) error {
			op, err := rm.DeleteRepository(ctx, &cb2pb.DeleteRepositoryRequest{Name: repo.GetName()})
			if err == nil {
				err = op.Wait(ctx)
			}
			return err
		},
	}
}

func invRunWorkerPool(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	h.Endpoint(EnvRun)
	pc, err := run.NewWorkerPoolsClient(ctx, runClientOptions(h)...)
	if err != nil {
		t.Fatal(err)
	}
	keepClient(e, pc.Close)
	parent := "projects/" + e.project + "/locations/us-central1"
	zero := int32(0)
	op, err := pc.CreateWorkerPool(ctx, &runpb.CreateWorkerPoolRequest{Parent: parent, WorkerPoolId: "inv-wp",
		WorkerPool: &runpb.WorkerPool{Labels: map[string]string{"side": "before"},
			Template: &runpb.WorkerPoolRevisionTemplate{Containers: sleeper("inventory")},
			Scaling:  &runpb.WorkerPoolScaling{ManualInstanceCount: &zero}}})
	wp := invWait[*runpb.WorkerPool](t, "CreateWorkerPool", op, err, ctx)
	e.later(func() {
		if op, err := pc.DeleteWorkerPool(context.Background(), &runpb.DeleteWorkerPoolRequest{Name: wp.GetName()}); err == nil {
			_, _ = op.Wait(context.Background())
		}
	})
	name := "//run.googleapis.com/" + wp.GetName()
	return &invMade{
		assets:  []invAsset{{name, "run.googleapis.com/WorkerPool", false, false}},
		removed: []string{name},
		remove: func(ctx context.Context) error {
			op, err := pc.DeleteWorkerPool(ctx, &runpb.DeleteWorkerPoolRequest{Name: wp.GetName()})
			if err == nil {
				_, err = op.Wait(ctx)
			}
			return err
		},
	}
}

// invAnalyticsHub (BigQuery's project): a data exchange and a listing of
// a dataset.
func invAnalyticsHub(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	addr := h.Endpoint(EnvAnalyticsHub)
	g, err := analyticshub.NewClient(ctx, option.WithEndpoint(addr), option.WithoutAuthentication(), instanceGRPC(), option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	keepClient(e, g.Close)
	bq, project := bigqueryClient(e.t, h)
	ds := "inv_share_" + invSuffix()
	if err := bq.Dataset(ds).Create(ctx, &bigquery.DatasetMetadata{Location: "US"}); err != nil {
		t.Fatalf("create dataset: %v", err)
	}
	e.later(func() { _ = bq.Dataset(ds).DeleteWithContents(context.Background()) })
	parent := "projects/" + project + "/locations/us"
	exID := "inv_exchange_" + invSuffix()
	ex, err := g.CreateDataExchange(ctx, &analyticshubpb.CreateDataExchangeRequest{Parent: parent, DataExchangeId: exID,
		DataExchange: &analyticshubpb.DataExchange{DisplayName: "Inventory", Description: "before"}})
	if err != nil {
		t.Fatalf("CreateDataExchange: %v", err)
	}
	e.later(func() {
		_ = g.DeleteDataExchange(context.Background(), &analyticshubpb.DeleteDataExchangeRequest{Name: ex.GetName()})
	})
	listing, err := g.CreateListing(ctx, &analyticshubpb.CreateListingRequest{Parent: ex.GetName(), ListingId: "inv_listing",
		Listing: &analyticshubpb.Listing{DisplayName: "Inventory", Source: &analyticshubpb.Listing_BigqueryDataset{
			BigqueryDataset: &analyticshubpb.Listing_BigQueryDatasetSource{Dataset: "projects/" + project + "/datasets/" + ds}}}})
	if err != nil {
		t.Fatalf("CreateListing: %v", err)
	}
	n := func(s string) string { return "//analyticshub.googleapis.com/" + s }
	return &invMade{
		assets: []invAsset{
			{n(ex.GetName()), "analyticshub.googleapis.com/DataExchange", false, false},
			{n(listing.GetName()), "analyticshub.googleapis.com/Listing", false, false},
		},
		updated: []string{n(ex.GetName())},
		update: func(ctx context.Context) error {
			_, err := g.UpdateDataExchange(ctx, &analyticshubpb.UpdateDataExchangeRequest{DataExchange: &analyticshubpb.DataExchange{
				Name: ex.GetName(), DisplayName: "Inventory", Description: "after"}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"description"}}})
			return err
		},
		removed: []string{n(listing.GetName())},
		remove: func(ctx context.Context) error {
			return g.DeleteListing(ctx, &analyticshubpb.DeleteListingRequest{Name: listing.GetName()})
		},
	}
}

// invDataTransfer (BigQuery's project): a scheduled query.
func invDataTransfer(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	g, _ := dataTransferClients(e.t, h)
	bq, project := bigqueryClient(e.t, h)
	ds := "inv_dts_" + invSuffix()
	if err := bq.Dataset(ds).Create(ctx, &bigquery.DatasetMetadata{Location: "US"}); err != nil {
		t.Fatalf("create dataset: %v", err)
	}
	e.later(func() { _ = bq.Dataset(ds).DeleteWithContents(context.Background()) })
	cfg, err := g.CreateTransferConfig(ctx, &datatransferpb.CreateTransferConfigRequest{Parent: "projects/" + project,
		TransferConfig: &datatransferpb.TransferConfig{DisplayName: "before", DataSourceId: "scheduled_query", Schedule: "every 24 hours",
			Destination: &datatransferpb.TransferConfig_DestinationDatasetId{DestinationDatasetId: ds},
			Params: mustStruct(t, map[string]any{"query": "SELECT 1 AS x", "destination_table_name_template": "inv",
				"write_disposition": "WRITE_TRUNCATE"})}})
	if err != nil {
		t.Fatalf("CreateTransferConfig: %v", err)
	}
	e.later(func() {
		_ = g.DeleteTransferConfig(context.Background(), &datatransferpb.DeleteTransferConfigRequest{Name: cfg.GetName()})
	})
	// Named by the project's number, by the API and Google's asset name.
	name := "//bigquerydatatransfer.googleapis.com/" + cfg.GetName()
	return &invMade{
		assets:  []invAsset{{name, "bigquerydatatransfer.googleapis.com/TransferConfig", false, false}},
		updated: []string{name},
		update: func(ctx context.Context) error {
			_, err := g.UpdateTransferConfig(ctx, &datatransferpb.UpdateTransferConfigRequest{TransferConfig: &datatransferpb.TransferConfig{
				Name: cfg.GetName(), DisplayName: "after"}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"display_name"}}})
			return err
		},
		removed: []string{name},
		remove: func(ctx context.Context) error {
			return g.DeleteTransferConfig(ctx, &datatransferpb.DeleteTransferConfigRequest{Name: cfg.GetName()})
		},
	}
}

// TestGcloudAsset2366Round5 (crossservice): gcloud asset list,
// search-all-resources and get-history over round 5's types: a
// certificate map, a notification channel and an API key, made through
// their own official clients.
func TestGcloudAsset2366Round5(t *testing.T) {
	h := New(t)
	rm := h.Endpoint(EnvResourceManager)
	h.Endpoint(EnvMetadata)
	ctx := h.Context()
	e := invProject(t, h, rm, "agr5-")
	opts := computeAt(t, h)
	cm, err := certificatemanager.NewRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cm.Close() })
	mop, err := cm.CreateCertificateMap(ctx, &certificatemanagerpb.CreateCertificateMapRequest{Parent: "projects/" + e.project + "/locations/global",
		CertificateMapId: "gx-map"})
	m := invWait[*certificatemanagerpb.CertificateMap](t, "CreateCertificateMap", mop, err, ctx)
	t.Cleanup(func() {
		if op, err := cm.DeleteCertificateMap(context.Background(), &certificatemanagerpb.DeleteCertificateMapRequest{Name: m.GetName()}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	nc, err := monitoring.NewNotificationChannelClient(ctx, option.WithEndpoint(shardEndpoint(h, "CLOUDBURROW_TEST_RUN_MONITORING", EnvMonitoring)),
		option.WithoutAuthentication(), instanceGRPC(), option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = nc.Close() })
	ch, err := nc.CreateNotificationChannel(ctx, &monitoringpb.CreateNotificationChannelRequest{Name: "projects/" + e.project,
		NotificationChannel: &monitoringpb.NotificationChannel{Type: "email", DisplayName: "gx",
			Labels: map[string]string{"email_address": "gx@example.com"}}})
	if err != nil {
		t.Fatalf("CreateNotificationChannel: %v", err)
	}
	t.Cleanup(func() {
		_ = nc.DeleteNotificationChannel(context.Background(), &monitoringpb.DeleteNotificationChannelRequest{Name: ch.GetName(), Force: true})
	})
	keys, err := ak.NewService(ctx, option.WithEndpoint("http://"+shardEndpoint(h, "CLOUDBURROW_TEST_RUN_APIKEYS", EnvAPIKeys)+"/"),
		option.WithoutAuthentication(), option.WithHTTPClient(instanceHTTPClient(t, h))) // a key's string needs a credential (#3386)
	if err != nil {
		t.Fatal(err)
	}
	key := "projects/" + e.project + "/locations/global/keys/gx-key"
	if _, err := keys.Projects.Locations.Keys.Create("projects/"+e.project+"/locations/global", &ak.V2Key{DisplayName: "gx"}).
		KeyId("gx-key").Context(ctx).Do(); err != nil {
		t.Fatalf("keys.create: %v", err)
	}
	t.Cleanup(func() { _, _ = keys.Projects.Locations.Keys.Delete(key).Context(context.Background()).Do() })

	want := map[string]string{
		"//certificatemanager.googleapis.com/" + m.GetName():          "certificatemanager.googleapis.com/CertificateMap",
		"//monitoring.googleapis.com/" + invByNumber(ch.GetName(), e): "monitoring.googleapis.com/NotificationChannel",
		"//apikeys.googleapis.com/" + key:                             "apikeys.googleapis.com/Key",
	}
	types := "--asset-types=certificatemanager.googleapis.com/CertificateMap,monitoring.googleapis.com/NotificationChannel,apikeys.googleapis.com/Key"
	g := newGcloudSession(t, h)
	var listed []struct {
		Name, AssetType string
		Resource        struct{ Data map[string]any }
	}
	out := g.must("asset", "list", "--project="+e.project, types, "--content-type=resource", "--format=json")
	if err := json.Unmarshal([]byte(out), &listed); err != nil {
		t.Fatalf("asset list: %v: %s", err, out)
	}
	got := map[string]string{}
	for _, a := range listed {
		if len(a.Resource.Data) > 0 {
			got[a.Name] = a.AssetType
		}
	}
	for n, ty := range want {
		if got[n] != ty {
			t.Errorf("asset list: %s is %q, want %s with data (%s)", n, got[n], ty, out)
		}
	}
	out = g.must("asset", "search-all-resources", "--scope=projects/"+e.project, types, "--format=json")
	var found []struct{ Name, AssetType string }
	if err := json.Unmarshal([]byte(out), &found); err != nil {
		t.Fatalf("search-all-resources: %v: %s", err, out)
	}
	got = map[string]string{}
	for _, r := range found {
		got[r.Name] = r.AssetType
	}
	for n, ty := range want {
		if got[n] != ty {
			t.Errorf("search-all-resources: %s is %q, want %s (%s)", n, got[n], ty, out)
		}
	}
	mapAsset := "//certificatemanager.googleapis.com/" + m.GetName()
	out = g.must("asset", "get-history", "--project="+e.project, "--asset-names="+mapAsset, "--content-type=resource",
		"--start-time="+time.Now().Add(-time.Hour).UTC().Format(time.RFC3339), "--format=json")
	if !strings.Contains(out, `"name": "`+mapAsset+`"`) || !strings.Contains(out, `"assetType": "certificatemanager.googleapis.com/CertificateMap"`) {
		t.Errorf("get-history = %s", out)
	}
}

// TestTerraformCloudAsset2366Round5 (crossservice): a certificate map, a
// notification channel and an API key applied by Terraform are found by
// the google_cloud_asset_search_all_resources data source.
func TestTerraformCloudAsset2366Round5(t *testing.T) {
	h := New(t)
	rm := shardEndpoint(h, "CLOUDBURROW_TEST_RUN_RESOURCEMANAGER", EnvResourceManager)
	h.Endpoint(EnvMetadata)
	computeAt(t, h) // skips without Compute Engine
	shardEndpoint(h, "CLOUDBURROW_TEST_RUN_MONITORING", EnvMonitoring)
	e := invProject(t, h, rm, "atr5-")
	m := newTFModule(t)
	m.flags = append(m.flags, "--intercept-hardcoded")
	m.write(fmt.Sprintf(`
resource "google_certificate_manager_certificate_map" "m" {
  project = %[1]q
  name    = "tf-map"
}

resource "google_monitoring_notification_channel" "c" {
  project      = %[1]q
  display_name = "tf-channel"
  type         = "email"
  labels       = { email_address = "tf@example.com" }
}

resource "google_apikeys_key" "k" {
  project      = %[1]q
  name         = "tf-key"
  display_name = "tf-key"
}

data "google_cloud_asset_search_all_resources" "r5" {
  scope       = "projects/%[1]s"
  asset_types = ["certificatemanager.googleapis.com/CertificateMap", "monitoring.googleapis.com/NotificationChannel", "apikeys.googleapis.com/Key"]
  depends_on  = [google_certificate_manager_certificate_map.m, google_monitoring_notification_channel.c, google_apikeys_key.k]
}

output "found" {
  value = sort([for r in data.google_cloud_asset_search_all_resources.r5.results : "${r.asset_type} ${r.name}"])
}
`, e.project))
	m.must("init", "-input=false", "-no-color")
	m.apply()
	var found []string
	if err := json.Unmarshal([]byte(m.stdout("output", "-json", "found")), &found); err != nil {
		t.Fatalf("output: %v", err)
	}
	joined := strings.Join(found, "\n")
	for _, w := range []string{
		"apikeys.googleapis.com/Key //apikeys.googleapis.com/projects/" + e.project + "/locations/global/keys/tf-key",
		"certificatemanager.googleapis.com/CertificateMap //certificatemanager.googleapis.com/projects/" + e.project + "/locations/global/certificateMaps/tf-map",
		"monitoring.googleapis.com/NotificationChannel //monitoring.googleapis.com/projects/" + e.number + "/notificationChannels/",
	} {
		if !strings.Contains(joined, w) {
			t.Errorf("the data source found %v, want %s", found, w)
		}
	}
	m.planClean()
	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
}

func invEventarcAdvanced(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	h.Endpoint(EnvRun)
	ec, err := eventarc.NewClient(ctx, runClientOptions(h)...)
	if err != nil {
		t.Fatal(err)
	}
	keepClient(e, ec.Close)
	parent := "projects/" + e.project + "/locations/us-central1"
	bop, err := ec.CreateMessageBus(ctx, &eventarcpb.CreateMessageBusRequest{Parent: parent, MessageBusId: "inv-bus",
		MessageBus: &eventarcpb.MessageBus{DisplayName: "before"}})
	bus := invWait[*eventarcpb.MessageBus](t, "CreateMessageBus", bop, err, ctx)
	pop, err := ec.CreatePipeline(ctx, &eventarcpb.CreatePipelineRequest{Parent: parent, PipelineId: "inv-pipe",
		Pipeline: &eventarcpb.Pipeline{Destinations: []*eventarcpb.Pipeline_Destination{{
			DestinationDescriptor: &eventarcpb.Pipeline_Destination_HttpEndpoint_{HttpEndpoint: &eventarcpb.Pipeline_Destination_HttpEndpoint{
				Uri: "https://inventory.example.com/hook"}},
			NetworkConfig: &eventarcpb.Pipeline_Destination_NetworkConfig{
				NetworkAttachment: "projects/" + e.project + "/regions/us-central1/networkAttachments/inv-att"}}}}})
	pl := invWait[*eventarcpb.Pipeline](t, "CreatePipeline", pop, err, ctx)
	eop, err := ec.CreateEnrollment(ctx, &eventarcpb.CreateEnrollmentRequest{Parent: parent, EnrollmentId: "inv-enroll",
		Enrollment: &eventarcpb.Enrollment{CelMatch: `message.type == "com.example.inventory"`, MessageBus: bus.GetName(), Destination: pl.GetName()}})
	en := invWait[*eventarcpb.Enrollment](t, "CreateEnrollment", eop, err, ctx)
	sop, err := ec.CreateGoogleApiSource(ctx, &eventarcpb.CreateGoogleApiSourceRequest{Parent: parent, GoogleApiSourceId: "inv-source",
		GoogleApiSource: &eventarcpb.GoogleApiSource{Destination: bus.GetName()}})
	src := invWait[*eventarcpb.GoogleApiSource](t, "CreateGoogleApiSource", sop, err, ctx)
	e.later(func() {
		bg := context.Background()
		if op, err := ec.DeleteGoogleApiSource(bg, &eventarcpb.DeleteGoogleApiSourceRequest{Name: src.GetName()}); err == nil {
			_, _ = op.Wait(bg)
		}
		if op, err := ec.DeleteEnrollment(bg, &eventarcpb.DeleteEnrollmentRequest{Name: en.GetName()}); err == nil {
			_, _ = op.Wait(bg)
		}
		if op, err := ec.DeletePipeline(bg, &eventarcpb.DeletePipelineRequest{Name: pl.GetName()}); err == nil {
			_, _ = op.Wait(bg)
		}
		if op, err := ec.DeleteMessageBus(bg, &eventarcpb.DeleteMessageBusRequest{Name: bus.GetName()}); err == nil {
			_, _ = op.Wait(bg)
		}
	})
	n := func(s string) string { return "//eventarc.googleapis.com/" + s }
	return &invMade{
		assets: []invAsset{
			{n(bus.GetName()), "eventarc.googleapis.com/MessageBus", false, false},
			{n(pl.GetName()), "eventarc.googleapis.com/Pipeline", false, false},
			{n(en.GetName()), "eventarc.googleapis.com/Enrollment", false, false},
			{n(src.GetName()), "eventarc.googleapis.com/GoogleApiSource", false, false},
		},
		updated: []string{n(bus.GetName())},
		update: func(ctx context.Context) error {
			op, err := ec.UpdateMessageBus(ctx, &eventarcpb.UpdateMessageBusRequest{MessageBus: &eventarcpb.MessageBus{Name: bus.GetName(),
				DisplayName: "after"}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"display_name"}}})
			if err == nil {
				_, err = op.Wait(ctx)
			}
			return err
		},
		removed: []string{n(src.GetName())},
		remove: func(ctx context.Context) error {
			op, err := ec.DeleteGoogleApiSource(ctx, &eventarcpb.DeleteGoogleApiSourceRequest{Name: src.GetName()})
			if err == nil {
				_, err = op.Wait(ctx)
			}
			return err
		},
	}
}

func invArtifactRegistryRule(t *testing.T, h *Harness, ctx context.Context, e invEnv) *invMade {
	h.Endpoint(EnvRun)
	ar, err := artifactregistry.NewClient(ctx, runClientOptions(h)...)
	if err != nil {
		t.Fatal(err)
	}
	keepClient(e, ar.Close)
	parent := "projects/" + e.project + "/locations/us-central1"
	op, err := ar.CreateRepository(ctx, &arpb.CreateRepositoryRequest{Parent: parent, RepositoryId: "inv-rules",
		Repository: &arpb.Repository{Format: arpb.Repository_DOCKER}})
	repo := invWait[*arpb.Repository](t, "CreateRepository", op, err, ctx)
	rule, err := ar.CreateRule(ctx, &arpb.CreateRuleRequest{Parent: repo.GetName(), RuleId: "deny-old", Rule: &arpb.Rule{
		Action: arpb.Rule_DENY, Operation: arpb.Rule_DOWNLOAD, PackageId: "app"}})
	if err != nil {
		t.Fatalf("CreateRule: %v", err)
	}
	e.later(func() {
		if op, err := ar.DeleteRepository(context.Background(), &arpb.DeleteRepositoryRequest{Name: repo.GetName()}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	// Google names rules by project number.
	name := "//artifactregistry.googleapis.com/" + invByNumber(rule.GetName(), e)
	return &invMade{
		assets:  []invAsset{{name, "artifactregistry.googleapis.com/Rule", false, false}},
		updated: []string{name},
		update: func(ctx context.Context) error {
			_, err := ar.UpdateRule(ctx, &arpb.UpdateRuleRequest{Rule: &arpb.Rule{Name: rule.GetName(), Action: arpb.Rule_DENY,
				Operation: arpb.Rule_DOWNLOAD, PackageId: "app2"}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"package_id"}}})
			return err
		},
		removed: []string{name},
		remove: func(ctx context.Context) error {
			return ar.DeleteRule(ctx, &arpb.DeleteRuleRequest{Name: rule.GetName()})
		},
	}
}
