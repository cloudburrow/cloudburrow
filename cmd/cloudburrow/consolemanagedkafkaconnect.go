package main

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	mkpb "cloud.google.com/go/managedkafka/apiv1/managedkafkapb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/managedkafka"
)

// The console's Connect clusters page (#2358 round 2), Google's: a
// project's Connect clusters in every region (status, region, primary
// Kafka cluster, vCPUs, memory); Create with Google's fields (name,
// region, primary cluster, vCPUs, memory, subnet, labels); a Connect
// cluster's page with its Configurations and Connectors tabs, and Create
// connector, Edit and Delete. A connector's page (its state and
// configurations) offers Pause, Resume, Stop, Restart, Edit and Delete.
// Console names are REGION/CONNECT_CLUSTER; a connector is
// REGION/CONNECT_CLUSTER/connectors/CONNECTOR.

type managedKafkaConnectProvider struct{ svc *managedKafkaService }

func (managedKafkaConnectProvider) ID() string    { return "managedkafka-connect" }
func (managedKafkaConnectProvider) Title() string { return "Connect clusters" }

func managedKafkaConnectName(project, name string) (string, error) {
	loc, id, ok := strings.Cut(name, "/")
	if !ok || loc == "" || id == "" || strings.Contains(id, "/") {
		return "", fmt.Errorf("no such Connect cluster: %s", name)
	}
	return "projects/" + project + "/locations/" + loc + "/connectClusters/" + id, nil
}

func (p managedKafkaConnectProvider) connect() (mkpb.ManagedKafkaConnectServer, *managedkafka.Server, error) {
	s, err := managedKafkaAPI(p.svc)
	if err != nil {
		return nil, nil, err
	}
	return s.Connect(), s, nil
}

func (p managedKafkaConnectProvider) List(ctx context.Context, project string) (console.Listing, error) {
	c, _, err := p.connect()
	if err != nil {
		return console.Listing{}, err
	}
	l := console.Listing{Columns: []string{"Status", "Region", "Kafka cluster", "vCPUs", "Memory", "Labels", "Created"},
		NameColumn: "Name", Noun: "Connect clusters", AlwaysStatus: true}
	if project == "" {
		l.Prompt = "Managed Kafka Connect lists Connect clusters per project. Choose one in the toolbar."
		return l, nil
	}
	resp, err := c.ListConnectClusters(ctx, &mkpb.ListConnectClustersRequest{Parent: "projects/" + project + "/locations/-", PageSize: 1000})
	if err != nil {
		return console.Listing{Unavailable: consoleErr(err)}, nil
	}
	for _, cc := range resp.GetConnectClusters() {
		parts := strings.Split(cc.GetName(), "/")
		st := managedKafkaState(cc.GetState().String())
		l.Items = append(l.Items, console.Resource{Name: parts[3] + "/" + parts[5], Status: st, Fields: map[string]string{
			"Status": st, "Region": parts[3], "Kafka cluster": lastSegment(cc.GetKafkaCluster()),
			"vCPUs": strconv.FormatInt(cc.GetCapacityConfig().GetVcpuCount(), 10), "Memory": managedKafkaGiB(cc.GetCapacityConfig().GetMemoryBytes()),
			"Labels": kmsOrDash(labelsText(cc.GetLabels())), "Created": kmsTime(cc.GetCreateTime())}})
	}
	l.Total = len(l.Items)
	l.RowsOpenable = true
	return l, nil
}

// CreateForm is Google's Create Connect cluster page, in its order.
func (managedKafkaConnectProvider) CreateForm() (string, []console.Field) {
	return "Create Connect cluster", []console.Field{
		{Name: "connectClusterId", Label: "Connect cluster name", Type: "text", Required: true, Pattern: `^[a-z]([a-z0-9\-]{0,61}[a-z0-9])?$`,
			Help: "1 to 63 lowercase letters, digits and hyphens. It cannot be changed later."},
		{Name: "region", Label: "Region", Type: "text", Required: true, Default: "us-central1", Section: "Location"},
		{Name: "kafkaCluster", Label: "Primary Kafka cluster", Type: "text", Required: true, Section: "Primary Kafka cluster",
			Help: "A Managed Service for Apache Kafka cluster's name in this project and region, or projects/PROJECT/locations/REGION/clusters/CLUSTER. The workers keep their state in it, and a MirrorMaker 2 connector's target must be it."},
		{Name: "vcpus", Label: "vCPUs", Type: "number", Required: true, Default: "3", Section: "Capacity configuration", Help: "At least 3."},
		{Name: "memoryGib", Label: "Memory (GiB)", Type: "number", Required: true, Default: "3", Section: "Capacity configuration",
			Help: "At least 3 GiB, and 1 to 8 GiB per vCPU."},
		{Name: "subnet", Label: "Primary subnet", Type: "text", Required: true, Default: "default", Section: "Network configuration",
			Help: "A subnetwork in the Connect cluster's region: projects/PROJECT/regions/REGION/subnetworks/SUBNET, or its name in this project and region."},
		{Name: "secrets", Label: "Secrets to load", Type: "text", Section: "Secrets",
			Help: "Comma-separated Secret Manager versions, projects/PROJECT/secrets/SECRET/versions/VERSION, mounted at /var/secrets/PROJECT-SECRET-VERSION."},
		{Name: "labels", Label: "Labels", Type: "map", Section: "Labels"},
	}
}

func (managedKafkaConnectProvider) CreateTitle() string  { return "Create Connect cluster" }
func (managedKafkaConnectProvider) CreateSubmit() string { return "Create" }
func (managedKafkaConnectProvider) CreateLayout() string { return console.CreateLayoutPage }
func (managedKafkaConnectProvider) CreateOnPage() bool   { return true }

func managedKafkaCapacity(values map[string]string) (*mkpb.CapacityConfig, error) {
	vcpus, err := strconv.ParseInt(strings.TrimSpace(values["vcpus"]), 10, 64)
	if err != nil {
		return nil, fmt.Errorf("vCPUs %q is not a number", values["vcpus"])
	}
	gib, err := strconv.ParseFloat(strings.TrimSpace(values["memoryGib"]), 64)
	if err != nil {
		return nil, fmt.Errorf("memory %q is not a number of GiB", values["memoryGib"])
	}
	return &mkpb.CapacityConfig{VcpuCount: vcpus, MemoryBytes: int64(gib * (1 << 30))}, nil
}

func managedKafkaSecretPaths(v string) []string {
	var out []string
	for _, s := range strings.Split(v, ",") {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// Create starts the Connect cluster's creation.
func (p managedKafkaConnectProvider) Create(ctx context.Context, project string, values map[string]string) (string, error) {
	c, _, err := p.connect()
	if err != nil {
		return "", err
	}
	if project == "" {
		return "", errors.New("choose a project before creating a Connect cluster")
	}
	region, id := strings.TrimSpace(values["region"]), strings.TrimSpace(values["connectClusterId"])
	capacity, err := managedKafkaCapacity(values)
	if err != nil {
		return "", err
	}
	labels, err := console.ParseMap(values["labels"])
	if err != nil {
		return "", err
	}
	kc := strings.TrimSpace(values["kafkaCluster"])
	if !strings.Contains(kc, "/") {
		kc = "projects/" + project + "/locations/" + region + "/clusters/" + kc
	}
	subnet := strings.TrimSpace(values["subnet"])
	if !strings.Contains(subnet, "/") {
		subnet = "projects/" + project + "/regions/" + region + "/subnetworks/" + subnet
	}
	cc := &mkpb.ConnectCluster{KafkaCluster: kc, CapacityConfig: capacity, Labels: labels,
		PlatformConfig: &mkpb.ConnectCluster_GcpConfig{GcpConfig: &mkpb.ConnectGcpConfig{
			AccessConfig: &mkpb.ConnectAccessConfig{NetworkConfigs: []*mkpb.ConnectNetworkConfig{{PrimarySubnet: subnet}}},
			SecretPaths:  managedKafkaSecretPaths(values["secrets"])}}}
	if _, err := c.CreateConnectCluster(ctx, &mkpb.CreateConnectClusterRequest{Parent: "projects/" + project + "/locations/" + region,
		ConnectClusterId: id, ConnectCluster: cc}); err != nil {
		return "", err
	}
	return region + "/" + id, nil
}

// Detail is a Connect cluster's page, [CC], or a connector's,
// [CC, "connectors", ID].
func (p managedKafkaConnectProvider) Detail(ctx context.Context, project string, path []string) (console.Detail, error) {
	c, s, err := p.connect()
	if err != nil {
		return console.Detail{}, err
	}
	if len(path) == 3 && path[1] == "connectors" {
		return p.connectorDetail(ctx, c, project, path)
	}
	if len(path) != 1 {
		return console.DeeperThan(1, path), nil
	}
	name, err := managedKafkaConnectName(project, path[0])
	if err != nil {
		return console.Detail{Unavailable: err.Error()}, nil
	}
	cc, err := c.GetConnectCluster(ctx, &mkpb.GetConnectClusterRequest{Name: name})
	if err != nil {
		return console.Detail{Unavailable: "cannot read the Connect cluster: " + consoleErr(err)}, nil
	}
	st := managedKafkaState(cc.GetState().String())
	status := st
	if serving, startErr, ok := s.ConnectInfo(name); ok {
		if startErr != "" {
			status += ": " + startErr
		} else if cc.GetState() == mkpb.ConnectCluster_ACTIVE && !serving {
			status += " (workers starting)"
		}
	}
	var subnets []string
	for _, n := range cc.GetGcpConfig().GetAccessConfig().GetNetworkConfigs() {
		subnets = append(subnets, n.GetPrimarySubnet())
	}
	cfg := console.Listing{Columns: []string{"Value"}, NameColumn: "Worker configuration", Noun: "configurations"}
	keys := make([]string, 0, len(cc.GetConfig()))
	for k := range cc.GetConfig() {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		cfg.Items = append(cfg.Items, console.Resource{Name: k, Fields: map[string]string{"Value": cc.GetConfig()[k]}})
	}
	cfg.Total = len(cfg.Items)
	groups := []console.PropertyGroup{
		{Heading: "Connect cluster", Properties: []console.Property{{Label: "Name", Value: lastSegment(name)},
			{Label: "Status", Value: status}, {Label: "Region", Value: strings.Split(name, "/")[3]},
			{Label: "Primary Kafka cluster", Value: cc.GetKafkaCluster()},
			{Label: "Created", Value: kmsTime(cc.GetCreateTime())}, {Label: "Updated", Value: kmsTime(cc.GetUpdateTime())},
			{Label: "Labels", Value: kmsOrDash(labelsText(cc.GetLabels()))}}},
		{Heading: "Capacity", Properties: []console.Property{{Label: "vCPUs", Value: strconv.FormatInt(cc.GetCapacityConfig().GetVcpuCount(), 10)},
			{Label: "Memory", Value: managedKafkaGiB(cc.GetCapacityConfig().GetMemoryBytes())}}},
		{Heading: "Networking", Properties: []console.Property{{Label: "Subnets", Value: kmsOrDash(strings.Join(subnets, ", "))}}},
		{Heading: "Secrets", Properties: []console.Property{{Label: "Secrets", Value: kmsOrDash(strings.Join(cc.GetGcpConfig().GetSecretPaths(), ", "))}}},
	}
	conns := console.Listing{Columns: []string{"State", "Connector class"}, NameColumn: "Connector", Noun: "connectors", AlwaysStatus: true}
	if cc.GetState() == mkpb.ConnectCluster_ACTIVE {
		if resp, err := c.ListConnectors(ctx, &mkpb.ListConnectorsRequest{Parent: name, PageSize: 1000}); err != nil {
			conns.Unavailable = consoleErr(err)
		} else {
			for _, k := range resp.GetConnectors() {
				id := lastSegment(k.GetName())
				st := managedKafkaState(k.GetState().String())
				conns.Items = append(conns.Items, console.Resource{Name: id, Status: st, Opens: []string{path[0], "connectors", id},
					Fields: map[string]string{"State": st, "Connector class": k.GetConfigs()["connector.class"]}})
			}
		}
	} else {
		conns.Prompt = "Connectors are listed once the Connect cluster is Active."
	}
	conns.Total = len(conns.Items)
	return console.Detail{Summary: []console.Property{{Label: "Status", Value: st}},
		Sections: []console.Section{
			{ID: "configurations", Label: "Configurations", Kind: console.KindProperties, Groups: groups},
			{ID: "workerConfig", Label: "Worker configurations", Listing: cfg},
			{ID: "connectors", Label: "Connectors", Listing: conns}}}, nil
}

func (p managedKafkaConnectProvider) connectorDetail(ctx context.Context, c mkpb.ManagedKafkaConnectServer, project string, path []string) (console.Detail, error) {
	name, err := managedKafkaConnectName(project, path[0])
	if err != nil {
		return console.Detail{Unavailable: err.Error()}, nil
	}
	k, err := c.GetConnector(ctx, &mkpb.GetConnectorRequest{Name: name + "/connectors/" + path[2]})
	if err != nil {
		return console.Detail{Unavailable: "cannot read the connector: " + consoleErr(err)}, nil
	}
	st := managedKafkaState(k.GetState().String())
	cfg := console.Listing{Columns: []string{"Value"}, NameColumn: "Configuration", Noun: "configurations"}
	keys := make([]string, 0, len(k.GetConfigs()))
	for key := range k.GetConfigs() {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		cfg.Items = append(cfg.Items, console.Resource{Name: key, Fields: map[string]string{"Value": k.GetConfigs()[key]}})
	}
	cfg.Total = len(cfg.Items)
	policy := "—"
	if rp := k.GetTaskRestartPolicy(); rp != nil {
		policy = fmt.Sprintf("minimum backoff %s, maximum backoff %s", rp.GetMinimumBackoff().AsDuration(), rp.GetMaximumBackoff().AsDuration())
	}
	return console.Detail{Summary: []console.Property{{Label: "State", Value: st}},
		Sections: []console.Section{
			{ID: "overview", Label: "Overview", Kind: console.KindProperties, Groups: []console.PropertyGroup{{Heading: "Connector", Properties: []console.Property{
				{Label: "Connector name", Value: path[2]}, {Label: "Connect cluster", Value: lastSegment(name)}, {Label: "State", Value: st},
				{Label: "Connector class", Value: k.GetConfigs()["connector.class"]}, {Label: "Task restart policy", Value: policy}}}}},
			{ID: "configurations", Label: "Configurations", Listing: cfg}}}, nil
}

func (p managedKafkaConnectProvider) DetailActions(ctx context.Context, project string, path []string) []console.Action {
	c, _, err := p.connect()
	if err != nil {
		return nil
	}
	name, err := managedKafkaConnectName(project, path[0])
	if err != nil {
		return nil
	}
	if len(path) == 3 && path[1] == "connectors" {
		k, err := c.GetConnector(ctx, &mkpb.GetConnectorRequest{Name: name + "/connectors/" + path[2]})
		if err != nil {
			return nil
		}
		return []console.Action{
			{ID: "pause", Label: "Pause"}, {ID: "resume", Label: "Resume"}, {ID: "stop", Label: "Stop"}, {ID: "restart", Label: "Restart"},
			{ID: "edit", Label: "Edit", Title: "Edit connector", Submit: "Save", Fields: []console.Field{
				{Name: "configs", Label: "Configurations", Type: "map", Required: true, Default: console.FormatMap(k.GetConfigs()),
					Help: "The connector's configurations, replaced as a whole; connector.class cannot change."}}},
			{ID: "delete", Label: "Delete", Destructive: true, Leaves: true, ConfirmWord: path[2], Confirm: "The connector is deleted from the workers."},
		}
	}
	if len(path) != 1 {
		return nil
	}
	cc, err := c.GetConnectCluster(ctx, &mkpb.GetConnectClusterRequest{Name: name})
	if err != nil {
		return nil
	}
	busy := ""
	if cc.GetState() != mkpb.ConnectCluster_ACTIVE {
		busy = "The Connect cluster is " + managedKafkaState(cc.GetState().String()) + "."
	}
	return []console.Action{
		{ID: "connector", Label: "Create connector", Title: "Create a connector", Submit: "Create", Unavailable: busy, Fields: []console.Field{
			{Name: "connectorId", Label: "Connector name", Type: "text", Required: true, Pattern: `^[a-z]([a-z0-9\-]{0,61}[a-z0-9])?$`},
			{Name: "class", Label: "Connector plugin", Type: "select", Required: true, Default: "com.google.pubsub.kafka.source.CloudPubSubSourceConnector",
				Options: []string{"com.google.pubsub.kafka.source.CloudPubSubSourceConnector", "com.google.pubsub.kafka.sink.CloudPubSubSinkConnector",
					"io.aiven.kafka.connect.gcs.GcsSinkConnector", "com.wepay.kafka.connect.bigquery.BigQuerySinkConnector",
					"org.apache.kafka.connect.mirror.MirrorSourceConnector", "org.apache.kafka.connect.mirror.MirrorCheckpointConnector",
					"org.apache.kafka.connect.mirror.MirrorHeartbeatConnector", "io.debezium.connector.postgresql.PostgresConnector"},
				OptionLabels: map[string]string{"com.google.pubsub.kafka.source.CloudPubSubSourceConnector": "Pub/Sub Source",
					"com.google.pubsub.kafka.sink.CloudPubSubSinkConnector": "Pub/Sub Sink", "io.aiven.kafka.connect.gcs.GcsSinkConnector": "Cloud Storage Sink",
					"com.wepay.kafka.connect.bigquery.BigQuerySinkConnector":    "BigQuery Sink",
					"org.apache.kafka.connect.mirror.MirrorSourceConnector":     "MirrorMaker 2.0 Source",
					"org.apache.kafka.connect.mirror.MirrorCheckpointConnector": "MirrorMaker 2.0 Checkpoint",
					"org.apache.kafka.connect.mirror.MirrorHeartbeatConnector":  "MirrorMaker 2.0 Heartbeat",
					"io.debezium.connector.postgresql.PostgresConnector":        "PostgreSQL Source (Cloud SQL or generic)"}},
			{Name: "configs", Label: "Configurations", Type: "map", Required: true,
				Help: "The plugin's configurations, such as cps.project, cps.subscription and kafka.topic for Pub/Sub Source, or driver.cloudSqlInstance, driver.enableIamAuth, database.dbname and topic.prefix for the Cloud SQL for PostgreSQL Source."}}},
		{ID: "edit", Label: "Edit", Title: "Edit Connect cluster", Submit: "Save", Page: true, Unavailable: busy, Fields: []console.Field{
			{Name: "vcpus", Label: "vCPUs", Type: "number", Required: true, Default: strconv.FormatInt(cc.GetCapacityConfig().GetVcpuCount(), 10)},
			{Name: "memoryGib", Label: "Memory (GiB)", Type: "number", Required: true,
				Default: strconv.FormatFloat(float64(cc.GetCapacityConfig().GetMemoryBytes())/(1<<30), 'f', -1, 64)},
			{Name: "labels", Label: "Labels", Type: "map", Default: console.FormatMap(cc.GetLabels())}}},
		{ID: "delete", Label: "Delete", Destructive: true, Leaves: true, ConfirmWord: lastSegment(name), Unavailable: busy,
			Confirm: "The Connect cluster, its connectors and workers are deleted."},
	}
}

func (p managedKafkaConnectProvider) ActAt(ctx context.Context, project string, path []string, action string, values map[string]string) error {
	c, s, err := p.connect()
	if err != nil {
		return err
	}
	if len(path) == 0 {
		return errors.New("no Connect cluster")
	}
	name, err := managedKafkaConnectName(project, path[0])
	if err != nil {
		return err
	}
	if len(path) == 3 && path[1] == "connectors" {
		kn := name + "/connectors/" + path[2]
		switch action {
		case "pause":
			_, err = c.PauseConnector(ctx, &mkpb.PauseConnectorRequest{Name: kn})
		case "resume":
			_, err = c.ResumeConnector(ctx, &mkpb.ResumeConnectorRequest{Name: kn})
		case "stop":
			_, err = c.StopConnector(ctx, &mkpb.StopConnectorRequest{Name: kn})
		case "restart":
			_, err = c.RestartConnector(ctx, &mkpb.RestartConnectorRequest{Name: kn})
		case "edit":
			cfg, perr := console.ParseMap(values["configs"])
			if perr != nil {
				return perr
			}
			_, err = c.UpdateConnector(ctx, &mkpb.UpdateConnectorRequest{Connector: &mkpb.Connector{Name: kn, Configs: cfg},
				UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"configs"}}})
		case "delete":
			_, err = c.DeleteConnector(ctx, &mkpb.DeleteConnectorRequest{Name: kn})
		default:
			return fmt.Errorf("unknown action %q", action)
		}
		return err
	}
	switch action {
	case "connector":
		cfg, err := console.ParseMap(values["configs"])
		if err != nil {
			return err
		}
		if cfg == nil {
			cfg = map[string]string{}
		}
		cfg["connector.class"] = values["class"]
		_, err = c.CreateConnector(ctx, &mkpb.CreateConnectorRequest{Parent: name, ConnectorId: strings.TrimSpace(values["connectorId"]),
			Connector: &mkpb.Connector{Configs: cfg}})
		return err
	case "edit":
		capacity, err := managedKafkaCapacity(values)
		if err != nil {
			return err
		}
		labels, err := console.ParseMap(values["labels"])
		if err != nil {
			return err
		}
		op, err := c.UpdateConnectCluster(ctx, &mkpb.UpdateConnectClusterRequest{ConnectCluster: &mkpb.ConnectCluster{Name: name, CapacityConfig: capacity, Labels: labels},
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"capacity_config", "labels"}}})
		if err != nil {
			return err
		}
		s.WaitDone(ctx, op.GetName())
		return nil
	case "delete":
		_, err := c.DeleteConnectCluster(ctx, &mkpb.DeleteConnectClusterRequest{Name: name})
		return err
	}
	return fmt.Errorf("unknown action %q", action)
}
