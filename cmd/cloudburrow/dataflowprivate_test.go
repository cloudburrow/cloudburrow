package main

import (
	"context"
	"fmt"
	"reflect"
	"testing"

	redispb "cloud.google.com/go/redis/apiv1/redispb"

	"github.com/cloudburrow/cloudburrow/internal/beamrun"
)

// TestDataflowNetwork (#2215): a job's workers run on its network option
// (a name or a complete URL), on Dataflow's default network named
// default when it gives none, and a subnetwork's network is not guessed
// without Compute Engine.
func TestDataflowNetwork(t *testing.T) {
	for _, c := range []struct{ network, subnetwork, want string }{
		{"", "", "projects/p/global/networks/default"},
		{"vpc", "", "projects/p/global/networks/vpc"},
		{"https://www.googleapis.com/compute/v1/projects/host/global/networks/shared", "", "projects/host/global/networks/shared"},
		{"global/networks/vpc", "", "projects/p/global/networks/vpc"},
		{"", "regions/us-central1/subnetworks/s", ""},
	} {
		if got := dataflowNetwork("p", c.network, c.subnetwork, "us-central1", nil); got != c.want {
			t.Errorf("dataflowNetwork(%q, %q) = %q; want %q", c.network, c.subnetwork, got, c.want)
		}
	}
}

// TestDataflowPrivateMemorystore (#2266): a job's workers reach the READY
// Memorystore for Redis instances authorized on their network, of the
// job's project and of the network's (Shared VPC) host project, at the
// host and port the instance reports and its read endpoint; not an
// instance on another network, one not READY, nor one without an
// address. Without Cloud SQL served, the instances are still reached.
func TestDataflowPrivateMemorystore(t *testing.T) {
	inst := func(project, id, network string, state redispb.Instance_State, port int32) *redispb.Instance {
		return &redispb.Instance{Name: "projects/" + project + "/locations/us-central1/instances/" + id, State: state,
			AuthorizedNetwork: "projects/" + network, Host: "127.0.0.1", Port: port}
	}
	ha := inst("p", "ha", "p/global/networks/default", redispb.Instance_READY, 7001)
	ha.ReadEndpoint, ha.ReadEndpointPort = "127.0.0.1", 7002
	byProject := map[string][]*redispb.Instance{
		"p": {inst("p", "cache", "p/global/networks/default", redispb.Instance_READY, 7000), ha,
			inst("p", "other", "p/global/networks/vpc", redispb.Instance_READY, 7003),
			inst("p", "creating", "p/global/networks/default", redispb.Instance_CREATING, 7004),
			inst("p", "noport", "p/global/networks/default", redispb.Instance_READY, 0)},
		"host": {inst("host", "shared", "host/global/networks/shared", redispb.Instance_READY, 7005)},
	}
	var asked []string
	list := func(_ context.Context, project string) ([]*redispb.Instance, error) {
		asked = append(asked, project)
		if project == "broken" {
			return nil, fmt.Errorf("down")
		}
		return byProject[project], nil
	}
	private := dataflowPrivateServices(nil, list, nil, nil, nil)
	want := []beamrun.PrivateService{
		{Name: "memorystore cache", IP: "127.0.0.1", Port: 7000, Target: "127.0.0.1:7000"},
		{Name: "memorystore ha", IP: "127.0.0.1", Port: 7001, Target: "127.0.0.1:7001"},
		{Name: "memorystore ha read endpoint", IP: "127.0.0.1", Port: 7002, Target: "127.0.0.1:7002"},
	}
	if got := private("p", "", "", "us-central1"); !reflect.DeepEqual(got, want) {
		t.Errorf("default network: %v; want %v", got, want)
	}
	if got := private("p", "vpc", "", "us-central1"); len(got) != 1 || got[0].Port != 7003 {
		t.Errorf("network vpc: %v; want instance other only", got)
	}
	asked = nil
	got := private("p", "https://www.googleapis.com/compute/v1/projects/host/global/networks/shared", "", "us-central1")
	if len(got) != 1 || got[0].Name != "memorystore shared" || !reflect.DeepEqual(asked, []string{"p", "host"}) {
		t.Errorf("Shared VPC network: %v (asked %v); want instance shared of host", got, asked)
	}
	if got := private("broken", "", "", "us-central1"); len(got) != 0 {
		t.Errorf("a failed list: %v; want none", got)
	}
	if got := dataflowPrivateServices(nil, nil, nil, nil, nil)("p", "", "", "us-central1"); len(got) != 0 {
		t.Errorf("neither Cloud SQL nor Memorystore: %v", got)
	}
}

// TestDataflowManagedKafkaServices (#2266 round 6): a job's private
// services are the Managed Service for Apache Kafka endpoints of its
// network's subnets, each address's 9092 and 9192 relayed to the front's
// listeners, its name resolving to it, the front's CA trusted; another
// network's are not, and none are without a front.
func TestDataflowManagedKafkaServices(t *testing.T) {
	n := newKafkaNet("")
	n.ips = map[string]kafkaIP{
		"c|s|b": {Cluster: "c", Project: "p", Subnet: "s", Network: "projects/p/global/networks/default", Host: "bootstrap.c.us-central1.managedkafka.p.cloud.goog", IP: "10.128.0.9"},
		"c|s|0": {Cluster: "c", Project: "p", Subnet: "s", Network: "projects/p/global/networks/default", Host: "broker-0.c.us-central1.managedkafka.p.cloud.goog", IP: "10.128.0.10"},
		"c|o|b": {Cluster: "c", Project: "p", Subnet: "o", Network: "projects/p/global/networks/other", Host: "bootstrap.c.us-central1.managedkafka.p.cloud.goog", IP: "10.9.0.9"},
	}
	ca := []byte("CA")
	got := n.dataflowServices("projects/p/global/networks/default", "127.0.0.1:1", "127.0.0.1:2", ca)
	want := []beamrun.PrivateService{
		{Name: "managedkafka broker-0.c.us-central1.managedkafka.p.cloud.goog", IP: "10.128.0.10", Port: 9092, Target: "127.0.0.1:1",
			Hosts: []string{"broker-0.c.us-central1.managedkafka.p.cloud.goog"}, TrustCA: ca},
		{Name: "managedkafka broker-0.c.us-central1.managedkafka.p.cloud.goog mTLS", IP: "10.128.0.10", Port: 9192, Target: "127.0.0.1:2", TrustCA: ca},
		{Name: "managedkafka bootstrap.c.us-central1.managedkafka.p.cloud.goog", IP: "10.128.0.9", Port: 9092, Target: "127.0.0.1:1",
			Hosts: []string{"bootstrap.c.us-central1.managedkafka.p.cloud.goog"}, TrustCA: ca},
		{Name: "managedkafka bootstrap.c.us-central1.managedkafka.p.cloud.goog mTLS", IP: "10.128.0.9", Port: 9192, Target: "127.0.0.1:2", TrustCA: ca},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("dataflowServices = %+v\nwant %+v", got, want)
	}
	if got := n.dataflowServices("projects/p/global/networks/default", "", "", ca); got != nil {
		t.Errorf("without a front: %+v", got)
	}
	kafka := func(network string) []beamrun.PrivateService {
		return n.dataflowServices(network, "127.0.0.1:1", "", ca)
	}
	if got := dataflowPrivateServices(nil, nil, nil, kafka, nil)("p", "", "", "us-central1"); len(got) != 2 {
		t.Errorf("a job on default reaches %+v; want the 2 endpoints' 9092", got)
	}
	if got := dataflowPrivateServices(nil, nil, nil, kafka, nil)("p", "nowhere", "", "us-central1"); len(got) != 0 {
		t.Errorf("a job on another network reaches %+v", got)
	}
}
