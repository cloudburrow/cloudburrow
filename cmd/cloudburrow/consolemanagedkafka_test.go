package main

import (
	"context"
	"strings"
	"testing"
	"time"

	mkpb "cloud.google.com/go/managedkafka/apiv1/managedkafkapb"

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
