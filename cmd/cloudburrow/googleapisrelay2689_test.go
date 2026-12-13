package main

import (
	"strings"
	"testing"
)

// #2689: the relay's Service carries the Private Google Access addresses
// as external IPs, at HTTPS's port and HTTP's, both to the relay's port;
// no other Service does.
func TestGoogleAPIsRelayServicePGA2689(t *testing.T) {
	t.Parallel()
	m := clusterHostManifest("cloudburrow", "demo", "192.168.65.254",
		map[string]int{googleAPIsRelayService: 24123, traceRelayService: 24124, "run": 24125}, nil)
	docs := strings.Split(m, "---\n")
	var relay string
	for _, d := range docs {
		if strings.Contains(d, "kind: Service\n") && strings.Contains(d, "name: "+dedicatedServiceName(googleAPIsRelayService)+"\n") {
			relay = d
		}
	}
	for _, want := range []string{
		`  externalIPs: ["199.36.153.4", "199.36.153.5", "199.36.153.6", "199.36.153.7", "199.36.153.8", "199.36.153.9", "199.36.153.10", "199.36.153.11"]` + "\n  ports:\n",
		"- name: googleapis\n      port: 443\n      targetPort: 24123\n",
		"- name: googleapis-http\n      port: 80\n      targetPort: 24123\n",
	} {
		if !strings.Contains(relay, want) {
			t.Errorf("no %q in the relay's Service:\n%s", want, relay)
		}
	}
	if strings.Count(m, "externalIPs") != 1 {
		t.Errorf("external IPs on another Service:\n%s", m)
	}
	if !strings.Contains(m, "  - name: googleapis-http\n    port: 24123\n") {
		t.Errorf("the EndpointSlice lacks HTTP's port:\n%s", m)
	}
}
