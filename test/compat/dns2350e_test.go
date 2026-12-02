//go:build compat

package compat

import (
	"context"
	"strings"
	"testing"
	"time"

	certificatemanager "cloud.google.com/go/certificatemanager/apiv1"
	"cloud.google.com/go/certificatemanager/apiv1/certificatemanagerpb"
	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	dnsv1 "google.golang.org/api/dns/v1"
	"google.golang.org/protobuf/proto"
)

// Cloud DNS round 4 (#2350): what other services keep in a network's DNS,
// and the names Compute Engine's internal DNS answers.

// covers: google.cloud.certificatemanager.v1.CertificateManager/CreateDnsAuthorization, google.cloud.certificatemanager.v1.CertificateManager/CreateCertificate, google.cloud.certificatemanager.v1.CertificateManager/GetCertificate, dns.managedZones.create, dns.changes.create
//
// TestCertificateManagerDNSAuthorizationCNAME2350, the official
// certificatemanager/apiv1 REST and dns/v1 clients, as
// certificate-manager/docs/dns-authorizations and
// certificate-manager/docs/troubleshooting describe a Google-managed
// certificate with DNS authorization: until the authorization's CNAME is
// in public DNS the certificate is PROVISIONING, its authorization
// attempts FAILED with CONFIG (CNAME_MISMATCH) and its provisioning issue
// AUTHORIZATION_ISSUE; a CNAME with another target does not authorize it;
// once a Cloud DNS public zone has the CNAME the authorization gives, the
// certificate is ACTIVE with a certificate.
func TestCertificateManagerDNSAuthorizationCNAME2350(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvCompute) // skips without it
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	t.Cleanup(cancel)
	c, err := certificatemanager.NewRESTClient(ctx, computeOpts(t, h)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	svc := dnsClient(t, h)
	p := h.Project()
	g := "projects/" + p + "/locations/global"
	sfx := dnsSuffix()
	domain := "cn" + sfx + ".example.com"
	dop, err := c.CreateDnsAuthorization(ctx, &certificatemanagerpb.CreateDnsAuthorizationRequest{Parent: g, DnsAuthorizationId: "r4dns-" + sfx,
		DnsAuthorization: &certificatemanagerpb.DnsAuthorization{Domain: domain}})
	if err != nil {
		t.Fatal(err)
	}
	da, err := dop.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = c.DeleteDnsAuthorization(context.Background(), &certificatemanagerpb.DeleteDnsAuthorizationRequest{Name: da.GetName()})
	})
	rr := da.GetDnsResourceRecord()
	name := g + "/certificates/r4cert-" + sfx
	op, err := c.CreateCertificate(ctx, &certificatemanagerpb.CreateCertificateRequest{Parent: g, CertificateId: "r4cert-" + sfx,
		Certificate: &certificatemanagerpb.Certificate{Type: &certificatemanagerpb.Certificate_Managed{Managed: &certificatemanagerpb.Certificate_ManagedCertificate{
			Domains: []string{"*." + domain, domain}, DnsAuthorizations: []string{da.GetName()}}}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := op.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if op, err := c.DeleteCertificate(context.Background(), &certificatemanagerpb.DeleteCertificateRequest{Name: name}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	pending := func(what string) {
		t.Helper()
		// Held for a few of the checker's rounds.
		time.Sleep(8 * time.Second)
		cert, err := c.GetCertificate(ctx, &certificatemanagerpb.GetCertificateRequest{Name: name})
		if err != nil {
			t.Fatal(err)
		}
		mg := cert.GetManaged()
		if mg.GetState() != certificatemanagerpb.Certificate_ManagedCertificate_PROVISIONING || cert.GetPemCertificate() != "" ||
			mg.GetProvisioningIssue().GetReason() != certificatemanagerpb.Certificate_ManagedCertificate_ProvisioningIssue_AUTHORIZATION_ISSUE ||
			len(mg.GetAuthorizationAttemptInfo()) != 2 {
			t.Fatalf("%s: %v", what, cert)
		}
		for _, at := range mg.GetAuthorizationAttemptInfo() {
			if at.GetState() != certificatemanagerpb.Certificate_ManagedCertificate_AuthorizationAttemptInfo_FAILED ||
				at.GetFailureReason() != certificatemanagerpb.Certificate_ManagedCertificate_AuthorizationAttemptInfo_CONFIG ||
				!strings.Contains(at.GetDetails(), "CNAME_MISMATCH") {
				t.Errorf("%s: attempt %v", what, at)
			}
		}
	}
	pending("without the CNAME")

	zone := "ct-r4cm-" + sfx
	if _, err := svc.ManagedZones.Create(p, &dnsv1.ManagedZone{Name: zone, DnsName: domain + ".", Description: ""}).Do(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dnsDeleteZone(svc, p, zone) })
	wrong := &dnsv1.ResourceRecordSet{Name: rr.GetName(), Type: "CNAME", Ttl: 300, Rrdatas: []string{"other.example.net."}}
	if _, err := svc.Changes.Create(p, zone, &dnsv1.Change{Additions: []*dnsv1.ResourceRecordSet{wrong}}).Do(); err != nil {
		t.Fatal(err)
	}
	pending("with a CNAME of another target")

	if _, err := svc.Changes.Create(p, zone, &dnsv1.Change{Deletions: []*dnsv1.ResourceRecordSet{wrong},
		Additions: []*dnsv1.ResourceRecordSet{{Name: rr.GetName(), Type: rr.GetType(), Ttl: 300, Rrdatas: []string{rr.GetData()}}}}).Do(); err != nil {
		t.Fatal(err)
	}
	var cert *certificatemanagerpb.Certificate
	if !dnsEventually(30*time.Second, func() bool {
		cert, err = c.GetCertificate(ctx, &certificatemanagerpb.GetCertificateRequest{Name: name})
		return err == nil && cert.GetManaged().GetState() == certificatemanagerpb.Certificate_ManagedCertificate_ACTIVE
	}) {
		t.Fatalf("with the CNAME in a public zone: %v, %v; want ACTIVE", cert, err)
	}
	if !strings.Contains(cert.GetPemCertificate(), "BEGIN CERTIFICATE") || cert.GetManaged().GetProvisioningIssue() != nil {
		t.Errorf("the ACTIVE certificate: %v", cert)
	}
	for _, at := range cert.GetManaged().GetAuthorizationAttemptInfo() {
		if at.GetState() != certificatemanagerpb.Certificate_ManagedCertificate_AuthorizationAttemptInfo_AUTHORIZED {
			t.Errorf("an attempt of the ACTIVE certificate: %v", at)
		}
	}
}

// covers: dns.managedZones.create, compute.globalForwardingRules.insert, compute.globalAddresses.insert, compute.instances.setMetadata, compute.instanceGroups.insert, compute.instanceGroups.addInstances
//
// TestCloudDNSRound4FromVMs2350, the official dns/v1 and compute/apiv1
// clients, from a VM on the default network:
//   - Compute Engine's global internal name of another VM of its region,
//     INSTANCE.c.PROJECT.internal (compute/docs/internal-dns), and
//     metadata.google.internal;
//   - with VmDnsSetting GlobalDefault in its metadata
//     (compute/docs/networking/migrate-to-zonal-dns), the global search
//     path, c.PROJECT.internal google.internal;
//   - a forwarding zone whose target is an internal passthrough Network
//     Load Balancer's address (dns/docs/zones/forwarding-zones, "Type 1"
//     targets), answered by the DNS server on its backend VM once a
//     firewall rule lets 35.199.192.0/19 in;
//   - a Private Service Connect endpoint for Google APIs' name,
//     storage-ENDPOINT.p.googleapis.com
//     (vpc/docs/configure-private-service-connect-apis), at the
//     endpoint's address.
func TestCloudDNSRound4FromVMs2350(t *testing.T) {
	h := New(t)
	svc := dnsClient(t, h)
	opts := computeOpts(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	t.Cleanup(cancel)
	p := h.Project()
	const zone, region = "us-central1-a", "us-central1"
	sfx := dnsSuffix()
	def := "projects/" + p + "/global/networks/default"
	dnsd := buildDNSD(ctx, t)
	wait := func(op *computeapi.Operation, err error) {
		t.Helper()
		if err == nil {
			err = op.Wait(ctx)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	vms := newVPCVMs(ctx, t, h, zone)
	srv, cli := "ct-r4srv-"+sfx, "ct-r4cli-"+sfx
	ips := vms.make(map[string]*computepb.NetworkInterface{srv: {Network: proto.String("global/networks/default")},
		cli: {Network: proto.String("global/networks/default")}})
	vms.push(srv, dnsd, "/tmp/dnsd", "sudo systemd-run --unit=dnsd /tmp/dnsd -ip 10.99.0.4")
	vms.push(cli, dnsd, "/tmp/dnsd", "true")
	dig := func(name, typ string) string {
		return strings.TrimSpace(vms.run(cli, "/tmp/dnsd -dig "+name+" -type "+typ))
	}
	eventually := func(what, name, typ, want string) {
		t.Helper()
		if !dnsEventually(90*time.Second, func() bool { return strings.Contains(dig(name, typ), want) }) {
			t.Fatalf("%s: dig %s %s on the VM = %q; want %s", what, name, typ, dig(name, typ), want)
		}
	}

	// Global internal names.
	eventually("the global internal name of a VM of the region", srv+".c."+p+".internal.", "A", ips[srv])
	eventually("metadata.google.internal", "metadata.google.internal.", "A", "169.254.169.254")
	insts, err := computeapi.NewInstancesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	in, err := insts.Get(ctx, &computepb.GetInstanceRequest{Project: p, Zone: zone, Instance: cli})
	if err != nil {
		t.Fatal(err)
	}
	md := in.GetMetadata()
	md.Items = append(md.Items, &computepb.Items{Key: proto.String("VmDnsSetting"), Value: proto.String("GlobalDefault")})
	wait(insts.SetMetadata(ctx, &computepb.SetMetadataInstanceRequest{Project: p, Zone: zone, Instance: cli, MetadataResource: md}))
	vms.eventually("the global search path with VmDnsSetting GlobalDefault", cli, "grep '^search ' /etc/resolv.conf",
		"search c."+p+".internal google.internal")

	// A forwarding zone to an internal passthrough Network Load Balancer.
	fws, err := computeapi.NewFirewallsRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	fw := "ct-r4fw-" + sfx
	wait(fws.Insert(ctx, &computepb.InsertFirewallRequest{Project: p, FirewallResource: &computepb.Firewall{Name: proto.String(fw),
		Network: proto.String("global/networks/default"), SourceRanges: []string{"35.199.192.0/19", "35.191.0.0/16", "130.211.0.0/22"},
		Allowed: []*computepb.Allowed{{IPProtocol: proto.String("tcp"), Ports: []string{"53"}}, {IPProtocol: proto.String("udp"), Ports: []string{"53"}}}}}))
	t.Cleanup(func() {
		if op, err := fws.Delete(context.Background(), &computepb.DeleteFirewallRequest{Project: p, Firewall: fw}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	igs, err := computeapi.NewInstanceGroupsRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	group := "ct-r4ig-" + sfx
	wait(igs.Insert(ctx, &computepb.InsertInstanceGroupRequest{Project: p, Zone: zone, InstanceGroupResource: &computepb.InstanceGroup{
		Name: proto.String(group), Network: proto.String(def)}}))
	t.Cleanup(func() {
		if op, err := igs.Delete(context.Background(), &computepb.DeleteInstanceGroupRequest{Project: p, Zone: zone, InstanceGroup: group}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	wait(igs.AddInstances(ctx, &computepb.AddInstancesInstanceGroupRequest{Project: p, Zone: zone, InstanceGroup: group,
		InstanceGroupsAddInstancesRequestResource: &computepb.InstanceGroupsAddInstancesRequest{
			Instances: []*computepb.InstanceReference{{Instance: proto.String("zones/" + zone + "/instances/" + srv)}}}}))
	internalLB(ctx, t, opts, p, region, def, "", "ct-r4ilb-"+sfx, "projects/"+p+"/zones/"+zone+"/instanceGroups/"+group, 53)
	frs, _ := computeapi.NewForwardingRulesRESTClient(ctx, opts...)
	rule, err := frs.Get(ctx, &computepb.GetForwardingRuleRequest{Project: p, Region: region, ForwardingRule: "ct-r4ilb-" + sfx})
	if err != nil {
		t.Fatal(err)
	}
	fz, fd := "ct-r4fwd-"+sfx, "ilb"+sfx+".example."
	if _, err := svc.ManagedZones.Create(p, &dnsv1.ManagedZone{Name: fz, DnsName: fd, Description: "", Visibility: "private",
		PrivateVisibilityConfig: &dnsv1.ManagedZonePrivateVisibilityConfig{Networks: []*dnsv1.ManagedZonePrivateVisibilityConfigNetwork{{NetworkUrl: def}}},
		ForwardingConfig: &dnsv1.ManagedZoneForwardingConfig{TargetNameServers: []*dnsv1.ManagedZoneForwardingConfigNameServerTarget{
			{Ipv4Address: rule.GetIPAddress()}}}}).Do(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dnsDeleteZone(svc, p, fz) })
	eventually("a forwarding zone to an internal passthrough load balancer", "host."+fd, "A", "10.99.0.4")

	// A Private Service Connect endpoint for Google APIs.
	gaddrs, _ := computeapi.NewGlobalAddressesRESTClient(ctx, opts...)
	gfr, _ := computeapi.NewGlobalForwardingRulesRESTClient(ctx, opts...)
	ep := "r4ep" + sfx
	epIP := "10.31." + itoa(int(time.Now().UnixNano()%200)+1) + ".5"
	wait(gaddrs.Insert(ctx, &computepb.InsertGlobalAddressRequest{Project: p, AddressResource: &computepb.Address{
		Name: proto.String(ep), AddressType: proto.String("INTERNAL"), Purpose: proto.String("PRIVATE_SERVICE_CONNECT"),
		Address: proto.String(epIP), Network: proto.String(def)}}))
	t.Cleanup(func() {
		if op, err := gaddrs.Delete(context.Background(), &computepb.DeleteGlobalAddressRequest{Project: p, Address: ep}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	wait(gfr.Insert(ctx, &computepb.InsertGlobalForwardingRuleRequest{Project: p, ForwardingRuleResource: &computepb.ForwardingRule{
		Name: proto.String(ep), Target: proto.String("all-apis"), Network: proto.String(def), IPAddress: proto.String("global/addresses/" + ep)}}))
	t.Cleanup(func() {
		if op, err := gfr.Delete(context.Background(), &computepb.DeleteGlobalForwardingRuleRequest{Project: p, ForwardingRule: ep}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	eventually("a Private Service Connect endpoint for Google APIs", "storage-"+ep+".p.googleapis.com.", "A", epIP)
}
