package main

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	alloydbpb "cloud.google.com/go/alloydb/apiv1/alloydbpb"
	longrunningpb "cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/alloydb"
	"github.com/cloudburrow/cloudburrow/internal/service/compute"
)

// The console's AlloyDB pages (#2191), as Google's menu has them: Clusters
// (a project's clusters in every region with their instances, Create
// cluster with its primary instance; a cluster's page with its Overview
// (the instances, Add read pool, Edit, Restart, Failover, Delete, Upgrade), Data protection
// (Create backup, Restore), Users (Add user account, Delete) and
// Databases), and Backups (the project's backups, Restore and Delete).

const alloyDBNotStarted = "AlloyDB has not started"

func alloyDBAPI(svc *alloyDBService) (*alloydb.Server, error) {
	s := svc.API()
	if s == nil {
		return nil, errors.New(alloyDBNotStarted)
	}
	return s, nil
}

var alloyDBVersions = []string{"POSTGRES_18", "POSTGRES_17", "POSTGRES_16", "POSTGRES_15", "POSTGRES_14"}

var alloyDBVersionLabels = map[string]string{"POSTGRES_18": "PostgreSQL 18 (default)", "POSTGRES_17": "PostgreSQL 17", "POSTGRES_16": "PostgreSQL 16",
	"POSTGRES_15": "PostgreSQL 15", "POSTGRES_14": "PostgreSQL 14"}

var alloyDBCPUs = []string{"2", "4", "8", "16", "32", "64", "96", "128"}

func alloyDBCPULabels() map[string]string {
	out := map[string]string{}
	for _, c := range alloyDBCPUs {
		n, _ := strconv.Atoi(c)
		out[c] = fmt.Sprintf("%d vCPU, %d GB", n, n*8)
	}
	return out
}

func alloyDBVersionLabel(v alloydbpb.DatabaseVersion) string {
	return strings.Replace(strings.Replace(v.String(), "POSTGRES_", "PostgreSQL ", 1), "_", ".", 1)
}

func alloyDBState(s fmt.Stringer) string {
	switch s.String() {
	case "READY":
		return "Ready"
	case "CREATING":
		return "Creating"
	case "DELETING":
		return "Deleting"
	case "STOPPED":
		return "Stopped"
	case "FAILED":
		return "Failed"
	case "MAINTENANCE":
		return "Maintenance"
	}
	return s.String()
}

func alloyDBInstanceType(t alloydbpb.Instance_InstanceType) string {
	switch t {
	case alloydbpb.Instance_PRIMARY:
		return "Primary"
	case alloydbpb.Instance_READ_POOL:
		return "Read pool"
	case alloydbpb.Instance_SECONDARY:
		return "Secondary"
	}
	return t.String()
}

// alloyDBWait waits for op, so the page drawn after an action shows its
// outcome, for at most a few minutes: an instance takes longer than a click
// should, and the page shows it Creating until then.
func alloyDBWait(ctx context.Context, s *alloydb.Server, op *longrunningpb.Operation, d time.Duration) error {
	deadline := time.Now().Add(d)
	for op != nil && !op.GetDone() && time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
		got, err := s.Operation(op.GetName())
		if err != nil {
			return err
		}
		op = got
	}
	if e := op.GetError(); e != nil {
		return errors.New(e.GetMessage())
	}
	return nil
}

// ---- Clusters ----

type alloyDBProvider struct {
	svc *alloyDBService
	// savedQueries is AlloyDB Studio's saved queries record, and
	// iamPrincipal the principal its IAM sign-in is made as (#2208).
	savedQueries string
	iamPrincipal string
	// metrics reads the clusters' alloydb.googleapis.com metrics from
	// the instance's Cloud Monitoring (#2251).
	metrics monitoringAdmin
	// logs is the instance's Cloud Logging, which System insights' Log
	// errors counts (#2253); nil without it.
	logs *loggingService
	// migrate is whether Database Migration Service is served (#2252):
	// the Clusters page then has Google's Migrate button.
	migrate bool
	// compute is Compute Engine's API when it is served (#2461): Create
	// cluster's Network lists its VPC networks, and Set up connection
	// allocates a private services access range on one.
	compute func() *compute.Server
}

// ListActions is the Clusters page's Migrate button (#2252), which opens
// Database Migration Service's migration jobs.
func (p alloyDBProvider) ListActions(context.Context, string) []console.Action {
	if !p.migrate {
		return nil
	}
	return []console.Action{dmsMigrateAction()}
}

func (alloyDBProvider) ID() string    { return "alloydb" }
func (alloyDBProvider) Title() string { return "Clusters" }

func (p alloyDBProvider) List(ctx context.Context, project string) (console.Listing, error) {
	s, err := alloyDBAPI(p.svc)
	if err != nil {
		return console.Listing{}, err
	}
	return alloyDBClusterListing(ctx, s, project)
}

func (p alloyDBProvider) CreateForm() (string, []console.Field) {
	const basics, primary = "Configure your cluster", "Configure your primary instance"
	return "Create cluster", []console.Field{
		{Name: "clusterId", Label: "Cluster ID", Type: "text", Required: true, Section: basics, Pattern: `^[a-z]([a-z0-9\-]{0,61}[a-z0-9])?$`,
			Help: "Lower-case letters, numbers and hyphens, starting with a letter; at most 63 characters."},
		{Name: "password", Label: "Password", Type: "password", Required: true, Section: basics,
			Help: "The password of the postgres user, the cluster's default user."},
		{Name: "version", Label: "Database version", Type: "select", Section: basics, Options: alloyDBVersions, OptionLabels: alloyDBVersionLabels, Default: alloydb.DefaultVersion.String()},
		// CloudBurrow's own (#2207): Google's page has no such box, as
		// Google holds AlloyDB's licence; as Cloud SQL's SQL Server box.
		{Name: "omniTerms", Label: "I accept the AlloyDB Omni licence terms", Type: "checkbox", Section: basics,
			Help: "Checked, this cluster's instances run Google's AlloyDB Omni image, published for PostgreSQL 15, 16 and 17 (choose one of " +
				"those as the database version: the default, PostgreSQL 18, has no Omni image), with AlloyDB's columnar " +
				"engine, google_ml_integration, alloydb_scann, query plan cache and index advisor; unchecked, they run PostgreSQL. " +
				"Omni's use is governed by Google's terms, and CloudBurrow never accepts them for you: checking this accepts them, as you, " +
				"for this cluster; who accepted and when is recorded with the cluster and shown by cloudburrow status. Not needed when " +
				"cloudburrow up was started with --accept-alloydb-omni-terms.",
			Links: []console.Link{{Label: "AlloyDB Omni License Terms", URL: alloydb.OmniTermsURL},
				{Label: "Run AlloyDB Omni in a container", URL: alloydb.OmniDocsURL}}},
		// CloudBurrow's own too (#2316): oracle_fdw links Oracle Instant
		// Client, which only the user may accept Oracle's terms for.
		{Name: "oracleTerms", Label: "I accept Oracle's licence terms for Oracle Instant Client", Type: "checkbox", Section: basics,
			Help: "Checked, this cluster's PostgreSQL servers get AlloyDB's oracle_fdw 1.2 extension, which needs Oracle Instant Client: " +
				"CloudBurrow then downloads Instant Client from Oracle (21 on x86-64, 19 on Arm, as Google's AlloyDB clients), pinned by " +
				"version and hash, and builds oracle_fdw with it on this machine; unchecked, CREATE EXTENSION oracle_fdw answers that " +
				"it is not available. Instant Client's use is governed by Oracle's terms, and CloudBurrow never accepts them for you: " +
				"checking this accepts them, as you, for this cluster; who accepted and when is recorded with the cluster and shown by " +
				"cloudburrow status. Not needed when cloudburrow up was started with --accept-oracle-instant-client-terms.",
			Links: []console.Link{{Label: "Oracle Technology Network License Terms for Instant Client", URL: alloydb.OracleTermsURL},
				{Label: "AlloyDB extensions: oracle_fdw", URL: "https://docs.cloud.google.com/alloydb/docs/reference/extensions"}}},
		{Name: "region", Label: "Region", Type: "select", Section: basics, Options: alloydb.Locations(), Default: "us-central1"},
		{Name: "network", Label: "Network", Type: "text", Section: basics, Default: "default",
			Help: "The VPC network the cluster's instances are reached on, by private services access."},
		alloyDBEncryptionFields("cluster")[0], alloyDBEncryptionFields("cluster")[1],
		{Name: "instanceId", Label: "Instance ID", Type: "text", Required: true, Section: primary, Pattern: `^[a-z]([a-z0-9\-]{0,61}[a-z0-9])?$`},
		{Name: "availability", Label: "Zonal availability", Type: "radio", Section: primary, Options: []string{"REGIONAL", "ZONAL"}, Default: "REGIONAL",
			OptionLabels: map[string]string{"REGIONAL": "Multiple zones (Highly available)", "ZONAL": "Single zone"}},
		{Name: "cpu", Label: "Machine", Type: "select", Section: primary, Options: alloyDBCPUs, OptionLabels: alloyDBCPULabels(), Default: "2"},
		// The primary's Connectivity (#2462).
		alloyDBPublicIPFields(nil, alloyDBConnectivitySection)[0], alloyDBPublicIPFields(nil, alloyDBConnectivitySection)[1],
	}
}

func (p alloyDBProvider) Create(ctx context.Context, project string, values map[string]string) (string, error) {
	s, err := alloyDBAPI(p.svc)
	if err != nil {
		return "", err
	}
	if project == "" {
		return "", fmt.Errorf("choose a project before creating a cluster")
	}
	parent := "projects/" + project + "/locations/" + strings.TrimSpace(values["region"])
	id := strings.TrimSpace(values["clusterId"])
	network := strings.TrimSpace(values["network"])
	if network != "" && !strings.HasPrefix(network, "projects/") {
		network = "projects/" + project + "/global/networks/" + network
	}
	version := alloydbpb.DatabaseVersion(alloydbpb.DatabaseVersion_value[values["version"]])
	if values["omniTerms"] == "true" {
		// The user's own acceptance of Google's AlloyDB Omni terms for
		// this cluster, the checkbox they checked (#2207); never otherwise.
		ctx = alloydb.WithOmniTermsAccepted(ctx)
	}
	if values["oracleTerms"] == "true" {
		// The user's own acceptance of Oracle Instant Client's terms for
		// this cluster, the checkbox they checked (#2316); never otherwise.
		ctx = alloydb.WithOracleTermsAccepted(ctx)
	}
	enc, err := alloyDBEncryptionConfig(values)
	if err != nil {
		return "", err
	}
	publicIP, err := alloyDBPublicIPConfig(values, nil)
	if err != nil {
		return "", err
	}
	op, err := s.CreateCluster(ctx, &alloydbpb.CreateClusterRequest{Parent: parent, ClusterId: id, Cluster: &alloydbpb.Cluster{
		DatabaseVersion: version, EncryptionConfig: enc,
		NetworkConfig: &alloydbpb.Cluster_NetworkConfig{Network: network, AllocatedIpRange: strings.TrimSpace(values["allocatedIpRange"])},
		InitialUser:   &alloydbpb.UserPassword{User: "postgres", Password: values["password"]}}})
	if err != nil {
		return "", err
	}
	if err := alloyDBWait(ctx, s, op, 30*time.Second); err != nil {
		return "", err
	}
	cpu, _ := strconv.Atoi(values["cpu"])
	avail := alloydbpb.Instance_REGIONAL
	if values["availability"] == "ZONAL" {
		avail = alloydbpb.Instance_ZONAL
	}
	name := parent + "/clusters/" + id
	if _, err := s.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: name, InstanceId: strings.TrimSpace(values["instanceId"]),
		Instance: &alloydbpb.Instance{InstanceType: alloydbpb.Instance_PRIMARY, AvailabilityType: avail,
			MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: int32(cpu)}, NetworkConfig: publicIP}}); err != nil {
		return "", err
	}
	return name, nil
}

func (p alloyDBProvider) cluster(ctx context.Context, project, name string) (*alloydb.Server, *alloydbpb.Cluster, error) {
	s, err := alloyDBAPI(p.svc)
	if err != nil {
		return nil, nil, err
	}
	if err := kmsOwned(project, name); err != nil {
		return nil, nil, err
	}
	c, err := s.GetCluster(ctx, &alloydbpb.GetClusterRequest{Name: name})
	return s, c, err
}

// The labels of where this machine serves an instance's 5432 and its
// managed connection pooler's 6432 (#2386, alloydb.Server.HostPorts): an
// instance with public IP's pooler at its private IP (#2574), and, in a
// hidden column of the Instances list, its public IP's 6432, which pools
// nothing (alloydb.Server.PublicPooler).
const (
	alloyDBDirectLabel       = "Port 5432 (direct)"
	alloyDBPoolerLabel       = "Port 6432 (connection pooling)"
	alloyDBPublicPoolerLabel = "Port 6432 (public IP, not pooled)"
)

func alloyDBInstances(ctx context.Context, s *alloydb.Server, cluster string) ([]*alloydbpb.Instance, console.Listing) {
	l := console.Listing{Columns: []string{"Instance", "Status", "Type", "Machine", "Availability", "Nodes", "Private IP", "Connectivity", "Connection pooling",
		alloyDBDirectLabel, alloyDBPoolerLabel, alloyDBPublicPoolerLabel},
		// Where this machine serves each instance's 5432 and 6432 (#2386):
		// at its address, or at ports of its own; with public IP, its
		// pooler at its private IP, and its public IP's 6432 (#2574).
		HiddenColumns: []string{alloyDBDirectLabel, alloyDBPoolerLabel, alloyDBPublicPoolerLabel},
		NameColumn:    "Name", Noun: "instances", TableTitle: "Instances in your cluster"}
	resp, err := s.ListInstances(ctx, &alloydbpb.ListInstancesRequest{Parent: cluster, PageSize: 1000})
	if err != nil {
		l.Unavailable = consoleErr(err)
		return nil, l
	}
	ins := resp.GetInstances()
	sort.SliceStable(ins, func(i, j int) bool { return ins[i].GetInstanceType() < ins[j].GetInstanceType() })
	for _, in := range ins {
		nodes := 1
		avail := "Zonal"
		if in.GetAvailabilityType() == alloydbpb.Instance_REGIONAL {
			avail = "Regional (highly available)"
		}
		if in.GetInstanceType() == alloydbpb.Instance_READ_POOL {
			// The nodes it runs on: its autoscaler's, #2278, at least its
			// node_count.
			nodes, avail = max(int(in.GetReadPoolConfig().GetNodeCount()), len(in.GetNodes())), "-"
			if s.Autoscaled(in.GetName()) {
				avail = "Autoscaling"
			}
		}
		pooling := "Disabled"
		if in.GetConnectionPoolConfig().GetEnabled() {
			pooling = "Enabled"
		}
		conn := "Private IP"
		if in.GetPscInstanceConfig().GetPscDnsName() != "" {
			conn = "Private Service Connect"
		}
		direct, pooler := s.HostPorts(in.GetName())
		l.Items = append(l.Items, console.Resource{Name: lastSegment(in.GetName()), Status: in.GetState().String(), Fields: map[string]string{
			"Instance": lastSegment(in.GetName()), "Status": alloyDBState(in.GetState()), "Type": alloyDBInstanceType(in.GetInstanceType()),
			"Machine":      fmt.Sprintf("%d vCPU, %d GB", in.GetMachineConfig().GetCpuCount(), in.GetMachineConfig().GetCpuCount()*8),
			"Availability": avail, "Nodes": strconv.Itoa(nodes), "Private IP": kmsOrDash(in.GetIpAddress()), "Connectivity": conn,
			"Connection pooling": pooling, alloyDBDirectLabel: kmsOrDash(direct), alloyDBPoolerLabel: kmsOrDash(pooler),
			alloyDBPublicPoolerLabel: kmsOrDash(s.PublicPooler(in.GetName()))}})
	}
	l.Total = len(l.Items)
	return ins, l
}

func (p alloyDBProvider) Detail(ctx context.Context, project string, path []string) (console.Detail, error) {
	if len(path) == 4 || len(path) == 6 {
		// A query's details, a plan sample's, and a tag's (#2253).
		if path[1] == "query" || path[1] == "tag" && len(path) == 4 {
			s, c, err := p.cluster(ctx, project, path[0])
			if err != nil {
				return console.Detail{Unavailable: "cannot read the cluster: " + consoleErr(err)}, nil
			}
			if path[1] == "tag" {
				return p.alloyDBTagDetail(ctx, s, c, path), nil
			}
			return p.alloyDBQueryDetail(ctx, s, c, path), nil
		}
	}
	if len(path) != 1 {
		return console.DeeperThan(1, path), nil
	}
	s, c, err := p.cluster(ctx, project, path[0])
	if err != nil {
		return console.Detail{Unavailable: "cannot read the cluster: " + consoleErr(err)}, nil
	}
	ins, instances := alloyDBInstances(ctx, s, c.GetName())
	var primary *alloydbpb.Instance
	for _, in := range ins {
		if t := in.GetInstanceType(); t == alloydbpb.Instance_PRIMARY || t == alloydbpb.Instance_SECONDARY {
			primary = in
		}
	}
	// Each instance row's Edit, as Google's Instances in your cluster has
	// (#2251), addressed as [cluster, "instances", instance].
	for i := range instances.Items {
		for _, in := range ins {
			if lastSegment(in.GetName()) == instances.Items[i].Name {
				instances.Items[i].Actions = alloyDBInstanceRowActions(ctx, s, c, in)
				instances.Items[i].ActsOn = []string{path[0], "instances", instances.Items[i].Name}
			}
		}
	}
	cb := "Disabled"
	if c.GetContinuousBackupConfig().GetEnabled() {
		cb = fmt.Sprintf("Enabled, %d days", c.GetContinuousBackupConfig().GetRecoveryWindowDays())
	}
	earliest := "-"
	if t := c.GetContinuousBackupInfo().GetEarliestRestorableTime(); t != nil {
		earliest = kmsTime(t)
	}
	auto := "Disabled"
	if c.GetAutomatedBackupPolicy().GetEnabled() {
		auto = "Enabled"
	}
	// Google's detail page names the key ("Encryption key", use-cmek);
	// the versions are encryption_info's (#2313).
	enc, encKey := "Google-managed encryption key", "-"
	if k := c.GetEncryptionConfig().GetKmsKeyName(); k != "" {
		enc, encKey = "Customer-managed encryption key (CMEK)", k
	}
	overview := []console.PropertyGroup{{Heading: "Cluster", Properties: []console.Property{
		{Label: "Cluster ID", Value: lastSegment(c.GetName())}, {Label: "Status", Value: alloyDBState(c.GetState())},
		{Label: "Region", Value: kmsLocation(c.GetName())},
		{Label: "Database version", Value: alloyDBVersionLabel(c.GetDatabaseVersion()), Action: "upgrade", ActionText: "Upgrade"},
		{Label: "Database engine", Value: omniEngineLabel(s.OmniOf(c.GetName()))},
		{Label: "oracle_fdw", Value: oracleFDWLabel(s.OracleOf(c.GetName()))},
		{Label: "Network", Value: kmsOrDash(c.GetNetworkConfig().GetNetwork())}, {Label: "Encryption", Value: enc},
		{Label: "Encryption key", Value: encKey}, {Label: "Key versions in use", Value: alloyDBKeyVersions(c.GetEncryptionInfo())},
		{Label: "Continuous backup and recovery", Value: cb}, {Label: "Earliest restore point", Value: earliest},
		{Label: "Automated backups", Value: auto}, {Label: "Labels", Value: alloyDBLabels(c.GetLabels())},
		{Label: "Created", Value: kmsTime(c.GetCreateTime())}}}}
	if g, _ := alloyDBUpgradeStatus(ctx, s, c.GetName()); g != nil {
		overview = append(overview, *g)
	}
	overview = append(overview, alloyDBMaintenanceGroup(c))
	clusterType := "Primary"
	repl := []console.Property{}
	if c.GetClusterType() == alloydbpb.Cluster_SECONDARY {
		clusterType = "Secondary"
		repl = append(repl, console.Property{Label: "Primary cluster", Value: c.GetSecondaryConfig().GetPrimaryClusterName()})
	} else if n := c.GetPrimaryConfig().GetSecondaryClusterNames(); len(n) > 0 {
		repl = append(repl, console.Property{Label: "Secondary clusters", Value: strings.Join(n, ", ")})
	}
	overview[0].Properties = append([]console.Property{overview[0].Properties[0], {Label: "Cluster type", Value: clusterType}}, overview[0].Properties[1:]...)
	if len(repl) > 0 {
		overview = append(overview, console.PropertyGroup{Heading: "Cross-region replication", Properties: repl})
	}
	if primary != nil {
		info, err := s.GetConnectionInfo(ctx, &alloydbpb.GetConnectionInfoRequest{Parent: primary.GetName()})
		props := []console.Property{{Label: "Instance URI", Value: primary.GetName()}}
		if err == nil {
			props = append(props, console.Property{Label: "Private IP", Value: info.GetIpAddress()},
				console.Property{Label: "Connector port", Value: strconv.Itoa(alloydb.ConnectorPort)})
			props = append(props, alloyDBPublicIPProperties(primary, info.GetPublicIpAddress())...)
		}
		// Where this machine serves the primary's 5432 and 6432 (#2386):
		// at its address, or, with none of its own, at ports of its own;
		// with public IP, its pooler at its private IP (#2574).
		if direct, pooler := s.HostPorts(primary.GetName()); direct != "" {
			props = append(props, console.Property{Label: alloyDBDirectLabel, Value: direct},
				console.Property{Label: alloyDBPoolerLabel, Value: kmsOrDash(pooler)})
		}
		if a := p.svc.engine.Addr(alloydb.ServerOf(primary.GetName())); a != "" {
			props = append(props, console.Property{Label: "Local PostgreSQL address", Value: a})
		}
		overview = append(overview, console.PropertyGroup{Heading: "Connectivity", Properties: props})
	}
	// The tabs' own buttons, as Google's Data protection has Create backup
	// and Users Add user account at their top (#2251).
	byID := map[string]console.Action{}
	for _, a := range p.DetailActions(ctx, project, path) {
		byID[a.ID] = a
	}
	protection := alloyDBDataProtection(ctx, s, c)
	protection.Actions = []console.Action{byID["backup"], byID["restore-pitr"]}
	users := console.Section{ID: "users", Label: "Users", Listing: alloyDBUsers(ctx, s, c.GetName()), Actions: []console.Action{byID["add-user"]}}
	return console.Detail{
		Summary: []console.Property{{Label: "Region", Value: kmsLocation(c.GetName())}, {Label: "Status", Value: alloyDBState(c.GetState())},
			{Label: "Version", Value: alloyDBVersionLabel(c.GetDatabaseVersion())}},
		Sections: []console.Section{
			{ID: "overview", Label: "Overview", Kind: console.KindProperties, Groups: overview, Listing: instances,
				Series: alloyDBOverviewSeries(ctx, p.metrics, c, lastSegment(primary.GetName())), Note: alloyDBMetricsNote},
			// System insights and Query insights (#2251), as Google's
			// cluster menu has them.
			alloyDBSystemInsights(ctx, s, p.metrics, p.logs, c, ins),
			alloyDBQueryInsights(ctx, s, p.metrics, c, ins),
			// AlloyDB Studio (#2208), as Google's cluster menu has it.
			{ID: "studio", Label: "AlloyDB Studio", Kind: console.KindStudio},
			{ID: "instances", Label: "Instances", Listing: instances},
			// Google's Data protection (#2251): the policies' Edit over
			// the backups; "backups" stays its address.
			protection, users,
			{ID: "databases", Label: "Databases", Listing: alloyDBDatabases(ctx, s, c.GetName())},
		},
	}, nil
}

func alloyDBUsers(ctx context.Context, s *alloydb.Server, cluster string) console.Listing {
	l := console.Listing{Columns: []string{"User name", "Authentication", "Database roles"}, NameColumn: "Name", Noun: "users"}
	resp, err := s.ListUsers(ctx, &alloydbpb.ListUsersRequest{Parent: cluster, PageSize: 1000})
	if err != nil {
		l.Unavailable = consoleErr(err)
		return l
	}
	for _, u := range resp.GetUsers() {
		auth := "Built-in"
		if u.GetUserType() == alloydbpb.User_ALLOYDB_IAM_USER {
			auth = "Cloud IAM"
		}
		l.Items = append(l.Items, console.Resource{Name: lastSegment(u.GetName()), Actions: alloyDBUserRowActions(u), Fields: map[string]string{
			"User name": lastSegment(u.GetName()), "Authentication": auth, "Database roles": kmsOrDash(strings.Join(u.GetDatabaseRoles(), ", "))}})
	}
	l.Total = len(l.Items)
	return l
}

func alloyDBDatabases(ctx context.Context, s *alloydb.Server, cluster string) console.Listing {
	l := console.Listing{Columns: []string{"Database", "Character set", "Collation"}, NameColumn: "Name", Noun: "databases"}
	resp, err := s.ListDatabases(ctx, &alloydbpb.ListDatabasesRequest{Parent: cluster, PageSize: 1000})
	if err != nil {
		l.Prompt = "Databases are listed once the cluster's primary instance is ready."
		return l
	}
	for _, d := range resp.GetDatabases() {
		if d.GetIsTemplateDatabase() {
			continue
		}
		l.Items = append(l.Items, console.Resource{Name: lastSegment(d.GetName()), Fields: map[string]string{
			"Database": lastSegment(d.GetName()), "Character set": d.GetCharset(), "Collation": d.GetCollation()}})
	}
	l.Total = len(l.Items)
	return l
}

func alloyDBBackupListing(ctx context.Context, s *alloydb.Server, cluster, region string) console.Listing {
	l := console.Listing{Columns: []string{"Backup", "Status", "Type", "Cluster", "Created", "Size", "Expires", "Labels", "Encryption",
		"Encryption key", "Key versions in use"}, HiddenColumns: []string{"Encryption key", "Key versions in use"}, NameColumn: "Name", Noun: "backups"}
	parent := strings.Join(strings.Split(cluster, "/")[:4], "/")
	if region == "" {
		parent = cluster
	}
	resp, err := s.ListBackups(ctx, &alloydbpb.ListBackupsRequest{Parent: parent, PageSize: 1000})
	if err != nil {
		l.Unavailable = consoleErr(err)
		return l
	}
	for _, b := range resp.GetBackups() {
		if region != "" && b.GetClusterName() != cluster {
			continue
		}
		typ := map[alloydbpb.Backup_Type]string{alloydbpb.Backup_ON_DEMAND: "On demand", alloydbpb.Backup_AUTOMATED: "Automated",
			alloydbpb.Backup_CONTINUOUS: "Continuous"}[b.GetType()]
		exp := "-"
		if b.GetExpiryTime() != nil {
			exp = kmsTime(b.GetExpiryTime())
		}
		l.Items = append(l.Items, console.Resource{Name: lastSegment(b.GetName()), Status: b.GetState().String(), Fields: map[string]string{
			"Backup": lastSegment(b.GetName()), "Status": alloyDBState(b.GetState()), "Type": typ, "Cluster": lastSegment(b.GetClusterName()),
			"Created": kmsTime(b.GetCreateTime()), "Size": consoleBytes(b.GetSizeBytes()), "Expires": exp, "Labels": alloyDBLabels(b.GetLabels()),
			// Google's Backups page has an Encryption column (use-cmek, #2313).
			"Encryption": alloyDBEncryption(b.GetEncryptionConfig()), "Encryption key": kmsOrDash(b.GetEncryptionConfig().GetKmsKeyName()),
			"Key versions in use": alloyDBKeyVersions(b.GetEncryptionInfo())}})
	}
	l.Total = len(l.Items)
	return l
}

func consoleBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

func (p alloyDBProvider) DetailActions(ctx context.Context, project string, path []string) []console.Action {
	if len(path) == 5 && path[1] == "active" {
		// An Active queries row's Terminate connection (#2353):
		// [cluster, "active", instance, node, pid].
		pid, err := strconv.ParseInt(path[4], 10, 32)
		if err != nil {
			return nil
		}
		return []console.Action{alloyDBTerminateAction(alloydb.ActiveProcess{PID: int32(pid), NodeID: path[3]})}
	}
	if len(path) == 3 && path[1] == "instances" {
		// An instance row's actions menu (#2251).
		s, c, err := p.cluster(ctx, project, path[0])
		if err != nil {
			return nil
		}
		in, err := s.GetInstance(ctx, &alloydbpb.GetInstanceRequest{Name: c.GetName() + "/instances/" + path[2]})
		if err != nil {
			return nil
		}
		return alloyDBInstanceRowActions(ctx, s, c, in)
	}
	if len(path) == 2 {
		// A Users row's actions menu (#2251).
		s, c, err := p.cluster(ctx, project, path[0])
		if err != nil {
			return nil
		}
		u, err := s.GetUser(ctx, &alloydbpb.GetUserRequest{Name: c.GetName() + "/users/" + path[1]})
		if err != nil {
			return nil
		}
		return alloyDBUserRowActions(u)
	}
	if len(path) != 1 {
		return nil
	}
	s, c, err := p.cluster(ctx, project, path[0])
	if err != nil {
		return nil
	}
	_, upgrading := alloyDBUpgradeStatus(ctx, s, c.GetName())
	ins, _ := alloyDBInstances(ctx, s, c.GetName())
	var names []string
	hasPrimary := false
	for _, in := range ins {
		names = append(names, lastSegment(in.GetName()))
		hasPrimary = hasPrimary || in.GetInstanceType() == alloydbpb.Instance_PRIMARY
	}
	idPattern := `^[a-z]([a-z0-9\-]{0,61}[a-z0-9])?$`
	readPool := console.Action{ID: "add-read-pool", Label: "Add read pool instance", Fields: []console.Field{
		{Name: "instanceId", Label: "Read pool instance ID", Type: "text", Required: true, Pattern: idPattern},
		{Name: "nodes", Label: "Node count", Type: "number", Default: "1", Help: "1 to 20 nodes."},
		{Name: "cpu", Label: "Machine", Type: "select", Options: alloyDBCPUs, OptionLabels: alloyDBCPULabels(), Default: "2"}}}
	primary := console.Action{ID: "add-primary", Label: "Create primary instance", Fields: append([]console.Field{
		{Name: "instanceId", Label: "Instance ID", Type: "text", Required: true, Pattern: idPattern},
		{Name: "cpu", Label: "Machine", Type: "select", Options: alloyDBCPUs, OptionLabels: alloyDBCPULabels(), Default: "2"}},
		alloyDBPublicIPFields(nil, "")...)}
	if hasPrimary {
		primary.Unavailable = "The cluster has a primary instance."
	} else {
		readPool.Unavailable = "Create the cluster's primary instance first."
	}
	backup := console.Action{ID: "backup", Label: "Create backup", Fields: []console.Field{
		{Name: "backupId", Label: "Backup ID", Type: "text", Required: true, Pattern: idPattern},
		// Google's optional Description (backup/create-on-demand), and
		// the backup's labels (#2251).
		{Name: "description", Label: "Description", Type: "text", Help: "Optional: to help you identify this backup."},
		alloyDBLabelField(""), alloyDBEncryptionFields("cluster")[0], alloyDBEncryptionFields("cluster")[1]}}
	if !hasPrimary {
		backup.Unavailable = "A backup is taken of the cluster's primary instance, which it does not have."
	}
	restore := console.Action{ID: "restore-pitr", Label: "Restore to a point in time", Fields: []console.Field{
		{Name: "clusterId", Label: "New cluster ID", Type: "text", Required: true, Pattern: idPattern},
		{Name: "time", Label: "Restore point (RFC 3339, UTC)", Type: "text", Required: true, Default: time.Now().UTC().Format(time.RFC3339)},
		alloyDBEncryptionFields("cluster")[0], alloyDBEncryptionFields("cluster")[1]}}
	if c.GetContinuousBackupInfo().GetEarliestRestorableTime() == nil {
		restore.Unavailable = "Continuous backup and recovery has no restore point yet."
	}
	secondary := c.GetClusterType() == alloydbpb.Cluster_SECONDARY
	if secondary {
		primary.Label, primary.ID = "Create secondary instance", "add-secondary"
		primary.Unavailable = ""
		if hasPrimary {
			primary.Unavailable = "The cluster has a secondary instance."
		}
		backup.Unavailable = ""
	}
	sqlOrCSV := map[string]string{"SQL": "SQL", "CSV": "CSV"}
	importAction := console.Action{ID: "import", Label: "Import", Fields: []console.Field{
		{Name: "uri", Label: "Source", Type: "text", Required: true, Help: "A Cloud Storage file: gs://bucket/file. A .gz file is decompressed."},
		{Name: "format", Label: "File format", Type: "radio", Options: []string{"SQL", "CSV"}, OptionLabels: sqlOrCSV, Default: "SQL"},
		{Name: "database", Label: "Database", Type: "text", Help: "For SQL, optional: the file can name its own with \\connect."},
		{Name: "table", Label: "Table", Type: "text", ShowWhen: "format=CSV"},
		{Name: "columns", Label: "Columns", Type: "text", ShowWhen: "format=CSV", Help: "Optional, separated by commas: every column, in the table's order, by default."},
		{Name: "user", Label: "User", Type: "text", Help: "Optional: the database user the import runs as."}}}
	exportAction := console.Action{ID: "export", Label: "Export", Fields: []console.Field{
		{Name: "uri", Label: "Destination", Type: "text", Required: true, Help: "A Cloud Storage file: gs://bucket/file. A name ending in .gz is compressed."},
		{Name: "format", Label: "File format", Type: "radio", Options: []string{"SQL", "CSV"}, OptionLabels: sqlOrCSV, Default: "SQL"},
		{Name: "database", Label: "Database", Type: "text", Required: true},
		{Name: "query", Label: "SQL query", Type: "text", ShowWhen: "format=CSV", Help: "The SELECT query whose rows are exported."},
		{Name: "tables", Label: "Tables", Type: "text", ShowWhen: "format=SQL", Help: "Optional, separated by commas: every table by default."},
		{Name: "schemaOnly", Label: "Export schema only", Type: "checkbox", ShowWhen: "format=SQL"},
		{Name: "clean", Label: "Clean target objects (DROP before CREATE, IF EXISTS)", Type: "checkbox", ShowWhen: "format=SQL"}}}
	if !hasPrimary {
		importAction.Unavailable = "An import runs on the cluster's primary instance, which it does not have."
		exportAction.Unavailable = "An export runs on the cluster's primary instance, which it does not have."
	}
	if secondary {
		importAction.Unavailable = "A secondary cluster takes no writes: import into its primary cluster."
	}
	createSecondary := console.Action{ID: "create-secondary", Label: "Create secondary cluster", Fields: []console.Field{
		{Name: "clusterId", Label: "Secondary cluster ID", Type: "text", Required: true, Pattern: idPattern},
		{Name: "region", Label: "Region", Type: "select", Options: alloydb.Locations(), Default: "us-east1",
			Help: "Another region is recommended."},
		{Name: "instanceId", Label: "Secondary instance ID", Type: "text", Required: true, Pattern: idPattern}}}
	switch {
	case secondary:
		createSecondary.Unavailable = "This is a secondary cluster: create secondaries of its primary cluster."
	case !hasPrimary:
		createSecondary.Unavailable = "A secondary cluster replicates the primary instance, which this cluster does not have."
	}
	promote := console.Action{ID: "promote", Label: "Promote", Confirm: "Replication from the primary cluster stops: this cluster becomes a standalone primary cluster, and its secondary instance takes writes."}
	switchover := console.Action{ID: "switchover", Label: "Switchover", Confirm: "This cluster becomes the primary cluster, and the primary cluster its secondary. Stop writing to the primary first."}
	// Each is confirmed by the cluster's ID typed back, as Google's dialogs
	// ask.
	promote.ConfirmWord, switchover.ConfirmWord = lastSegment(c.GetName()), lastSegment(c.GetName())
	if !secondary {
		promote.Unavailable = "Only a secondary cluster is promoted."
		switchover.Unavailable = "Only a secondary cluster switches over."
	}
	return append([]console.Action{primary, readPool,
		{ID: "edit-instance", Label: "Edit instance", Fields: []console.Field{
			{Name: "instance", Label: "Instance", Type: "select", Required: true, Options: names},
			{Name: "cpu", Label: "Machine", Type: "select", Options: alloyDBCPUs, OptionLabels: alloyDBCPULabels(), Default: "2"},
			{Name: "nodes", Label: "Node count (read pool)", Type: "number", Default: "1",
				Help: "With autoscaling, the fewest nodes the autoscaler keeps."},
			// Read pool autoscaling (#2278), Google's Edit read pool's
			// Autoscaling.
			{Name: "autoscale", Label: "Enable autoscaling (read pool)", Type: "checkbox"},
			{Name: "maxNodes", Label: "Maximum nodes", Type: "number", ShowWhen: "autoscale=true", Help: "At most 20 across the cluster's read pools."},
			{Name: "cpuTarget", Label: "Target CPU utilization (%)", Type: "number", ShowWhen: "autoscale=true"},
			{Name: "connTarget", Label: "Target connections per node", Type: "number", ShowWhen: "autoscale=true"},
			{Name: "coolDown", Label: "Cool-down period (seconds)", Type: "number", ShowWhen: "autoscale=true", Default: "300"},
			{Name: "schedules", Label: "Schedules", Type: "text", ShowWhen: "autoscale=true",
				Help: "name|cron expression|duration seconds|minimum nodes|time zone, separated by semicolons."},
			{Name: "flags", Label: "Database flags", Type: "text", Help: "name=value pairs, separated by commas."},
			{Name: "pooling", Label: "Enable Managed Connection Pooling", Type: "checkbox",
				Help: "A pooler beside the instance, on port 6432; the connectors and the Auth Proxy are pooled too."},
			{Name: "poolFlags", Label: "Connection pooling flags", Type: "text", ShowWhen: "pooling=true",
				Help: "name=value pairs, separated by commas: pool_mode, max_pool_size, min_pool_size, max_client_connections, ..."},
			// The stats_users flag (#2386), gcloud's
			// --connection-pooling-stats-users: a list of its own, as its
			// commas would split the flags' pairs.
			{Name: "poolStatsUsers", Label: "Connection pooling stats users", Type: "text", ShowWhen: "pooling=true",
				Help: "Database users who may read the poolers' statistics console: the alloydb_mcp_stats_{pooler_id} databases on port 6432 (SHOW STATS, SHOW POOLS, SHOW CLIENTS), separated by commas. None by default."}}},
		importAction, exportAction, createSecondary, promote, switchover,
		{ID: "restart", Label: "Restart instance", Fields: []console.Field{{Name: "instance", Label: "Instance", Type: "select", Required: true, Options: names}}},
		{ID: "failover", Label: "Failover", Confirm: "The primary instance's standby becomes its active node.", Fields: []console.Field{
			{Name: "instance", Label: "Instance", Type: "select", Required: true, Options: names}}},
		{ID: "delete-instance", Label: "Delete instance", Destructive: true, Fields: []console.Field{
			{Name: "instance", Label: "Instance", Type: "select", Required: true, Options: names}}, Confirm: "The instance and its data are deleted."},
		backup, restore,
		{ID: "add-user", Label: "Add user account", Fields: []console.Field{
			{Name: "type", Label: "Authentication", Type: "radio", Options: []string{"ALLOYDB_BUILT_IN", "ALLOYDB_IAM_USER"}, Default: "ALLOYDB_BUILT_IN",
				OptionLabels: map[string]string{"ALLOYDB_BUILT_IN": "Built-in database authentication", "ALLOYDB_IAM_USER": "Cloud IAM"}},
			{Name: "user", Label: "User name", Type: "text", Required: true, Help: "For Cloud IAM, the principal's email address."},
			{Name: "password", Label: "Password", Type: "password", ShowWhen: "type=ALLOYDB_BUILT_IN"},
			{Name: "superuser", Label: "Grant alloydbsuperuser", Type: "checkbox"}}},
		{ID: "delete", Label: "Delete cluster", Destructive: true, Leaves: true, Confirm: "The cluster and all its instances are deleted. Its backups are kept."},
		alloyDBUpgradeAction(c, upgrading), alloyDBCancelUpgrade(upgrading), alloyDBMaintenanceAction(c),
	}, append(alloyDBDataProtectionActions(c), alloyDBInsightsActions(c, ins)...)...)
}

// alloyDBInsightsActions are Query insights' Edits, one an instance:
// each drawn at the top of its instance's Query insights tab, so Linked
// here, not a button beside the page's title.
func alloyDBInsightsActions(c *alloydbpb.Cluster, ins []*alloydbpb.Instance) []console.Action {
	out := make([]console.Action, 0, len(ins))
	for _, in := range ins {
		a := alloyDBEditInsightsAction(c, in)
		a.Linked = true
		out = append(out, a)
	}
	return out
}

func (p alloyDBProvider) ActAt(ctx context.Context, project string, path []string, action string, values map[string]string) error {
	if len(path) == 5 && path[1] == "active" {
		if action != "terminate-connection" {
			return fmt.Errorf("unknown action %q", action)
		}
		s, c, err := p.cluster(ctx, project, path[0])
		if err != nil {
			return err
		}
		return p.terminateConnection(ctx, s, c, path)
	}
	if len(path) < 1 || len(path) > 3 || len(path) == 3 && path[1] != "instances" {
		return fmt.Errorf("no cluster")
	}
	s, c, err := p.cluster(ctx, project, path[0])
	if err != nil {
		return err
	}
	if len(path) == 3 {
		if action != "edit" {
			return fmt.Errorf("unknown action %q", action)
		}
		return p.editInstanceRow(ctx, s, c, path[2], values)
	}
	if strings.HasPrefix(action, "edit-query-insights-") {
		if values == nil {
			values = map[string]string{}
		}
		values["instance"] = strings.TrimPrefix(action, "edit-query-insights-")
		return p.editQueryInsights(ctx, s, c, values)
	}
	if len(path) == 2 {
		return p.userActions(ctx, s, c, path[1], action, values)
	}
	inst := c.GetName() + "/instances/" + strings.TrimSpace(values["instance"])
	cpu, _ := strconv.Atoi(values["cpu"])
	nodes, _ := strconv.Atoi(values["nodes"])
	var op *longrunningpb.Operation
	switch action {
	case "add-primary":
		publicIP, err := alloyDBPublicIPConfig(values, nil)
		if err != nil {
			return err
		}
		op, err = s.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: c.GetName(), InstanceId: strings.TrimSpace(values["instanceId"]),
			Instance: &alloydbpb.Instance{InstanceType: alloydbpb.Instance_PRIMARY, MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: int32(cpu)},
				NetworkConfig: publicIP}})
		return err
	case "add-read-pool":
		_, err = s.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: c.GetName(), InstanceId: strings.TrimSpace(values["instanceId"]),
			Instance: &alloydbpb.Instance{InstanceType: alloydbpb.Instance_READ_POOL, MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: int32(cpu)},
				ReadPoolConfig: &alloydbpb.Instance_ReadPoolConfig{NodeCount: int32(nodes)}}})
		return err
	case "edit-instance":
		in, err := s.GetInstance(ctx, &alloydbpb.GetInstanceRequest{Name: inst})
		if err != nil {
			return err
		}
		next := &alloydbpb.Instance{Name: inst, MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: int32(cpu)}, DatabaseFlags: map[string]string{}}
		paths := []string{"machine_config.cpu_count", "database_flags"}
		for _, kv := range strings.Split(values["flags"], ",") {
			if k, v, ok := strings.Cut(strings.TrimSpace(kv), "="); ok {
				next.DatabaseFlags[strings.TrimSpace(k)] = strings.TrimSpace(v)
			}
		}
		if in.GetInstanceType() == alloydbpb.Instance_READ_POOL {
			next.ReadPoolConfig = &alloydbpb.Instance_ReadPoolConfig{NodeCount: int32(nodes)}
			paths = append(paths, "read_pool_config.node_count")
		}
		if in.GetInstanceType() != alloydbpb.Instance_SECONDARY {
			next.ConnectionPoolConfig = &alloydbpb.Instance_ConnectionPoolConfig{Enabled: values["pooling"] == "true" || values["pooling"] == "on",
				Flags: map[string]string{}}
			for _, kv := range strings.Split(values["poolFlags"], ",") {
				if k, v, ok := strings.Cut(strings.TrimSpace(kv), "="); ok {
					next.ConnectionPoolConfig.Flags[strings.TrimSpace(k)] = strings.TrimSpace(v)
				}
			}
			withPoolStatsUsers(next.ConnectionPoolConfig.Flags, values["poolStatsUsers"])
			paths = append(paths, "connection_pool_config")
		}
		if in.GetInstanceType() == alloydbpb.Instance_READ_POOL {
			// The autoscaling is checked against the node count it sets.
			if cfgErr := alloyDBConsoleAutoscalingCheck(values, int32(nodes)); cfgErr != nil {
				return cfgErr
			}
		}
		op, err = s.UpdateInstance(ctx, &alloydbpb.UpdateInstanceRequest{Instance: next, UpdateMask: &fieldmaskpb.FieldMask{Paths: paths}})
		if err != nil {
			return err
		}
		if err := alloyDBWait(ctx, s, op, 5*time.Second); err != nil {
			return err
		}
		if in.GetInstanceType() == alloydbpb.Instance_READ_POOL {
			return alloyDBConsoleAutoscaling(s, inst, values)
		}
		return nil
	case "add-secondary":
		op, err = s.CreateSecondaryInstance(ctx, &alloydbpb.CreateSecondaryInstanceRequest{Parent: c.GetName(), InstanceId: strings.TrimSpace(values["instanceId"]),
			Instance: &alloydbpb.Instance{InstanceType: alloydbpb.Instance_SECONDARY, MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: int32(cpu)}}})
		return err
	case "import":
		req := &alloydbpb.ImportClusterRequest{Name: c.GetName(), GcsUri: strings.TrimSpace(values["uri"]), Database: strings.TrimSpace(values["database"]),
			User: strings.TrimSpace(values["user"])}
		if values["format"] == "CSV" {
			req.ImportOptions = &alloydbpb.ImportClusterRequest_CsvImportOptions_{CsvImportOptions: &alloydbpb.ImportClusterRequest_CsvImportOptions{
				Table: strings.TrimSpace(values["table"]), Columns: consoleList(values["columns"])}}
		} else {
			req.ImportOptions = &alloydbpb.ImportClusterRequest_SqlImportOptions_{SqlImportOptions: &alloydbpb.ImportClusterRequest_SqlImportOptions{}}
		}
		op, err = s.ImportCluster(ctx, req)
		if err != nil {
			return err
		}
		return alloyDBWait(ctx, s, op, 2*time.Minute)
	case "export":
		req := &alloydbpb.ExportClusterRequest{Name: c.GetName(), Database: strings.TrimSpace(values["database"]),
			Destination: &alloydbpb.ExportClusterRequest_GcsDestination{GcsDestination: &alloydbpb.GcsDestination{Uri: strings.TrimSpace(values["uri"])}}}
		if values["format"] == "CSV" {
			req.ExportOptions = &alloydbpb.ExportClusterRequest_CsvExportOptions_{CsvExportOptions: &alloydbpb.ExportClusterRequest_CsvExportOptions{
				SelectQuery: values["query"]}}
		} else {
			on := func(k string) *bool { b := values[k] == "true" || values[k] == "on"; return &b }
			o := &alloydbpb.ExportClusterRequest_SqlExportOptions{Tables: consoleList(values["tables"]), SchemaOnly: on("schemaOnly"),
				CleanTargetObjects: on("clean"), IfExistTargetObjects: on("clean")}
			req.ExportOptions = &alloydbpb.ExportClusterRequest_SqlExportOptions_{SqlExportOptions: o}
		}
		op, err = s.ExportCluster(ctx, req)
		if err != nil {
			return err
		}
		return alloyDBWait(ctx, s, op, 2*time.Minute)
	case "create-secondary":
		loc := strings.Join(strings.Split(c.GetName(), "/")[:3], "/") + "/" + strings.TrimSpace(values["region"])
		sid := strings.TrimSpace(values["clusterId"])
		op, err = s.CreateSecondaryCluster(ctx, &alloydbpb.CreateSecondaryClusterRequest{Parent: loc, ClusterId: sid, Cluster: &alloydbpb.Cluster{
			NetworkConfig: c.GetNetworkConfig(), SecondaryConfig: &alloydbpb.Cluster_SecondaryConfig{PrimaryClusterName: c.GetName()}}})
		if err != nil {
			return err
		}
		if err := alloyDBWait(ctx, s, op, 30*time.Second); err != nil {
			return err
		}
		_, err = s.CreateSecondaryInstance(ctx, &alloydbpb.CreateSecondaryInstanceRequest{Parent: loc + "/clusters/" + sid,
			InstanceId: strings.TrimSpace(values["instanceId"]), Instance: &alloydbpb.Instance{}})
		return err
	case "promote":
		op, err = s.PromoteCluster(ctx, &alloydbpb.PromoteClusterRequest{Name: c.GetName()})
		if err != nil {
			return err
		}
		return alloyDBWait(ctx, s, op, 2*time.Minute)
	case "switchover":
		op, err = s.SwitchoverCluster(ctx, &alloydbpb.SwitchoverClusterRequest{Name: c.GetName()})
		if err != nil {
			return err
		}
		return alloyDBWait(ctx, s, op, 3*time.Minute)
	case "restart":
		op, err = s.RestartInstance(ctx, &alloydbpb.RestartInstanceRequest{Name: inst})
	case "failover":
		op, err = s.FailoverInstance(ctx, &alloydbpb.FailoverInstanceRequest{Name: inst})
	case "delete-instance":
		op, err = s.DeleteInstance(ctx, &alloydbpb.DeleteInstanceRequest{Name: inst})
	case "backup":
		loc := strings.Join(strings.Split(c.GetName(), "/")[:4], "/")
		labels, lerr := console.ParseMap(values["labels"])
		if lerr != nil {
			return fmt.Errorf("labels: %w", lerr)
		}
		if len(labels) == 0 {
			labels = nil
		}
		enc, eerr := alloyDBEncryptionConfig(values)
		if eerr != nil {
			return eerr
		}
		op, err = s.CreateBackup(ctx, &alloydbpb.CreateBackupRequest{Parent: loc, BackupId: strings.TrimSpace(values["backupId"]),
			Backup: &alloydbpb.Backup{ClusterName: c.GetName(), Description: strings.TrimSpace(values["description"]), Labels: labels,
				EncryptionConfig: enc}})
	case "restore-pitr":
		at, perr := time.Parse(time.RFC3339, strings.TrimSpace(values["time"]))
		if perr != nil {
			return fmt.Errorf("restore point: %v", perr)
		}
		loc := strings.Join(strings.Split(c.GetName(), "/")[:4], "/")
		enc, eerr := alloyDBEncryptionConfig(values)
		if eerr != nil {
			return eerr
		}
		_, err = s.RestoreCluster(ctx, &alloydbpb.RestoreClusterRequest{Parent: loc, ClusterId: strings.TrimSpace(values["clusterId"]),
			Cluster: &alloydbpb.Cluster{NetworkConfig: c.GetNetworkConfig(), EncryptionConfig: enc},
			Source:  &alloydbpb.RestoreClusterRequest_ContinuousBackupSource{ContinuousBackupSource: &alloydbpb.ContinuousBackupSource{Cluster: c.GetName(), PointInTime: timestamppb.New(at)}}})
		return err
	case "add-user":
		u := &alloydbpb.User{UserType: alloydbpb.User_UserType(alloydbpb.User_UserType_value[values["type"]])}
		if u.UserType != alloydbpb.User_ALLOYDB_IAM_USER {
			u.Password = values["password"]
		}
		if values["superuser"] == "true" || values["superuser"] == "on" {
			u.DatabaseRoles = []string{alloydb.SuperuserRole}
		}
		_, err = s.CreateUser(ctx, &alloydbpb.CreateUserRequest{Parent: c.GetName(), UserId: strings.TrimSpace(values["user"]), User: u})
		return err
	case "upgrade":
		return p.upgrade(ctx, s, c, values)
	case "cancel-upgrade":
		_, running := alloyDBUpgradeStatus(ctx, s, c.GetName())
		return alloyDBErrorOf(alloyDBCancelUpgrade(running).Unavailable)
	case "edit-continuous-backup":
		return p.editContinuousBackup(ctx, s, c, values)
	case "edit-automated-backup":
		return p.editAutomatedBackup(ctx, s, c, values)
	case "edit-maintenance":
		return p.editMaintenance(ctx, s, c, values)
	case "delete":
		op, err = s.DeleteCluster(ctx, &alloydbpb.DeleteClusterRequest{Name: c.GetName(), Force: true})
		if err != nil {
			return err
		}
		return alloyDBWait(ctx, s, op, 2*time.Minute)
	default:
		return fmt.Errorf("unknown action %q", action)
	}
	if err != nil {
		return err
	}
	return alloyDBWait(ctx, s, op, 3*time.Second)
}

// ---- Backups ----

type alloyDBBackupsProvider struct{ svc *alloyDBService }

func (alloyDBBackupsProvider) ID() string    { return "alloydb-backups" }
func (alloyDBBackupsProvider) Title() string { return "Backups" }

func (p alloyDBBackupsProvider) List(ctx context.Context, project string) (console.Listing, error) {
	s, err := alloyDBAPI(p.svc)
	if err != nil {
		return console.Listing{}, err
	}
	if project == "" {
		return console.Listing{Prompt: "AlloyDB lists a project's backups. Choose one in the toolbar."}, nil
	}
	l := alloyDBBackupListing(ctx, s, "projects/"+project+"/locations/-", "")
	for i := range l.Items {
		name := l.Items[i].Name
		var full string
		var backup *alloydbpb.Backup
		if resp, err := s.ListBackups(ctx, &alloydbpb.ListBackupsRequest{Parent: "projects/" + project + "/locations/-", PageSize: 1000}); err == nil {
			for _, b := range resp.GetBackups() {
				if lastSegment(b.GetName()) == name {
					full, backup = b.GetName(), b
				}
			}
		}
		l.Items[i].Name = full
		l.Items[i].Fields["Region"] = kmsLocation(full)
		l.Items[i].Actions = []console.Action{
			{ID: "restore", Label: "Restore", Fields: []console.Field{
				{Name: "clusterId", Label: "New cluster ID", Type: "text", Required: true, Pattern: `^[a-z]([a-z0-9\-]{0,61}[a-z0-9])?$`},
				{Name: "network", Label: "Network", Type: "text", Default: "default"},
				// "the Encryption key field appears in the detail panel
				// after you click Restore" (use-cmek, #2313).
				alloyDBEncryptionFields("backup")[0], alloyDBEncryptionFields("backup")[1]}},
			alloyDBEditBackupLabels(backup),
			{ID: "delete", Label: "Delete", Destructive: true, Confirm: "The backup is deleted."},
		}
	}
	l.Columns = append(l.Columns, "Region")
	return l, nil
}

// DetailActions and ActAt take a row's actions whose dialogs have fields
// (Restore, Edit labels, #2251): the console sends those addressed by
// path, the backup's name its one segment.
func (p alloyDBBackupsProvider) DetailActions(ctx context.Context, project string, path []string) []console.Action {
	if len(path) != 1 {
		return nil
	}
	l, err := p.List(ctx, project)
	if err != nil {
		return nil
	}
	for _, it := range l.Items {
		if it.Name == path[0] {
			return it.Actions
		}
	}
	return nil
}

func (p alloyDBBackupsProvider) ActAt(ctx context.Context, project string, path []string, action string, values map[string]string) error {
	if len(path) != 1 {
		return fmt.Errorf("no backup")
	}
	return p.Act(ctx, project, path[0], action, values)
}

func (p alloyDBBackupsProvider) Act(ctx context.Context, project, name, action string, values map[string]string) error {
	s, err := alloyDBAPI(p.svc)
	if err != nil {
		return err
	}
	if err := kmsOwned(project, name); err != nil {
		return err
	}
	switch action {
	case "restore":
		network := strings.TrimSpace(values["network"])
		if network != "" && !strings.HasPrefix(network, "projects/") {
			network = "projects/" + project + "/global/networks/" + network
		}
		loc := strings.Join(strings.Split(name, "/")[:4], "/")
		enc, eerr := alloyDBEncryptionConfig(values)
		if eerr != nil {
			return eerr
		}
		_, err = s.RestoreCluster(ctx, &alloydbpb.RestoreClusterRequest{Parent: loc, ClusterId: strings.TrimSpace(values["clusterId"]),
			Cluster: &alloydbpb.Cluster{NetworkConfig: &alloydbpb.Cluster_NetworkConfig{Network: network}, EncryptionConfig: enc},
			Source:  &alloydbpb.RestoreClusterRequest_BackupSource{BackupSource: &alloydbpb.BackupSource{BackupName: name}}})
		return err
	case "edit-labels":
		return alloyDBUpdateBackupLabels(ctx, s, name, values)
	case "delete":
		op, err := s.DeleteBackup(ctx, &alloydbpb.DeleteBackupRequest{Name: name})
		if err != nil {
			return err
		}
		return alloyDBWait(ctx, s, op, 5*time.Second)
	}
	return fmt.Errorf("unknown action %q", action)
}

// ---- reset ----

type alloyDBResetter struct{ svc *alloyDBService }

func (r *alloyDBResetter) Name() string { return "alloydb" }

func (r *alloyDBResetter) Reset(ctx context.Context) error { return r.ResetProject(ctx, "") }

func (r *alloyDBResetter) ResetProject(ctx context.Context, project string) error {
	api := r.svc.API()
	if api == nil {
		return errors.New(alloyDBNotStarted)
	}
	return api.ResetProject(ctx, project)
}

// consoleList is a comma-separated field's items, trimmed, without empty
// ones.
func consoleList(v string) []string {
	var out []string
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// alloyDBConsoleAutoscaling sets read pool inst's autoscaling from the
// Edit instance form (#2278): off removes it, the pool back to its node
// count.
func alloyDBConsoleAutoscaling(s *alloydb.Server, inst string, values map[string]string) error {
	cfg := alloyDBConsoleAutoscalingConfig(values)
	if cfg == nil && s.AutoScaling(inst) == nil {
		return nil
	}
	return s.SetAutoScaling(inst, cfg)
}

// alloyDBConsoleAutoscalingCheck refuses the form's autoscaling for a pool
// of nodes before anything changes.
func alloyDBConsoleAutoscalingCheck(values map[string]string, nodes int32) error {
	return alloyDBConsoleAutoscalingConfig(values).Check(nodes)
}

// alloyDBConsoleAutoscalingConfig is the form's autoscaling, nil when off.
func alloyDBConsoleAutoscalingConfig(values map[string]string) *alloydb.AutoScalingConfig {
	if values["autoscale"] != "true" && values["autoscale"] != "on" {
		return nil
	}
	num := func(k string) int64 {
		n, _ := strconv.ParseInt(strings.TrimSpace(values[k]), 10, 64)
		return n
	}
	coolDown := int64(-1)
	if strings.TrimSpace(values["coolDown"]) != "" {
		coolDown = num("coolDown")
	}
	cfg := &alloydb.AutoScalingConfig{Policy: alloydb.NewAutoScalingPolicy(true, num("maxNodes"), float64(num("cpuTarget"))/100, num("connTarget"), coolDown)}
	for _, sc := range strings.Split(values["schedules"], ";") {
		if strings.TrimSpace(sc) == "" {
			continue
		}
		f := strings.Split(sc, "|")
		for len(f) < 5 {
			f = append(f, "")
		}
		d, _ := strconv.ParseInt(strings.TrimSpace(f[2]), 10, 64)
		m, _ := strconv.ParseInt(strings.TrimSpace(f[3]), 10, 64)
		cfg.Schedules = append(cfg.Schedules, alloydb.NewAutoScalingSchedule(strings.TrimSpace(f[0]), strings.TrimSpace(f[1]), d, m, strings.TrimSpace(f[4])))
	}
	return cfg
}
