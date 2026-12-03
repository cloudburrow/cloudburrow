package main

import (
	"context"
	"strings"
	"testing"
	"time"

	mkpb "cloud.google.com/go/managedkafka/apiv1/managedkafkapb"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/managedkafka"
)

type consoleKafkaProvisioner struct{}

func (consoleKafkaProvisioner) Provision(context.Context, managedkafka.Spec) ([]string, string, error) {
	return []string{"127.0.0.1:1", "127.0.0.1:2", "127.0.0.1:3"}, "4.1.1", nil
}

func (consoleKafkaProvisioner) Roll(context.Context, managedkafka.Spec, int) (string, error) {
	return "127.0.0.1:1", nil
}

func (consoleKafkaProvisioner) Remove(context.Context, managedkafka.Spec) error { return nil }

// TestConsoleManagedKafka (#2358): the Clusters page's provider over a
// server whose brokers are stand-ins: Create cluster with Google's form
// defaults (3 vCPUs, 3 GiB, the default subnet), a refused 2 vCPUs; the
// cluster's page with its bootstrap URL and brokers; Edit; Delete.
func TestConsoleManagedKafka(t *testing.T) {
	ctx := context.Background()
	const project = "mk-console"
	api, err := managedkafka.NewServer(managedkafka.Options{Provisioner: consoleKafkaProvisioner{}, FakeBrokers: true})
	if err != nil {
		t.Fatal(err)
	}
	defer api.Close()
	p := managedKafkaProvider{svc: &managedKafkaService{api: api}}
	form := func(over map[string]string) map[string]string {
		v := map[string]string{}
		_, fields := p.CreateForm()
		for _, f := range fields {
			v[f.Name] = f.Default
		}
		for k, x := range over {
			v[k] = x
		}
		return v
	}
	if _, err := p.Create(ctx, project, form(map[string]string{"clusterId": "small", "vcpus": "2"})); err == nil {
		t.Fatal("a 2 vCPU cluster was created")
	}
	name, err := p.Create(ctx, project, form(map[string]string{"clusterId": "orders", "labels": `{"team":"a"}`}))
	if err != nil || name != "us-central1/orders" {
		t.Fatalf("Create cluster: %q, %v", name, err)
	}
	full := "projects/" + project + "/locations/us-central1/clusters/orders"
	deadline := time.Now().Add(10 * time.Second)
	for {
		c, err := api.GetCluster(ctx, &mkpb.GetClusterRequest{Name: full})
		if err == nil && c.GetState() == mkpb.Cluster_ACTIVE {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the cluster never became Active: %v, %v", c, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	l, err := p.List(ctx, project)
	if err != nil || len(l.Items) != 1 || l.Items[0].Name != name || l.Items[0].Fields["vCPUs"] != "3" || l.Items[0].Fields["Memory"] != "3 GiB" {
		t.Fatalf("Clusters: %+v, %v", l, err)
	}
	d, err := p.Detail(ctx, project, []string{name})
	text := appHubPageText(d)
	if err != nil || !strings.Contains(text, "bootstrap.orders.us-central1.managedkafka."+project+".cloud.goog:9092") {
		t.Fatalf("the cluster's page: %s, %v", text, err)
	}
	racks := ""
	for _, sec := range d.Sections {
		if sec.ID == "brokers" {
			for _, b := range sec.Listing.Items {
				racks += b.Fields["Rack"] + ","
			}
		}
	}
	if racks != "us-central1-a,us-central1-b,us-central1-c," {
		t.Errorf("the Brokers tab's racks: %q", racks)
	}
	ids := map[string]bool{}
	for _, a := range p.DetailActions(ctx, project, []string{name}) {
		ids[a.ID] = a.Unavailable == ""
	}
	if !ids["edit"] || !ids["topic"] || !ids["delete"] {
		t.Fatalf("the cluster's actions: %v", ids)
	}
	if err := p.ActAt(ctx, project, []string{name}, "edit", map[string]string{"vcpus": "4", "memoryGib": "8", "rebalance": "AUTO_REBALANCE_ON_SCALE_UP", "labels": `{"team":"b"}`}); err != nil {
		t.Fatalf("Edit: %v", err)
	}
	c, _ := api.GetCluster(ctx, &mkpb.GetClusterRequest{Name: full})
	if c.GetCapacityConfig().GetVcpuCount() != 4 || c.GetCapacityConfig().GetMemoryBytes() != 8<<30 || c.GetLabels()["team"] != "b" ||
		c.GetRebalanceConfig().GetMode() != mkpb.RebalanceConfig_AUTO_REBALANCE_ON_SCALE_UP {
		t.Fatalf("the edited cluster: %v", c)
	}
	gids := map[string]bool{}
	for _, a := range p.DetailActions(ctx, project, []string{name, "consumerGroups", "g"}) {
		gids[a.ID] = true
	}
	if !gids["offset"] || !gids["delete"] {
		t.Errorf("a consumer group's actions: %v", gids)
	}
	if err := p.ActAt(ctx, project, []string{name, "consumerGroups", "g"}, "offset", map[string]string{"topic": "t", "partition": "x", "offset": "1"}); err == nil {
		t.Error("Set offset took a partition that is not a number")
	}
	if err := p.ActAt(ctx, project, []string{name}, "delete", nil); err != nil {
		t.Fatalf("Delete: %v", err)
	}
}

// TestConsoleManagedKafkaPublicAndDisk (#2358 round 4): Create cluster's
// public access and broker disk fields, the cluster's page showing them,
// and Edit changing the ranges, raising the disk and turning public
// access off.
func TestConsoleManagedKafkaPublicAndDisk(t *testing.T) {
	ctx := context.Background()
	const project = "mk-console-pub"
	api, err := managedkafka.NewServer(managedkafka.Options{Provisioner: consoleKafkaProvisioner{}, FakeBrokers: true})
	if err != nil {
		t.Fatal(err)
	}
	defer api.Close()
	p := managedKafkaProvider{svc: &managedKafkaService{api: api}}
	values := map[string]string{}
	_, fields := p.CreateForm()
	for _, f := range fields {
		values[f.Name] = f.Default
	}
	values["clusterId"], values["publicCluster"], values["brokerDiskGib"] = "pub", "true", ""
	if _, err := p.Create(ctx, project, values); err == nil {
		t.Fatal("a public cluster without ranges was created")
	}
	values["allowedRanges"], values["brokerDiskGib"] = "203.0.113.0/24, 198.51.100.0/24", "200"
	name, err := p.Create(ctx, project, values)
	if err != nil {
		t.Fatalf("Create cluster: %v", err)
	}
	full := "projects/" + project + "/locations/us-central1/clusters/pub"
	wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for {
		if c, err := api.GetCluster(wctx, &mkpb.GetClusterRequest{Name: full}); err == nil && c.GetState() == mkpb.Cluster_ACTIVE {
			break
		}
		if wctx.Err() != nil {
			t.Fatal("the cluster never became Active")
		}
		time.Sleep(20 * time.Millisecond)
	}
	d, _ := p.Detail(ctx, project, []string{name})
	if text := appHubPageText(d); !strings.Contains(text, "203.0.113.0/24, 198.51.100.0/24") || !strings.Contains(text, "200 GiB a broker") {
		t.Fatalf("the cluster's page: %s", text)
	}
	edit := map[string]string{}
	for _, a := range p.DetailActions(ctx, project, []string{name}) {
		if a.ID == "edit" {
			for _, f := range a.Fields {
				edit[f.Name] = f.Default
			}
		}
	}
	if edit["publicCluster"] != "true" || edit["brokerDiskGib"] != "200" {
		t.Fatalf("Edit's defaults: %v", edit)
	}
	edit["allowedRanges"], edit["brokerDiskGib"] = "198.51.100.0/24", "300"
	if err := p.ActAt(ctx, project, []string{name}, "edit", edit); err != nil {
		t.Fatalf("Edit: %v", err)
	}
	if r, disk, _ := api.PublicAndDisk(full); strings.Join(r, ",") != "198.51.100.0/24" || disk != 300 {
		t.Fatalf("after Edit: %v, %d", r, disk)
	}
	edit["brokerDiskGib"] = "250"
	if err := p.ActAt(ctx, project, []string{name}, "edit", edit); err == nil {
		t.Error("Edit lowered the disk")
	}
	edit["brokerDiskGib"], edit["publicCluster"] = "300", ""
	if err := p.ActAt(ctx, project, []string{name}, "edit", edit); err != nil {
		t.Fatalf("Edit, public access off: %v", err)
	}
	if r, disk, _ := api.PublicAndDisk(full); r != nil || disk != 300 {
		t.Fatalf("after public access off: %v, %d", r, disk)
	}
}

// TestConsoleManagedKafkaSchemaRegistry (#2358 round 6): the Schema
// registries page's provider: Create with the registry ID and region, a
// refused ID; Create subject (Avro), one in a context, a Protocol Buffer
// subject with a reference; the registry's page listing them with its
// compatibility and mode; Add version, refused when incompatible; a
// subject's Edit (NONE, READONLY) and Delete; the registry's Edit and
// Delete.
func TestConsoleManagedKafkaSchemaRegistry(t *testing.T) {
	ctx := context.Background()
	const project = "mk-console-sr"
	api, err := managedkafka.NewServer(managedkafka.Options{Provisioner: consoleKafkaProvisioner{}, FakeBrokers: true})
	if err != nil {
		t.Fatal(err)
	}
	defer api.Close()
	p := managedKafkaRegistryProvider{svc: &managedKafkaService{api: api}}
	if _, err := p.Create(ctx, project, map[string]string{"schemaRegistryId": "1bad", "region": "us-central1"}); err == nil {
		t.Fatal("a registry ID starting with a digit was accepted")
	}
	name, err := p.Create(ctx, project, map[string]string{"schemaRegistryId": "orders_registry", "region": "us-central1"})
	if err != nil || name != "us-central1/orders_registry" {
		t.Fatalf("Create: %q, %v", name, err)
	}
	if l, err := p.List(ctx, project); err != nil || len(l.Items) != 1 || l.Items[0].Name != name {
		t.Fatalf("List: %+v, %v", l, err)
	}
	user := `{"type":"record","name":"User","fields":[{"name":"name","type":"string"}]}`
	for _, v := range []map[string]string{
		{"subject": "users-value", "context": ".", "schemaType": "AVRO", "schema": user},
		{"subject": "users-value", "context": "teama", "schemaType": "AVRO", "schema": user},
		{"subject": "money", "context": ".", "schemaType": "PROTOBUF", "schema": `syntax = "proto3"; message Money { int64 units = 1; }`},
		{"subject": "orders", "context": ".", "schemaType": "PROTOBUF", "references": "money.proto=money:1",
			"schema": `syntax = "proto3"; import "money.proto"; message Order { Money total = 1; }`},
	} {
		if err := p.ActAt(ctx, project, []string{name}, "subject", v); err != nil {
			t.Fatalf("Create subject %v: %v", v, err)
		}
	}
	d, err := p.Detail(ctx, project, []string{name})
	text := registryPageText(d)
	for _, want := range []string{"users-value", "teama", "Protocol Buffer", "BACKWARD", "READWRITE",
		"https://managedkafka.googleapis.com/v1/projects/" + project + "/locations/us-central1/schemaRegistries/orders_registry"} {
		if err != nil || !strings.Contains(text, want) {
			t.Fatalf("the registry's page lacks %q: %s, %v", want, text, err)
		}
	}
	sub := []string{name, "subjects", "users-value"}
	bad := map[string]string{"schemaType": "AVRO", "schema": `{"type":"record","name":"User","fields":[{"name":"name","type":"string"},{"name":"email","type":"string"}]}`}
	if err := p.ActAt(ctx, project, sub, "version", bad); err == nil || !strings.Contains(err.Error(), "incompatible") {
		t.Fatalf("Add version of an incompatible schema: %v", err)
	}
	if err := p.ActAt(ctx, project, sub, "edit", map[string]string{"compatibility": "NONE"}); err != nil {
		t.Fatal(err)
	}
	if err := p.ActAt(ctx, project, sub, "version", bad); err != nil {
		t.Fatalf("Add version under NONE: %v", err)
	}
	if err := p.ActAt(ctx, project, sub, "edit", map[string]string{"compatibility": "NONE", "mode": "READONLY"}); err != nil {
		t.Fatal(err)
	}
	d, err = p.Detail(ctx, project, sub)
	if text := registryPageText(d); err != nil || !strings.Contains(text, "READONLY") || !strings.Contains(text, "email") {
		t.Fatalf("the subject's page: %s, %v", text, err)
	}
	if err := p.ActAt(ctx, project, sub, "version", map[string]string{"schemaType": "AVRO", "schema": `"string"`}); err == nil {
		t.Fatal("a READONLY subject took a version")
	}
	if err := p.ActAt(ctx, project, sub, "edit", map[string]string{"mode": "READWRITE"}); err != nil {
		t.Fatal(err)
	}
	if err := p.ActAt(ctx, project, sub, "deleteVersion", map[string]string{"version": "2"}); err != nil {
		t.Fatalf("Delete version 2: %v", err)
	}
	if d, err := p.Detail(ctx, project, sub); err != nil || strings.Contains(registryPageText(d), "email") {
		t.Fatalf("after Delete version 2: %s, %v", registryPageText(d), err)
	}
	if err := p.ActAt(ctx, project, []string{name, "subjects", "money"}, "deleteVersion", map[string]string{"version": "1"}); err == nil {
		t.Fatal("a referenced version was deleted")
	}
	if err := p.ActAt(ctx, project, sub, "delete", nil); err != nil {
		t.Fatalf("Delete subject: %v", err)
	}
	if err := p.ActAt(ctx, project, []string{name}, "edit", map[string]string{"compatibility": "FULL", "mode": "READONLY"}); err != nil {
		t.Fatal(err)
	}
	// teama's users-value is left.
	if d, err := p.Detail(ctx, project, []string{name}); err != nil || !strings.Contains(registryPageText(d), "FULL") || strings.Count(registryPageText(d), "users-value") != 1 {
		t.Fatalf("after Edit: %s, %v", registryPageText(d), err)
	}
	if err := p.ActAt(ctx, project, []string{name}, "delete", nil); err != nil {
		t.Fatal(err)
	}
	if l, err := p.List(ctx, project); err != nil || len(l.Items) != 0 {
		t.Fatalf("after Delete: %+v, %v", l, err)
	}
}

// registryPageText is a page's properties and its listings' rows.
func registryPageText(d console.Detail) string {
	var b strings.Builder
	b.WriteString(appHubPageText(d))
	for _, s := range d.Sections {
		for _, r := range s.Listing.Items {
			b.WriteString(r.Name + "\n")
			for _, v := range r.Fields {
				b.WriteString(v + "\n")
			}
		}
	}
	return b.String()
}
