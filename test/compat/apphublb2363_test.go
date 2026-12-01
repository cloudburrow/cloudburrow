//go:build compat

package compat

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	apphub "cloud.google.com/go/apphub/apiv1"
	"cloud.google.com/go/apphub/apiv1/apphubpb"
	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"
)

// hubLB is what appHubLBFixture made, as App Hub's URIs
// (supported-resources, re-read 2026-12-01).
type hubLB struct {
	// The global external Application Load Balancer's forwarding rule
	// and backend service, its URL map and target proxy, and the zonal
	// unmanaged instance group behind it.
	globalRule, globalBackend, urlMap, proxy, group string
	// The regional internal passthrough Network Load Balancer's
	// forwarding rule and backend service.
	regionalRule, regionalBackend string
	// The service attachment publishing the internal load balancer, when
	// asked for.
	attachment string
	// The names the fixture gave, by role.
	name func(string) string
}

// appHubLBFixture makes, through the official compute/apiv1 REST clients,
// with no VM, the load balancers App Hub discovers (#2363): a global
// external Application Load Balancer (HTTP health check, backend service
// of a zonal unmanaged instance group, URL map, target HTTP proxy, global
// forwarding rule on port 80) and a regional internal passthrough Network
// Load Balancer (region health check, regional backend service, regional
// forwarding rule) in us-central1; with psc, the internal one is on a VPC
// network of its own and published by a service attachment on a
// PRIVATE_SERVICE_CONNECT NAT subnet. Everything is deleted when the test
// ends.
func appHubLBFixture(ctx context.Context, t *testing.T, h *Harness, project, prefix string, psc bool) hubLB {
	t.Helper()
	opts := computeOpts(t, h)
	const zone, region = "us-central1-a", "us-central1"
	sfx := time.Now().UnixNano() % 1e6
	n := func(s string) string { return fmt.Sprintf("%s-%s-%d", prefix, s, sfx) }
	igs, err := computeapi.NewInstanceGroupsRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	hcs, _ := computeapi.NewHealthChecksRESTClient(ctx, opts...)
	bss, _ := computeapi.NewBackendServicesRESTClient(ctx, opts...)
	ums, _ := computeapi.NewUrlMapsRESTClient(ctx, opts...)
	thps, _ := computeapi.NewTargetHttpProxiesRESTClient(ctx, opts...)
	gfrs, _ := computeapi.NewGlobalForwardingRulesRESTClient(ctx, opts...)
	do := func(what string, op *computeapi.Operation, err error) {
		t.Helper()
		if err == nil {
			err = op.Wait(ctx)
		}
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	later := func(f func(c context.Context) (*computeapi.Operation, error)) {
		t.Cleanup(func() {
			c := context.Background()
			if op, err := f(c); err == nil {
				_ = op.Wait(c)
			}
		})
	}
	op, err := igs.Insert(ctx, &computepb.InsertInstanceGroupRequest{Project: project, Zone: zone, InstanceGroupResource: &computepb.InstanceGroup{
		Name: proto.String(n("web")), Network: proto.String("global/networks/default"),
		NamedPorts: []*computepb.NamedPort{{Name: proto.String("http"), Port: proto.Int32(80)}}}})
	do("the unmanaged instance group", op, err)
	later(func(c context.Context) (*computeapi.Operation, error) {
		return igs.Delete(c, &computepb.DeleteInstanceGroupRequest{Project: project, Zone: zone, InstanceGroup: n("web")})
	})
	op, err = hcs.Insert(ctx, &computepb.InsertHealthCheckRequest{Project: project, HealthCheckResource: &computepb.HealthCheck{
		Name: proto.String(n("hc")), Type: proto.String("HTTP"),
		HttpHealthCheck: &computepb.HTTPHealthCheck{PortSpecification: proto.String("USE_SERVING_PORT"), RequestPath: proto.String("/")}}})
	do("the health check", op, err)
	later(func(c context.Context) (*computeapi.Operation, error) {
		return hcs.Delete(c, &computepb.DeleteHealthCheckRequest{Project: project, HealthCheck: n("hc")})
	})
	op, err = bss.Insert(ctx, &computepb.InsertBackendServiceRequest{Project: project, BackendServiceResource: &computepb.BackendService{
		Name: proto.String(n("web")), Protocol: proto.String("HTTP"), PortName: proto.String("http"),
		LoadBalancingScheme: proto.String("EXTERNAL_MANAGED"), HealthChecks: []string{"global/healthChecks/" + n("hc")},
		Backends: []*computepb.Backend{{Group: proto.String("zones/" + zone + "/instanceGroups/" + n("web")), BalancingMode: proto.String("UTILIZATION")}}}})
	do("the backend service", op, err)
	later(func(c context.Context) (*computeapi.Operation, error) {
		return bss.Delete(c, &computepb.DeleteBackendServiceRequest{Project: project, BackendService: n("web")})
	})
	op, err = ums.Insert(ctx, &computepb.InsertUrlMapRequest{Project: project, UrlMapResource: &computepb.UrlMap{
		Name: proto.String(n("map")), DefaultService: proto.String("global/backendServices/" + n("web"))}})
	do("the URL map", op, err)
	later(func(c context.Context) (*computeapi.Operation, error) {
		return ums.Delete(c, &computepb.DeleteUrlMapRequest{Project: project, UrlMap: n("map")})
	})
	op, err = thps.Insert(ctx, &computepb.InsertTargetHttpProxyRequest{Project: project, TargetHttpProxyResource: &computepb.TargetHttpProxy{
		Name: proto.String(n("proxy")), UrlMap: proto.String("global/urlMaps/" + n("map"))}})
	do("the target HTTP proxy", op, err)
	later(func(c context.Context) (*computeapi.Operation, error) {
		return thps.Delete(c, &computepb.DeleteTargetHttpProxyRequest{Project: project, TargetHttpProxy: n("proxy")})
	})
	op, err = gfrs.Insert(ctx, &computepb.InsertGlobalForwardingRuleRequest{Project: project, ForwardingRuleResource: &computepb.ForwardingRule{
		Name: proto.String(n("rule")), Target: proto.String("global/targetHttpProxies/" + n("proxy")), PortRange: proto.String("80"),
		LoadBalancingScheme: proto.String("EXTERNAL_MANAGED"), IPProtocol: proto.String("TCP")}})
	do("the global forwarding rule", op, err)
	later(func(c context.Context) (*computeapi.Operation, error) {
		return gfrs.Delete(c, &computepb.DeleteGlobalForwardingRuleRequest{Project: project, ForwardingRule: n("rule")})
	})

	network, subnet := "projects/"+project+"/global/networks/default", ""
	var natSubnet string
	if psc {
		nets, _ := computeapi.NewNetworksRESTClient(ctx, opts...)
		subs, _ := computeapi.NewSubnetworksRESTClient(ctx, opts...)
		// A network of its own, so its ranges collide with no other test's.
		op, err = nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: project, NetworkResource: &computepb.Network{
			Name: proto.String(n("vpc")), AutoCreateSubnetworks: proto.Bool(false)}})
		do("the network", op, err)
		later(func(c context.Context) (*computeapi.Operation, error) {
			return nets.Delete(c, &computepb.DeleteNetworkRequest{Project: project, Network: n("vpc")})
		})
		network = "projects/" + project + "/global/networks/" + n("vpc")
		for _, s := range []struct{ name, cidr, purpose string }{{n("main"), "10.62.0.0/24", ""}, {n("nat"), "10.62.1.0/24", "PRIVATE_SERVICE_CONNECT"}} {
			sn := &computepb.Subnetwork{Name: proto.String(s.name), Network: proto.String(network), IpCidrRange: proto.String(s.cidr)}
			if s.purpose != "" {
				sn.Purpose = proto.String(s.purpose)
			}
			op, err = subs.Insert(ctx, &computepb.InsertSubnetworkRequest{Project: project, Region: region, SubnetworkResource: sn})
			do("subnet "+s.name, op, err)
			later(func(c context.Context) (*computeapi.Operation, error) {
				return subs.Delete(c, &computepb.DeleteSubnetworkRequest{Project: project, Region: region, Subnetwork: s.name})
			})
		}
		subnet = "projects/" + project + "/regions/" + region + "/subnetworks/" + n("main")
		natSubnet = "regions/" + region + "/subnetworks/" + n("nat")
	}
	ilb := internalLB(ctx, t, opts, project, region, network, subnet, n("ilb"), "", 80)
	cp := "//compute.googleapis.com/projects/" + project + "/"
	out := hubLB{
		globalRule: cp + "global/forwardingRules/" + n("rule"), globalBackend: cp + "global/backendServices/" + n("web"),
		urlMap: cp + "global/urlMaps/" + n("map"), proxy: cp + "global/targetHttpProxies/" + n("proxy"),
		group:        cp + "zones/" + zone + "/instanceGroups/" + n("web"),
		regionalRule: "//compute.googleapis.com/" + ilb, regionalBackend: cp + "regions/" + region + "/backendServices/" + n("ilb"),
		name: n,
	}
	if psc {
		sas, _ := computeapi.NewServiceAttachmentsRESTClient(ctx, opts...)
		op, err = sas.Insert(ctx, &computepb.InsertServiceAttachmentRequest{Project: project, Region: region, ServiceAttachmentResource: &computepb.ServiceAttachment{
			Name: proto.String(n("sa")), TargetService: proto.String(ilb), ConnectionPreference: proto.String("ACCEPT_AUTOMATIC"),
			NatSubnets: []string{natSubnet}}})
		do("the service attachment", op, err)
		// Cleanups run last first: the attachment goes before the
		// internal load balancer it publishes.
		later(func(c context.Context) (*computeapi.Operation, error) {
			return sas.Delete(c, &computepb.DeleteServiceAttachmentRequest{Project: project, Region: region, ServiceAttachment: n("sa")})
		})
		out.attachment = cp + "regions/" + region + "/serviceAttachments/" + n("sa")
	}
	return out
}

// attachAppHubSelf attaches project to itself as App Hub's host, detaching
// it before and when the test ends.
func attachAppHubSelf(ctx context.Context, t *testing.T, h *Harness, c *apphub.Client, project string) {
	t.Helper()
	detachAppHubProject(t, h, c, project)
	op, err := c.CreateServiceProjectAttachment(ctx, &apphubpb.CreateServiceProjectAttachmentRequest{Parent: "projects/" + project + "/locations/global",
		ServiceProjectAttachmentId: project, ServiceProjectAttachment: &apphubpb.ServiceProjectAttachment{ServiceProject: "projects/" + project}})
	if err == nil {
		_, err = op.Wait(ctx)
	}
	if err != nil {
		t.Fatalf("attaching %s: %v", project, err)
	}
}

// TestAppHubDiscoversLoadBalancers2363 (#2363), with the official
// compute/apiv1 and apphub/apiv1 clients, over gRPC and REST: the load
// balancers Compute Engine serves here are App Hub's discovered services
// at the URIs supported-resources writes, each in its own location: a
// global external Application Load Balancer's forwarding rule and backend
// service in global, a regional internal passthrough load balancer's
// forwarding rule and backend service and the service attachment
// publishing it in us-central1 (Cloud Load Balancing's pages: "global and
// regional forwarding rules", "global and regional backend services"),
// and the zonal instance group behind the global one a discovered
// workload in us-central1 with its zone. URL maps and target proxies are
// no supported type: their URIs look nothing up. ListDiscoveredServices,
// GetDiscoveredService and LookupDiscoveredService (and the workload
// ones) find them; a global application registers the global forwarding
// rule and the instance group, a regional one the regional backend
// service and refuses the global backend service; an EXCLUSIVE service
// registered once is refused a second application; deleting the
// registered forwarding rule leaves its service DETACHED until it is
// unregistered, and unregistering returns each to discovered.
func TestAppHubDiscoversLoadBalancers2363(t *testing.T) {
	h := New(t)
	clients := appHubClients(t, h) // skips without App Hub
	// The run shard exports Compute Engine as RUN_COMPUTE (#2153).
	shardEndpoint(h, "CLOUDBURROW_TEST_RUN_COMPUTE", EnvCompute)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)
	project := h.Project()
	const region = "us-central1"
	lb := appHubLBFixture(ctx, t, h, project, "ahlb", true)
	c := clients["grpc"]
	attachAppHubSelf(ctx, t, h, c, project)
	host := "projects/" + project + "/locations/"

	services := []struct{ uri, loc string }{
		{lb.globalRule, "global"}, {lb.globalBackend, "global"},
		{lb.regionalRule, region}, {lb.regionalBackend, region}, {lb.attachment, region},
	}
	for proto, c := range clients {
		t.Run(proto, func(t *testing.T) {
			listed := map[string]map[string]*apphubpb.DiscoveredService{}
			for _, loc := range []string{"global", region} {
				listed[loc] = map[string]*apphubpb.DiscoveredService{}
				it := c.ListDiscoveredServices(ctx, &apphubpb.ListDiscoveredServicesRequest{Parent: host + loc})
				for {
					d, err := it.Next()
					if err == iterator.Done {
						break
					}
					if err != nil {
						t.Fatalf("ListDiscoveredServices %s: %v", loc, err)
					}
					listed[loc][d.GetServiceReference().GetUri()] = d
				}
			}
			for _, s := range services {
				d := listed[s.loc][s.uri]
				if d == nil {
					t.Errorf("ListDiscoveredServices %s lacks %s", s.loc, s.uri)
					continue
				}
				pr := d.GetServiceProperties()
				if !strings.HasPrefix(d.GetName(), host+s.loc+"/discoveredServices/") || pr.GetGcpProject() != "projects/"+project ||
					pr.GetLocation() != s.loc || pr.GetRegistrationType().GetType() != apphubpb.RegistrationType_EXCLUSIVE {
					t.Errorf("discovered %s = %v", s.uri, d)
				}
				got, err := c.GetDiscoveredService(ctx, &apphubpb.GetDiscoveredServiceRequest{Name: d.GetName()})
				if err != nil || got.GetServiceReference().GetUri() != s.uri {
					t.Errorf("GetDiscoveredService %s: %v, %v", d.GetName(), got, err)
				}
				l, err := c.LookupDiscoveredService(ctx, &apphubpb.LookupDiscoveredServiceRequest{Parent: host + s.loc, Uri: s.uri})
				if err != nil || l.GetDiscoveredService().GetName() != d.GetName() {
					t.Errorf("LookupDiscoveredService %s: %v, %v", s.uri, l, err)
				}
			}
			// A resource is discovered in its own location only.
			if l, err := c.LookupDiscoveredService(ctx, &apphubpb.LookupDiscoveredServiceRequest{Parent: host + region, Uri: lb.globalRule}); err != nil || l.GetDiscoveredService() != nil {
				t.Errorf("the global forwarding rule looked up in %s: %v, %v; want none", region, l, err)
			}
			// URL maps and target proxies are no supported type.
			for _, uri := range []string{lb.urlMap, lb.proxy} {
				if l, err := c.LookupDiscoveredService(ctx, &apphubpb.LookupDiscoveredServiceRequest{Parent: host + "global", Uri: uri}); err != nil || l.GetDiscoveredService() != nil {
					t.Errorf("LookupDiscoveredService %s: %v, %v; want none", uri, l, err)
				}
			}
			// The instance group behind the global load balancer: a
			// workload in its zone's region.
			l, err := c.LookupDiscoveredWorkload(ctx, &apphubpb.LookupDiscoveredWorkloadRequest{Parent: host + region, Uri: lb.group})
			if err != nil || l.GetDiscoveredWorkload() == nil || l.GetDiscoveredWorkload().GetWorkloadProperties().GetZone() != region+"-a" {
				t.Fatalf("LookupDiscoveredWorkload %s: %v, %v", lb.group, l, err)
			}
			found := false
			it := c.ListDiscoveredWorkloads(ctx, &apphubpb.ListDiscoveredWorkloadsRequest{Parent: host + region})
			for {
				d, err := it.Next()
				if err == iterator.Done {
					break
				}
				if err != nil {
					t.Fatalf("ListDiscoveredWorkloads: %v", err)
				}
				found = found || d.GetName() == l.GetDiscoveredWorkload().GetName()
			}
			if !found {
				t.Errorf("ListDiscoveredWorkloads %s lacks %s", region, lb.group)
			}
		})
	}

	// Registration, through gRPC.
	lookup := func(loc, uri string) string {
		t.Helper()
		l, err := c.LookupDiscoveredService(ctx, &apphubpb.LookupDiscoveredServiceRequest{Parent: host + loc, Uri: uri})
		if err != nil || l.GetDiscoveredService() == nil {
			t.Fatalf("LookupDiscoveredService %s: %v, %v", uri, l, err)
		}
		return l.GetDiscoveredService().GetName()
	}
	sfx := time.Now().UnixNano() % 1e6
	app := func(loc string, scope apphubpb.Scope_Type) string {
		t.Helper()
		id := fmt.Sprintf("lb-%s-%d", strings.ToLower(scope.String())[:3], sfx)
		op, err := c.CreateApplication(ctx, &apphubpb.CreateApplicationRequest{Parent: host + loc, ApplicationId: id,
			Application: &apphubpb.Application{Scope: &apphubpb.Scope{Type: scope}}})
		if err == nil {
			_, err = op.Wait(ctx)
		}
		if err != nil {
			t.Fatalf("CreateApplication %s: %v", id, err)
		}
		name := host + loc + "/applications/" + id
		t.Cleanup(func() {
			if op, err := c.DeleteApplication(context.Background(), &apphubpb.DeleteApplicationRequest{Name: name}); err == nil {
				_ = op.Wait(context.Background())
			}
		})
		return name
	}
	register := func(parent, id, disc string) error {
		op, err := c.CreateService(ctx, &apphubpb.CreateServiceRequest{Parent: parent, ServiceId: id,
			Service: &apphubpb.Service{DiscoveredService: disc, DisplayName: id}})
		if err == nil {
			_, err = op.Wait(ctx)
		}
		return err
	}
	unregister := func(name string) {
		t.Helper()
		op, err := c.DeleteService(ctx, &apphubpb.DeleteServiceRequest{Name: name})
		if err == nil {
			err = op.Wait(ctx)
		}
		if err != nil {
			t.Fatalf("DeleteService %s: %v", name, err)
		}
	}
	global, regional := app("global", apphubpb.Scope_GLOBAL), app(region, apphubpb.Scope_REGIONAL)
	frDisc := lookup("global", lb.globalRule)
	if err := register(global, "frontend", frDisc); err != nil {
		t.Fatalf("registering the global forwarding rule: %v", err)
	}
	s, err := c.GetService(ctx, &apphubpb.GetServiceRequest{Name: global + "/services/frontend"})
	if err != nil || s.GetState() != apphubpb.Service_ACTIVE || s.GetServiceReference().GetUri() != lb.globalRule || s.GetDiscoveredService() != frDisc {
		t.Fatalf("the registered forwarding rule: %v, %v", s, err)
	}
	wl, _ := c.LookupDiscoveredWorkload(ctx, &apphubpb.LookupDiscoveredWorkloadRequest{Parent: host + region, Uri: lb.group})
	wop, err := c.CreateWorkload(ctx, &apphubpb.CreateWorkloadRequest{Parent: global, WorkloadId: "web",
		Workload: &apphubpb.Workload{DiscoveredWorkload: wl.GetDiscoveredWorkload().GetName()}})
	if err == nil {
		_, err = wop.Wait(ctx)
	}
	if err != nil {
		t.Fatalf("registering the instance group: %v", err)
	}
	if w, err := c.GetWorkload(ctx, &apphubpb.GetWorkloadRequest{Name: global + "/workloads/web"}); err != nil || w.GetWorkloadReference().GetUri() != lb.group {
		t.Errorf("the registered instance group: %v, %v", w, err)
	}
	if err := register(regional, "backend", lookup(region, lb.regionalBackend)); err != nil {
		t.Fatalf("registering the regional backend service: %v", err)
	}
	// A regional application registers its own region's resources only.
	if err := register(regional, "global-backend", lookup("global", lb.globalBackend)); pmCode(err) != codes.InvalidArgument {
		t.Errorf("a global backend service in a regional application: %v, want INVALID_ARGUMENT", err)
	}
	// An EXCLUSIVE service is registered to one application at a time.
	if err := register(global, "backend-again", lookup(region, lb.regionalBackend)); pmCode(err) != codes.AlreadyExists {
		t.Errorf("the regional backend service registered twice: %v, want ALREADY_EXISTS", err)
	}

	// The forwarding rule deleted: its service is DETACHED until it is
	// unregistered, and it is discovered no more.
	gfrs, _ := computeapi.NewGlobalForwardingRulesRESTClient(ctx, computeOpts(t, h)...)
	op, err := gfrs.Delete(ctx, &computepb.DeleteGlobalForwardingRuleRequest{Project: project, ForwardingRule: lb.name("rule")})
	if err == nil {
		err = op.Wait(ctx)
	}
	if err != nil {
		t.Fatalf("deleting the forwarding rule: %v", err)
	}
	if s, err := c.GetService(ctx, &apphubpb.GetServiceRequest{Name: global + "/services/frontend"}); err != nil || s.GetState() != apphubpb.Service_DETACHED {
		t.Errorf("the registered forwarding rule after its deletion: %v, %v; want DETACHED", s, err)
	}
	if l, err := c.LookupDiscoveredService(ctx, &apphubpb.LookupDiscoveredServiceRequest{Parent: host + "global", Uri: lb.globalRule}); err != nil || l.GetDiscoveredService() != nil {
		t.Errorf("the deleted forwarding rule looked up: %v, %v; want none", l, err)
	}
	unregister(global + "/services/frontend")
	unregister(regional + "/services/backend")
	if _, err := c.GetService(ctx, &apphubpb.GetServiceRequest{Name: regional + "/services/backend"}); pmCode(err) != codes.NotFound {
		t.Errorf("after unregistering: %v, want NOT_FOUND", err)
	}
	// Unregistered, the backend service registers again elsewhere.
	if err := register(global, "backend", lookup(region, lb.regionalBackend)); err != nil {
		t.Errorf("registering the unregistered backend service again: %v", err)
	} else {
		unregister(global + "/services/backend")
	}
	dop, err := c.DeleteWorkload(ctx, &apphubpb.DeleteWorkloadRequest{Name: global + "/workloads/web"})
	if err == nil {
		err = dop.Wait(ctx)
	}
	if err != nil {
		t.Errorf("DeleteWorkload: %v", err)
	}
}

// TestGcloudAppHubLoadBalancers2363 (#2363): gcloud apphub, through
// gcloud-setup's apphub override, attaches the project, lists and looks
// up the regional internal load balancer's forwarding rule and backend
// service among discovered-services and the instance group among
// discovered-workloads, describes one, registers the forwarding rule to a
// regional application with applications services create, lists it and
// unregisters it; the official client reads back what gcloud made.
func TestGcloudAppHubLoadBalancers2363(t *testing.T) {
	h := New(t)
	c := appHubClients(t, h)["grpc"] // skips without App Hub
	shardEndpoint(h, "CLOUDBURROW_TEST_RUN_COMPUTE", EnvCompute)
	g := newGcloudSession(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)
	const region = "us-central1"
	lb := appHubLBFixture(ctx, t, h, g.project, "gclb", false)
	detachAppHubProject(t, h, c, g.project)
	run := func(a ...string) string {
		t.Helper()
		out, err := g.run(nil, append(append([]string{"apphub"}, a...), "--project", g.project, "--quiet")...)
		if err != nil {
			t.Fatalf("gcloud apphub %s: %v\n%s", strings.Join(a, " "), err, out)
		}
		return out
	}
	run("service-projects", "add", g.project, "--location", "global")
	disc := map[string]string{}
	for _, uri := range []string{lb.regionalRule, lb.regionalBackend} {
		d := strings.TrimSpace(run("discovered-services", "lookup", "--location", region, "--uri", uri, "--format", "value(discoveredService.name)"))
		if !strings.Contains(d, "/locations/"+region+"/discoveredServices/") {
			t.Fatalf("gcloud apphub discovered-services lookup %s: %q", uri, d)
		}
		disc[uri] = d
	}
	listed := run("discovered-services", "list", "--location", region, "--format", "value(serviceReference.uri)")
	for _, uri := range []string{lb.regionalRule, lb.regionalBackend} {
		if !strings.Contains(listed, uri) {
			t.Errorf("gcloud apphub discovered-services list lacks %s:\n%s", uri, listed)
		}
	}
	if out := run("discovered-services", "list", "--location", "global", "--format", "value(serviceReference.uri)"); !strings.Contains(out, lb.globalRule) || !strings.Contains(out, lb.globalBackend) || strings.Contains(out, lb.urlMap) {
		t.Errorf("gcloud apphub discovered-services list --location global:\n%s", out)
	}
	id := disc[lb.regionalRule][strings.LastIndex(disc[lb.regionalRule], "/")+1:]
	if out := run("discovered-services", "describe", id, "--location", region, "--format", "value(serviceProperties.gcpProject,serviceProperties.registrationType.type)"); !strings.Contains(out, g.project) || !strings.Contains(out, "EXCLUSIVE") {
		t.Errorf("gcloud apphub discovered-services describe: %s", out)
	}
	if out := run("discovered-workloads", "lookup", "--location", region, "--uri", lb.group, "--format", "value(discoveredWorkload.workloadProperties.zone)"); strings.TrimSpace(out) != region+"-a" {
		t.Errorf("gcloud apphub discovered-workloads lookup %s: %q", lb.group, out)
	}
	app := fmt.Sprintf("gc-lb-%d", time.Now().UnixNano()%1e6)
	run("applications", "create", app, "--location", region, "--scope-type", "REGIONAL")
	name := "projects/" + g.project + "/locations/" + region + "/applications/" + app
	t.Cleanup(func() {
		if op, err := c.DeleteApplication(context.Background(), &apphubpb.DeleteApplicationRequest{Name: name}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	run("applications", "services", "create", "frontend", "--application", app, "--location", region, "--discovered-service", disc[lb.regionalRule])
	if s, err := c.GetService(ctx, &apphubpb.GetServiceRequest{Name: name + "/services/frontend"}); err != nil || s.GetServiceReference().GetUri() != lb.regionalRule {
		t.Errorf("the service gcloud registered: %v, %v", s, err)
	}
	if out := run("applications", "services", "list", "--application", app, "--location", region, "--format", "value(serviceReference.uri)"); !strings.Contains(out, lb.regionalRule) {
		t.Errorf("gcloud apphub applications services list: %s", out)
	}
	run("applications", "services", "delete", "frontend", "--application", app, "--location", region)
	if _, err := c.GetService(ctx, &apphubpb.GetServiceRequest{Name: name + "/services/frontend"}); pmCode(err) != codes.NotFound {
		t.Errorf("after gcloud unregistered it: %v, want NOT_FOUND", err)
	}
	run("applications", "delete", app, "--location", region)
	run("service-projects", "remove", g.project, "--location", "global")
}

// TestTerraformAppHubLoadBalancer2363 (#2363): Terraform's own
// google_apphub_discovered_service example, against this instance: a
// regional internal passthrough load balancer (google_compute_region_health_check,
// google_compute_region_backend_service, google_compute_forwarding_rule on
// the default network), the project attached to itself, the forwarding
// rule looked up with the google_apphub_discovered_service data source by
// its URI, and registered to a regional application with
// google_apphub_service; plan clean, destroy, the official client reading
// back what Terraform made.
func TestTerraformAppHubLoadBalancer2363(t *testing.T) {
	h := New(t)
	c := appHubClients(t, h)["grpc"] // skips without App Hub
	shardEndpoint(h, "CLOUDBURROW_TEST_RUN_COMPUTE", EnvCompute)
	m := newTFModule(t)
	detachAppHubProject(t, h, c, m.project)
	sfx := time.Now().UnixNano() % 1e6
	ilb, app := fmt.Sprintf("tf-ilb-%d", sfx), fmt.Sprintf("tf-lbapp-%d", sfx)
	m.write(fmt.Sprintf(`
resource "google_compute_region_health_check" "hc" {
  project = %[1]q
  region  = "us-central1"
  name    = "%[2]s-hc"
  tcp_health_check {
    port = 80
  }
}

resource "google_compute_region_backend_service" "ilb" {
  project               = %[1]q
  region                = "us-central1"
  name                  = %[2]q
  protocol              = "TCP"
  load_balancing_scheme = "INTERNAL"
  network               = "projects/%[1]s/global/networks/default"
  health_checks         = [google_compute_region_health_check.hc.id]
}

resource "google_compute_forwarding_rule" "ilb" {
  project               = %[1]q
  region                = "us-central1"
  name                  = %[2]q
  load_balancing_scheme = "INTERNAL"
  ip_protocol           = "TCP"
  ports                 = ["80"]
  network               = "projects/%[1]s/global/networks/default"
  backend_service       = google_compute_region_backend_service.ilb.id
}

resource "google_apphub_service_project_attachment" "self" {
  project                       = %[1]q
  service_project_attachment_id = %[1]q
}

data "google_apphub_discovered_service" "ilb" {
  project     = %[1]q
  location    = "us-central1"
  service_uri = "//compute.googleapis.com/${google_compute_forwarding_rule.ilb.id}"
  depends_on  = [google_apphub_service_project_attachment.self]
}

resource "google_apphub_application" "app" {
  project        = %[1]q
  location       = "us-central1"
  application_id = %[3]q
  scope {
    type = "REGIONAL"
  }
}

resource "google_apphub_service" "ilb" {
  project            = %[1]q
  location           = "us-central1"
  application_id     = google_apphub_application.app.application_id
  service_id         = "frontend"
  discovered_service = data.google_apphub_discovered_service.ilb.name
}
`, m.project, ilb, app))
	m.must("init", "-input=false", "-no-color")
	m.apply()
	name := "projects/" + m.project + "/locations/us-central1/applications/" + app + "/services/frontend"
	uri := "//compute.googleapis.com/projects/" + m.project + "/regions/us-central1/forwardingRules/" + ilb
	if s, err := c.GetService(h.Context(), &apphubpb.GetServiceRequest{Name: name}); err != nil || s.GetServiceReference().GetUri() != uri {
		t.Fatalf("the service Terraform registered: %v, %v; want %s", s, err, uri)
	}
	m.planClean()
	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	if _, err := c.GetService(h.Context(), &apphubpb.GetServiceRequest{Name: name}); pmCode(err) != codes.NotFound {
		t.Errorf("after destroy: %v; want NOT_FOUND", err)
	}
}
