package dns

import (
	"net/http"
	"reflect"
	"testing"

	dnsv1 "google.golang.org/api/dns/v1"
)

// TestBindChecks (#2350, round 5): the bind permissions of a zone's,
// server policy's and response policy's create and update, each on its
// network's or cluster's project, a peering zone's on its target
// network's, a Service Directory zone's on its namespace; none for a
// read, a delete or a public zone.
func TestBindChecks(t *testing.T) {
	s, err := New(Options{Networks: testNetworks, ServiceDirectory: fakeSD{},
		Clusters: func(name string) bool { return name == "projects/host/locations/us-central1/clusters/c1" }})
	if err != nil {
		t.Fatal(err)
	}
	host := "https://www.googleapis.com/compute/v1/projects/host/global/networks/net-a"
	cases := []struct {
		name, method, path, body string
		want                     []BindCheck
	}{
		{"a private zone on its own and a host project's network", "POST", "/dns/v1/projects/svc/managedZones",
			`{"name":"z","visibility":"private","privateVisibilityConfig":{"networks":[{"networkUrl":"net-b"},{"networkUrl":"` + host + `"}],
			"gkeClusters":[{"gkeClusterName":"projects/host/locations/us-central1/clusters/c1"}]}}`,
			[]BindCheck{{"dns.networks.bindPrivateDNSZone", "projects/svc"}, {"dns.networks.bindPrivateDNSZone", "projects/host"},
				{"dns.gkeClusters.bindPrivateDNSZone", "projects/host"}}},
		{"a peering zone of another project's network", "POST", "/dns/v1/projects/svc/managedZones",
			`{"name":"z","visibility":"private","privateVisibilityConfig":{"networks":[{"networkUrl":"net-b"}]},
			"peeringConfig":{"targetNetwork":{"networkUrl":"` + host + `"}}}`,
			[]BindCheck{{"dns.networks.bindPrivateDNSZone", "projects/svc"}, {"dns.networks.targetWithPeeringZone", "projects/host"}}},
		{"a Service Directory zone", "POST", "/dns/v1/projects/svc/managedZones",
			`{"name":"z","visibility":"private","serviceDirectoryConfig":{"namespace":{"namespaceUrl":"projects/svc/locations/us-central1/namespaces/ns"}}}`,
			[]BindCheck{{"servicedirectory.namespaces.associatePrivateZone", "projects/svc/locations/us-central1/namespaces/ns"}}},
		{"a public zone", "POST", "/dns/v1/projects/svc/managedZones", `{"name":"z","visibility":"public"}`, nil},
		{"a zone's patch", "PATCH", "/dns/v1/projects/svc/managedZones/z",
			`{"privateVisibilityConfig":{"networks":[{"networkUrl":"` + host + `"}]}}`,
			[]BindCheck{{"dns.networks.bindPrivateDNSZone", "projects/host"}}},
		{"a zone's patch of its description", "PATCH", "/dns/v1/projects/svc/managedZones/z", `{"description":"d"}`, nil},
		{"a server policy", "POST", "/dns/v1/projects/svc/policies", `{"name":"p","networks":[{"networkUrl":"` + host + `"}]}`,
			[]BindCheck{{"dns.networks.bindPrivateDNSPolicy", "projects/host"}}},
		{"a server policy's update", "PUT", "/dns/v1/projects/svc/policies/p", `{"name":"p","networks":[{"networkUrl":"net-a"}]}`,
			[]BindCheck{{"dns.networks.bindPrivateDNSPolicy", "projects/svc"}}},
		{"a response policy", "POST", "/dns/v1/projects/svc/responsePolicies",
			`{"responsePolicyName":"r","networks":[{"networkUrl":"` + host + `"}],"gkeClusters":[{"gkeClusterName":"projects/host/locations/us-central1/clusters/c1"}]}`,
			[]BindCheck{{"dns.networks.bindDNSResponsePolicy", "projects/host"}, {"dns.gkeClusters.bindDNSResponsePolicy", "projects/host"}}},
		{"a network that does not exist", "POST", "/dns/v1/projects/svc/policies", `{"name":"p","networks":[{"networkUrl":"nope"}]}`, nil},
		{"a delete", "DELETE", "/dns/v1/projects/svc/policies/p", ``, nil},
		{"a record set", "POST", "/dns/v1/projects/svc/managedZones/z/rrsets", `{"name":"a.","type":"A"}`, nil},
	}
	for _, c := range cases {
		if got := s.BindChecks(c.method, c.path, []byte(c.body)); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %v; want %v", c.name, got, c.want)
		}
	}
}

// fakeSD knows every namespace by its relative name.
type fakeSD struct{}

func (fakeSD) Namespace(url string) (string, string, bool) {
	return url, projectOf(url), url != ""
}
func (fakeSD) Deleted(string) string       { return "" }
func (fakeSD) Services(string) []SDService { return nil }

// TestCrossProjectBindingNeedsOneOrganization (#2350, round 5): a private
// zone binds a network of another project of its organization, not one
// of a project in another organization or none.
func TestCrossProjectBindingNeedsOneOrganization(t *testing.T) {
	orgs := map[string]string{"p1": "organizations/1", "same": "organizations/1", "other": "organizations/2", "none": ""}
	s, err := New(Options{Networks: testNetworks, Organization: func(p string) (string, bool) {
		o, ok := orgs[p]
		return o, ok
	}})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		network string
		code    int
	}{{"projects/same/global/networks/net-a", 0}, {"projects/p1/global/networks/net-a", 0}, {"projects/unknown/global/networks/net-a", 0},
		{"projects/other/global/networks/net-a", http.StatusBadRequest}, {"projects/none/global/networks/net-a", http.StatusBadRequest}} {
		_, err := s.CreateZone(project, &dnsv1.ManagedZone{Name: "z" + projectOf(c.network), DnsName: projectOf(c.network) + ".internal.",
			Description: "", Visibility: "private",
			PrivateVisibilityConfig: &dnsv1.ManagedZonePrivateVisibilityConfig{Networks: []*dnsv1.ManagedZonePrivateVisibilityConfigNetwork{{NetworkUrl: c.network}}}})
		code := 0
		if ae, ok := err.(*apiError); ok {
			code = ae.code
		} else if err != nil {
			t.Fatalf("%s: %v", c.network, err)
		}
		if code != c.code {
			t.Errorf("a zone of p1 on %s: %v; want %d", c.network, err, c.code)
		}
	}
}
