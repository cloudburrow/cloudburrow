package compute

import (
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/cloudburrow/cloudburrow/internal/service/servicedirectory"
)

// testSD is Service Directory (the real one) and a record of the zones
// asked for.
type testSD struct {
	sd    *servicedirectory.Server
	zones map[string]string // project/name -> dnsName namespace network
	bound []string          // network's p.googleapis.com, as PrivateZones says
}

func (t *testSD) RegisterOwned(owner string, regs []SDRegistration) error {
	var out []servicedirectory.Registration
	for _, r := range regs {
		g := servicedirectory.Registration{Namespace: r.Namespace, CreateNamespace: r.CreateNamespace, NamespaceOwner: r.NamespaceOwner,
			Service: r.Service, OwnService: r.OwnService}
		for _, e := range r.Endpoints {
			g.Endpoints = append(g.Endpoints, servicedirectory.Endpoint{Name: e.ID, Address: e.Address, Port: int32(e.Port), Network: e.Network})
		}
		out = append(out, g)
	}
	return t.sd.RegisterOwned(owner, out)
}
func (t *testSD) UnregisterOwned(owner string) error { return t.sd.UnregisterOwned(owner) }
func (t *testSD) DropNamespace(owner string) error   { return t.sd.DropNamespace(owner) }
func (t *testSD) NamespaceExists(name string) bool {
	_, err := t.sd.GetNamespace(name)
	return err == nil
}
func (t *testSD) NamespaceServices(ns string) map[string]string {
	return t.sd.NamespaceServices(ns)
}
func (t *testSD) PrivateZones(network string) []string { return t.bound }
func (t *testSD) ZoneExists(project, name string) bool {
	_, ok := t.zones[project+"/"+name]
	return ok
}
func (t *testSD) CreateZone(project, name, dnsName, network, namespace string) error {
	t.zones[project+"/"+name] = dnsName + " " + namespace + " " + network
	return nil
}
func (t *testSD) DeleteZone(project, name string) error {
	delete(t.zones, project+"/"+name)
	return nil
}

// TestForwardingRuleServiceDirectoryRegistrations (#2357): an internal
// load balancer's rule registers RULE-PORT endpoints in an existing
// service, which the API cannot change or delete and the rule's deletion
// removes; endpoints for Google APIs register their namespace (made, with
// its p.googleapis.com zone, by the network's first and dropped by its
// last); an endpoint for a published service makes its service in
// goog-psc-default or the namespace given, and the producer's domain's
// zone.
func TestForwardingRuleServiceDirectoryRegistrations(t *testing.T) {
	s, err := New(Options{})
	if err != nil {
		t.Fatal(err)
	}
	sd, _ := servicedirectory.New(servicedirectory.Options{})
	fake := &testSD{sd: sd, zones: map[string]string{}}
	s.UseServiceDirectory(fake)
	const p, region = "p", "us-central1"
	must := func(method, path string, body obj) obj {
		t.Helper()
		out, err := s.Call(method, p, path, nil, body)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		return out
	}
	if _, err := s.Call("POST", p, "global/networks", nil, obj{"name": "net", "autoCreateSubnetworks": true}); err != nil {
		t.Fatal(err)
	}
	if _, err := sd.CreateNamespace("projects/p/locations/"+region, "ns", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := sd.CreateService("projects/p/locations/"+region+"/namespaces/ns", "web", nil); err != nil {
		t.Fatal(err)
	}
	must("POST", "regions/"+region+"/backendServices", obj{"name": "bs", "protocol": "TCP", "loadBalancingScheme": "INTERNAL", "network": "global/networks/net"})
	rule := func(name, service string, ports ...any) (obj, error) {
		b := obj{"name": name, "loadBalancingScheme": "INTERNAL",
			"IPProtocol": "TCP", "network": "global/networks/net", "backendService": "projects/p/regions/" + region + "/backendServices/bs",
			"serviceDirectoryRegistrations": []any{obj{"namespace": "ns", "service": service}}}
		if len(ports) == 0 {
			b["allPorts"] = true
		} else {
			b["ports"] = ports
		}
		return s.Call("POST", p, "regions/"+region+"/forwardingRules", nil, b)
	}
	if _, err := rule("nosvc", "absent", "80"); ErrorStatus(err) != 404 {
		t.Fatalf("an absent service: %v", err)
	}
	if _, err := s.Call("GET", p, "regions/"+region+"/forwardingRules/nosvc", nil, nil); ErrorStatus(err) != 404 {
		t.Fatalf("the refused rule was kept: %v", err)
	}
	if _, err := rule("ilb", "web", "80", "443"); err != nil {
		t.Fatal(err)
	}
	fr := must("GET", "regions/"+region+"/forwardingRules/ilb", nil)
	svc := "projects/p/locations/" + region + "/namespaces/ns/services/web"
	_, eps, _ := sd.Resolve(svc)
	if len(eps) != 2 || eps[0].Name != svc+"/endpoints/ilb-443" || eps[1].Name != svc+"/endpoints/ilb-80" ||
		eps[1].Address != str(fr, "IPAddress") || eps[1].Port != 80 || !strings.HasSuffix(eps[1].Network, "/locations/global/networks/net") {
		t.Fatalf("endpoints = %+v (rule %v)", eps, fr["IPAddress"])
	}
	if err := sd.DeleteEndpoint(eps[0].Name); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("the API deletes a rule's endpoint: %v", err)
	}
	if _, err := sd.UpdateEndpoint(&servicedirectory.Endpoint{Name: eps[0].Name, Port: 1}, []string{"port"}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("the API changes a rule's endpoint: %v", err)
	}
	if err := sd.DeleteService(svc); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("the API deletes the service while the rule exists: %v", err)
	}
	if err := sd.DeleteNamespace("projects/p/locations/" + region + "/namespaces/ns"); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("the API deletes the namespace while the rule exists: %v", err)
	}
	if _, err := rule("ilb2", "web"); err != nil {
		t.Fatalf("all ports: %v", err)
	}
	if _, err := sd.GetEndpoint(svc + "/endpoints/ilb2-0"); err != nil {
		t.Fatalf("all ports registers port 0: %v", err)
	}
	must("DELETE", "regions/"+region+"/forwardingRules/ilb", nil)
	must("DELETE", "regions/"+region+"/forwardingRules/ilb2", nil)
	if _, eps, _ := sd.Resolve(svc); len(eps) != 0 {
		t.Fatalf("endpoints after the rules' deletion: %+v", eps)
	}
	if err := sd.DeleteService(svc); err != nil {
		t.Fatal(err)
	}

	// Endpoints for Google APIs.
	netID := str(s.res["projects/p/global/networks/net"], "id")
	for _, a := range []obj{{"name": "a1", "address": "10.250.0.5"}, {"name": "a2", "address": "10.250.0.6"}, {"name": "a3", "address": "10.250.0.7"}} {
		a["addressType"], a["purpose"], a["network"] = "INTERNAL", "PRIVATE_SERVICE_CONNECT", "global/networks/net"
		must("POST", "global/addresses", a)
	}
	apis := func(name, addr string, reg obj) error {
		b := obj{"name": name, "target": "all-apis", "network": "global/networks/net", "IPAddress": "global/addresses/" + addr}
		if reg != nil {
			b["serviceDirectoryRegistrations"] = []any{reg}
		}
		_, err := s.Call("POST", p, "global/forwardingRules", nil, b)
		return err
	}
	fake.bound = []string{"p.googleapis.com."}
	if err := apis("xyz", "a1", nil); ErrorStatus(err) != 400 {
		t.Fatalf("a network with its own p.googleapis.com zone: %v", err)
	}
	fake.bound = nil
	if err := apis("xyz", "a1", nil); err != nil {
		t.Fatal(err)
	}
	ns := "projects/p/locations/us-central1/namespaces/goog-psc-net-" + netID
	if _, err := sd.GetService(ns + "/services/storage-xyz"); err != nil {
		t.Fatalf("storage-xyz: %v", err)
	}
	if z := fake.zones["p/goog-psc-net-"+netID]; !strings.HasPrefix(z, "p.googleapis.com. "+ns+" ") {
		t.Fatalf("zones = %v", fake.zones)
	}
	if err := apis("abc", "a2", obj{"serviceDirectoryRegion": "europe-west1"}); ErrorStatus(err) != 400 {
		t.Fatalf("a second region on the network: %v", err)
	}
	if err := apis("abc", "a2", obj{"serviceDirectoryRegion": "us-central1"}); err != nil {
		t.Fatal(err)
	}
	got := must("GET", "global/forwardingRules/abc", nil)
	if r := sliceOf(got["serviceDirectoryRegistrations"]); len(r) != 1 || str(r[0].(map[string]any), "namespace") != "goog-psc-net-"+netID {
		t.Fatalf("registrations = %v", got["serviceDirectoryRegistrations"])
	}
	must("DELETE", "global/forwardingRules/xyz", nil)
	if _, err := sd.GetService(ns + "/services/storage-xyz"); status.Code(err) != codes.NotFound {
		t.Fatalf("storage-xyz after its endpoint: %v", err)
	}
	if _, err := sd.GetNamespace(ns); err != nil || len(fake.zones) != 1 {
		t.Fatalf("the network's other endpoint lost its namespace or zone: %v %v", err, fake.zones)
	}
	must("DELETE", "global/forwardingRules/abc", nil)
	if _, err := sd.GetNamespace(ns); status.Code(err) != codes.NotFound || len(fake.zones) != 0 {
		t.Fatalf("the network's last endpoint left its namespace or zone: %v %v", err, fake.zones)
	}

	// An endpoint for a published service.
	must("POST", "regions/"+region+"/subnetworks", obj{"name": "nat", "network": "global/networks/net", "ipCidrRange": "192.168.77.0/24",
		"purpose": "PRIVATE_SERVICE_CONNECT"})
	must("POST", "regions/"+region+"/forwardingRules", obj{"name": "prod", "loadBalancingScheme": "INTERNAL", "IPProtocol": "TCP",
		"ports": []any{"80"}, "network": "global/networks/net", "backendService": "projects/p/regions/" + region + "/backendServices/bs"})
	must("POST", "regions/"+region+"/serviceAttachments", obj{"name": "att", "connectionPreference": "ACCEPT_AUTOMATIC",
		"natSubnets": []any{"nat"}, "targetService": "regions/" + region + "/forwardingRules/prod", "domainNames": []any{"svc.example.com."}})
	ep := func(name string, reg obj) error {
		b := obj{"name": name, "target": "regions/" + region + "/serviceAttachments/att", "network": "global/networks/net"}
		if reg != nil {
			b["serviceDirectoryRegistrations"] = []any{reg}
		}
		_, err := s.Call("POST", p, "regions/"+region+"/forwardingRules", nil, b)
		return err
	}
	if err := ep("ep1", nil); err != nil {
		t.Fatal(err)
	}
	def := "projects/p/locations/" + region + "/namespaces/goog-psc-default"
	e, err := sd.GetEndpoint(def + "/services/ep1/endpoints/default")
	if err != nil || e.Port != 443 || e.Address != str(must("GET", "regions/"+region+"/forwardingRules/ep1", nil), "IPAddress") {
		t.Fatalf("ep1's endpoint = %+v, %v", e, err)
	}
	if z := fake.zones["p/goog-psc-default--"+region]; !strings.HasPrefix(z, "svc.example.com. "+def+" ") {
		t.Fatalf("zones = %v", fake.zones)
	}
	if err := ep("ep2", obj{"namespace": "projects/p/locations/" + region + "/namespaces/mine"}); err != nil {
		t.Fatal(err)
	}
	if _, err := sd.GetService("projects/p/locations/" + region + "/namespaces/mine/services/ep2"); err != nil {
		t.Fatal(err)
	}
	if err := ep("ep3", obj{"namespace": "projects/p/locations/europe-west1/namespaces/mine"}); ErrorStatus(err) != 400 {
		t.Fatalf("a namespace of another region: %v", err)
	}
	must("DELETE", "regions/"+region+"/forwardingRules/ep1", nil)
	if _, err := sd.GetService(def + "/services/ep1"); status.Code(err) != codes.NotFound {
		t.Fatalf("ep1's service after it: %v", err)
	}
	if _, err := sd.GetNamespace(def); err != nil || len(fake.zones) != 2 {
		t.Fatalf("the namespace and zone stay: %v %v", err, fake.zones)
	}
}
