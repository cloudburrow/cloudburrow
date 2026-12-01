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
		{&sqladminapi.DatabaseInstance{InstanceType: "CLOUD_SQL_INSTANCE", DatabaseVersion: "SQLSERVER_2022_ENTERPRISE",
			Settings: &sqladminapi.Settings{Edition: "ENTERPRISE_PLUS"}}, ""},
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
