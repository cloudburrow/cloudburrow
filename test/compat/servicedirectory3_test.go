//go:build compat

package compat

import (
	"context"
	"errors"
	"fmt"
	"net/http"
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
	networksecurity "cloud.google.com/go/networksecurity/apiv1"
	servicedirectory "cloud.google.com/go/servicedirectory/apiv1"
	sdpb "cloud.google.com/go/servicedirectory/apiv1/servicedirectorypb"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	locationpb "google.golang.org/genproto/googleapis/cloud/location"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// Service Directory round 3 (#2357): gRPC Locations by host, and the
// Service Directory permissions of forwarding rules' registrations under
// IAM enforcement, through the official Go clients.

// withAuthority dials the Compute Engine port as host, as a client of
// Google's own host for the API sends it (:authority).
func withAuthority(host string) option.ClientOption {
	return option.WithGRPCDialOption(grpc.WithAuthority(host))
}

// locationIDs are the IDs a ListLocations iterator's next gives.
func locationIDs(t *testing.T, next func() (*locationpb.Location, error)) []string {
	t.Helper()
	var out []string
	for {
		l, err := next()
		if err == iterator.Done {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, l.GetLocationId())
	}
}

func hasID(ids []string, id string) bool {
	for _, x := range ids {
		if x == id {
			return true
		}
	}
	return false
}

// covers: google.cloud.location.Locations/ListLocations, google.cloud.location.Locations/GetLocation
//
// TestServiceDirectoryLocationsOverGRPC2357: on the Compute Engine port,
// where Network Security's gRPC Locations is served too, the official
// Service Directory Go client sent to servicedirectory.googleapis.com (its
// :authority, as Google's host tells the APIs apart) lists the regions
// alone, no global, and GetLocation of global is NOT_FOUND; the official
// Network Security client, to its own host or the port's address, keeps
// its list with global; a Service Directory client to the port's address
// gets Network Security's answer, as before.
func TestServiceDirectoryLocationsOverGRPC2357(t *testing.T) {
	h := New(t)
	addr := h.Endpoint(EnvCompute) // skips without it
	ctx := h.Context()
	project := "projects/" + h.Project()
	sd, err := servicedirectory.NewRegistrationClient(ctx, append(traceGRPCOpts(addr), withAuthority("servicedirectory.googleapis.com"))...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sd.Close() })
	it := sd.ListLocations(ctx, &locationpb.ListLocationsRequest{Name: project})
	ids := locationIDs(t, it.Next)
	if hasID(ids, "global") || !hasID(ids, "us-central1") || !hasID(ids, "europe-west1") {
		t.Fatalf("Service Directory's locations over gRPC = %v; want the regions alone", ids)
	}
	if l, err := sd.GetLocation(ctx, &locationpb.GetLocationRequest{Name: project + "/locations/us-east1"}); err != nil || l.GetLocationId() != "us-east1" {
		t.Fatalf("Service Directory's GetLocation of us-east1 = %v, %v", l, err)
	}
	if _, err := sd.GetLocation(ctx, &locationpb.GetLocationRequest{Name: project + "/locations/global"}); status.Code(err) != codes.NotFound {
		t.Fatalf("Service Directory's GetLocation of global = %v; want NOT_FOUND", err)
	}
	for _, host := range []string{"networksecurity.googleapis.com:443", ""} {
		opts := traceGRPCOpts(addr)
		if host != "" {
			opts = append(opts, withAuthority(host))
		}
		ns, err := networksecurity.NewAddressGroupClient(ctx, opts...)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ns.Close() })
		nit := ns.ListLocations(ctx, &locationpb.ListLocationsRequest{Name: project})
		nids := locationIDs(t, nit.Next)
		if !hasID(nids, "global") || !hasID(nids, "us-central1") {
			t.Fatalf("Network Security's locations over gRPC (authority %q) = %v; want global and the regions", host, nids)
		}
		if _, err := ns.GetLocation(ctx, &locationpb.GetLocationRequest{Name: project + "/locations/global"}); err != nil {
			t.Fatalf("Network Security's GetLocation of global (authority %q): %v", host, err)
		}
	}
	plain, err := servicedirectory.NewRegistrationClient(ctx, traceGRPCOpts(addr)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = plain.Close() })
	pit := plain.ListLocations(ctx, &locationpb.ListLocationsRequest{Name: project})
	if pids := locationIDs(t, pit.Next); !hasID(pids, "global") {
		t.Fatalf("the port's address's Locations = %v; want Network Security's, with global", pids)
	}
}

// covers: compute.forwardingRules.insert, compute.forwardingRules.delete, compute.globalForwardingRules.insert, compute.globalForwardingRules.delete, google.cloud.servicedirectory.v1.RegistrationService/SetIamPolicy, google.cloud.location.Locations/ListLocations
//
// TestIAMEnforcementServiceDirectoryRegistrations2357 (`up
// --iam-enforcement=on`): a caller with the Compute Engine roles but no
// Service Directory role cannot register an internal load balancer's rule
// (servicedirectory.endpoints.create on the service, Compute Engine's
// 403) and nothing is registered; Service Directory Editor on the
// service's own policy lets the rule through, and its removal refuses the
// rule's deletion (servicedirectory.endpoints.delete); an endpoint for
// Google APIs, whose namespace and services Compute Network Admin may
// make, needs servicedirectory.namespaces.associatePrivateZone for its
// automatic zone, and with Service Directory Editor on the project,
// dns.managedZones.create, which DNS Administrator grants; Service
// Directory's gRPC Locations (its host) needs servicedirectory.locations.list.
func TestIAMEnforcementServiceDirectoryRegistrations2357(t *testing.T) {
	h := New(t)
	addr := h.Endpoint(EnvCompute)
	h.Endpoint(EnvResourceManager)
	h.Endpoint(EnvMetadata)
	requireIAMEnforcement(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)
	project := iamProject(t, h, "iesd-")
	p := newIAMPrincipal(t, h, project, "iesd")
	const region = "us-central1"
	sfx := sdSuffix()
	owner := computeAs(addr, "")
	as := computeAs(addr, p.token)
	nets, err := computeapi.NewNetworksRESTClient(ctx, owner...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = nets.Close() })
	subs, _ := computeapi.NewSubnetworksRESTClient(ctx, owner...)
	bss, _ := computeapi.NewRegionBackendServicesRESTClient(ctx, owner...)
	gaddrs, _ := computeapi.NewGlobalAddressesRESTClient(ctx, owner...)
	frsOwner, _ := computeapi.NewForwardingRulesRESTClient(ctx, owner...)
	gfrsOwner, _ := computeapi.NewGlobalForwardingRulesRESTClient(ctx, owner...)
	frs, _ := computeapi.NewForwardingRulesRESTClient(ctx, as...)
	gfrs, _ := computeapi.NewGlobalForwardingRulesRESTClient(ctx, as...)
	t.Cleanup(func() {
		_ = subs.Close()
		_ = bss.Close()
		_ = gaddrs.Close()
		_ = frsOwner.Close()
		_ = gfrsOwner.Close()
		_ = frs.Close()
		_ = gfrs.Close()
	})
	reg, err := servicedirectory.NewRegistrationClient(ctx, grpcAs(addr, "")...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close() })
	wait := func(op *computeapi.Operation, err error) error {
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
	vpc := "iesd-" + sfx
	netLink := "projects/" + project + "/global/networks/" + vpc
	scope := "projects/" + project + "/regions/" + region + "/"
	var cleanups []func()
	t.Cleanup(func() {
		for i := len(cleanups) - 1; i >= 0; i-- {
			cleanups[i]()
		}
	})
	later := func(f func()) { cleanups = append(cleanups, f) }
	bg := context.Background()
	must(wait(nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: project, NetworkResource: &computepb.Network{
		Name: proto.String(vpc), AutoCreateSubnetworks: proto.Bool(false)}})))
	later(func() { _ = wait(nets.Delete(bg, &computepb.DeleteNetworkRequest{Project: project, Network: vpc})) })
	must(wait(subs.Insert(ctx, &computepb.InsertSubnetworkRequest{Project: project, Region: region, SubnetworkResource: &computepb.Subnetwork{
		Name: proto.String(vpc), Network: proto.String(netLink), IpCidrRange: proto.String("10.76.0.0/24")}})))
	later(func() {
		_ = wait(subs.Delete(bg, &computepb.DeleteSubnetworkRequest{Project: project, Region: region, Subnetwork: vpc}))
	})
	must(wait(bss.Insert(ctx, &computepb.InsertRegionBackendServiceRequest{Project: project, Region: region, BackendServiceResource: &computepb.BackendService{
		Name: proto.String(vpc), Protocol: proto.String("TCP"), LoadBalancingScheme: proto.String("INTERNAL"), Network: proto.String(netLink)}})))
	later(func() {
		_ = wait(bss.Delete(bg, &computepb.DeleteRegionBackendServiceRequest{Project: project, Region: region, BackendService: vpc}))
	})
	nsID := "iesd-ns-" + sfx
	ns := "projects/" + project + "/locations/" + region + "/namespaces/" + nsID
	if _, err := reg.CreateNamespace(ctx, &sdpb.CreateNamespaceRequest{Parent: "projects/" + project + "/locations/" + region,
		NamespaceId: nsID, Namespace: &sdpb.Namespace{}}); err != nil {
		t.Fatal(err)
	}
	later(func() { _ = reg.DeleteNamespace(bg, &sdpb.DeleteNamespaceRequest{Name: ns}) })
	svc := ns + "/services/web"
	if _, err := reg.CreateService(ctx, &sdpb.CreateServiceRequest{Parent: ns, ServiceId: "web", Service: &sdpb.Service{}}); err != nil {
		t.Fatal(err)
	}

	// Compute Engine's roles alone.
	p.grant("roles/compute.networkAdmin")
	p.grant("roles/compute.loadBalancerAdmin")
	t.Cleanup(func() { p.revoke("roles/compute.networkAdmin"); p.revoke("roles/compute.loadBalancerAdmin") })
	rule := "iesd-fr-" + sfx
	insertRule := func() error {
		return wait(frs.Insert(ctx, &computepb.InsertForwardingRuleRequest{Project: project, Region: region, ForwardingRuleResource: &computepb.ForwardingRule{
			Name: proto.String(rule), LoadBalancingScheme: proto.String("INTERNAL"), IPProtocol: proto.String("TCP"),
			Ports: []string{"80"}, Network: proto.String(netLink), Subnetwork: proto.String(scope + "subnetworks/" + vpc),
			BackendService: proto.String(scope + "backendServices/" + vpc),
			ServiceDirectoryRegistrations: []*computepb.ForwardingRuleServiceDirectoryRegistration{
				{Namespace: proto.String(nsID), Service: proto.String("web")}}}}))
	}
	createDenied := "Required 'servicedirectory.endpoints.create' permission for '" + svc + "'"
	waitGranted(t, "the Compute Engine roles", func() error {
		err := insertRule()
		var ge *googleapi.Error
		if errors.As(err, &ge) && ge.Message == createDenied {
			return nil
		}
		return err
	})
	wantHTTPDenied(t, "a registering rule without a Service Directory role", insertRule(), createDenied)
	if _, err := frsOwner.Get(ctx, &computepb.GetForwardingRuleRequest{Project: project, Region: region, ForwardingRule: rule}); computeCode(err) != http.StatusNotFound {
		t.Fatalf("the denied rule exists: %v", err)
	}
	if e, err := reg.ListEndpoints(ctx, &sdpb.ListEndpointsRequest{Parent: svc}).Next(); err != iterator.Done {
		t.Fatalf("the denied rule registered %v, %v", e, err)
	}

	// Service Directory Editor on the service's own policy.
	setEditor := func(on bool) {
		t.Helper()
		pol := &iampb.Policy{}
		if on {
			pol.Bindings = []*iampb.Binding{{Role: "roles/servicedirectory.editor", Members: []string{"serviceAccount:" + p.email}}}
		}
		if _, err := reg.SetIamPolicy(ctx, &iampb.SetIamPolicyRequest{Resource: svc, Policy: pol}); err != nil {
			t.Fatal(err)
		}
	}
	setEditor(true)
	later(func() {
		_ = wait(frsOwner.Delete(bg, &computepb.DeleteForwardingRuleRequest{Project: project, Region: region, ForwardingRule: rule}))
	})
	waitHTTPGranted(t, "a registering rule with Service Directory Editor on the service", insertRule)
	if _, err := reg.GetEndpoint(ctx, &sdpb.GetEndpointRequest{Name: svc + "/endpoints/" + rule + "-80"}); err != nil {
		t.Fatalf("the rule's endpoint: %v", err)
	}
	setEditor(false)
	deleteRule := func() error {
		return wait(frs.Delete(ctx, &computepb.DeleteForwardingRuleRequest{Project: project, Region: region, ForwardingRule: rule}))
	}
	wantHTTPDenied(t, "the rule's deletion without endpoints.delete", deleteRule(),
		"Required 'servicedirectory.endpoints.delete' permission for '"+svc+"'")
	setEditor(true)
	waitHTTPGranted(t, "the rule's deletion with Service Directory Editor", deleteRule)
	if _, err := reg.GetEndpoint(ctx, &sdpb.GetEndpointRequest{Name: svc + "/endpoints/" + rule + "-80"}); status.Code(err) != codes.NotFound {
		t.Fatalf("the deleted rule's endpoint: %v", err)
	}

	// An endpoint for Google APIs: its namespace and its zone.
	addrName := "iesd-ip-" + sfx
	must(wait(gaddrs.Insert(ctx, &computepb.InsertGlobalAddressRequest{Project: project, AddressResource: &computepb.Address{
		Name: proto.String(addrName), AddressType: proto.String("INTERNAL"), Purpose: proto.String("PRIVATE_SERVICE_CONNECT"),
		Address: proto.String("10.77.0.5"), Network: proto.String(netLink)}})))
	later(func() {
		_ = wait(gaddrs.Delete(bg, &computepb.DeleteGlobalAddressRequest{Project: project, Address: addrName}))
	})
	ep := "iesd" + sfx
	insertAPIs := func() error {
		return wait(gfrs.Insert(ctx, &computepb.InsertGlobalForwardingRuleRequest{Project: project, ForwardingRuleResource: &computepb.ForwardingRule{
			Name: proto.String(ep), Target: proto.String("all-apis"), Network: proto.String(netLink),
			IPAddress: proto.String("global/addresses/" + addrName)}}))
	}
	// Compute Network Admin holds servicedirectory.namespaces.create and
	// services.create (as Google's roles do); the automatic zone needs
	// associatePrivateZone on the namespace.
	n, err := nets.Get(ctx, &computepb.GetNetworkRequest{Project: project, Network: vpc})
	must(err)
	apisNS := "projects/" + project + "/locations/us-central1/namespaces/goog-psc-" + vpc + "-" + strconv.FormatUint(n.GetId(), 10)
	wantHTTPDenied(t, "an endpoint for Google APIs without associatePrivateZone", insertAPIs(),
		"Required 'servicedirectory.namespaces.associatePrivateZone' permission for '"+apisNS+"'")
	if _, err := reg.GetNamespace(ctx, &sdpb.GetNamespaceRequest{Name: apisNS}); status.Code(err) != codes.NotFound {
		t.Fatalf("the denied endpoint's namespace: %v", err)
	}
	p.grant("roles/servicedirectory.editor")
	t.Cleanup(func() { p.revoke("roles/servicedirectory.editor") })
	zoneDenied := "Required 'dns.managedZones.create' permission for 'projects/" + project + "'"
	waitGranted(t, "Service Directory Editor on the project", func() error {
		err := insertAPIs()
		var ge *googleapi.Error
		if errors.As(err, &ge) && ge.Message == zoneDenied {
			return nil
		}
		return err
	})
	wantHTTPDenied(t, "an endpoint for Google APIs without dns.managedZones.create", insertAPIs(), zoneDenied)
	p.grant("roles/dns.admin")
	t.Cleanup(func() { p.revoke("roles/dns.admin") })
	later(func() {
		_ = wait(gfrsOwner.Delete(bg, &computepb.DeleteGlobalForwardingRuleRequest{Project: project, ForwardingRule: ep}))
	})
	waitHTTPGranted(t, "an endpoint for Google APIs as DNS Administrator", insertAPIs)
	fr, err := gfrsOwner.Get(ctx, &computepb.GetGlobalForwardingRuleRequest{Project: project, ForwardingRule: ep})
	if err != nil || len(fr.GetServiceDirectoryRegistrations()) != 1 || !strings.HasPrefix(fr.GetServiceDirectoryRegistrations()[0].GetNamespace(), "goog-psc-"+vpc+"-") {
		t.Fatalf("the endpoint = %v, %v", fr, err)
	}
	must(wait(gfrs.Delete(ctx, &computepb.DeleteGlobalForwardingRuleRequest{Project: project, ForwardingRule: ep})))

	// Service Directory's gRPC Locations, on its host.
	p.revoke("roles/servicedirectory.editor")
	locs, err := servicedirectory.NewRegistrationClient(ctx, append(grpcAs(addr, p.token), withAuthority("servicedirectory.googleapis.com"))...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = locs.Close() })
	list := func() error {
		_, err := locs.ListLocations(ctx, &locationpb.ListLocationsRequest{Name: "projects/" + project}).Next()
		if err == iterator.Done {
			err = nil
		}
		return err
	}
	msg := "Permission 'servicedirectory.locations.list' denied on resource 'projects/" + project + "' (or it may not exist)."
	waitGranted(t, "Service Directory Editor's removal", func() error {
		if err := list(); status.Code(err) == codes.PermissionDenied {
			return nil
		}
		return errors.New("still allowed")
	})
	wantDenied(t, "Service Directory's ListLocations without a role", list(), msg, "servicedirectory.locations.list", true)
	p.grant("roles/servicedirectory.viewer")
	t.Cleanup(func() { p.revoke("roles/servicedirectory.viewer") })
	waitGranted(t, "Service Directory's ListLocations as a viewer", list)
}

// covers: compute.forwardingRules.insert, compute.forwardingRules.delete
//
// TestIAMEnforcementGcloudForwardingRuleServiceDirectory2357 (`up
// --iam-enforcement=on`): gcloud, as a caller with Compute Engine's roles
// (its access token, through gcloud's batch requests), cannot create an
// internal load balancer's rule with --service-directory-registration
// until it holds Service Directory Editor on the service; then it creates
// and deletes it.
func TestIAMEnforcementGcloudForwardingRuleServiceDirectory2357(t *testing.T) {
	h := New(t)
	addr := h.Endpoint(EnvCompute)
	h.Endpoint(EnvResourceManager)
	h.Endpoint(EnvMetadata)
	requireIAMEnforcement(t)
	gcloud := gcloudBinary(t)
	cli := os.Getenv(EnvCLI)
	if cli == "" {
		t.Skipf("%s is not set", EnvCLI)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)
	project := iamProject(t, h, "iesdg-")
	p := newIAMPrincipal(t, h, project, "iesdg", "roles/compute.networkAdmin", "roles/compute.loadBalancerAdmin")
	const region = "us-central1"
	sfx := sdSuffix()
	owner := computeAs(addr, "")
	vpc := "iesdg-" + sfx
	netLink := "projects/" + project + "/global/networks/" + vpc
	subnet := "projects/" + project + "/regions/" + region + "/subnetworks/" + vpc
	nets, err := computeapi.NewNetworksRESTClient(ctx, owner...)
	if err != nil {
		t.Fatal(err)
	}
	subs, _ := computeapi.NewSubnetworksRESTClient(ctx, owner...)
	t.Cleanup(func() {
		c := context.Background()
		if op, err := subs.Delete(c, &computepb.DeleteSubnetworkRequest{Project: project, Region: region, Subnetwork: vpc}); err == nil {
			_ = op.Wait(c)
		}
		if op, err := nets.Delete(c, &computepb.DeleteNetworkRequest{Project: project, Network: vpc}); err == nil {
			_ = op.Wait(c)
		}
		_ = subs.Close()
		_ = nets.Close()
	})
	for _, f := range []func() (*computeapi.Operation, error){
		func() (*computeapi.Operation, error) {
			return nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: project, NetworkResource: &computepb.Network{
				Name: proto.String(vpc), AutoCreateSubnetworks: proto.Bool(false)}})
		},
		func() (*computeapi.Operation, error) {
			return subs.Insert(ctx, &computepb.InsertSubnetworkRequest{Project: project, Region: region, SubnetworkResource: &computepb.Subnetwork{
				Name: proto.String(vpc), Network: proto.String(netLink), IpCidrRange: proto.String("10.78.0.0/24")}})
		},
	} {
		op, err := f()
		if err == nil {
			err = op.Wait(ctx)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	internalLB(ctx, t, owner, project, region, netLink, subnet, vpc+"-lb", "", 80)
	reg, err := servicedirectory.NewRegistrationClient(ctx, grpcAs(addr, "")...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close() })
	nsID := "iesdg-ns-" + sfx
	ns := "projects/" + project + "/locations/" + region + "/namespaces/" + nsID
	if _, err := reg.CreateNamespace(ctx, &sdpb.CreateNamespaceRequest{Parent: "projects/" + project + "/locations/" + region,
		NamespaceId: nsID, Namespace: &sdpb.Namespace{}}); err != nil {
		t.Fatal(err)
	}
	svc := ns + "/services/web"
	if _, err := reg.CreateService(ctx, &sdpb.CreateServiceRequest{Parent: ns, ServiceId: "web", Service: &sdpb.Service{}}); err != nil {
		t.Fatal(err)
	}
	gdir := t.TempDir()
	conf := gcloudSetup(t, cli, gdir)
	token := filepath.Join(gdir, "token")
	if err := os.WriteFile(token, []byte(p.token), 0o600); err != nil {
		t.Fatal(err)
	}
	rule := "iesdg-fr-" + sfx
	run := func(args ...string) (string, error) {
		cmd := exec.Command(gcloud, append(args, "--project", project, "--quiet", "--access-token-file="+token)...)
		// The token is sent: gcloud-setup's configuration sends none
		// (auth/disable_credentials), the instance's account then.
		cmd.Env = append(gcloudTargetEnv(toolEnv()), "CLOUDSDK_CONFIG="+gdir, "CLOUDSDK_ACTIVE_CONFIG_NAME="+conf,
			"CLOUDSDK_AUTH_DISABLE_CREDENTIALS=false")
		b, err := cmd.CombinedOutput()
		return string(b), err
	}
	t.Cleanup(func() {
		if frs, err := computeapi.NewForwardingRulesRESTClient(context.Background(), owner...); err == nil {
			if op, err := frs.Delete(context.Background(), &computepb.DeleteForwardingRuleRequest{Project: project, Region: region, ForwardingRule: rule}); err == nil {
				_ = op.Wait(context.Background())
			}
			_ = frs.Close()
		}
		_ = reg.DeleteNamespace(context.Background(), &sdpb.DeleteNamespaceRequest{Name: ns})
	})
	create := func() (string, error) {
		return run("beta", "compute", "forwarding-rules", "create", rule, "--region", region, "--load-balancing-scheme=INTERNAL",
			"--network", vpc, "--subnet", vpc, "--ip-protocol=TCP", "--ports=8080", "--backend-service", vpc+"-lb",
			"--backend-service-region", region, "--service-directory-registration", svc)
	}
	denied := "Required 'servicedirectory.endpoints.create' permission for '" + svc + "'"
	var out string
	for i := 0; i < 10; i++ {
		if out, err = create(); err != nil && strings.Contains(out, denied) {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if err == nil || !strings.Contains(out, denied) {
		t.Fatalf("gcloud forwarding-rules create without a Service Directory role: %v\n%s", err, out)
	}
	if _, err := reg.SetIamPolicy(ctx, &iampb.SetIamPolicyRequest{Resource: svc, Policy: &iampb.Policy{Bindings: []*iampb.Binding{
		{Role: "roles/servicedirectory.editor", Members: []string{"serviceAccount:" + p.email}}}}}); err != nil {
		t.Fatal(err)
	}
	waitGranted(t, "gcloud forwarding-rules create as Service Directory Editor on the service", func() error {
		out, err := create()
		if err != nil {
			return fmt.Errorf("%v: %s", err, out)
		}
		return nil
	})
	if _, err := reg.GetEndpoint(ctx, &sdpb.GetEndpointRequest{Name: svc + "/endpoints/" + rule + "-8080"}); err != nil {
		t.Fatalf("the rule's endpoint: %v", err)
	}
	if out, err := run("compute", "forwarding-rules", "delete", rule, "--region", region); err != nil {
		t.Fatalf("gcloud forwarding-rules delete: %v\n%s", err, out)
	}
	if _, err := reg.GetEndpoint(ctx, &sdpb.GetEndpointRequest{Name: svc + "/endpoints/" + rule + "-8080"}); status.Code(err) != codes.NotFound {
		t.Fatalf("the deleted rule's endpoint: %v", err)
	}
}
