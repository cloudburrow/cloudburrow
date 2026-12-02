//go:build compat

package compat

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"cloud.google.com/go/iam/apiv1/iampb"
	sdpb "cloud.google.com/go/servicedirectory/apiv1/servicedirectorypb"
	sdbeta "cloud.google.com/go/servicedirectory/apiv1beta1"
	"github.com/googleapis/gax-go/v2/apierror"
	"golang.org/x/crypto/ssh"
	dnsv1 "google.golang.org/api/dns/v1"
	"google.golang.org/api/option"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/cloudburrow/cloudburrow/internal/resource"
)

// Service Directory round 2 (#2357): forwarding rules'
// serviceDirectoryRegistrations, through the official Compute Engine and
// Service Directory Go clients.

// sdCode is a call's code, over gRPC or REST.
func sdCode(err error) codes.Code {
	var ae *apierror.APIError
	if errors.As(err, &ae) {
		return ae.GRPCStatus().Code()
	}
	return status.Code(err)
}

// TestInternalLBRegisteredInServiceDirectoryFromAVM2357: an internal
// passthrough Network Load Balancer's forwarding rule with
// serviceDirectoryRegistrations registers RULE-PORT endpoints at its
// address in an existing service (configuring-ilb-in-sd); the Service
// Directory API can neither change nor delete them, nor delete the service
// while the rule exists; a VM on the network resolves the service through
// a Service Directory zone to the load balancer's address; deleting the
// rule deletes the endpoints, and the name stops resolving.
// covers: compute.forwardingRules.insert, compute.forwardingRules.get, compute.forwardingRules.delete, google.cloud.servicedirectory.v1.RegistrationService/GetEndpoint, google.cloud.servicedirectory.v1.RegistrationService/UpdateEndpoint, google.cloud.servicedirectory.v1.RegistrationService/DeleteEndpoint, google.cloud.servicedirectory.v1.RegistrationService/DeleteService, google.cloud.servicedirectory.v1.LookupService/ResolveService
func TestInternalLBRegisteredInServiceDirectoryFromAVM2357(t *testing.T) {
	h := New(t)
	opts := computeOpts(t, h)
	addr := h.Endpoint(EnvCompute)
	reg := sdClients(t, h)["grpc"].reg
	dns := dnsClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	t.Cleanup(cancel)
	nets, err := computeapi.NewNetworksRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	subs, _ := computeapi.NewSubnetworksRESTClient(ctx, opts...)
	insts, _ := computeapi.NewInstancesRESTClient(ctx, opts...)
	hcs, _ := computeapi.NewRegionHealthChecksRESTClient(ctx, opts...)
	bss, _ := computeapi.NewRegionBackendServicesRESTClient(ctx, opts...)
	frs, _ := computeapi.NewForwardingRulesRESTClient(ctx, opts...)
	p := h.Project()
	const zone, region = "us-central1-a", "us-central1"
	sfx := sdSuffix()
	vpc, vm, rule := "ct-sdilb-"+sfx, "ct-sdvm-"+sfx, "ct-sdfr-"+sfx
	nsID := "ct-ilbns-" + sfx
	ns := "projects/" + p + "/locations/" + region + "/namespaces/" + nsID
	dnsZone, domain := "ct-sdilbz-"+sfx, "ilb"+sfx+".internal."
	wait := func(op *computeapi.Operation, err error) {
		t.Helper()
		if err == nil {
			err = op.Wait(ctx)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		c := context.Background()
		for _, del := range []func() (*computeapi.Operation, error){
			func() (*computeapi.Operation, error) {
				return insts.Delete(c, &computepb.DeleteInstanceRequest{Project: p, Zone: zone, Instance: vm})
			},
			func() (*computeapi.Operation, error) {
				return frs.Delete(c, &computepb.DeleteForwardingRuleRequest{Project: p, Region: region, ForwardingRule: rule})
			},
			func() (*computeapi.Operation, error) {
				return bss.Delete(c, &computepb.DeleteRegionBackendServiceRequest{Project: p, Region: region, BackendService: rule})
			},
			func() (*computeapi.Operation, error) {
				return hcs.Delete(c, &computepb.DeleteRegionHealthCheckRequest{Project: p, Region: region, HealthCheck: rule})
			},
			func() (*computeapi.Operation, error) {
				return subs.Delete(c, &computepb.DeleteSubnetworkRequest{Project: p, Region: region, Subnetwork: vpc})
			},
		} {
			if op, err := del(); err == nil {
				_ = op.Wait(c)
			}
		}
		dnsDeleteZone(dns, p, dnsZone)
		_ = reg.DeleteNamespace(c, &sdpb.DeleteNamespaceRequest{Name: ns})
		if op, err := nets.Delete(c, &computepb.DeleteNetworkRequest{Project: p, Network: vpc}); err == nil {
			_ = op.Wait(c)
		}
	})
	wait(nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: p, NetworkResource: &computepb.Network{
		Name: proto.String(vpc), AutoCreateSubnetworks: proto.Bool(false)}}))
	netLink := "projects/" + p + "/global/networks/" + vpc
	wait(subs.Insert(ctx, &computepb.InsertSubnetworkRequest{Project: p, Region: region, SubnetworkResource: &computepb.Subnetwork{
		Name: proto.String(vpc), Network: proto.String(netLink), IpCidrRange: proto.String("10.73.0.0/24")}}))
	if _, err := reg.CreateNamespace(ctx, &sdpb.CreateNamespaceRequest{Parent: "projects/" + p + "/locations/" + region, NamespaceId: nsID,
		Namespace: &sdpb.Namespace{}}); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.CreateService(ctx, &sdpb.CreateServiceRequest{Parent: ns, ServiceId: "web", Service: &sdpb.Service{}}); err != nil {
		t.Fatal(err)
	}
	// The Service Directory zone on the network, before the VM.
	if _, err := dns.ManagedZones.Create(p, &dnsv1.ManagedZone{Name: dnsZone, DnsName: domain, Description: "", Visibility: "private",
		PrivateVisibilityConfig: &dnsv1.ManagedZonePrivateVisibilityConfig{Networks: []*dnsv1.ManagedZonePrivateVisibilityConfigNetwork{{NetworkUrl: netLink}}},
		ServiceDirectoryConfig: &dnsv1.ManagedZoneServiceDirectoryConfig{Namespace: &dnsv1.ManagedZoneServiceDirectoryConfigNamespace{
			NamespaceUrl: "https://servicedirectory.googleapis.com/v1/" + ns}}}).Do(); err != nil {
		t.Fatal(err)
	}

	scope := "projects/" + p + "/regions/" + region + "/"
	wait(hcs.Insert(ctx, &computepb.InsertRegionHealthCheckRequest{Project: p, Region: region, HealthCheckResource: &computepb.HealthCheck{
		Name: proto.String(rule), Type: proto.String("TCP"), TcpHealthCheck: &computepb.TCPHealthCheck{Port: proto.Int32(80)}}}))
	wait(bss.Insert(ctx, &computepb.InsertRegionBackendServiceRequest{Project: p, Region: region, BackendServiceResource: &computepb.BackendService{
		Name: proto.String(rule), Protocol: proto.String("TCP"), LoadBalancingScheme: proto.String("INTERNAL"),
		HealthChecks: []string{scope + "healthChecks/" + rule}, Network: proto.String(netLink)}}))
	insertRule := func(name, service string) error {
		op, err := frs.Insert(ctx, &computepb.InsertForwardingRuleRequest{Project: p, Region: region, ForwardingRuleResource: &computepb.ForwardingRule{
			Name: proto.String(name), LoadBalancingScheme: proto.String("INTERNAL"), IPProtocol: proto.String("TCP"),
			Ports: []string{"80", "443"}, Network: proto.String(netLink), Subnetwork: proto.String(scope + "subnetworks/" + vpc),
			BackendService: proto.String(scope + "backendServices/" + rule),
			ServiceDirectoryRegistrations: []*computepb.ForwardingRuleServiceDirectoryRegistration{
				{Namespace: proto.String(nsID), Service: proto.String(service)}}}})
		if err == nil {
			err = op.Wait(ctx)
		}
		return err
	}
	if err := insertRule(rule+"x", "absent"); computeCode(err) != 404 {
		t.Fatalf("a rule naming an absent service: %v", err)
	}
	if err := insertRule(rule, "web"); err != nil {
		t.Fatal(err)
	}
	fr, err := frs.Get(ctx, &computepb.GetForwardingRuleRequest{Project: p, Region: region, ForwardingRule: rule})
	if err != nil || len(fr.GetServiceDirectoryRegistrations()) != 1 || fr.GetServiceDirectoryRegistrations()[0].GetService() != "web" {
		t.Fatalf("the rule = %v, %v", fr, err)
	}
	ip := fr.GetIPAddress()
	svc := ns + "/services/web"
	number := strconv.FormatInt(resource.ProjectNumber(p), 10)
	for _, port := range []int32{80, 443} {
		e, err := reg.GetEndpoint(ctx, &sdpb.GetEndpointRequest{Name: svc + "/endpoints/" + rule + "-" + strconv.Itoa(int(port))})
		if err != nil || e.GetAddress() != ip || e.GetPort() != port || e.GetNetwork() != "projects/"+number+"/locations/global/networks/"+vpc {
			t.Fatalf("the endpoint of port %d = %v, %v", port, e, err)
		}
	}
	if _, err := reg.UpdateEndpoint(ctx, &sdpb.UpdateEndpointRequest{Endpoint: &sdpb.Endpoint{Name: svc + "/endpoints/" + rule + "-80", Port: 81},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"port"}}}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("the API changed the rule's endpoint: %v", err)
	}
	if err := reg.DeleteEndpoint(ctx, &sdpb.DeleteEndpointRequest{Name: svc + "/endpoints/" + rule + "-80"}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("the API deleted the rule's endpoint: %v", err)
	}
	if err := reg.DeleteService(ctx, &sdpb.DeleteServiceRequest{Name: svc}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("the API deleted the service while the rule exists: %v", err)
	}

	// A VM of the network resolves web.DOMAIN to the load balancer.
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	sshPub, _ := ssh.NewPublicKey(pub)
	signer, _ := ssh.NewSignerFromKey(priv)
	keyLine := "tester:" + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub))) + " tester"
	wait(insts.Insert(ctx, &computepb.InsertInstanceRequest{Project: p, Zone: zone, InstanceResource: &computepb.Instance{
		Name:        proto.String(vm),
		MachineType: proto.String("zones/" + zone + "/machineTypes/e2-small"),
		Disks: []*computepb.AttachedDisk{{Boot: proto.Bool(true), AutoDelete: proto.Bool(true),
			InitializeParams: &computepb.AttachedDiskInitializeParams{SourceImage: proto.String("projects/debian-cloud/global/images/family/debian-12")}}},
		NetworkInterfaces: []*computepb.NetworkInterface{{Subnetwork: proto.String("regions/" + region + "/subnetworks/" + vpc)}},
		Metadata:          &computepb.Metadata{Items: []*computepb.Items{{Key: proto.String("ssh-keys"), Value: proto.String(keyLine)}}},
	}}))
	sshAddr := vmSSHAddress(t, addr, p, zone, vm)
	run := func(cmd string) string {
		t.Helper()
		deadline := time.Now().Add(3 * time.Minute)
		for {
			c, err := ssh.Dial("tcp", sshAddr, &ssh.ClientConfig{User: "tester", Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)},
				HostKeyCallback: ssh.InsecureIgnoreHostKey(), Timeout: 10 * time.Second})
			if err == nil {
				s, err2 := c.NewSession()
				if err2 == nil {
					b, _ := s.CombinedOutput(cmd)
					c.Close()
					return string(b)
				}
				c.Close()
				err = err2
			}
			if time.Now().After(deadline) {
				t.Fatalf("ssh %q: %v", cmd, err)
			}
			time.Sleep(2 * time.Second)
		}
	}
	resolve := func(name string) string {
		return strings.TrimSpace(run("getent ahostsv4 " + strings.TrimSuffix(name, ".") + " | awk 'NR==1{print $1}'"))
	}
	if !dnsEventually(90*time.Second, func() bool { return resolve("web."+domain) == ip }) {
		t.Fatalf("the VM resolves web.%s to %q, not the load balancer's %s", domain, resolve("web."+domain), ip)
	}
	if got := resolve(rule + "-443.web." + domain); got != ip {
		t.Errorf("the VM resolves the endpoint's own name to %q", got)
	}
	if out := run("getent hosts _web._tcp.web." + strings.TrimSuffix(domain, ".") + " || true"); strings.Contains(out, "NXDOMAIN") {
		t.Logf("SRV lookups are not getent's: %s", out)
	}

	// The rule's deletion takes its endpoints.
	wait(frs.Delete(ctx, &computepb.DeleteForwardingRuleRequest{Project: p, Region: region, ForwardingRule: rule}))
	r, err := sdClients(t, h)["grpc"].lookup.ResolveService(ctx, &sdpb.ResolveServiceRequest{Name: svc})
	if err != nil || len(r.GetService().GetEndpoints()) != 0 {
		t.Fatalf("the service after the rule's deletion: %v, %v", r, err)
	}
	if !dnsEventually(60*time.Second, func() bool { return resolve("web."+domain) == "" }) {
		t.Errorf("web.%s still resolves to %q after the rule's deletion", domain, resolve("web."+domain))
	}
	if err := reg.DeleteService(ctx, &sdpb.DeleteServiceRequest{Name: svc}); err != nil {
		t.Errorf("the service after the rule's deletion: %v", err)
	}
}

// TestPSCEndpointsRegisteredInServiceDirectory2357: an endpoint for Google
// APIs registers in its network's system-generated namespace
// (goog-psc-NETWORK-ID) in us-central1, a service SERVICE-ENDPOINT per
// API, with a Service Directory zone of p.googleapis.com on the network;
// another region on the same network is refused; the network's last
// endpoint takes the namespace and zone. An endpoint for a published
// service registers in the namespace it names (made when it does not
// exist) or goog-psc-default, a service of its name with its address,
// and the producer's domain name gets a NAMESPACE--REGION zone. v1beta1's
// workloads' IAM methods find no workload.
// covers: compute.globalForwardingRules.insert, compute.globalForwardingRules.get, compute.globalForwardingRules.delete, compute.forwardingRules.insert, compute.forwardingRules.get, compute.forwardingRules.delete, compute.serviceAttachments.insert, google.cloud.servicedirectory.v1beta1.RegistrationService/GetIamPolicy, google.cloud.servicedirectory.v1beta1.RegistrationService/TestIamPermissions
func TestPSCEndpointsRegisteredInServiceDirectory2357(t *testing.T) {
	h := New(t)
	opts := computeOpts(t, h)
	reg := sdClients(t, h)["rest"].reg
	dns := dnsClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)
	nets, err := computeapi.NewNetworksRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	subs, _ := computeapi.NewSubnetworksRESTClient(ctx, opts...)
	gaddrs, _ := computeapi.NewGlobalAddressesRESTClient(ctx, opts...)
	gfr, _ := computeapi.NewGlobalForwardingRulesRESTClient(ctx, opts...)
	fr, _ := computeapi.NewForwardingRulesRESTClient(ctx, opts...)
	sas, _ := computeapi.NewServiceAttachmentsRESTClient(ctx, opts...)
	p := h.Project()
	const region = "us-central1"
	sfx := sdSuffix()
	vpc := "ct-sdpsc-" + sfx
	netLink := "projects/" + p + "/global/networks/" + vpc
	wait := func(op *computeapi.Operation, err error) error {
		t.Helper()
		if err != nil {
			return err
		}
		return op.Wait(ctx)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	var cleanups []func()
	t.Cleanup(func() {
		for i := len(cleanups) - 1; i >= 0; i-- {
			cleanups[i]()
		}
	})
	later := func(f func()) { cleanups = append(cleanups, f) }
	must(wait(nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: p, NetworkResource: &computepb.Network{
		Name: proto.String(vpc), AutoCreateSubnetworks: proto.Bool(false)}})))
	later(func() {
		_ = wait(nets.Delete(context.Background(), &computepb.DeleteNetworkRequest{Project: p, Network: vpc}))
	})
	subnet := func(name, cidr, purpose string) {
		t.Helper()
		s := &computepb.Subnetwork{Name: proto.String(name), Network: proto.String(netLink), IpCidrRange: proto.String(cidr)}
		if purpose != "" {
			s.Purpose = proto.String(purpose)
		}
		must(wait(subs.Insert(ctx, &computepb.InsertSubnetworkRequest{Project: p, Region: region, SubnetworkResource: s})))
		later(func() {
			_ = wait(subs.Delete(context.Background(), &computepb.DeleteSubnetworkRequest{Project: p, Region: region, Subnetwork: name}))
		})
	}
	subnet("main-"+sfx, "10.74.0.0/24", "")
	subnet("nat-"+sfx, "10.74.1.0/24", "PRIVATE_SERVICE_CONNECT")
	n, err := nets.Get(ctx, &computepb.GetNetworkRequest{Project: p, Network: vpc})
	must(err)

	// Endpoints for Google APIs.
	for i, ip := range []string{"10.75.0.5", "10.75.0.6", "10.75.0.7"} {
		name := "sdip" + strconv.Itoa(i) + "-" + sfx
		must(wait(gaddrs.Insert(ctx, &computepb.InsertGlobalAddressRequest{Project: p, AddressResource: &computepb.Address{
			Name: proto.String(name), AddressType: proto.String("INTERNAL"), Purpose: proto.String("PRIVATE_SERVICE_CONNECT"),
			Address: proto.String(ip), Network: proto.String(netLink)}})))
		later(func() {
			_ = wait(gaddrs.Delete(context.Background(), &computepb.DeleteGlobalAddressRequest{Project: p, Address: name}))
		})
	}
	apis := func(name string, i int, r *computepb.ForwardingRuleServiceDirectoryRegistration) error {
		fwd := &computepb.ForwardingRule{Name: proto.String(name), Target: proto.String("all-apis"), Network: proto.String(netLink),
			IPAddress: proto.String("global/addresses/sdip" + strconv.Itoa(i) + "-" + sfx)}
		if r != nil {
			fwd.ServiceDirectoryRegistrations = []*computepb.ForwardingRuleServiceDirectoryRegistration{r}
		}
		err := wait(gfr.Insert(ctx, &computepb.InsertGlobalForwardingRuleRequest{Project: p, ForwardingRuleResource: fwd}))
		if err == nil {
			later(func() {
				_ = wait(gfr.Delete(context.Background(), &computepb.DeleteGlobalForwardingRuleRequest{Project: p, ForwardingRule: name}))
			})
		}
		return err
	}
	a1, a2 := "sda"+sfx, "sdb"+sfx
	must(apis(a1, 0, nil))
	nsID := "goog-psc-" + vpc + "-" + strconv.FormatUint(n.GetId(), 10)
	ns := "projects/" + p + "/locations/us-central1/namespaces/" + nsID
	got, err := gfr.Get(ctx, &computepb.GetGlobalForwardingRuleRequest{Project: p, ForwardingRule: a1})
	if err != nil || len(got.GetServiceDirectoryRegistrations()) != 1 || got.GetServiceDirectoryRegistrations()[0].GetNamespace() != nsID ||
		got.GetServiceDirectoryRegistrations()[0].GetServiceDirectoryRegion() != "us-central1" {
		t.Fatalf("the endpoint's registration = %v, %v", got.GetServiceDirectoryRegistrations(), err)
	}
	r, err := sdClients(t, h)["rest"].lookup.ResolveService(ctx, &sdpb.ResolveServiceRequest{Name: ns + "/services/storage-" + a1})
	if err != nil || len(r.GetService().GetEndpoints()) != 1 || r.GetService().GetEndpoints()[0].GetAddress() != "10.75.0.5" {
		t.Fatalf("storage-%s = %v, %v", a1, r, err)
	}
	mz, err := dns.ManagedZones.Get(p, nsID).Do()
	if err != nil || mz.DnsName != "p.googleapis.com." || mz.ServiceDirectoryConfig == nil ||
		!strings.HasSuffix(mz.ServiceDirectoryConfig.Namespace.NamespaceUrl, ns) {
		t.Fatalf("the p.googleapis.com zone = %+v, %v", mz, err)
	}
	if err := apis(a2, 1, &computepb.ForwardingRuleServiceDirectoryRegistration{ServiceDirectoryRegion: proto.String("europe-west1")}); computeCode(err) != 400 {
		t.Errorf("a second Service Directory region on the network: %v", err)
	}
	must(apis(a2, 1, &computepb.ForwardingRuleServiceDirectoryRegistration{ServiceDirectoryRegion: proto.String("us-central1")}))
	must(wait(gfr.Delete(ctx, &computepb.DeleteGlobalForwardingRuleRequest{Project: p, ForwardingRule: a1})))
	if _, err := reg.GetService(ctx, &sdpb.GetServiceRequest{Name: ns + "/services/storage-" + a1}); sdCode(err) != codes.NotFound {
		t.Errorf("storage-%s after its endpoint: %v", a1, err)
	}
	if _, err := reg.GetService(ctx, &sdpb.GetServiceRequest{Name: ns + "/services/compute-" + a2}); err != nil {
		t.Errorf("compute-%s: %v", a2, err)
	}
	must(wait(gfr.Delete(ctx, &computepb.DeleteGlobalForwardingRuleRequest{Project: p, ForwardingRule: a2})))
	if _, err := reg.GetNamespace(ctx, &sdpb.GetNamespaceRequest{Name: ns}); sdCode(err) != codes.NotFound {
		t.Errorf("the namespace after the network's last endpoint: %v", err)
	}
	if !dnsEventually(10*time.Second, func() bool { _, err := dns.ManagedZones.Get(p, nsID).Do(); return err != nil }) {
		t.Errorf("the p.googleapis.com zone after the network's last endpoint")
	}

	// Endpoints for a published service: the producer's internal load
	// balancer and its attachment, with a domain name.
	ilb := internalLB(ctx, t, opts, p, region, netLink, "projects/"+p+"/regions/"+region+"/subnetworks/main-"+sfx, "sdilb-"+sfx, "", 80)
	att := "sdatt-" + sfx
	domain := "svc" + sfx + ".example.com."
	must(wait(sas.Insert(ctx, &computepb.InsertServiceAttachmentRequest{Project: p, Region: region, ServiceAttachmentResource: &computepb.ServiceAttachment{
		Name: proto.String(att), ConnectionPreference: proto.String("ACCEPT_AUTOMATIC"), TargetService: proto.String(ilb),
		NatSubnets: []string{"regions/" + region + "/subnetworks/nat-" + sfx}, DomainNames: []string{domain}}})))
	later(func() {
		_ = wait(sas.Delete(context.Background(), &computepb.DeleteServiceAttachmentRequest{Project: p, Region: region, ServiceAttachment: att}))
	})
	mine := "ct-pscns-" + sfx
	minefull := "projects/" + p + "/locations/" + region + "/namespaces/" + mine
	later(func() {
		c := context.Background()
		_ = reg.DeleteNamespace(c, &sdpb.DeleteNamespaceRequest{Name: minefull})
		dnsDeleteZone(dns, p, mine+"--"+region)
	})
	ep := func(name string, r *computepb.ForwardingRuleServiceDirectoryRegistration) error {
		fwd := &computepb.ForwardingRule{Name: proto.String(name), Target: proto.String("projects/" + p + "/regions/" + region + "/serviceAttachments/" + att),
			Network: proto.String(netLink), Subnetwork: proto.String("regions/" + region + "/subnetworks/main-" + sfx)}
		if r != nil {
			fwd.ServiceDirectoryRegistrations = []*computepb.ForwardingRuleServiceDirectoryRegistration{r}
		}
		err := wait(fr.Insert(ctx, &computepb.InsertForwardingRuleRequest{Project: p, Region: region, ForwardingRuleResource: fwd}))
		if err == nil {
			later(func() {
				_ = wait(fr.Delete(context.Background(), &computepb.DeleteForwardingRuleRequest{Project: p, Region: region, ForwardingRule: name}))
			})
		}
		return err
	}
	e1, e2 := "sdep1-"+sfx, "sdep2-"+sfx
	must(ep(e1, &computepb.ForwardingRuleServiceDirectoryRegistration{Namespace: proto.String(mine)}))
	g1, err := fr.Get(ctx, &computepb.GetForwardingRuleRequest{Project: p, Region: region, ForwardingRule: e1})
	must(err)
	e, err := reg.GetEndpoint(ctx, &sdpb.GetEndpointRequest{Name: minefull + "/services/" + e1 + "/endpoints/default"})
	if err != nil || e.GetAddress() != g1.GetIPAddress() || e.GetPort() != 443 {
		t.Fatalf("%s's registration = %v, %v", e1, e, err)
	}
	if z, err := dns.ManagedZones.Get(p, mine+"--"+region).Do(); err != nil || z.DnsName != domain || z.ServiceDirectoryConfig == nil {
		t.Errorf("the producer's domain's zone = %+v, %v", z, err)
	}
	if err := ep(e2, &computepb.ForwardingRuleServiceDirectoryRegistration{Namespace: proto.String("projects/" + p + "/locations/europe-west1/namespaces/x")}); computeCode(err) != 400 {
		t.Errorf("a namespace of another region: %v", err)
	}
	must(ep(e2, nil))
	def := "projects/" + p + "/locations/" + region + "/namespaces/goog-psc-default"
	if _, err := reg.GetService(ctx, &sdpb.GetServiceRequest{Name: def + "/services/" + e2}); err != nil {
		t.Errorf("%s in goog-psc-default: %v", e2, err)
	}
	must(wait(fr.Delete(ctx, &computepb.DeleteForwardingRuleRequest{Project: p, Region: region, ForwardingRule: e1})))
	if _, err := reg.GetService(ctx, &sdpb.GetServiceRequest{Name: minefull + "/services/" + e1}); sdCode(err) != codes.NotFound {
		t.Errorf("%s's service after it: %v", e1, err)
	}
	if _, err := reg.GetNamespace(ctx, &sdpb.GetNamespaceRequest{Name: minefull}); err != nil {
		t.Errorf("the namespace stays: %v", err)
	}

	// v1beta1's workloads: only IAM methods, and no workload to hold a
	// policy.
	addr := h.Endpoint(EnvCompute)
	for name, mk := range map[string]func() (*sdbeta.RegistrationClient, error){
		"grpc": func() (*sdbeta.RegistrationClient, error) {
			return sdbeta.NewRegistrationClient(ctx, traceGRPCOpts(addr)...)
		},
		"rest": func() (*sdbeta.RegistrationClient, error) {
			return sdbeta.NewRegistrationRESTClient(ctx, option.WithEndpoint("http://"+addr+"/servicedirectory"), option.WithoutAuthentication())
		},
	} {
		c, err := mk()
		must(err)
		wl := minefull + "/workloads/w1"
		if _, err := c.GetIamPolicy(ctx, &iampb.GetIamPolicyRequest{Resource: wl}); sdCode(err) != codes.NotFound {
			t.Errorf("%s: a workload's policy: %v", name, err)
		}
		if _, err := c.TestIamPermissions(ctx, &iampb.TestIamPermissionsRequest{Resource: wl, Permissions: []string{"servicedirectory.namespaces.get"}}); sdCode(err) != codes.NotFound {
			t.Errorf("%s: a workload's permissions: %v", name, err)
		}
		_ = c.Close()
	}
}

// TestGcloudForwardingRuleServiceDirectory2357: gcloud beta compute
// forwarding-rules create --service-directory-registration (the form
// projects/P/locations/R/namespaces/N/services/S) registers an internal
// load balancer, and gcloud compute forwarding-rules create --global
// --target-google-apis-bundle with --service-directory-registration
// (projects/P/locations/R/namespaces/N) an endpoint for Google APIs;
// gcloud service-directory services resolve shows the endpoints, and the
// rules' deletion removes them.
func TestGcloudForwardingRuleServiceDirectory2357(t *testing.T) {
	h := New(t)
	opts := computeOpts(t, h)
	reg := sdClients(t, h)["grpc"].reg
	ctx := h.Context()
	gcloud := gcloudBinary(t)
	cli := os.Getenv(EnvCLI)
	if cli == "" {
		t.Skipf("%s is not set", EnvCLI)
	}
	gdir := t.TempDir()
	conf := gcloudSetup(t, cli, gdir)
	run := func(args ...string) (string, error) {
		cmd := exec.Command(gcloud, append(args, "--project", h.Project(), "--quiet")...)
		cmd.Env = append(gcloudTargetEnv(toolEnv()), "CLOUDSDK_CONFIG="+gdir, "CLOUDSDK_ACTIVE_CONFIG_NAME="+conf)
		b, err := cmd.CombinedOutput()
		return string(b), err
	}
	gc := func(args ...string) string {
		t.Helper()
		out, err := run(args...)
		if err != nil {
			t.Fatalf("gcloud %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return out
	}
	p := h.Project()
	const region = "us-central1"
	sfx := sdSuffix()
	vpc, rule, apis := "gc-sdnet-"+sfx, "gc-sdfr-"+sfx, "gcapis"+sfx
	nsID := "gc-sdns-" + sfx
	ns := "projects/" + p + "/locations/" + region + "/namespaces/" + nsID
	t.Cleanup(func() {
		_, _ = run("compute", "forwarding-rules", "delete", rule, "--region", region)
		_, _ = run("compute", "forwarding-rules", "delete", apis, "--global")
		_, _ = run("compute", "addresses", "delete", apis, "--global")
		_ = reg.DeleteNamespace(context.Background(), &sdpb.DeleteNamespaceRequest{Name: ns})
		_, _ = run("compute", "networks", "subnets", "delete", vpc, "--region", region)
		_, _ = run("compute", "networks", "delete", vpc)
	})
	gc("compute", "networks", "create", vpc, "--subnet-mode=custom")
	gc("compute", "networks", "subnets", "create", vpc, "--network", vpc, "--region", region, "--range", "10.76.0.0/24")
	if _, err := reg.CreateNamespace(ctx, &sdpb.CreateNamespaceRequest{Parent: "projects/" + p + "/locations/" + region, NamespaceId: nsID,
		Namespace: &sdpb.Namespace{}}); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.CreateService(ctx, &sdpb.CreateServiceRequest{Parent: ns, ServiceId: "web", Service: &sdpb.Service{}}); err != nil {
		t.Fatal(err)
	}
	internalLB(ctx, t, opts, p, region, "projects/"+p+"/global/networks/"+vpc, "projects/"+p+"/regions/"+region+"/subnetworks/"+vpc, rule+"-lb", "", 80)
	gc("beta", "compute", "forwarding-rules", "create", rule, "--region", region, "--load-balancing-scheme=INTERNAL", "--network", vpc,
		"--subnet", vpc, "--ip-protocol=TCP", "--ports=8080", "--backend-service", rule+"-lb", "--backend-service-region", region,
		"--service-directory-registration", ns+"/services/web")
	if out := gc("service-directory", "services", "resolve", "web", "--namespace", nsID, "--location", region, "--format=json"); !strings.Contains(out, rule+"-8080") {
		t.Errorf("services resolve after the rule: %s", out)
	}
	if out := gc("compute", "forwarding-rules", "describe", rule, "--region", region, "--format=json(serviceDirectoryRegistrations)"); !strings.Contains(out, `"service": "web"`) {
		t.Errorf("forwarding-rules describe: %s", out)
	}

	gc("compute", "addresses", "create", apis, "--global", "--purpose=PRIVATE_SERVICE_CONNECT", "--addresses=10.77.0.5", "--network", vpc)
	gc("compute", "forwarding-rules", "create", apis, "--global", "--network", vpc, "--address", apis, "--target-google-apis-bundle=all-apis",
		"--service-directory-registration", "projects/"+p+"/locations/us-east1/namespaces/gc-apis-"+sfx)
	apisNS := "projects/" + p + "/locations/us-east1/namespaces/gc-apis-" + sfx
	if v, err := reg.GetService(ctx, &sdpb.GetServiceRequest{Name: apisNS + "/services/storage-" + apis}); err != nil {
		t.Errorf("the endpoint for Google APIs' storage service: %v %v", v, err)
	}

	gc("compute", "forwarding-rules", "delete", rule, "--region", region)
	if out := gc("service-directory", "services", "resolve", "web", "--namespace", nsID, "--location", region, "--format=json"); strings.Contains(out, rule+"-8080") {
		t.Errorf("services resolve after the rule's deletion: %s", out)
	}
	gc("compute", "forwarding-rules", "delete", apis, "--global")
	if _, err := reg.GetNamespace(ctx, &sdpb.GetNamespaceRequest{Name: apisNS}); status.Code(err) != codes.NotFound {
		t.Errorf("the endpoint's namespace after it: %v", err)
	}
}

// TestTerraformForwardingRuleServiceDirectory2357: hashicorp/google's
// google_compute_forwarding_rule with service_directory_registrations (an
// internal load balancer's, in a google_service_directory_service) and
// google_compute_global_forwarding_rule's (an endpoint for Google APIs,
// with its namespace and service_directory_region) apply, register what
// the official client reads back, plan clean and destroy, the endpoints
// going with the rules.
func TestTerraformForwardingRuleServiceDirectory2357(t *testing.T) {
	h := New(t)
	reg := sdClients(t, h)["grpc"].reg
	m := newTFModule(t)
	sfx := sdSuffix()
	body := fmt.Sprintf(`
terraform {
  required_providers {
    google = { source = "hashicorp/google", version = %[3]q }
  }
}

resource "google_compute_network" "n" {
  project                 = %[1]q
  name                    = "tf-sdfr-%[2]s"
  auto_create_subnetworks = false
}

resource "google_compute_subnetwork" "s" {
  project       = %[1]q
  name          = "tf-sdfr-%[2]s"
  region        = "us-central1"
  network       = google_compute_network.n.id
  ip_cidr_range = "10.78.0.0/24"
}

resource "google_service_directory_namespace" "ns" {
  project      = %[1]q
  namespace_id = "tf-frns-%[2]s"
  location     = "us-central1"
}

resource "google_service_directory_service" "svc" {
  service_id = "web"
  namespace  = google_service_directory_namespace.ns.id
}

resource "google_compute_region_health_check" "hc" {
  project = %[1]q
  name    = "tf-sdfr-%[2]s"
  region  = "us-central1"
  tcp_health_check {
    port = 80
  }
}

resource "google_compute_region_backend_service" "bs" {
  project               = %[1]q
  name                  = "tf-sdfr-%[2]s"
  region                = "us-central1"
  protocol              = "TCP"
  load_balancing_scheme = "INTERNAL"
  network               = google_compute_network.n.id
  health_checks         = [google_compute_region_health_check.hc.id]
}

resource "google_compute_forwarding_rule" "ilb" {
  project               = %[1]q
  name                  = "tf-sdfr-%[2]s"
  region                = "us-central1"
  load_balancing_scheme = "INTERNAL"
  ip_protocol           = "TCP"
  ports                 = ["80"]
  network               = google_compute_network.n.id
  subnetwork            = google_compute_subnetwork.s.id
  backend_service       = google_compute_region_backend_service.bs.id
  service_directory_registrations {
    namespace = google_service_directory_namespace.ns.namespace_id
    service   = google_service_directory_service.svc.service_id
  }
}

resource "google_compute_global_address" "psc" {
  project      = %[1]q
  name         = "tfpsc%[2]s"
  address_type = "INTERNAL"
  purpose      = "PRIVATE_SERVICE_CONNECT"
  address      = "10.79.0.5"
  network      = google_compute_network.n.id
}

resource "google_compute_global_forwarding_rule" "apis" {
  project               = %[1]q
  name                  = "tfapis%[2]s"
  target                = "all-apis"
  network               = google_compute_network.n.id
  ip_address            = google_compute_global_address.psc.id
  load_balancing_scheme = ""
  service_directory_registrations {
    namespace                = "tf-apisns-%[2]s"
    service_directory_region = "us-east1"
  }
}
`, m.project, sfx, googleProviderVersion)
	if err := os.WriteFile(filepath.Join(m.dir, "main.tf"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	m.must("init", "-input=false", "-no-color")
	m.apply()
	ns := "projects/" + m.project + "/locations/us-central1/namespaces/tf-frns-" + sfx
	if e, err := reg.GetEndpoint(h.Context(), &sdpb.GetEndpointRequest{Name: ns + "/services/web/endpoints/tf-sdfr-" + sfx + "-80"}); err != nil || e.GetPort() != 80 {
		t.Fatalf("the load balancer's endpoint: %v %v", e, err)
	}
	apisNS := "projects/" + m.project + "/locations/us-east1/namespaces/tf-apisns-" + sfx
	if _, err := reg.GetService(h.Context(), &sdpb.GetServiceRequest{Name: apisNS + "/services/storage-tfapis" + sfx}); err != nil {
		t.Fatalf("the endpoint for Google APIs' storage service: %v", err)
	}
	m.planClean()
	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	if _, err := reg.GetNamespace(h.Context(), &sdpb.GetNamespaceRequest{Name: ns}); status.Code(err) != codes.NotFound {
		t.Errorf("the namespace after destroy: %v", err)
	}
	if _, err := reg.GetNamespace(h.Context(), &sdpb.GetNamespaceRequest{Name: apisNS}); status.Code(err) != codes.NotFound {
		t.Errorf("the endpoint's namespace after destroy: %v", err)
	}
}
