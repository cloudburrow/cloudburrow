package main

import (
	"context"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/compute"
)

// AlloyDB's Create cluster with Compute Engine (#2461): Network lists the
// project's VPC networks; Set up connection is drawn on the ones with no
// private services access range, a required step ending in Create
// connection; Show allocated IP range option on the ones with a range.
// Create connection allocates the automatic or the named range, once.
func TestConsoleAlloyDBSetUpConnection(t *testing.T) {
	api, err := compute.New(compute.Options{})
	if err != nil {
		t.Fatal(err)
	}
	const project = "psa-proj"
	if _, err := api.Call("POST", project, "global/networks", nil, map[string]any{"name": "app", "autoCreateSubnetworks": false}); err != nil {
		t.Fatal(err)
	}
	p := alloyDBProvider{compute: func() *compute.Server { return api }}
	byName := func(fs []console.Field) map[string]console.Field {
		m := map[string]console.Field{}
		for _, f := range fs {
			m[f.Name] = f
		}
		return m
	}
	f := byName(p.CreateFormFor(context.Background(), project))
	app := "projects/" + project + "/global/networks/app"
	if n := f["network"]; n.Type != "select" || !strings.Contains(strings.Join(n.Options, ","), app) {
		t.Fatalf("Network: %+v", n)
	}
	a := f["psaAllocation"]
	if a.Panel != "Set up connection" || a.PanelSave != "Create connection" || a.PanelRequired == "" ||
		!strings.Contains(a.VisibleWhen["network"], app) || a.OptionLabels["auto"] != "Use an automatically allocated IP range in your network" ||
		a.PanelCall != "alloydb:setupconnection" || !strings.HasPrefix(a.PanelRequired, "Private service connection required.") {
		t.Fatalf("Set up connection: %+v", a)
	}
	if _, ok := f["allocatedIpRange"]; ok {
		t.Error("Show allocated IP range option is offered with no range on any network")
	}

	// A named range.
	if err := p.alloyDBSetUpConnection(project, app, map[string]string{"psaAllocation": "custom", "psaRangeName": "app-psa", "psaRange": "10.90.0.0/20"}); err != nil {
		t.Fatal(err)
	}
	r := api.AllocatedRanges(app)
	if len(r) != 1 || r["app-psa"] == nil || r["app-psa"].String() != "10.90.0.0/20" {
		t.Fatalf("the network's ranges after Create connection: %v", r)
	}
	// A range with no connection is not peered (#2476): Set up
	// connection is still drawn.
	f = byName(p.CreateFormFor(context.Background(), project))
	if !strings.Contains(f["psaAllocation"].VisibleWhen["network"], app) {
		t.Errorf("Set up connection is not drawn for %s, which has a range but no connection", app)
	}
	if err := api.CreateServiceNetworkingConnection(app, []string{"app-psa"}); err != nil {
		t.Fatal(err)
	}
	// Peered now: no Set up connection for it, and its range offered.
	f = byName(p.CreateFormFor(context.Background(), project))
	if strings.Contains(f["psaAllocation"].VisibleWhen["network"], app) {
		t.Errorf("Set up connection is still drawn for %s", app)
	}
	if rg := f["allocatedIpRange"]; rg.Panel != "Show allocated IP range option" || !strings.Contains(strings.Join(rg.OptionsFor[app], ","), "app-psa") {
		t.Errorf("Allocated IP range: %+v", rg)
	}
	// A second Create connection on a peered network allocates nothing.
	if err := p.alloyDBSetUpConnection(project, app, map[string]string{"psaAllocation": "auto"}); err != nil {
		t.Fatal(err)
	}
	if r := api.AllocatedRanges(app); len(r) != 1 {
		t.Errorf("ranges after a second set up: %v", r)
	}

	// The automatic range, on the default network.
	def := "projects/" + project + "/global/networks/default"
	if _, err := api.Call("GET", project, "global/networks/default", nil, nil); err != nil {
		t.Skipf("no default network: %v", err)
	}
	if err := p.alloyDBSetUpConnection(project, def, map[string]string{"psaAllocation": "auto"}); err != nil {
		t.Fatal(err)
	}
	if r := api.AllocatedRanges(def)["google-managed-services-default"]; r == nil || !strings.HasSuffix(r.String(), "/16") {
		t.Errorf("the automatic range: %v", api.AllocatedRanges(def))
	}
	// A bad block is refused before anything is allocated.
	if err := p.alloyDBSetUpConnection(project, app, map[string]string{"psaAllocation": "custom", "psaRangeName": "x", "psaRange": "nope"}); err != nil {
		t.Errorf("a peered network still checked the block: %v", err)
	}
	// Without Compute Engine nothing is drawn or done.
	if _, err := (alloyDBProvider{}).alloyDBCreateConnection(project, []byte(`{"network":"`+app+`"}`)); err == nil {
		t.Error("Create connection without Compute Engine succeeded")
	}
	if fs := byName((alloyDBProvider{}).CreateFormFor(context.Background(), project)); fs["network"].Type != "text" || fs["psaAllocation"].Name != "" {
		t.Errorf("without Compute Engine: %+v", fs["network"])
	}
}

// Create connection (#2466): the Studio call Set up connection's dialog
// makes allocates the range and creates Service Networking's connection
// there and then, before the cluster is created, and answers Google's
// note; a network of another project is refused. DMS's AlloyDB
// destination form has the same Network and Set up connection, shown for
// the AlloyDB destination only, without Show allocated IP range option.
func TestConsoleAlloyDBCreateConnection(t *testing.T) {
	api, err := compute.New(compute.Options{})
	if err != nil {
		t.Fatal(err)
	}
	const project = "psa-conn"
	if _, err := api.Call("POST", project, "global/networks", nil, map[string]any{"name": "app", "autoCreateSubnetworks": false}); err != nil {
		t.Fatal(err)
	}
	p := alloyDBProvider{compute: func() *compute.Server { return api }}
	app := "projects/" + project + "/global/networks/app"
	if _, err := p.StudioCall(context.Background(), project, "setupconnection", []byte(`{"network":"projects/other/global/networks/app"}`)); err == nil {
		t.Error("Create connection on another project's network succeeded")
	}
	out, err := p.StudioCall(context.Background(), project, "setupconnection",
		[]byte(`{"network":"`+app+`","psaAllocation":"auto","clusterId":"c1"}`))
	if err != nil {
		t.Fatal(err)
	}
	if m, _ := out.(map[string]string); m["note"] != "Private service connection for network app has been successfully created" {
		t.Errorf("note = %v", out)
	}
	if r := api.AllocatedRanges(app)["google-managed-services-app"]; r == nil {
		t.Errorf("no automatic range after Create connection: %v", api.AllocatedRanges(app))
	}
	if rs, ok := api.ServiceNetworkingRanges(app); !ok || strings.Join(rs, ",") != "google-managed-services-app" {
		t.Errorf("Service Networking connection = %v, %v", rs, ok)
	}
	// Again: nothing new allocated, the connection kept.
	if _, err := p.StudioCall(context.Background(), project, "setupconnection", []byte(`{"network":"`+app+`","psaAllocation":"auto"}`)); err != nil {
		t.Fatal(err)
	}
	if r := api.AllocatedRanges(app); len(r) != 1 {
		t.Errorf("ranges after a second Create connection: %v", r)
	}

	// DMS's AlloyDB destination.
	if _, err := api.Call("POST", project, "global/networks", nil, map[string]any{"name": "fresh", "autoCreateSubnetworks": false}); err != nil {
		t.Fatal(err)
	}
	d := dmsProfilesProvider{compute: func() *compute.Server { return api }}
	byName := map[string]console.Field{}
	for _, f := range d.withNetworks(project, d.profileFields(nil)) {
		byName[f.Name] = f
	}
	n := byName["network"]
	if n.Type != "select" || n.ShowWhen != "kind=alloydb" || !strings.Contains(strings.Join(n.Options, ","), app) {
		t.Errorf("DMS Network: %+v", n)
	}
	a := byName["psaAllocation"]
	if a.Panel != "Set up connection" || a.ShowWhen != "kind=alloydb" || a.PanelCall != "alloydb:setupconnection" ||
		!strings.Contains(a.VisibleWhen["network"], "projects/"+project+"/global/networks/fresh") || strings.Contains(a.VisibleWhen["network"], app) {
		t.Errorf("DMS Set up connection: %+v", a)
	}
	if _, ok := byName["allocatedIpRange"]; ok {
		t.Error("DMS's AlloyDB destination offers Allocated IP range, which its settings have no field for")
	}
}
