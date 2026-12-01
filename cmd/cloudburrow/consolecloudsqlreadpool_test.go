package main

import (
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/console"
	sqladminapi "google.golang.org/api/sqladmin/v1"
)

// TestReadPoolConsoleActions (#1524): Create read pool is offered on an
// Enterprise Plus primary only, Convert to read pool on a zonal replica,
// Edit read pool and Convert to read replica on a pool, whose page drops
// what Google refuses on one; a pool's nodes are its Read pool nodes.
func TestReadPoolConsoleActions(t *testing.T) {
	ids := func(acts []console.Action) string {
		var out []string
		for _, a := range acts {
			out = append(out, a.ID)
		}
		return strings.Join(out, ",")
	}
	for _, tc := range []struct {
		in   *sqladminapi.DatabaseInstance
		want string
	}{
		{&sqladminapi.DatabaseInstance{InstanceType: "CLOUD_SQL_INSTANCE", DatabaseVersion: "POSTGRES_17"}, "create-read-pool"},
		{&sqladminapi.DatabaseInstance{InstanceType: "CLOUD_SQL_INSTANCE", DatabaseVersion: "POSTGRES_15"}, ""},
		{&sqladminapi.DatabaseInstance{InstanceType: "CLOUD_SQL_INSTANCE", DatabaseVersion: "MYSQL_8_0",
			Settings: &sqladminapi.Settings{Edition: "ENTERPRISE_PLUS"}}, "create-read-pool"},
		// SQL Server read pools (#2345).
		{&sqladminapi.DatabaseInstance{InstanceType: "CLOUD_SQL_INSTANCE", DatabaseVersion: "SQLSERVER_2022_ENTERPRISE",
			Settings: &sqladminapi.Settings{Edition: "ENTERPRISE_PLUS"}}, "create-read-pool"},
		{&sqladminapi.DatabaseInstance{InstanceType: "CLOUD_SQL_INSTANCE", DatabaseVersion: "SQLSERVER_2022_ENTERPRISE"}, ""},
		{&sqladminapi.DatabaseInstance{InstanceType: "READ_REPLICA_INSTANCE", MasterInstanceName: "p:x", DatabaseVersion: "SQLSERVER_2022_ENTERPRISE"},
			"convert-to-read-pool"},
		{&sqladminapi.DatabaseInstance{InstanceType: "READ_REPLICA_INSTANCE", MasterInstanceName: "p:x", DatabaseVersion: "POSTGRES_17"}, "convert-to-read-pool"},
		{&sqladminapi.DatabaseInstance{InstanceType: "READ_REPLICA_INSTANCE", MasterInstanceName: "p:x", DatabaseVersion: "POSTGRES_17",
			Settings: &sqladminapi.Settings{AvailabilityType: "REGIONAL"}}, ""},
		{&sqladminapi.DatabaseInstance{InstanceType: "READ_POOL_INSTANCE", MasterInstanceName: "p:x", DatabaseVersion: "POSTGRES_17", NodeCount: 2},
			"edit-read-pool,convert-to-read-replica"},
	} {
		if got := ids(readPoolActions(tc.in)); got != tc.want {
			t.Errorf("%s %s: %q, want %q", tc.in.InstanceType, tc.in.DatabaseVersion, got, tc.want)
		}
	}
	got := ids(withoutPoolRefused([]console.Action{{ID: "restart"}, {ID: "edit-read-pool"}, {ID: "clone"}, {ID: "export"}, {ID: "delete-instance"}}))
	if got != "edit-read-pool,delete-instance" {
		t.Errorf("a pool's actions: %s", got)
	}
	pool := &sqladminapi.DatabaseInstance{InstanceType: "READ_POOL_INSTANCE", NodeCount: 1, Nodes: []*sqladminapi.PoolNodeConfig{{Name: "rp-node-01",
		GceZone: "us-central1-a", State: "RUNNABLE", IpAddresses: []*sqladminapi.IpMapping{{IpAddress: "10.0.0.5", Type: "PRIVATE"}}}}}
	sec, ok := readPoolNodesSection(pool)
	if !ok || sec.Label != "Read pool nodes" || len(sec.Listing.Items) != 1 || sec.Listing.Items[0].Name != "rp-node-01" ||
		sec.Listing.Items[0].Fields["IP addresses"] != "10.0.0.5 (private)" {
		t.Errorf("the nodes: %+v", sec)
	}
	if _, ok := readPoolNodesSection(&sqladminapi.DatabaseInstance{InstanceType: "CLOUD_SQL_INSTANCE"}); ok {
		t.Error("a primary has Read pool nodes")
	}
	cfg, err := readPoolAutoscaleConfig(map[string]string{"autoScale": "true", "autoScaleMin": "1", "autoScaleMax": "4",
		"autoScaleMetric": "AVERAGE_DB_CONNECTIONS", "autoScaleTarget": "50", "autoScaleInCooldown": "120"})
	if err != nil || !cfg.Enabled || cfg.MaxNodeCount != 4 || cfg.ScaleInCooldownSeconds != 120 || cfg.TargetMetrics[0].TargetValue != 50 {
		t.Errorf("the form's autoscaling: %+v %v", cfg, err)
	}
}

// TestReadPoolConsoleConnections (#2345): Create read pool offers Private
// Service Connect and managed connection pooling, and on a SQL Server
// primary 1 to 7 nodes and Microsoft's licence but no pooling; Edit read
// pool shows the pool's pooling, and what it was, to send only a change;
// the form's Private Service Connect is the pool's pscConfig; the nodes'
// service attachments and automatic endpoints are listed.
func TestReadPoolConsoleConnections(t *testing.T) {
	fields := func(a console.Action) map[string]console.Field {
		out := map[string]console.Field{}
		for _, f := range a.Fields {
			out[f.Name] = f
		}
		return out
	}
	pg := readPoolActions(&sqladminapi.DatabaseInstance{InstanceType: "CLOUD_SQL_INSTANCE", DatabaseVersion: "POSTGRES_17"})
	f := fields(pg[0])
	for _, n := range []string{"psc", "pscAllowedProjects", "pscAutoNetwork", "pooling"} {
		if _, ok := f[n]; !ok {
			t.Errorf("Create read pool lacks %s", n)
		}
	}
	if _, ok := f["mssqlEula"]; ok {
		t.Error("a PostgreSQL pool asks for Microsoft's licence")
	}
	ms := readPoolActions(&sqladminapi.DatabaseInstance{InstanceType: "CLOUD_SQL_INSTANCE", DatabaseVersion: "SQLSERVER_2022_ENTERPRISE",
		Settings: &sqladminapi.Settings{Edition: "ENTERPRISE_PLUS"}})
	f = fields(ms[0])
	if _, ok := f["pooling"]; ok {
		t.Error("a SQL Server pool offers managed connection pooling")
	}
	if _, ok := f["mssqlEula"]; !ok {
		t.Error("a SQL Server pool does not ask for Microsoft's licence")
	}
	if !strings.Contains(f["nodeCount"].Help, "1 to 7") || f["autoScaleMax"].Default != "7" {
		t.Errorf("a SQL Server pool's node count: %q, max %q", f["nodeCount"].Help, f["autoScaleMax"].Default)
	}
	ic := readPoolPSC(map[string]string{"psc": "true", "pscAllowedProjects": "a, b", "pscAutoNetwork": "projects/a/global/networks/n"})
	if ic == nil || !ic.PscConfig.PscEnabled || strings.Join(ic.PscConfig.AllowedConsumerProjects, ",") != "a,b" ||
		len(ic.PscConfig.PscAutoConnections) != 1 || ic.PscConfig.PscAutoConnections[0].ConsumerNetwork != "projects/a/global/networks/n" {
		t.Errorf("the form's Private Service Connect: %+v", ic)
	}
	if readPoolPSC(map[string]string{"psc": "false"}) != nil {
		t.Error("Private Service Connect off is a pscConfig")
	}
	edit := readPoolActions(&sqladminapi.DatabaseInstance{InstanceType: "READ_POOL_INSTANCE", DatabaseVersion: "POSTGRES_17", NodeCount: 2,
		Settings: &sqladminapi.Settings{ConnectionPoolConfig: &sqladminapi.ConnectionPoolConfig{ConnectionPoolingEnabled: true}}})
	f = fields(edit[0])
	if f["pooling"].Default != "true" || f["poolingWas"].Default != "true" || f["poolingWas"].Type != "hidden" {
		t.Errorf("Edit read pool's pooling: %+v %+v", f["pooling"], f["poolingWas"])
	}
	pool := &sqladminapi.DatabaseInstance{InstanceType: "READ_POOL_INSTANCE", NodeCount: 1, Nodes: []*sqladminapi.PoolNodeConfig{{Name: "rp-node-01",
		State: "RUNNABLE", PscServiceAttachmentLink: "projects/1/regions/r/serviceAttachments/a",
		PscAutoConnections: []*sqladminapi.PscAutoConnectionConfig{{ConsumerNetwork: "projects/p/global/networks/n", IpAddress: "10.1.0.2", Status: "ACTIVE"}}}}}
	sec, _ := readPoolNodesSection(pool)
	it := sec.Listing.Items[0].Fields
	if it["Service attachment"] != "projects/1/regions/r/serviceAttachments/a" || it["Automatic endpoints"] != "projects/p/global/networks/n 10.1.0.2 (active)" {
		t.Errorf("a PSC node's row: %v", it)
	}
}
