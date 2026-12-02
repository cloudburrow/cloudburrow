package main

import (
	"context"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/console"
)

// TestConsoleServiceDirectory2357 (#2357): Service Directory's Namespaces
// tab (Create namespace, the list, Edit labels, Delete), its Services tab
// (Register service with a namespace of the project's and annotations, the
// list), a namespace's page with its services, a service's page with Add
// endpoint and its endpoints' Edit and Delete, the API's refusals shown as
// they are, the Permissions tabs, and Cloud DNS's Create a DNS zone binding
// a private zone to a namespace.
func TestConsoleServiceDirectory2357(t *testing.T) {
	ctx := context.Background()
	screen := computeConsoleFixture(t)
	const project = "sd-2357"
	nsp := serviceDirectoryNamespacesProvider{sdScreen{screen}}
	svp := serviceDirectoryServicesProvider{sdScreen{screen}}
	if _, fields := nsp.CreateForm(); vpcFieldNames(fields) != "region,name" {
		t.Fatalf("Create namespace fields = %s", vpcFieldNames(fields))
	}
	if _, err := nsp.Create(ctx, project, map[string]string{"region": "us-east1", "name": "shop"}); err != nil {
		t.Fatal(err)
	}
	if _, err := nsp.Create(ctx, project, map[string]string{"region": "us-east1", "name": "shop"}); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("a duplicate namespace: %v", err)
	}
	if _, err := nsp.Create(ctx, project, map[string]string{"region": "global", "name": "x"}); err == nil {
		t.Fatal("a namespace in global was made")
	}
	fields := svp.CreateFormFor(ctx, project)
	if vpcFieldNames(fields) != "namespace,name,annotations" || strings.Join(fields[0].Options, ",") != "projects/sd-2357/locations/us-east1/namespaces/shop" ||
		fields[0].OptionLabels[fields[0].Options[0]] != "shop (us-east1)" {
		t.Fatalf("Register service fields = %s %v", vpcFieldNames(fields), fields[0])
	}
	if _, err := svp.Create(ctx, project, map[string]string{"namespace": fields[0].Options[0], "name": "web", "annotations": `{"protocol":"https"}`}); err != nil {
		t.Fatal(err)
	}
	if _, err := svp.Create(ctx, project, map[string]string{"namespace": "us-east1/shop", "name": "api"}); err != nil {
		t.Fatal(err)
	}
	l, err := svp.List(ctx, project)
	if err != nil || len(l.Items) != 2 {
		t.Fatalf("services: %+v %v", l, err)
	}
	web := vpcRow(l, "web")
	if web == nil || web.Fields["Namespace"] != "shop" || web.Fields["Region"] != "us-east1" || web.Fields["Annotations"] != "protocol: https" ||
		strings.Join(web.Opens, "/") != "us-east1/shop/web" {
		t.Fatalf("the web row: %+v", web)
	}
	svcPath := []string{"us-east1", "shop", "web"}
	if got := vpcActionIDs(svp.DetailActions(ctx, project, svcPath)); got != "addendpoint,edit,delete" {
		t.Fatalf("a service's actions = %s", got)
	}
	if err := svp.ActAt(ctx, project, svcPath, "addendpoint", map[string]string{"name": "e1", "address": "10.0.0.1:80", "port": "80"}); err == nil ||
		!strings.Contains(err.Error(), "address") {
		t.Fatalf("an address with a port: %v", err)
	}
	if err := svp.ActAt(ctx, project, svcPath, "addendpoint", map[string]string{"name": "e1", "address": "10.0.0.1", "port": "80", "annotations": `{"zone":"a"}`}); err != nil {
		t.Fatal(err)
	}
	d, err := svp.Detail(ctx, project, svcPath)
	if err != nil || d.Unavailable != "" {
		t.Fatalf("the service's page: %+v %v", d, err)
	}
	eps := dnsSection(d, "endpoints")
	if eps == nil || len(eps.Listing.Items) != 1 || eps.Listing.Items[0].Fields["IP address"] != "10.0.0.1" || eps.Listing.Items[0].Fields["Port"] != "80" {
		t.Fatalf("the endpoints: %+v", eps)
	}
	epPath := append(append([]string{}, svcPath...), "e1")
	if got := vpcActionIDs(svp.DetailActions(ctx, project, epPath)); got != "edit,delete" {
		t.Fatalf("an endpoint's actions = %s", got)
	}
	if err := svp.ActAt(ctx, project, epPath, "edit", map[string]string{"address": "10.0.0.2", "port": "8080", "annotations": ""}); err != nil {
		t.Fatal(err)
	}
	if err := svp.ActAt(ctx, project, epPath, "edit", map[string]string{"address": "10.0.0.2", "port": "70000"}); err == nil {
		t.Fatal("port 70000 was accepted")
	}
	d, _ = svp.Detail(ctx, project, svcPath)
	if row := dnsSection(d, "endpoints").Listing.Items[0]; row.Fields["IP address"] != "10.0.0.2" || row.Fields["Port"] != "8080" || row.Fields["Annotations"] != "—" {
		t.Fatalf("the edited endpoint: %+v", row)
	}
	if err := svp.ActAt(ctx, project, svcPath, "edit", map[string]string{"annotations": `{"tier":"front"}`}); err != nil {
		t.Fatal(err)
	}

	// The Permissions tabs on a namespace and a service.
	for _, path := range [][]string{{"us-east1", "shop"}, svcPath} {
		if nsp.PolicyOn(ctx, path) == nil {
			t.Fatalf("no Permissions tab at %v", path)
		}
		pol, err := nsp.GetPolicy(ctx, project, path)
		if err != nil {
			t.Fatal(err)
		}
		pol.Bindings = append(pol.Bindings, console.Binding{Role: "roles/servicedirectory.viewer", Members: []string{"user:a@example.com"}})
		if err := nsp.SetPolicy(ctx, project, path, pol); err != nil {
			t.Fatal(err)
		}
		if got, err := nsp.GetPolicy(ctx, project, path); err != nil || len(got.Bindings) != 1 {
			t.Fatalf("the policy at %v: %+v %v", path, got, err)
		}
	}
	if nsp.PolicyOn(ctx, epPath) != nil {
		t.Fatal("an endpoint has a Permissions tab")
	}

	nl, err := nsp.List(ctx, project)
	if err != nil {
		t.Fatal(err)
	}
	if row := vpcRow(nl, "shop"); row == nil || row.Fields["Services"] != "2" || row.Fields["Endpoints"] != "1" || row.Fields["Region"] != "us-east1" {
		t.Fatalf("the namespace row: %+v", row)
	}
	if err := nsp.ActAt(ctx, project, []string{"us-east1", "shop"}, "edit", map[string]string{"labels": `{"team":"a"}`}); err != nil {
		t.Fatal(err)
	}
	nd, err := nsp.Detail(ctx, project, []string{"us-east1", "shop"})
	if err != nil || len(dnsSection(nd, "services").Listing.Items) != 2 {
		t.Fatalf("the namespace's page: %+v %v", nd, err)
	}

	// Cloud DNS's Create a DNS zone offers the namespace (#2357).
	dp := cloudDNSProvider{screen}
	var nsField console.Field
	for _, f := range dp.CreateFormFor(ctx, project) {
		if f.Name == "namespace" {
			nsField = f
		}
	}
	if strings.Join(nsField.Options, ",") != "projects/sd-2357/locations/us-east1/namespaces/shop" || nsField.ShowWhen != "zoneType=private&privateKind=servicedirectory" {
		t.Fatalf("the zone form's namespace: %+v", nsField)
	}
	if _, err := dp.Create(ctx, project, map[string]string{"zoneType": "private", "privateKind": "servicedirectory", "namespace": nsField.Options[0],
		"name": "sdzone", "dnsName": "shop.internal", "networks": "default"}); err != nil {
		t.Fatal(err)
	}
	zd, err := dp.Detail(ctx, project, []string{"sdzone"})
	if err != nil || !strings.Contains(vpcProps(zd), "Service Directory namespace=projects/sd-2357/locations/us-east1/namespaces/shop") ||
		len(dnsSection(zd, "records").Actions) != 0 {
		t.Fatalf("the Service Directory zone's page: %+v %v", zd, err)
	}
	if got := vpcActionIDs(dp.DetailActions(ctx, project, []string{"sdzone"})); got != "edit,delete" {
		t.Fatalf("a Service Directory zone's actions = %s", got)
	}

	// Deletes: an endpoint, a service, and the namespace with the rest.
	if err := svp.ActAt(ctx, project, epPath, "delete", nil); err != nil {
		t.Fatal(err)
	}
	if err := svp.ActAt(ctx, project, []string{"us-east1", "shop", "api"}, "delete", nil); err != nil {
		t.Fatal(err)
	}
	if err := nsp.ActAt(ctx, project, []string{"us-east1", "shop"}, "delete", nil); err != nil {
		t.Fatal(err)
	}
	if l, _ := svp.List(ctx, project); len(l.Items) != 0 {
		t.Fatalf("services after the namespace's deletion: %+v", l.Items)
	}
}

// vpcProps are a page's properties as label=value lines.
func vpcProps(d console.Detail) string {
	var out []string
	for _, s := range d.Sections {
		for _, g := range s.Groups {
			for _, p := range g.Properties {
				out = append(out, p.Label+"="+p.Value)
			}
		}
	}
	return strings.Join(out, "\n")
}
