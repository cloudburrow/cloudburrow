package servicedirectory

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/fleet"
)

const clusterObjects = `{"items":[
 {"kind":"ServiceDirectoryRegistrationPolicy","metadata":{"name":"default","namespace":"web"},
  "spec":{"resources":[{"kind":"Service","selector":{"matchLabels":{"sd-import":"true"}},"annotationsToSync":["tier"]}]}},
 {"kind":"ServiceDirectoryRegistrationPolicy","metadata":{"name":"other","namespace":"web"},"spec":{}},
 {"kind":"ServiceDirectoryRegistrationPolicy","metadata":{"name":"default","namespace":"empty"},"spec":{"resources":[{"kind":"Service"}]}},
 {"kind":"Service","metadata":{"name":"front","namespace":"web","labels":{"sd-import":"true"},"annotations":{"tier":"a","skip":"x"}},
  "spec":{"type":"ClusterIP","clusterIP":"10.96.0.10","clusterIPs":["10.96.0.10"],"ports":[{"port":80},{"port":443}]}},
 {"kind":"Service","metadata":{"name":"np","namespace":"web","labels":{"sd-import":"true"}},
  "spec":{"type":"NodePort","clusterIP":"10.96.0.11","ports":[{"port":80,"nodePort":30007}]}},
 {"kind":"Service","metadata":{"name":"lb","namespace":"web","labels":{"sd-import":"true"}},
  "spec":{"type":"LoadBalancer","clusterIP":"10.96.0.12","ports":[{"port":80,"nodePort":30008}]},"status":{"loadBalancer":{"ingress":[{"ip":"10.0.0.50"}]}}},
 {"kind":"Service","metadata":{"name":"hl","namespace":"web","labels":{"sd-import":"true"}},
  "spec":{"type":"ClusterIP","clusterIP":"None","ports":[{"port":9000}]}},
 {"kind":"Service","metadata":{"name":"unlabelled","namespace":"web"},"spec":{"type":"ClusterIP","clusterIP":"10.96.0.13","ports":[{"port":80}]}},
 {"kind":"Service","metadata":{"name":"nopolicy","namespace":"other","labels":{"sd-import":"true"}},"spec":{"type":"ClusterIP","clusterIP":"10.96.0.14","ports":[{"port":80}]}},
 {"kind":"Service","metadata":{"name":"emptysel","namespace":"empty","labels":{"sd-import":"true"}},"spec":{"type":"ClusterIP","clusterIP":"10.96.0.15","ports":[{"port":80}]}},
 {"kind":"EndpointSlice","metadata":{"name":"np-x","namespace":"web","labels":{"kubernetes.io/service-name":"np"}},
  "endpoints":[{"addresses":["10.244.1.5"],"conditions":{"ready":true},"nodeName":"n1"},{"addresses":["10.244.2.5"],"conditions":{"ready":false},"nodeName":"n2"}],"ports":[{"port":8080}]},
 {"kind":"EndpointSlice","metadata":{"name":"hl-x","namespace":"web","labels":{"kubernetes.io/service-name":"hl"}},
  "endpoints":[{"addresses":["10.244.1.9"],"conditions":{"ready":true},"nodeName":"n1"}],"ports":[{"port":9000}]},
 {"kind":"Node","metadata":{"name":"n1"},"status":{"addresses":[{"type":"InternalIP","address":"172.18.0.5"},{"type":"Hostname","address":"n1"}]}},
 {"kind":"Node","metadata":{"name":"n2"},"status":{"addresses":[{"type":"InternalIP","address":"172.18.0.6"}]}}
]}`

// TestPlanServiceDirectory2357: the default policy's selector picks the
// labelled Services of its namespace; ClusterIP, NodePort (ready pods'
// nodes), LoadBalancer and headless Services' endpoints, with the
// synced annotations and the cluster's network; another policy name is
// reported and ignored; an empty selector selects nothing.
func TestPlanServiceDirectory2357(t *testing.T) {
	m := fleet.Member{Membership: "projects/fh/locations/us-central1/memberships/c1", FleetProject: "fh", Region: "us-central1",
		Cluster: "projects/p1/locations/us-central1-a/clusters/c1", Network: "projects/p1/global/networks/default"}
	regs, problems, err := PlanServiceDirectory([]byte(clusterObjects), m)
	if err != nil {
		t.Fatal(err)
	}
	if len(problems) != 1 || !strings.Contains(problems[0], "web/other") {
		t.Errorf("problems = %q", problems)
	}
	got := map[string][]Endpoint{}
	for _, r := range regs {
		if r.Namespace != "projects/fh/locations/us-central1/namespaces/web" {
			t.Errorf("namespace = %s", r.Namespace)
		}
		got[r.Service] = r.Endpoints
	}
	if len(got) != 4 {
		t.Fatalf("registered %v", got)
	}
	net := "projects/" + projectNumber("p1") + "/locations/global/networks/default"
	want := map[string][]string{"front": {"10.96.0.10:80", "10.96.0.10:443"}, "np": {"172.18.0.5:30007"}, "lb": {"10.0.0.50:80"}, "hl": {"10.244.1.9:9000"}}
	for svc, w := range want {
		var have []string
		for _, e := range got[svc] {
			have = append(have, e.Address+":"+itoa32(e.Port))
			if e.Network != net || !strings.HasPrefix(e.Name, "c1-") || len(e.Name) != len("c1-12345") {
				t.Errorf("%s endpoint %+v", svc, e)
			}
		}
		if strings.Join(have, ",") != strings.Join(w, ",") {
			t.Errorf("%s endpoints = %v, want %v", svc, have, w)
		}
	}
	if a := got["front"][0].Annotations; len(a) != 1 || a["tier"] != "a" {
		t.Errorf("front annotations = %v", a)
	}
	if got["np"][0].Annotations != nil {
		t.Errorf("np annotations = %v", got["np"][0].Annotations)
	}
}

func itoa32(n int32) string { b, _ := json.Marshal(n); return string(b) }
