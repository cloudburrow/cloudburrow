package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"

	mkpb "cloud.google.com/go/managedkafka/apiv1/managedkafkapb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/managedkafka"
)

// The console's Managed Service for Apache Kafka pages (#2358), Google's
// menu in its order: Clusters, Connect clusters (consolemanagedkafkaconnect.go).
// Clusters: a project's clusters in every region (status, region, vCPUs,
// memory, labels); Create with Google's fields (cluster name, region,
// vCPUs, memory, subnets, rebalancing, labels); a cluster's page with its
// Configurations (the bootstrap address, the brokers), Topics and
// Consumer groups tabs, an ACLs tab (round 2: each resource pattern's
// entries, Create ACL, and on an ACL's page Add entry, Remove entry and
// Delete), and Edit, Create topic and Delete. A topic's page
// (partitions, replication factor, configurations) offers Edit and Delete;
// a consumer group's (its offsets by topic and partition) Delete. Console
// names are REGION/CLUSTER; a topic is REGION/CLUSTER/topics/TOPIC.

const managedKafkaNotStarted = "Managed Service for Apache Kafka has not started"

func managedKafkaAPI(svc *managedKafkaService) (*managedkafka.Server, error) {
	if s := svc.API(); s != nil {
		return s, nil
	}
	return nil, errors.New(managedKafkaNotStarted)
}

func managedKafkaClusterName(project, name string) (string, error) {
	loc, id, ok := strings.Cut(name, "/")
	if !ok || loc == "" || id == "" || strings.Contains(id, "/") {
		return "", fmt.Errorf("no such cluster: %s", name)
	}
	return "projects/" + project + "/locations/" + loc + "/clusters/" + id, nil
}

func managedKafkaState(s string) string {
	switch s {
	case "", "STATE_UNSPECIFIED":
		return "—"
	}
	return strings.ToUpper(s[:1]) + strings.ToLower(s[1:])
}

func managedKafkaGiB(b int64) string {
	return strconv.FormatFloat(float64(b)/(1<<30), 'f', -1, 64) + " GiB"
}

// managedKafkaProvider is the Clusters page.
type managedKafkaProvider struct{ svc *managedKafkaService }

func (managedKafkaProvider) ID() string    { return "managedkafka" }
func (managedKafkaProvider) Title() string { return "Clusters" }

func (p managedKafkaProvider) List(ctx context.Context, project string) (console.Listing, error) {
	s, err := managedKafkaAPI(p.svc)
	if err != nil {
		return console.Listing{}, err
	}
	l := console.Listing{Columns: []string{"Status", "Region", "vCPUs", "Memory", "Rebalancing", "Labels", "Created"},
		NameColumn: "Name", Noun: "clusters", AlwaysStatus: true}
	if project == "" {
		l.Prompt = "Managed Service for Apache Kafka lists clusters per project. Choose one in the toolbar."
		return l, nil
	}
	resp, err := s.ListClusters(ctx, &mkpb.ListClustersRequest{Parent: "projects/" + project + "/locations/-", PageSize: 1000})
	if err != nil {
		return console.Listing{Unavailable: consoleErr(err)}, nil
	}
	for _, c := range resp.GetClusters() {
		p := strings.Split(c.GetName(), "/")
		st := managedKafkaState(c.GetState().String())
		l.Items = append(l.Items, console.Resource{Name: p[3] + "/" + p[5], Status: st, Fields: map[string]string{
			"Status": st, "Region": p[3], "vCPUs": strconv.FormatInt(c.GetCapacityConfig().GetVcpuCount(), 10),
			"Memory":      managedKafkaGiB(c.GetCapacityConfig().GetMemoryBytes()),
			"Rebalancing": managedKafkaRebalance(c.GetRebalanceConfig().GetMode()),
			"Labels":      kmsOrDash(labelsText(c.GetLabels())), "Created": kmsTime(c.GetCreateTime())}})
	}
	l.Total = len(l.Items)
	l.RowsOpenable = true
	return l, nil
}

// managedKafkaEncryption is the cluster's Encryption: Google-managed, or
// its Cloud KMS key, the version its brokers last wrapped their data key
// with, and whether the key can be used now.
func managedKafkaEncryption(s *managedkafka.Server, c *mkpb.Cluster) []console.Property {
	key := c.GetGcpConfig().GetKmsKey()
	if key == "" {
		return []console.Property{{Label: "Encryption", Value: "Google-managed"}}
	}
	state := "Usable"
	if s.KeyBlocked(c.GetName()) {
		state = "Cannot be used: publishing and delivery fail until the key's primary version is enabled and the service agent may use it"
	}
	return []console.Property{{Label: "Encryption", Value: "Customer-managed (Cloud KMS)"}, {Label: "Key", Value: key},
		{Label: "Key version in use", Value: kmsOrDash(s.KeyVersion(c.GetName()))}, {Label: "Key status", Value: state}}
}

func managedKafkaRebalance(m mkpb.RebalanceConfig_Mode) string {
	if m == mkpb.RebalanceConfig_AUTO_REBALANCE_ON_SCALE_UP {
		return "Auto rebalance on scale up"
	}
	return "No rebalance"
}

// CreateForm is Google's Create Kafka cluster page, in its order.
func (managedKafkaProvider) CreateForm() (string, []console.Field) {
	fields := []console.Field{
		{Name: "clusterId", Label: "Cluster name", Type: "text", Required: true, Pattern: `^[a-z]([a-z0-9\-]{0,61}[a-z0-9])?$`,
			Help: "1 to 63 lowercase letters, digits and hyphens, starting with a letter and ending with a letter or digit. It cannot be changed later."},
		{Name: "region", Label: "Region", Type: "text", Required: true, Default: "us-central1", Section: "Location",
			Help: "The brokers are spread over three zones of the region."},
		{Name: "vcpus", Label: "vCPUs", Type: "number", Required: true, Default: "3", Pattern: `^[0-9]{1,4}$`, Section: "Capacity configuration",
			Help: "At least 3."},
		{Name: "memoryGib", Label: "Memory (GiB)", Type: "number", Required: true, Default: "3", Pattern: `^[0-9]{1,5}$`, Section: "Capacity configuration",
			Help: "At least 3 GiB, and 1 to 8 GiB per vCPU."},
		managedKafkaDiskField(0, "Capacity configuration"),
		{Name: "subnets", Label: "Subnets", Type: "text", Required: true, Default: "default", Section: "Network configuration",
			Help: "Comma-separated subnetworks in the cluster's region, at most one per VPC network, 10 at most: projects/PROJECT/regions/REGION/subnetworks/SUBNET, or a subnetwork's name in this project and region."},
	}
	fields = append(fields, managedKafkaPublicFields(nil, "Network configuration")...)
	fields = append(fields,
		console.Field{Name: "rebalance", Label: "Rebalancing", Type: "radio", Default: "NO_REBALANCE", Section: "Rebalancing",
			Options:      []string{"NO_REBALANCE", "AUTO_REBALANCE_ON_SCALE_UP"},
			OptionLabels: map[string]string{"NO_REBALANCE": "No rebalance", "AUTO_REBALANCE_ON_SCALE_UP": "Auto rebalance on scale up"}},
		console.Field{Name: "labels", Label: "Labels", Type: "map", Section: "Labels"})
	fields = append(fields, managedKafkaMTLSFields(nil, "Optional mTLS configuration")...)
	return "Create cluster", append(fields, managedKafkaEncryptionFields()...)
}

// managedKafkaDiskField is the brokers' custom disk (#2358 round 4),
// gcloud's --broker-disk: empty for Google's default.
func managedKafkaDiskField(gib int64, section string) console.Field {
	def := ""
	if gib > 0 {
		def = strconv.FormatInt(gib, 10)
	}
	return console.Field{Name: "brokerDiskGib", Label: "Broker disk size (GiB)", Type: "number", Default: def, Pattern: `^[0-9]{0,5}$`, Section: section,
		Help: "Optional: each broker's disk, at least 100 GiB for each of its vCPUs and at most 32768 GiB. Empty, each broker has 100 GiB a vCPU. Once set, it cannot be lowered or removed."}
}

// managedKafkaPublicFields are the public cluster's settings (#2358 round
// 4): gcloud's --public-cluster and --allowed-source-ip-ranges.
func managedKafkaPublicFields(ranges []string, section string) []console.Field {
	on := ""
	if ranges != nil {
		on = "true"
	}
	return []console.Field{
		{Name: "publicCluster", Label: "Enable public access", Type: "checkbox", Default: on, Section: section,
			Help: "Clients outside the VPC network connect from the allowed source IP ranges."},
		{Name: "allowedRanges", Label: "Allowed source IP ranges", Type: "text", Default: strings.Join(ranges, ","), Section: section, ShowWhen: "publicCluster=true",
			Help: "Comma-separated IPv4 ranges in CIDR notation, each /16 to /32 and publicly routable, such as 203.0.113.0/24,198.51.100.0/24. At most 500."},
	}
}

// managedKafkaPublicAndDisk sets the public and disk fields' values on c,
// and is the update mask paths they make: none when disk is empty.
func managedKafkaPublicAndDisk(c *mkpb.Cluster, values map[string]string) ([]string, error) {
	paths := []string{"gcp_config.access_config.public_cluster_config"}
	if values["publicCluster"] == "true" {
		var ranges []string
		for _, r := range strings.Split(values["allowedRanges"], ",") {
			if r = strings.TrimSpace(r); r != "" {
				ranges = append(ranges, r)
			}
		}
		if len(ranges) == 0 {
			return nil, errors.New("a public cluster needs at least one allowed source IP range")
		}
		if err := managedkafka.SetPublicCluster(c.GetGcpConfig().GetAccessConfig(), ranges); err != nil {
			return nil, err
		}
	}
	if d := strings.TrimSpace(values["brokerDiskGib"]); d != "" {
		gib, err := strconv.ParseInt(d, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("broker disk size %q is not a number of GiB", d)
		}
		if err := managedkafka.SetBrokerDisk(c, gib); err != nil {
			return nil, err
		}
		paths = append(paths, "broker_capacity_config.disk_size_gib")
	}
	return paths, nil
}

// managedKafkaEncryptionFields are Create Kafka cluster's Encryption
// section (#2358 round 3): Google-managed, or a Cloud KMS key of the
// cluster's region, which cannot be changed later.
func managedKafkaEncryptionFields() []console.Field {
	return []console.Field{
		{Name: "encryption", Label: "Encryption", Type: "radio", Default: "GOOGLE", Section: "Encryption",
			Options:      []string{"GOOGLE", "CMEK"},
			OptionLabels: map[string]string{"GOOGLE": "Google-managed encryption key", "CMEK": "Cloud KMS key"}},
		{Name: "kmsKey", Label: "Select a customer-managed key", Type: "text", Section: "Encryption", ShowWhen: "encryption=CMEK",
			Pattern: `^projects/[^\/]+/locations/[^\/]+/keyRings/[^\/]+/cryptoKeys/[^\/]+$`,
			Help:    "projects/PROJECT/locations/REGION/keyRings/RING/cryptoKeys/KEY, in the cluster's region. The service agent service-PROJECT_NUMBER@gcp-sa-managedkafka.iam.gserviceaccount.com needs Cloud KMS CryptoKey Encrypter/Decrypter on it."},
	}
}

// managedKafkaMTLSFields are the mTLS configuration (#2358 round 3): up
// to 10 Certificate Authority Service CA pools, "Add CA Pool", and the
// SSL principal mapping rules, as Google's create and edit pages ask.
func managedKafkaMTLSFields(tc *mkpb.TlsConfig, section string) []console.Field {
	var rows []map[string]string
	for _, c := range tc.GetTrustConfig().GetCasConfigs() {
		rows = append(rows, map[string]string{"caPool": c.GetCaPool()})
	}
	pools := ""
	if len(rows) > 0 {
		b, _ := json.Marshal(rows)
		pools = string(b)
	}
	return []console.Field{
		{Name: "caPools", Label: "CA pools", Type: console.GroupFieldType, Section: section, AddLabel: "Add CA Pool", Default: pools,
			Group: []console.Field{{Name: "caPool", Label: "CA pool", Type: "text", Required: true,
				Pattern: `^projects/[^\/]+/locations/[^\/]+/caPools/[^\/]+$`, Help: "projects/PROJECT_ID/locations/LOCATION/caPools/POOL_ID"}},
			Help: "Up to 10 Certificate Authority Service CA pools whose certificates clients authenticate with, at port 9192."},
		{Name: "mappingRules", Label: "SSL principal mapping rules", Type: "text", Section: section, Default: tc.GetSslPrincipalMappingRules(),
			Help: "Kafka's ssl.principal.mapping.rules, such as RULE:^.*[Cc][Nn]=([a-zA-Z0-9.-]*).*$/$1/L,DEFAULT. Setting or changing them restarts the brokers one at a time."},
	}
}

// managedKafkaTLS reads the mTLS fields; nil when both are empty.
func managedKafkaTLS(values map[string]string) (*mkpb.TlsConfig, error) {
	rows, err := console.ParseGroup(values["caPools"])
	if err != nil {
		return nil, err
	}
	tc := &mkpb.TlsConfig{SslPrincipalMappingRules: strings.TrimSpace(values["mappingRules"])}
	for _, r := range rows {
		if p := strings.TrimSpace(r["caPool"]); p != "" {
			if tc.TrustConfig == nil {
				tc.TrustConfig = &mkpb.TrustConfig{}
			}
			tc.TrustConfig.CasConfigs = append(tc.TrustConfig.CasConfigs, &mkpb.TrustConfig_CertificateAuthorityServiceConfig{CaPool: p})
		}
	}
	if tc.TrustConfig == nil && tc.SslPrincipalMappingRules == "" {
		return nil, nil
	}
	return tc, nil
}

// CreateTitle is Google's page title.
func (managedKafkaProvider) CreateTitle() string { return "Create Kafka cluster" }

// CreateSubmit is the page's button.
func (managedKafkaProvider) CreateSubmit() string { return "Create" }

// CreateLayout is one page, as Google's.
func (managedKafkaProvider) CreateLayout() string { return console.CreateLayoutPage }

// CreateOnPage gives the form its page.
func (managedKafkaProvider) CreateOnPage() bool { return true }

// Create starts the cluster's creation: the list shows it Creating until
// its brokers serve, as Google's does.
func (p managedKafkaProvider) Create(ctx context.Context, project string, values map[string]string) (string, error) {
	s, err := managedKafkaAPI(p.svc)
	if err != nil {
		return "", err
	}
	if project == "" {
		return "", errors.New("choose a project before creating a cluster")
	}
	region, id := strings.TrimSpace(values["region"]), strings.TrimSpace(values["clusterId"])
	vcpus, err := strconv.ParseInt(strings.TrimSpace(values["vcpus"]), 10, 64)
	if err != nil {
		return "", fmt.Errorf("vCPUs %q is not a number", values["vcpus"])
	}
	gib, err := strconv.ParseFloat(strings.TrimSpace(values["memoryGib"]), 64)
	if err != nil {
		return "", fmt.Errorf("memory %q is not a number of GiB", values["memoryGib"])
	}
	labels, err := console.ParseMap(values["labels"])
	if err != nil {
		return "", err
	}
	var subnets []*mkpb.NetworkConfig
	for _, sn := range strings.Split(values["subnets"], ",") {
		if sn = strings.TrimSpace(sn); sn == "" {
			continue
		}
		if !strings.Contains(sn, "/") {
			sn = "projects/" + project + "/regions/" + region + "/subnetworks/" + sn
		}
		subnets = append(subnets, &mkpb.NetworkConfig{Subnet: sn})
	}
	tc, err := managedKafkaTLS(values)
	if err != nil {
		return "", err
	}
	key := ""
	if values["encryption"] == "CMEK" {
		if key = strings.TrimSpace(values["kmsKey"]); key == "" {
			return "", errors.New("select a customer-managed key, or choose Google-managed encryption")
		}
	}
	c := &mkpb.Cluster{Labels: labels, TlsConfig: tc,
		CapacityConfig:  &mkpb.CapacityConfig{VcpuCount: vcpus, MemoryBytes: int64(gib * (1 << 30))},
		RebalanceConfig: &mkpb.RebalanceConfig{Mode: mkpb.RebalanceConfig_Mode(mkpb.RebalanceConfig_Mode_value[values["rebalance"]])},
		PlatformConfig:  &mkpb.Cluster_GcpConfig{GcpConfig: &mkpb.GcpConfig{KmsKey: key, AccessConfig: &mkpb.AccessConfig{NetworkConfigs: subnets}}}}
	if _, err := managedKafkaPublicAndDisk(c, values); err != nil {
		return "", err
	}
	if _, err := s.CreateCluster(ctx, &mkpb.CreateClusterRequest{Parent: "projects/" + project + "/locations/" + region, ClusterId: id, Cluster: c}); err != nil {
		return "", err
	}
	return region + "/" + id, nil
}

func (p managedKafkaProvider) cluster(ctx context.Context, project, name string) (*managedkafka.Server, *mkpb.Cluster, error) {
	s, err := managedKafkaAPI(p.svc)
	if err != nil {
		return nil, nil, err
	}
	rn, err := managedKafkaClusterName(project, name)
	if err != nil {
		return nil, nil, err
	}
	c, err := s.GetCluster(ctx, &mkpb.GetClusterRequest{Name: rn})
	return s, c, err
}

// Detail is a cluster's page, [CLUSTER], or one of its topics' or
// consumer groups' pages, [CLUSTER, "topics"|"consumerGroups", ID].
func (p managedKafkaProvider) Detail(ctx context.Context, project string, path []string) (console.Detail, error) {
	if len(path) == 3 {
		return p.childDetail(ctx, project, path)
	}
	if len(path) != 1 {
		return console.DeeperThan(1, path), nil
	}
	s, c, err := p.cluster(ctx, project, path[0])
	if err != nil {
		return console.Detail{Unavailable: "cannot read the cluster: " + consoleErr(err)}, nil
	}
	info, _ := s.Info(c.GetName())
	ranges, customDisk, disk := s.PublicAndDisk(c.GetName())
	public := "Off"
	if ranges != nil {
		public = "On: " + strings.Join(ranges, ", ") + " (external address " + managedkafka.External + ")"
	}
	diskText := strconv.FormatInt(disk, 10) + " GiB a broker"
	if customDisk == 0 {
		diskText += " (default: 100 GiB a vCPU)"
	}
	st := managedKafkaState(c.GetState().String())
	bootstrap := managedkafka.BootstrapHost(c.GetName()) + ":" + strconv.Itoa(p.brokerPort())
	var subnets, pools []string
	for _, n := range c.GetGcpConfig().GetAccessConfig().GetNetworkConfigs() {
		subnets = append(subnets, n.GetSubnet())
	}
	for _, cp := range c.GetTlsConfig().GetTrustConfig().GetCasConfigs() {
		pools = append(pools, cp.GetCaPool())
	}
	brokers := console.Listing{Columns: []string{"Node ID", "Rack"}, NameColumn: "Broker", Noun: "brokers"}
	for i, rack := range info.Racks {
		brokers.Items = append(brokers.Items, console.Resource{Name: strconv.Itoa(i), Fields: map[string]string{"Node ID": strconv.Itoa(i), "Rack": rack}})
	}
	brokers.Total = len(brokers.Items)
	status := st
	if info.Error != "" {
		status += ": " + info.Error
	} else if c.GetState() == mkpb.Cluster_ACTIVE && !info.Serving {
		status += " (brokers starting)"
	}
	groups := []console.PropertyGroup{
		{Heading: "Cluster", Properties: []console.Property{{Label: "Name", Value: lastSegment(c.GetName())},
			{Label: "Status", Value: status}, {Label: "Region", Value: strings.Split(c.GetName(), "/")[3]},
			{Label: "Kafka version", Value: kmsOrDash(info.KafkaVersion)},
			{Label: "Created", Value: kmsTime(c.GetCreateTime())}, {Label: "Updated", Value: kmsTime(c.GetUpdateTime())},
			{Label: "Labels", Value: kmsOrDash(labelsText(c.GetLabels()))}}},
		{Heading: "Capacity", Properties: []console.Property{{Label: "vCPUs", Value: strconv.FormatInt(c.GetCapacityConfig().GetVcpuCount(), 10)},
			{Label: "Memory", Value: managedKafkaGiB(c.GetCapacityConfig().GetMemoryBytes())},
			{Label: "Rebalancing", Value: managedKafkaRebalance(c.GetRebalanceConfig().GetMode())},
			{Label: "Broker disk", Value: diskText}}},
		{Heading: "Networking", Properties: []console.Property{{Label: "Bootstrap URL", Value: bootstrap},
			{Label: "Subnets", Value: kmsOrDash(strings.Join(subnets, ", "))},
			{Label: "Public access", Value: public},
			{Label: "Authentication", Value: "SASL_SSL: OAUTHBEARER (Google's GcpLoginCallbackHandler) or PLAIN with an access token; the certificate is the instance's CA's (CLOUDBURROW_MANAGEDKAFKA_CA_FILE)"}}},
		{Heading: "Encryption", Properties: managedKafkaEncryption(s, c)},
		{Heading: "mTLS configuration", Properties: []console.Property{
			{Label: "CA pools", Value: kmsOrDash(strings.Join(pools, ", "))},
			{Label: "SSL principal mapping rules", Value: kmsOrDash(c.GetTlsConfig().GetSslPrincipalMappingRules())},
			{Label: "mTLS bootstrap URL", Value: managedkafka.BootstrapHost(c.GetName()) + ":" + strconv.Itoa(managedkafka.MTLSPort)}}},
	}
	sections := []console.Section{
		{ID: "configurations", Label: "Configurations", Kind: console.KindProperties, Groups: groups},
		{ID: "brokers", Label: "Brokers", Listing: brokers},
	}
	topics := console.Listing{Columns: []string{"Partitions", "Replication factor"}, NameColumn: "Topic name", Noun: "topics"}
	cgs := console.Listing{Columns: []string{"Topics"}, NameColumn: "Consumer group ID", Noun: "consumer groups"}
	if c.GetState() == mkpb.Cluster_ACTIVE && info.Serving {
		if resp, err := s.ListTopics(ctx, &mkpb.ListTopicsRequest{Parent: c.GetName()}); err != nil {
			topics.Unavailable = consoleErr(err)
		} else {
			for _, t := range resp.GetTopics() {
				id := lastSegment(t.GetName())
				topics.Items = append(topics.Items, console.Resource{Name: id, Opens: []string{path[0], "topics", id}, Fields: map[string]string{
					"Partitions": strconv.Itoa(int(t.GetPartitionCount())), "Replication factor": strconv.Itoa(int(t.GetReplicationFactor()))}})
			}
		}
		if resp, err := s.ListConsumerGroups(ctx, &mkpb.ListConsumerGroupsRequest{Parent: c.GetName()}); err != nil {
			cgs.Unavailable = consoleErr(err)
		} else {
			for _, g := range resp.GetConsumerGroups() {
				id := lastSegment(g.GetName())
				var ts []string
				for t := range g.GetTopics() {
					ts = append(ts, lastSegment(t))
				}
				sort.Strings(ts)
				cgs.Items = append(cgs.Items, console.Resource{Name: id, Opens: []string{path[0], "consumerGroups", id},
					Fields: map[string]string{"Topics": kmsOrDash(strings.Join(ts, ", "))}})
			}
		}
	} else {
		topics.Prompt = "Topics are listed once the cluster is Active."
		cgs.Prompt = "Consumer groups are listed once the cluster is Active."
	}
	acls := console.Listing{Columns: []string{"Resource type", "Resource name", "Pattern type", "Entries"}, NameColumn: "ACL", Noun: "ACLs"}
	if c.GetState() == mkpb.Cluster_ACTIVE && info.Serving {
		if resp, err := s.ListAcls(ctx, &mkpb.ListAclsRequest{Parent: c.GetName(), PageSize: 1000}); err != nil {
			acls.Unavailable = consoleErr(err)
		} else {
			for _, a := range resp.GetAcls() {
				id := strings.TrimPrefix(a.GetName(), c.GetName()+"/acls/")
				acls.Items = append(acls.Items, console.Resource{Name: id, Opens: []string{path[0], "acls", id}, Fields: map[string]string{
					"Resource type": a.GetResourceType(), "Resource name": a.GetResourceName(), "Pattern type": a.GetPatternType(),
					"Entries": strconv.Itoa(len(a.GetAclEntries()))}})
			}
		}
	} else {
		acls.Prompt = "ACLs are listed once the cluster is Active."
	}
	topics.Total, cgs.Total, acls.Total = len(topics.Items), len(cgs.Items), len(acls.Items)
	sections = append(sections, console.Section{ID: "topics", Label: "Topics", Listing: topics},
		console.Section{ID: "consumerGroups", Label: "Consumer groups", Listing: cgs},
		console.Section{ID: "acls", Label: "ACLs", Listing: acls})
	return console.Detail{Summary: []console.Property{{Label: "Status", Value: st}, {Label: "Bootstrap URL", Value: bootstrap}},
		Sections: sections}, nil
}

// brokerPort is the front's port, the bootstrap address's.
func (p managedKafkaProvider) brokerPort() int {
	if a := p.svc.BrokersAddr(); a != "" {
		if _, port, err := net.SplitHostPort(a); err == nil {
			if n, err := strconv.Atoi(port); err == nil {
				return n
			}
		}
	}
	return managedkafka.SASLPort
}

func (p managedKafkaProvider) childDetail(ctx context.Context, project string, path []string) (console.Detail, error) {
	s, err := managedKafkaAPI(p.svc)
	if err != nil {
		return console.Detail{}, err
	}
	cn, err := managedKafkaClusterName(project, path[0])
	if err != nil {
		return console.Detail{Unavailable: err.Error()}, nil
	}
	switch path[1] {
	case "topics":
		t, err := s.GetTopic(ctx, &mkpb.GetTopicRequest{Name: cn + "/topics/" + path[2]})
		if err != nil {
			return console.Detail{Unavailable: "cannot read the topic: " + consoleErr(err)}, nil
		}
		cfg := console.Listing{Columns: []string{"Value"}, NameColumn: "Configuration", Noun: "configurations"}
		keys := make([]string, 0, len(t.GetConfigs()))
		for k := range t.GetConfigs() {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			cfg.Items = append(cfg.Items, console.Resource{Name: k, Fields: map[string]string{"Value": t.GetConfigs()[k]}})
		}
		cfg.Total = len(cfg.Items)
		return console.Detail{Summary: []console.Property{{Label: "Partitions", Value: strconv.Itoa(int(t.GetPartitionCount()))}},
			Sections: []console.Section{
				{ID: "overview", Label: "Overview", Kind: console.KindProperties, Groups: []console.PropertyGroup{{Heading: "Topic", Properties: []console.Property{
					{Label: "Topic name", Value: path[2]}, {Label: "Cluster", Value: lastSegment(cn)},
					{Label: "Partitions", Value: strconv.Itoa(int(t.GetPartitionCount()))},
					{Label: "Replication factor", Value: strconv.Itoa(int(t.GetReplicationFactor()))}}}}},
				{ID: "configurations", Label: "Configurations", Listing: cfg}}}, nil
	case "consumerGroups":
		g, err := s.GetConsumerGroup(ctx, &mkpb.GetConsumerGroupRequest{Name: cn + "/consumerGroups/" + path[2]})
		if err != nil {
			return console.Detail{Unavailable: "cannot read the consumer group: " + consoleErr(err)}, nil
		}
		offsets := console.Listing{Columns: []string{"Topic", "Partition", "Offset", "Metadata"}, NameColumn: "Topic partition", Noun: "partitions"}
		var topics []string
		for t := range g.GetTopics() {
			topics = append(topics, t)
		}
		sort.Strings(topics)
		for _, t := range topics {
			parts := g.GetTopics()[t].GetPartitions()
			ids := make([]int, 0, len(parts))
			for id := range parts {
				ids = append(ids, int(id))
			}
			sort.Ints(ids)
			for _, id := range ids {
				m := parts[int32(id)]
				offsets.Items = append(offsets.Items, console.Resource{Name: lastSegment(t) + "-" + strconv.Itoa(id), Fields: map[string]string{
					"Topic": lastSegment(t), "Partition": strconv.Itoa(id), "Offset": strconv.FormatInt(m.GetOffset(), 10), "Metadata": kmsOrDash(m.GetMetadata())}})
			}
		}
		offsets.Total = len(offsets.Items)
		return console.Detail{Sections: []console.Section{{ID: "offsets", Label: "Offsets", Listing: offsets}}}, nil
	case "acls":
		a, err := s.GetAcl(ctx, &mkpb.GetAclRequest{Name: cn + "/acls/" + path[2]})
		if err != nil {
			return console.Detail{Unavailable: "cannot read the ACL: " + consoleErr(err)}, nil
		}
		entries := console.Listing{Columns: []string{"Principal", "Permission", "Operation", "Host"}, NameColumn: "Entry", Noun: "entries"}
		for i, e := range a.GetAclEntries() {
			entries.Items = append(entries.Items, console.Resource{Name: strconv.Itoa(i + 1), Fields: map[string]string{
				"Principal": e.GetPrincipal(), "Permission": e.GetPermissionType(), "Operation": e.GetOperation(), "Host": e.GetHost()}})
		}
		entries.Total = len(entries.Items)
		return console.Detail{Summary: []console.Property{{Label: "Resource type", Value: a.GetResourceType()}},
			Sections: []console.Section{
				{ID: "overview", Label: "Overview", Kind: console.KindProperties, Groups: []console.PropertyGroup{{Heading: "ACL", Properties: []console.Property{
					{Label: "ACL path", Value: path[2]}, {Label: "Cluster", Value: lastSegment(cn)},
					{Label: "Resource type", Value: a.GetResourceType()}, {Label: "Resource name", Value: a.GetResourceName()},
					{Label: "Pattern type", Value: a.GetPatternType()}, {Label: "Etag", Value: a.GetEtag()}}}}},
				{ID: "entries", Label: "ACL entries", Listing: entries}}}, nil
	}
	return console.DeeperThan(1, path), nil
}

func (p managedKafkaProvider) DetailActions(ctx context.Context, project string, path []string) []console.Action {
	if len(path) == 3 {
		del := console.Action{ID: "delete", Label: "Delete", Destructive: true, Leaves: true, ConfirmWord: path[2]}
		switch path[1] {
		case "topics":
			s, err := managedKafkaAPI(p.svc)
			if err != nil {
				return nil
			}
			cn, _ := managedKafkaClusterName(project, path[0])
			t, err := s.GetTopic(ctx, &mkpb.GetTopicRequest{Name: cn + "/topics/" + path[2]})
			if err != nil {
				return nil
			}
			del.Confirm = "The topic and its messages are deleted."
			return []console.Action{{ID: "edit", Label: "Edit", Title: "Edit topic", Submit: "Save", Fields: []console.Field{
				{Name: "partitions", Label: "Partition count", Type: "number", Required: true, Default: strconv.Itoa(int(t.GetPartitionCount())),
					Help: "Partitions can be added, not removed."},
				{Name: "configs", Label: "Configurations", Type: "map", Default: console.FormatMap(t.GetConfigs()),
					Help: "Kafka topic configurations, such as cleanup.policy or retention.ms; one left out returns to the cluster's default."}}}, del}
		case "acls":
			del.ConfirmWord = ""
			del.Confirm = "Every entry of the ACL is deleted: its resources fall back to every authenticated principal unless another ACL matches them."
			return []console.Action{
				{ID: "add-entry", Label: "Add entry", Title: "Add an ACL entry", Submit: "Add", Fields: managedKafkaEntryFields()},
				{ID: "remove-entry", Label: "Remove entry", Title: "Remove an ACL entry", Submit: "Remove", Fields: managedKafkaEntryFields()},
				del}
		case "consumerGroups":
			del.Confirm = "The consumer group's committed offsets are deleted. A group with active members cannot be deleted."
			return []console.Action{{ID: "offset", Label: "Set offset", Title: "Set a partition's committed offset", Submit: "Save", Fields: []console.Field{
				{Name: "topic", Label: "Topic", Type: "text", Required: true},
				{Name: "partition", Label: "Partition", Type: "number", Required: true, Default: "0"},
				{Name: "offset", Label: "Offset", Type: "number", Required: true, Default: "0",
					Help: "The group's next read of the partition starts here. A group with active members cannot be changed."}}}, del}
		}
		return nil
	}
	if len(path) != 1 {
		return nil
	}
	s, c, err := p.cluster(ctx, project, path[0])
	if err != nil {
		return nil
	}
	busy := ""
	if c.GetState() != mkpb.Cluster_ACTIVE {
		busy = "The cluster is " + managedKafkaState(c.GetState().String()) + "."
	}
	ranges, customDisk, _ := s.PublicAndDisk(c.GetName())
	return []console.Action{
		{ID: "edit", Label: "Edit", Title: "Edit cluster", Submit: "Save", Page: true, Unavailable: busy, Fields: append([]console.Field{
			{Name: "vcpus", Label: "vCPUs", Type: "number", Required: true, Default: strconv.FormatInt(c.GetCapacityConfig().GetVcpuCount(), 10)},
			{Name: "memoryGib", Label: "Memory (GiB)", Type: "number", Required: true,
				Default: strconv.FormatFloat(float64(c.GetCapacityConfig().GetMemoryBytes())/(1<<30), 'f', -1, 64)},
			{Name: "rebalance", Label: "Rebalancing", Type: "radio", Default: c.GetRebalanceConfig().GetMode().String(),
				Options:      []string{"NO_REBALANCE", "AUTO_REBALANCE_ON_SCALE_UP"},
				OptionLabels: map[string]string{"NO_REBALANCE": "No rebalance", "AUTO_REBALANCE_ON_SCALE_UP": "Auto rebalance on scale up"}},
			{Name: "labels", Label: "Labels", Type: "map", Default: console.FormatMap(c.GetLabels())},
			managedKafkaDiskField(customDisk, "")},
			append(managedKafkaPublicFields(ranges, ""), managedKafkaMTLSFields(c.GetTlsConfig(), "mTLS configuration")...)...)},
		{ID: "topic", Label: "Create topic", Title: "Create a topic", Submit: "Create", Unavailable: busy, Fields: []console.Field{
			{Name: "topicId", Label: "Topic name", Type: "text", Required: true, Pattern: `^[a-zA-Z0-9._\-]{1,249}$`},
			{Name: "partitions", Label: "Partition count", Type: "number", Required: true, Default: "3"},
			{Name: "replication", Label: "Replication factor", Type: "number", Required: true, Default: "3",
				Help: "At most the cluster's three brokers."},
			{Name: "configs", Label: "Configurations", Type: "map"}}},
		{ID: "acl", Label: "Create ACL", Title: "Create an ACL", Submit: "Create", Unavailable: busy, Fields: append([]console.Field{
			{Name: "aclId", Label: "ACL path", Type: "text", Required: true, Default: "allTopics",
				Help: "The resource pattern: cluster, topic/NAME, topicPrefixed/PREFIX, consumerGroup/NAME, consumerGroupPrefixed/PREFIX, transactionalId/NAME, transactionalIdPrefixed/PREFIX, allTopics, allConsumerGroups or allTransactionalIds."}},
			managedKafkaEntryFields()...)},
		{ID: "delete", Label: "Delete", Destructive: true, Leaves: true, ConfirmWord: lastSegment(c.GetName()), Unavailable: busy,
			Confirm: "The cluster, its brokers, topics and messages are deleted."},
	}
}

// managedKafkaEntryFields are an ACL entry's, as Google's console asks.
func managedKafkaEntryFields() []console.Field {
	ops := []string{"ALL", "READ", "WRITE", "CREATE", "DELETE", "ALTER", "DESCRIBE", "CLUSTER_ACTION", "DESCRIBE_CONFIGS", "ALTER_CONFIGS", "IDEMPOTENT_WRITE"}
	return []console.Field{
		{Name: "principal", Label: "Principal", Type: "text", Required: true, Default: "User:",
			Help: "User: and a Google Cloud account, such as User:client@PROJECT.iam.gserviceaccount.com, or User:* for every authenticated principal."},
		{Name: "permission", Label: "Permission", Type: "radio", Default: "ALLOW", Options: []string{"ALLOW", "DENY"},
			OptionLabels: map[string]string{"ALLOW": "Allow", "DENY": "Deny"}},
		{Name: "operation", Label: "Operation", Type: "select", Default: "ALL", Options: ops},
	}
}

func managedKafkaEntry(values map[string]string) *mkpb.AclEntry {
	return &mkpb.AclEntry{Principal: strings.TrimSpace(values["principal"]), PermissionType: values["permission"],
		Operation: values["operation"], Host: "*"}
}

func (p managedKafkaProvider) ActAt(ctx context.Context, project string, path []string, action string, values map[string]string) error {
	s, err := managedKafkaAPI(p.svc)
	if err != nil {
		return err
	}
	if len(path) == 0 {
		return errors.New("no cluster")
	}
	cn, err := managedKafkaClusterName(project, path[0])
	if err != nil {
		return err
	}
	if len(path) == 3 {
		switch path[1] + "/" + action {
		case "topics/edit":
			n, err := strconv.Atoi(strings.TrimSpace(values["partitions"]))
			if err != nil {
				return fmt.Errorf("partition count %q is not a number", values["partitions"])
			}
			cfg, err := console.ParseMap(values["configs"])
			if err != nil {
				return err
			}
			_, err = s.UpdateTopic(ctx, &mkpb.UpdateTopicRequest{Topic: &mkpb.Topic{Name: cn + "/topics/" + path[2], PartitionCount: int32(n), Configs: cfg},
				UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"partition_count", "configs"}}})
			return err
		case "topics/delete":
			_, err := s.DeleteTopic(ctx, &mkpb.DeleteTopicRequest{Name: cn + "/topics/" + path[2]})
			return err
		case "consumerGroups/offset":
			part, err := strconv.ParseInt(strings.TrimSpace(values["partition"]), 10, 32)
			if err != nil {
				return fmt.Errorf("partition %q is not a number", values["partition"])
			}
			off, err := strconv.ParseInt(strings.TrimSpace(values["offset"]), 10, 64)
			if err != nil {
				return fmt.Errorf("offset %q is not a number", values["offset"])
			}
			topic := strings.TrimSpace(values["topic"])
			_, err = s.UpdateConsumerGroup(ctx, &mkpb.UpdateConsumerGroupRequest{
				ConsumerGroup: &mkpb.ConsumerGroup{Name: cn + "/consumerGroups/" + path[2], Topics: map[string]*mkpb.ConsumerTopicMetadata{
					cn + "/topics/" + topic: {Partitions: map[int32]*mkpb.ConsumerPartitionMetadata{int32(part): {Offset: off}}}}},
				UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"topics"}}})
			return err
		case "consumerGroups/delete":
			_, err := s.DeleteConsumerGroup(ctx, &mkpb.DeleteConsumerGroupRequest{Name: cn + "/consumerGroups/" + path[2]})
			return err
		case "acls/add-entry":
			_, err := s.AddAclEntry(ctx, &mkpb.AddAclEntryRequest{Acl: cn + "/acls/" + path[2], AclEntry: managedKafkaEntry(values)})
			return err
		case "acls/remove-entry":
			_, err := s.RemoveAclEntry(ctx, &mkpb.RemoveAclEntryRequest{Acl: cn + "/acls/" + path[2], AclEntry: managedKafkaEntry(values)})
			return err
		case "acls/delete":
			_, err := s.DeleteAcl(ctx, &mkpb.DeleteAclRequest{Name: cn + "/acls/" + path[2]})
			return err
		}
		return fmt.Errorf("unknown action %q", action)
	}
	switch action {
	case "edit":
		vcpus, err := strconv.ParseInt(strings.TrimSpace(values["vcpus"]), 10, 64)
		if err != nil {
			return fmt.Errorf("vCPUs %q is not a number", values["vcpus"])
		}
		gib, err := strconv.ParseFloat(strings.TrimSpace(values["memoryGib"]), 64)
		if err != nil {
			return fmt.Errorf("memory %q is not a number of GiB", values["memoryGib"])
		}
		labels, err := console.ParseMap(values["labels"])
		if err != nil {
			return err
		}
		tc, err := managedKafkaTLS(values)
		if err != nil {
			return err
		}
		c := &mkpb.Cluster{Name: cn, Labels: labels, TlsConfig: tc,
			CapacityConfig:  &mkpb.CapacityConfig{VcpuCount: vcpus, MemoryBytes: int64(gib * (1 << 30))},
			RebalanceConfig: &mkpb.RebalanceConfig{Mode: mkpb.RebalanceConfig_Mode(mkpb.RebalanceConfig_Mode_value[values["rebalance"]])},
			PlatformConfig:  &mkpb.Cluster_GcpConfig{GcpConfig: &mkpb.GcpConfig{AccessConfig: &mkpb.AccessConfig{}}}}
		more, err := managedKafkaPublicAndDisk(c, values)
		if err != nil {
			return err
		}
		op, err := s.UpdateCluster(ctx, &mkpb.UpdateClusterRequest{Cluster: c,
			UpdateMask: &fieldmaskpb.FieldMask{Paths: append([]string{"capacity_config", "rebalance_config", "labels", "tls_config"}, more...)}})
		if err != nil {
			return err
		}
		s.WaitDone(ctx, op.GetName())
		return nil
	case "topic":
		n, err := strconv.Atoi(strings.TrimSpace(values["partitions"]))
		if err != nil {
			return fmt.Errorf("partition count %q is not a number", values["partitions"])
		}
		rf, err := strconv.Atoi(strings.TrimSpace(values["replication"]))
		if err != nil {
			return fmt.Errorf("replication factor %q is not a number", values["replication"])
		}
		cfg, err := console.ParseMap(values["configs"])
		if err != nil {
			return err
		}
		_, err = s.CreateTopic(ctx, &mkpb.CreateTopicRequest{Parent: cn, TopicId: strings.TrimSpace(values["topicId"]),
			Topic: &mkpb.Topic{PartitionCount: int32(n), ReplicationFactor: int32(rf), Configs: cfg}})
		return err
	case "acl":
		_, err := s.CreateAcl(ctx, &mkpb.CreateAclRequest{Parent: cn, AclId: strings.TrimSpace(values["aclId"]),
			Acl: &mkpb.Acl{AclEntries: []*mkpb.AclEntry{managedKafkaEntry(values)}}})
		return err
	case "delete":
		_, err := s.DeleteCluster(ctx, &mkpb.DeleteClusterRequest{Name: cn})
		return err
	}
	return fmt.Errorf("unknown action %q", action)
}
