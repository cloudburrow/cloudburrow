package main

import (
	"strconv"
	"strings"
	"testing"

	"cloud.google.com/go/run/apiv2/runpb"

	"github.com/cloudburrow/cloudburrow/internal/service/compute"
)

// TestRunEgressPodsAndGateways (#2140): Cloud Run's running pods with
// cloudburrow.dev/vpc-egress are read with their vpcAccess, gateway pods
// are told apart, a connector's and a Direct VPC egress setting's gateways
// are keyed by what they carry, and the nodes' script routes each pod's
// traffic to its gateway's table.
func TestRunEgressPodsAndGateways(t *testing.T) {
	list := `{"metadata":{"resourceVersion":"812"},"items":[
 {"metadata":{"name":"a","annotations":{"cloudburrow.dev/vpc-egress":"{\"name\":\"projects/p/locations/us-central1/services/s\",\"vpcAccess\":{\"connector\":\"projects/p/locations/us-central1/connectors/c\"}}"}},"status":{"phase":"Running","podIP":"10.244.0.20"}},
 {"metadata":{"name":"b","annotations":{"cloudburrow.dev/vpc-egress":"{\"name\":\"projects/p/locations/us-central1/services/d\",\"vpcAccess\":{\"egress\":\"ALL_TRAFFIC\",\"networkInterfaces\":[{\"network\":\"default\",\"tags\":[\"web\",\"api\"]}]}}"}},"status":{"phase":"Running","podIP":"10.244.0.21"}},
 {"metadata":{"name":"pending","annotations":{"cloudburrow.dev/vpc-egress":"{\"name\":\"projects/p/locations/us-central1/services/s\",\"vpcAccess\":{\"connector\":\"c\"}}"}},"status":{"phase":"Pending"}},
 {"metadata":{"name":"plain","uid":"u-plain"},"status":{"phase":"Running","podIP":"10.244.0.22"}},
 {"metadata":{"name":"stopping","uid":"u-stopping","deletionTimestamp":"2026-12-16T10:00:00Z"},"status":{"phase":"Running","podIP":"10.244.0.23"}},
 {"metadata":{"name":"done","uid":"u-done"},"status":{"phase":"Succeeded","podIP":"10.244.0.24"}},
 {"metadata":{"name":"cb-gw-1","uid":"u-gw","labels":{"cloudburrow.dev/run-gateway":"gwx"}},"status":{"phase":"Running","podIP":"10.244.0.30"}}]}`
	pods, gw, plain, rv := runEgressPods(list)
	if len(pods) != 2 || pods[0].ip != "10.244.0.20" || pods[1].access.GetEgress() != runpb.VpcAccess_ALL_TRAFFIC || !gw["cb-gw-1"] {
		t.Fatalf("pods = %+v, gateways = %v", pods, gw)
	}
	// The live pods without VPC egress, by address, with their UIDs
	// (#2990, #2992): never one with it, running or not, nor one being
	// deleted or done, whose address may be another pod's next; and the
	// list's resourceVersion, which the pod watch starts from.
	if len(plain) != 2 || plain["10.244.0.22"] != "u-plain" || plain["10.244.0.30"] != "u-gw" || rv != "812" {
		t.Fatalf("plain = %v at %q, want 10.244.0.22 and the gateway's 10.244.0.30 at 812", plain, rv)
	}
	conn := func(name string) (string, string, string, string, bool) {
		return "projects/p/global/networks/default", "10.8.0.0/28", "", "us-central1", name == "projects/p/locations/us-central1/connectors/c"
	}
	g, ok := runGateway(pods[0], conn)
	if !ok || !g.Connector || g.Key != "connector:projects/p/locations/us-central1/connectors/c" || g.Range != "10.8.0.0/28" {
		t.Fatalf("connector gateway = %+v", g)
	}
	d, ok := runGateway(pods[1], conn)
	if !ok || d.Connector || d.Subnetwork != "projects/p/regions/us-central1/subnetworks/default" || !d.AllTraffic ||
		d.Key != "direct:projects/p/regions/us-central1/subnetworks/default:api,web:all" {
		t.Fatalf("direct gateway = %+v", d)
	}
	script := runEgressScript(pods, map[string]string{"10.244.0.20": g.Key, "10.244.0.21": d.Key},
		[]compute.GatewayState{{Gateway: g, Pod: "10.244.0.30"}, {Gateway: d, Pod: "10.244.0.31"}},
		func(key string) []string { return []string{"10.128.0.0/20"} }, "192.168.65.254")
	tg, td := runEgressTableOf(g.Key), runEgressTableOf(d.Key)
	for _, want := range []string{
		"ip route replace 10.128.0.0/20 via 10.244.0.30 dev $d table " + strconv.Itoa(tg) + " onlink",
		"ip route replace throw 10.96.0.0/12 table " + strconv.Itoa(tg),
		"ip route replace default via 10.244.0.31 dev $d table " + strconv.Itoa(td) + " onlink",
		"ip rule add from 10.244.0.20/32 lookup " + strconv.Itoa(tg),
		"ip rule add from 10.244.0.21/32 lookup " + strconv.Itoa(td),
	} {
		if !strings.Contains(script, want) {
			t.Errorf("script lacks %q:\n%s", want, script)
		}
	}
	if strings.Contains(script, "default via 10.244.0.30") {
		t.Errorf("PRIVATE_RANGES_ONLY routes everything:\n%s", script)
	}
	// The node's own network and this machine stay direct for both
	// (#2443): PRIVATE_RANGES_ONLY's RFC 1918 routes would take them to
	// the gateway, as ALL_TRAFFIC's default route would.
	for _, tab := range []int{tg, td} {
		for _, want := range []string{
			"ip -4 -o route show dev eth0 scope link proto kernel | awk '{print $1}'); do ip route replace throw $c table " + strconv.Itoa(tab) + "; done",
			"ip route replace throw 192.168.65.254/32 table " + strconv.Itoa(tab),
		} {
			if !strings.Contains(script, want) {
				t.Errorf("script lacks %q:\n%s", want, script)
			}
		}
	}
	// This machine's address is the cluster host's, never looked up on the
	// node: on Docker Engine host.docker.internal went to the host's
	// upstream DNS server (main run 49154379545).
	if strings.Contains(script, "host.docker.internal") || strings.Contains(script, "getent") {
		t.Errorf("the script looks a name up on the node:\n%s", script)
	}
	// Before the cluster host has started there is no address to keep
	// direct, and no lookup in its place.
	none := runEgressScript(pods, map[string]string{"10.244.0.20": g.Key}, []compute.GatewayState{{Gateway: g, Pod: "10.244.0.30"}},
		func(key string) []string { return []string{"10.128.0.0/20"} }, "")
	if strings.Contains(none, "/32 table") || strings.Contains(none, "getent") {
		t.Errorf("with no host address the script still routes one:\n%s", none)
	}
}
