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
//
// #2345: Create read pool also offers Private Service Connect (the
// pool's pscConfig, whose attachments, the pool's and each node's, take
// endpoints) and managed connection pooling, and a SQL Server primary's
// pool, with the licence checkbox; Edit read pool turns pooling on and
// off; Read pool nodes lists each node's service attachment and automatic
// endpoints.

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/sqladmin"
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
// Convert to read replica on a pool. A SQL Server pool (#2345) has 1 to 7
// nodes, its user accepts Microsoft's licence for its servers, and it has
// no managed connection pooling, which SQL Server does not offer.
func readPoolActions(in *sqladminapi.DatabaseInstance) []console.Action {
	st := in.Settings
	if st == nil {
		st = &sqladminapi.Settings{}
	}
	ms := strings.HasPrefix(in.DatabaseVersion, "SQLSERVER_")
	most := "20"
	if ms {
		most = "7"
	}
	nodes := func(def int64) console.Field {
		return console.Field{Name: "nodeCount", Label: "Node count", Type: "number", Required: true, Default: strconv.FormatInt(def, 10),
			Help: "1 to " + most + " nodes, each a read replica of the primary behind the pool's read endpoint."}
	}
	autoscale := func(cfg *sqladminapi.ReadPoolAutoScaleConfig) []console.Field {
		fs := readPoolAutoscaleFields(cfg)
		if ms {
			for i := range fs {
				switch fs[i].Name {
				case "autoScaleMin":
					fs[i].Help = "1 to 7, with the primary's other replicas and pool nodes at most 7 in all."
				case "autoScaleMax":
					if cfg == nil || cfg.MaxNodeCount == 0 {
						fs[i].Default = "7"
					}
				case "autoScaleTarget":
					fs[i].Help = "CPU utilization 0.1 to 0.9; database connections 10 to 32767."
				}
			}
		}
		return fs
	}
	pooling := func(on bool) []console.Field {
		if ms {
			return nil
		}
		return []console.Field{{Name: "pooling", Label: "Enable managed connection pooling", Type: "checkbox", Section: "Connections",
			Default: strconv.FormatBool(on),
			Help: "Runs a connection pooler beside each node's server; the read endpoint hands each new connection to a node's pooler. " +
				"Turning it on or off restarts every node."},
			{Name: "poolingWas", Type: "hidden", Default: strconv.FormatBool(on)}}
	}
	switch {
	case sqlIsReadPool(in):
		on := st.ConnectionPoolConfig != nil && st.ConnectionPoolConfig.ConnectionPoolingEnabled
		fields := append([]console.Field{nodes(in.NodeCount),
			{Name: "tier", Label: "Machine type", Type: "text", Required: true, Default: st.Tier,
				Help: "Every node's; recorded and reported, the servers are not sized by it."}},
			autoscale(st.ReadPoolAutoScaleConfig)...)
		edit := console.Action{ID: "edit-read-pool", Label: "Edit read pool", Submit: "Save", Fields: append(fields, pooling(on)...)}
		back := console.Action{ID: "convert-to-read-replica", Label: "Convert to read replica", Destructive: true,
			Confirm: "The pool's nodes are replaced by one zonal read replica, which keeps the read endpoint's address."}
		return []console.Action{edit, back}
	case in.MasterInstanceName == "" && sqlEditionOf(in) == "ENTERPRISE_PLUS" && in.InstanceType == "CLOUD_SQL_INSTANCE":
		const conn = "Connections"
		fields := append([]console.Field{
			{Name: "pool", Label: "Read pool instance ID", Type: "text", Required: true, Pattern: "^[a-z][a-z0-9\\-]{0,53}[a-z0-9]$",
				Help: "A pool of read replicas of this instance, reached through one read endpoint."},
			nodes(2),
			{Name: "tier", Label: "Machine type", Type: "text", Required: true, Default: st.Tier,
				Help: "Every node's, such as db-perf-optimized-N-4."}},
			autoscale(nil)...)
		fields = append(fields,
			console.Field{Name: "psc", Label: "Enable Private Service Connect", Type: "checkbox", Section: conn, Default: "false",
				Help: "The pool's read endpoint and each node publish a service attachment of their own, for Private Service Connect endpoints."},
			console.Field{Name: "pscAllowedProjects", Label: "Allowed consumer projects", Type: "text", Section: conn, ShowWhen: "psc",
				Help: "Projects whose endpoints the attachments accept, separated by commas."},
			console.Field{Name: "pscAutoNetwork", Label: "Automatic endpoint network", Type: "text", Section: conn, ShowWhen: "psc",
				Help: "Optional: projects/PROJECT/global/networks/NETWORK, where an endpoint is made for the pool and for each node " +
					"through the network's service connection policy."})
		fields = append(fields, pooling(false)...)
		if ms {
			fields = append(fields, mssqlEULAField(nil))
		}
		return []console.Action{{ID: "create-read-pool", Label: "Create read pool", Submit: "Create read pool", Fields: fields}}
	case in.MasterInstanceName != "" && st.AvailabilityType != "REGIONAL":
		return []console.Action{{ID: "convert-to-read-pool", Label: "Convert to read pool", Fields: []console.Field{nodes(2)},
			Confirm: "The replica's server is replaced by the pool's nodes; its address becomes the pool's read endpoint."}}
	}
	return nil
}

// readPoolPSC is the form's Private Service Connect, nil when it is off.
func readPoolPSC(v map[string]string) *sqladminapi.IpConfiguration {
	if v["psc"] != "true" {
		return nil
	}
	pc := &sqladminapi.PscConfig{PscEnabled: true}
	for _, p := range strings.Split(v["pscAllowedProjects"], ",") {
		if p = strings.TrimSpace(p); p != "" {
			pc.AllowedConsumerProjects = append(pc.AllowedConsumerProjects, p)
		}
	}
	if n := strings.TrimSpace(v["pscAutoNetwork"]); n != "" {
		pc.PscAutoConnections = []*sqladminapi.PscAutoConnectionConfig{{ConsumerNetwork: n}}
	}
	return &sqladminapi.IpConfiguration{PscConfig: pc}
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
		st := &sqladminapi.Settings{Tier: strings.TrimSpace(v["tier"]), Edition: "ENTERPRISE_PLUS", ReadPoolAutoScaleConfig: cfg,
			IpConfiguration: readPoolPSC(v)}
		if v["pooling"] == "true" {
			st.ConnectionPoolConfig = &sqladminapi.ConnectionPoolConfig{ConnectionPoolingEnabled: true}
		}
		call := svc.Instances.Insert(project, &sqladminapi.DatabaseInstance{Name: strings.TrimSpace(v["pool"]), MasterInstanceName: name,
			InstanceType: readPoolInstanceType, NodeCount: n, Settings: st})
		if v["mssqlEula"] == "true" {
			// A SQL Server pool's servers (#2345): the user accepts
			// Microsoft's licence for them, as for a replica.
			call.Header().Set(sqladmin.EULAHeader, "Y")
		}
		_, err = call.Context(ctx).Do()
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
		st := &sqladminapi.Settings{Tier: strings.TrimSpace(v["tier"]), ReadPoolAutoScaleConfig: cfg}
		if on, ok := v["pooling"]; ok && on != v["poolingWas"] {
			// Only a change is sent: the pool's pooler flags stay as set.
			st.ConnectionPoolConfig = &sqladminapi.ConnectionPoolConfig{ConnectionPoolingEnabled: on == "true",
				ForceSendFields: []string{"ConnectionPoolingEnabled"}}
		}
		_, err = svc.Instances.Patch(project, name, &sqladminapi.DatabaseInstance{NodeCount: n, Settings: st}).Context(ctx).Do()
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
	cols := []string{"Zone", "IP addresses", "DNS name"}
	psc := false
	for _, n := range in.Nodes {
		psc = psc || n.PscServiceAttachmentLink != ""
	}
	if psc {
		// Private Service Connect on the pool (#2345): each node's own
		// service attachment, and its automatic endpoints.
		cols = append(cols, "Service attachment", "Automatic endpoints")
	}
	l := console.Listing{Columns: cols, NameColumn: "Node", Noun: "read pool nodes", AlwaysStatus: true,
		Note: fmt.Sprintf("%d nodes behind the read endpoint, which hands each new connection to a node that serves. "+
			"A node's own address is for looking into that node alone.", in.NodeCount)}
	for _, n := range in.Nodes {
		var ips []string
		for _, ip := range n.IpAddresses {
			ips = append(ips, ip.IpAddress+" ("+strings.ToLower(ip.Type)+")")
		}
		f := map[string]string{"Zone": n.GceZone, "IP addresses": strings.Join(ips, ", "), "DNS name": n.DnsName}
		if psc {
			f["Service attachment"] = n.PscServiceAttachmentLink
			var eps []string
			for _, a := range n.PscAutoConnections {
				e := a.ConsumerNetwork
				if a.IpAddress != "" {
					e += " " + a.IpAddress
				}
				if a.Status != "" {
					e += " (" + strings.ToLower(a.Status) + ")"
				}
				eps = append(eps, e)
			}
			f["Automatic endpoints"] = strings.Join(eps, ", ")
		}
		l.Items = append(l.Items, console.Resource{Name: n.Name, Status: n.State, Fields: f})
	}
	l.Total = len(l.Items)
	return console.Section{ID: "read-pool-nodes", Label: "Read pool nodes", Kind: console.KindListing, Listing: l}, true
}

// sqlEditionOf is in's edition: settings.edition, or Cloud SQL's default
// for its version (Enterprise Plus for MySQL 8.4 and 9.7 and PostgreSQL 16
// and later), as the Admin API takes it.
func sqlEditionOf(in *sqladminapi.DatabaseInstance) string {
	if in.Settings != nil && in.Settings.Edition != "" {
		return in.Settings.Edition
	}
	switch in.DatabaseVersion {
	case "MYSQL_8_4", "MYSQL_9_7", "POSTGRES_16", "POSTGRES_17", "POSTGRES_18":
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
	"pitr-restore": true, "switch-log-storage": true}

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
