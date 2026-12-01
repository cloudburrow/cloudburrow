package main

// Cloud SQL read pools in the console (#1524): Create read pool on an
// Enterprise Plus primary, Edit read pool (Node count, the machine type
// and Read pool autoscaling) on a pool, Convert to read pool on a zonal
// read replica and Convert to read replica on a pool, and the pool's
// nodes, each with its zone, addresses and state, on its Overview. Google
// documents the read endpoint and the nodes on the instance's page and
// the operations through gcloud, Terraform and REST
// (docs.cloud.google.com/sql/docs/mysql/create-read-pool and
// read-pool-autoscaling, read 2026-11-30); the form's fields are those
// operations' fields, named as gcloud's help names them.

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/console"
	sqladminapi "google.golang.org/api/sqladmin/v1"
)

const readPoolInstanceType = "READ_POOL_INSTANCE"

// sqlIsReadPool reports whether in is a read pool.
func sqlIsReadPool(in *sqladminapi.DatabaseInstance) bool {
	return in.InstanceType == readPoolInstanceType
}

// readPoolAutoscaleFields are Read pool autoscaling's fields, from cfg.
func readPoolAutoscaleFields(cfg *sqladminapi.ReadPoolAutoScaleConfig) []console.Field {
	if cfg == nil {
		cfg = &sqladminapi.ReadPoolAutoScaleConfig{}
	}
	metric, target := "AVERAGE_CPU_UTILIZATION", "0.8"
	if len(cfg.TargetMetrics) > 0 {
		metric, target = cfg.TargetMetrics[0].Metric, strconv.FormatFloat(cfg.TargetMetrics[0].TargetValue, 'f', -1, 64)
	}
	num := func(v int64, def string) string {
		if v == 0 {
			return def
		}
		return strconv.FormatInt(v, 10)
	}
	const sec = "Read pool autoscaling"
	return []console.Field{
		{Name: "autoScale", Label: "Enable autoscaling", Type: "checkbox", Section: sec, Default: strconv.FormatBool(cfg.Enabled),
			Help: "Adds and removes nodes by the pool's load: out by as many nodes as it needs, in one node at a time."},
		{Name: "autoScaleMin", Label: "Minimum node count", Type: "number", Section: sec, ShowWhen: "autoScale", Default: num(cfg.MinNodeCount, "1"),
			Help: "1 to 20; the pool's node count must be within the minimum and the maximum."},
		{Name: "autoScaleMax", Label: "Maximum node count", Type: "number", Section: sec, ShowWhen: "autoScale", Default: num(cfg.MaxNodeCount, "20")},
		{Name: "autoScaleMetric", Label: "Target metric", Type: "select", Section: sec, ShowWhen: "autoScale",
			Options: []string{"AVERAGE_CPU_UTILIZATION", "AVERAGE_DB_CONNECTIONS"}, Default: metric,
			OptionLabels: map[string]string{"AVERAGE_CPU_UTILIZATION": "Average CPU utilization", "AVERAGE_DB_CONNECTIONS": "Average database connections"}},
		{Name: "autoScaleTarget", Label: "Target value", Type: "text", Section: sec, ShowWhen: "autoScale", Default: target,
			Help: "CPU utilization 0.1 to 0.9; database connections 10 to 100000."},
		{Name: "autoScaleDisableScaleIn", Label: "Disable scale-in", Type: "checkbox", Section: sec, ShowWhen: "autoScale",
			Default: strconv.FormatBool(cfg.DisableScaleIn), Help: "Only add nodes."},
		{Name: "autoScaleInCooldown", Label: "Scale-in cooldown (seconds)", Type: "number", Section: sec, ShowWhen: "autoScale",
			Default: num(cfg.ScaleInCooldownSeconds, "600"), Help: "At least 60."},
		{Name: "autoScaleOutCooldown", Label: "Scale-out cooldown (seconds)", Type: "number", Section: sec, ShowWhen: "autoScale",
			Default: num(cfg.ScaleOutCooldownSeconds, "600"), Help: "At least 60."},
	}
}

// readPoolAutoscaleConfig is the form's Read pool autoscaling.
func readPoolAutoscaleConfig(v map[string]string) (*sqladminapi.ReadPoolAutoScaleConfig, error) {
	if v["autoScale"] != "true" {
		return &sqladminapi.ReadPoolAutoScaleConfig{Enabled: false, ForceSendFields: []string{"Enabled"}}, nil
	}
	atoi := func(k string) (int64, error) {
		s := strings.TrimSpace(v[k])
		if s == "" {
			return 0, nil
		}
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("%s %q is not a number", k, s)
		}
		return n, nil
	}
	cfg := &sqladminapi.ReadPoolAutoScaleConfig{Enabled: true, DisableScaleIn: v["autoScaleDisableScaleIn"] == "true",
		ForceSendFields: []string{"Enabled", "DisableScaleIn"}}
	var err error
	for _, f := range []struct {
		k string
		p *int64
	}{{"autoScaleMin", &cfg.MinNodeCount}, {"autoScaleMax", &cfg.MaxNodeCount},
		{"autoScaleInCooldown", &cfg.ScaleInCooldownSeconds}, {"autoScaleOutCooldown", &cfg.ScaleOutCooldownSeconds}} {
		if *f.p, err = atoi(f.k); err != nil {
			return nil, err
		}
	}
	target, err := strconv.ParseFloat(strings.TrimSpace(v["autoScaleTarget"]), 64)
	if err != nil {
		return nil, fmt.Errorf("target value %q is not a number", v["autoScaleTarget"])
	}
	cfg.TargetMetrics = []*sqladminapi.TargetMetric{{Metric: v["autoScaleMetric"], TargetValue: target}}
	return cfg, nil
}

// readPoolActions are Create read pool on an Enterprise Plus primary,
// Convert to read pool on a zonal read replica, and Edit read pool and
// Convert to read replica on a pool.
func readPoolActions(in *sqladminapi.DatabaseInstance) []console.Action {
	st := in.Settings
	if st == nil {
		st = &sqladminapi.Settings{}
	}
	nodes := func(def int64) console.Field {
		return console.Field{Name: "nodeCount", Label: "Node count", Type: "number", Required: true, Default: strconv.FormatInt(def, 10),
			Help: "1 to 20 nodes, each a read replica of the primary behind the pool's read endpoint."}
	}
	switch {
	case sqlIsReadPool(in):
		edit := console.Action{ID: "edit-read-pool", Label: "Edit read pool", Submit: "Save",
			Fields: append([]console.Field{nodes(in.NodeCount),
				{Name: "tier", Label: "Machine type", Type: "text", Required: true, Default: st.Tier,
					Help: "Every node's; recorded and reported, the servers are not sized by it."}},
				readPoolAutoscaleFields(st.ReadPoolAutoScaleConfig)...)}
		back := console.Action{ID: "convert-to-read-replica", Label: "Convert to read replica", Destructive: true,
			Confirm: "The pool's nodes are replaced by one zonal read replica, which keeps the read endpoint's address."}
		return []console.Action{edit, back}
	case in.MasterInstanceName == "" && sqlEditionOf(in) == "ENTERPRISE_PLUS" && !strings.HasPrefix(in.DatabaseVersion, "SQLSERVER_") &&
		in.InstanceType == "CLOUD_SQL_INSTANCE":
		return []console.Action{{ID: "create-read-pool", Label: "Create read pool", Submit: "Create read pool",
			Fields: append([]console.Field{
				{Name: "pool", Label: "Read pool instance ID", Type: "text", Required: true, Pattern: "^[a-z][a-z0-9\\-]{0,53}[a-z0-9]$",
					Help: "A pool of read replicas of this instance, reached through one read endpoint."},
				nodes(2),
				{Name: "tier", Label: "Machine type", Type: "text", Required: true, Default: st.Tier,
					Help: "Every node's, such as db-perf-optimized-N-4."}},
				readPoolAutoscaleFields(nil)...)}}
	case in.MasterInstanceName != "" && st.AvailabilityType != "REGIONAL" && !strings.HasPrefix(in.DatabaseVersion, "SQLSERVER_"):
		return []console.Action{{ID: "convert-to-read-pool", Label: "Convert to read pool", Fields: []console.Field{nodes(2)},
			Confirm: "The replica's server is replaced by the pool's nodes; its address becomes the pool's read endpoint."}}
	}
	return nil
}

// readPoolAct performs a read pool action, true when action is one.
func readPoolAct(ctx context.Context, svc *sqladminapi.Service, project, name, action string, v map[string]string) (bool, error) {
	count := func() (int64, error) {
		n, err := strconv.ParseInt(strings.TrimSpace(v["nodeCount"]), 10, 64)
		if err != nil {
			return 0, fmt.Errorf("node count %q is not a number", v["nodeCount"])
		}
		return n, nil
	}
	switch action {
	case "create-read-pool":
		n, err := count()
		if err != nil {
			return true, err
		}
		cfg, err := readPoolAutoscaleConfig(v)
		if err != nil {
			return true, err
		}
		if !cfg.Enabled {
			cfg = nil
		}
		_, err = svc.Instances.Insert(project, &sqladminapi.DatabaseInstance{Name: strings.TrimSpace(v["pool"]), MasterInstanceName: name,
			InstanceType: readPoolInstanceType, NodeCount: n,
			Settings: &sqladminapi.Settings{Tier: strings.TrimSpace(v["tier"]), Edition: "ENTERPRISE_PLUS", ReadPoolAutoScaleConfig: cfg}}).Context(ctx).Do()
		return true, sqlAPIError(err)
	case "edit-read-pool":
		n, err := count()
		if err != nil {
			return true, err
		}
		cfg, err := readPoolAutoscaleConfig(v)
		if err != nil {
			return true, err
		}
		_, err = svc.Instances.Patch(project, name, &sqladminapi.DatabaseInstance{NodeCount: n,
			Settings: &sqladminapi.Settings{Tier: strings.TrimSpace(v["tier"]), ReadPoolAutoScaleConfig: cfg}}).Context(ctx).Do()
		return true, sqlAPIError(err)
	case "convert-to-read-pool":
		n, err := count()
		if err != nil {
			return true, err
		}
		_, err = svc.Instances.Patch(project, name, &sqladminapi.DatabaseInstance{InstanceType: readPoolInstanceType, NodeCount: n}).Context(ctx).Do()
		return true, sqlAPIError(err)
	case "convert-to-read-replica":
		_, err := svc.Instances.Patch(project, name, &sqladminapi.DatabaseInstance{InstanceType: "READ_REPLICA_INSTANCE",
			Settings: &sqladminapi.Settings{AvailabilityType: "ZONAL"}}).Context(ctx).Do()
		return true, sqlAPIError(err)
	}
	return false, nil
}

// readPoolNodesSection is a read pool's nodes, its Read pool nodes page: each
// node's name, zone, addresses and state, as `gcloud sql instances
// describe` lists them.
func readPoolNodesSection(in *sqladminapi.DatabaseInstance) (console.Section, bool) {
	if !sqlIsReadPool(in) {
		return console.Section{}, false
	}
	l := console.Listing{Columns: []string{"Zone", "IP addresses", "DNS name"}, NameColumn: "Node", Noun: "read pool nodes", AlwaysStatus: true,
		Note: fmt.Sprintf("%d nodes behind the read endpoint, which hands each new connection to a node that serves. "+
			"A node's own address is for looking into that node alone.", in.NodeCount)}
	for _, n := range in.Nodes {
		var ips []string
		for _, ip := range n.IpAddresses {
			ips = append(ips, ip.IpAddress+" ("+strings.ToLower(ip.Type)+")")
		}
		l.Items = append(l.Items, console.Resource{Name: n.Name, Status: n.State,
			Fields: map[string]string{"Zone": n.GceZone, "IP addresses": strings.Join(ips, ", "), "DNS name": n.DnsName}})
	}
	l.Total = len(l.Items)
	return console.Section{ID: "read-pool-nodes", Label: "Read pool nodes", Kind: console.KindListing, Listing: l}, true
}

// sqlEditionOf is in's edition: settings.edition, or Cloud SQL's default
// for its version (Enterprise Plus for MySQL 8.4 and PostgreSQL 16 and
// later), as the Admin API takes it.
func sqlEditionOf(in *sqladminapi.DatabaseInstance) string {
	if in.Settings != nil && in.Settings.Edition != "" {
		return in.Settings.Edition
	}
	switch in.DatabaseVersion {
	case "MYSQL_8_4", "POSTGRES_16", "POSTGRES_17", "POSTGRES_18":
		return "ENTERPRISE_PLUS"
	}
	return "ENTERPRISE"
}

// poolRefusedActions are what Google does not support on a read pool
// (about-read-pools: restart, start and stop, import and export,
// failover, reencrypt, clone, major version upgrade), which the pool's
// page therefore does not offer.
var poolRefusedActions = map[string]bool{"restart": true, "stop": true, "start": true, "clone": true, "export": true,
	"import": true, "upgrade": true, "precheck-upgrade": true, "failover": true, "reencrypt": true, "binlog-clone": true,
	"pitr-restore": true}

// withoutPoolRefused is acts less poolRefusedActions.
func withoutPoolRefused(acts []console.Action) []console.Action {
	out := acts[:0:0]
	for _, a := range acts {
		if !poolRefusedActions[a.ID] {
			out = append(out, a)
		}
	}
	return out
}
