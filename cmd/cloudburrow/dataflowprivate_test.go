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
	private := dataflowPrivateServices(nil, list, nil)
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
	if got := dataflowPrivateServices(nil, nil, nil)("p", "", "", "us-central1"); len(got) != 0 {
		t.Errorf("neither Cloud SQL nor Memorystore: %v", got)
	}
}

// TestListeningPorts (#2266): an instance's ports a Dataflow worker can
// reach are its guest's LISTEN sockets on the wildcard address, IPv4 and
// IPv6, each once; loopback-only listeners and connections are not.
func TestListeningPorts(t *testing.T) {
	proc := `  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 00000000:2384 00000000:0000 0A 00000000:00000000 00:00000000 00000000  1000        0 1 1 0000000000000000 100 0 0 10 0
   1: 0100007F:1F90 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 2 1 0000000000000000 100 0 0 10 0
   2: 00000000:0016 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 3 1 0000000000000000 100 0 0 10 0
   3: 0100007F:2384 0100007F:D3A2 01 00000000:00000000 00:00000000 00000000  1000        0 4 1 0000000000000000 20 4 30 10 -1
  sl  local_address                         remote_address                        st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 00000000000000000000000000000000:2386 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000  1000        0 5 1 0000000000000000 100 0 0 10 0
   1: 00000000000000000000000001000000:0016 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 6 1 0000000000000000 100 0 0 10 0
   2: 00000000000000000000000000000000:0016 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 7 1 0000000000000000 100 0 0 10 0
`
	if got := listeningPorts(proc); !reflect.DeepEqual(got, []int{22, 9092, 9094}) {
		t.Fatalf("listeningPorts = %v, want [22 9092 9094]", got)
	}
}
