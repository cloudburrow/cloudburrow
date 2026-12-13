package main

import (
	"context"
	"strings"
	"testing"
)

// TestConsolePacketMirroring2562 (#2562): Create policy offers the
// project's collector forwarding rules, makes a policy listed with its
// sources, collector and filter; Edit disables it; Delete removes it.
func TestConsolePacketMirroring2562(t *testing.T) {
	ctx := context.Background()
	screen := computeVMConsoleFixture(t)
	const project = "pm-console"
	pm := computePacketMirroringProvider{screen}
	for _, c := range []struct {
		path string
		body map[string]any
	}{
		{"regions/us-central1/backendServices", map[string]any{"name": "col", "protocol": "TCP", "loadBalancingScheme": "INTERNAL", "network": "global/networks/default"}},
		{"regions/us-central1/forwardingRules", map[string]any{"name": "col", "loadBalancingScheme": "INTERNAL", "IPProtocol": "TCP", "allPorts": true,
			"network": "global/networks/default", "isMirroringCollector": true, "backendService": "projects/" + project + "/regions/us-central1/backendServices/col"}},
	} {
		if _, err := screen.call("POST", project, c.path, nil, c.body); err != nil {
			t.Fatal(err)
		}
	}
	if got := vpcFieldNames(pm.CreateFormFor(ctx, project)); got != "name,description,enable,network,subnets,tags,instances,collector,traffic,protocols,ranges,direction" {
		t.Fatalf("Create policy fields = %s", got)
	}
	for _, f := range pm.CreateFormFor(ctx, project) {
		if f.Name == "collector" && (f.Type != "select" || strings.Join(f.Options, ",") != "us-central1/col") {
			t.Fatalf("collector field = %+v", f)
		}
	}
	if _, err := pm.Create(ctx, project, map[string]string{"name": "pm", "network": "default", "tags": "web", "collector": "us-central1/col",
		"traffic": "filtered", "protocols": "udp", "ranges": "10.0.0.0/8", "direction": "INGRESS"}); err != nil {
		t.Fatal(err)
	}
	l, err := pm.List(ctx, project)
	if err != nil {
		t.Fatal(err)
	}
	r := vpcRow(l, "pm")
	if r == nil || r.Fields["Mirrored sources"] != "Tags: web" || r.Fields["Collector destination"] != "col" || r.Fields["Policy enforcement"] != "Enabled" ||
		!strings.Contains(r.Fields["Filter"], "udp") || !strings.Contains(r.Fields["Filter"], "ingress only") {
		t.Fatalf("row = %+v", r)
	}
	if err := pm.Edit(ctx, project, []string{"us-central1", "pm"}, map[string]string{"enable": "FALSE", "tags": "web", "collector": "us-central1/col"}); err != nil {
		t.Fatal(err)
	}
	l, _ = pm.List(ctx, project)
	if r := vpcRow(l, "pm"); r == nil || r.Fields["Policy enforcement"] != "Disabled" {
		t.Fatalf("after Edit: %+v", r)
	}
	if err := pm.ActAt(ctx, project, []string{"us-central1", "pm"}, "delete", nil); err != nil {
		t.Fatal(err)
	}
}
