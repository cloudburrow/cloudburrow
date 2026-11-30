package main

import (
	"context"
	"strings"
	"testing"

	alloydbpb "cloud.google.com/go/alloydb/apiv1/alloydbpb"

	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/alloydb"
)

// The console's Create cluster default is PostgreSQL 18, as Google's
// (#2291): the version list's default and its "(default)" label are 18's
// alone, and a cluster made with the form's defaults is POSTGRES_18. The
// Omni checkbox with 18, which no Omni image serves, is refused saying
// which versions Omni has, and makes no cluster.
func TestConsoleAlloyDBCreateDefault18(t *testing.T) {
	_, fields := alloyDBProvider{}.CreateForm()
	var version, box *console.Field
	for i := range fields {
		switch fields[i].Name {
		case "version":
			version = &fields[i]
		case "omniTerms":
			box = &fields[i]
		}
	}
	if version == nil || version.Default != "POSTGRES_18" || version.Options[0] != "POSTGRES_18" {
		t.Fatalf("the version field: %+v", version)
	}
	for v, label := range version.OptionLabels {
		if strings.Contains(label, "(default)") != (v == "POSTGRES_18") {
			t.Errorf("%s's label %q", v, label)
		}
	}
	if box == nil || !strings.Contains(box.Help, "PostgreSQL 15, 16 and 17") || !strings.Contains(box.Help, "PostgreSQL 18, has no Omni image") {
		t.Errorf("the Omni checkbox's help: %+v", box)
	}
	api, err := alloydb.NewServer("", "", alloydb.Options{ConnectorHost: "127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	p := alloyDBProvider{svc: &alloyDBService{api: api, engine: newAlloyDBEngine(config.Config{}, nil)}}
	values := map[string]string{"clusterId": "defaults", "password": "pw", "version": version.Default, "region": "us-central1",
		"network": "default", "instanceId": "primary", "cpu": "2"}
	// The primary's creation needs an engine; the cluster is made first.
	_, _ = p.Create(context.Background(), "p1", values)
	c, err := api.GetCluster(context.Background(), &alloydbpb.GetClusterRequest{Name: "projects/p1/locations/us-central1/clusters/defaults"})
	if err != nil || c.GetDatabaseVersion() != alloydbpb.DatabaseVersion_POSTGRES_18 {
		t.Fatalf("the form's defaults: %v, %v", c, err)
	}
	values["clusterId"], values["omniTerms"] = "omni18", "true"
	if _, err := p.Create(context.Background(), "p1", values); err == nil || !strings.Contains(err.Error(), "POSTGRES_15, POSTGRES_16 and POSTGRES_17") {
		t.Errorf("Omni with PostgreSQL 18: %v", err)
	}
	if _, err := api.GetCluster(context.Background(), &alloydbpb.GetClusterRequest{Name: "projects/p1/locations/us-central1/clusters/omni18"}); err == nil {
		t.Error("the refused Omni cluster was made")
	}
}

// An instance's Edit offers the flags of its cluster's version (#2291):
// io_method (PostgreSQL 18 or later) and transaction_timeout (17 or
// later) on a POSTGRES_18 cluster, neither on a POSTGRES_16 one.
func TestConsoleAlloyDBFlagsByVersion(t *testing.T) {
	api, err := alloydb.NewServer("", "", alloydb.Options{ConnectorHost: "127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	has := func(names []string, n string) bool {
		for _, x := range names {
			if x == n {
				return true
			}
		}
		return false
	}
	loc := "projects/p1/locations/us-central1"
	n18 := alloyDBFlagNames(context.Background(), api, &alloydbpb.Cluster{Name: loc + "/clusters/a", DatabaseVersion: alloydbpb.DatabaseVersion_POSTGRES_18})
	n16 := alloyDBFlagNames(context.Background(), api, &alloydbpb.Cluster{Name: loc + "/clusters/b", DatabaseVersion: alloydbpb.DatabaseVersion_POSTGRES_16})
	if !has(n18, "io_method") || !has(n18, "transaction_timeout") || !has(n18, "work_mem") {
		t.Errorf("POSTGRES_18's flags: %v", n18)
	}
	if has(n16, "io_method") || has(n16, "transaction_timeout") || !has(n16, "scram_iterations") || !has(n16, "work_mem") {
		t.Errorf("POSTGRES_16's flags: %v", n16)
	}
}
