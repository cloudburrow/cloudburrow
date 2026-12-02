package redisadmin

import (
	"strings"
	"testing"

	"cloud.google.com/go/memorystore/apiv1/memorystorepb"
	clusterpb "cloud.google.com/go/redis/cluster/apiv1/clusterpb"

	"github.com/cloudburrow/cloudburrow/internal/service/compute"
)

// TestUserRegisteredPSCConnections (#1578): a CLUSTER mode instance's
// service attachments (discovery and internal) are what Compute Engine's
// forwarding rules may target; registering one checks it against the
// forwarding rule; its status follows the rule; a Redis cluster's are
// its own; the registry forgets a deleted instance's.
func TestUserRegisteredPSCConnections(t *testing.T) {
	s := &Server{}
	cs, err := compute.New(compute.Options{ServiceAttachment: func(link, consumer string) (compute.PrivateService, bool, bool) {
		svc, port, ok := s.PSCAttachment(link)
		return compute.PrivateService{Name: svc, TargetPort: port}, ok, ok
	}})
	if err != nil {
		t.Fatal(err)
	}
	c := &clusters{valkey: true, api: s, byName: map[string]*clusterRecord{}}
	r := &clusterRecord{Name: "projects/p/locations/us-central1/instances/v1", UID: "0123456789abcdef", ShardCount: 1,
		Valkey: &valkeyFields{Mode: "CLUSTER"}, Nodes: []*clusterNode{{Server: "node-0", Primary: true, port: 30001}}}
	atts := attachmentsOf(r)
	if len(atts) != 2 || atts[0].Kind != "CONNECTION_TYPE_DISCOVERY" || atts[1].Kind != "" || atts[0].Service != "node-0" || atts[0].Port != 30001 {
		t.Fatalf("attachments = %+v", atts)
	}
	disc, internal := atts[0].Link, atts[1].Link
	if disc != "projects/p/regions/us-central1/serviceAttachments/v1-0" {
		t.Errorf("discovery attachment = %s", disc)
	}
	// Unknown to Compute Engine until the instance is published.
	if _, err := cs.Call("POST", "p", "regions/us-central1/forwardingRules", nil, map[string]any{"name": "early",
		"network": "global/networks/default", "target": disc}); err == nil {
		t.Error("a forwarding rule to an unpublished attachment was made")
	}
	s.publishAttachments(r.Name, atts)
	rule := func(name, target string) (ip, id string) {
		t.Helper()
		if _, err := cs.Call("POST", "p", "regions/us-central1/forwardingRules", nil, map[string]any{"name": name,
			"network": "global/networks/default", "target": target}); err != nil {
			t.Fatalf("insert %s: %v", name, err)
		}
		nw, ip, tg, id, ok := cs.ForwardingRule("projects/p/regions/us-central1/forwardingRules/" + name)
		if !ok || tg != target || nw != "projects/p/global/networks/default" {
			t.Fatalf("ForwardingRule(%s) = %s %s %s %v", name, nw, tg, id, ok)
		}
		return ip, id
	}
	ip0, id0 := rule("disc", disc)
	ip1, id1 := rule("internal", internal)
	in := func(id, ip, name, att string) pscIn {
		return pscIn{conn: userConn{ID: id, IP: ip, Rule: "https://www.googleapis.com/compute/v1/projects/p/regions/us-central1/forwardingRules/" + name,
			Network: "projects/p/global/networks/default", Attachment: att}}
	}
	good := [][]pscIn{{in(id0, ip0, "disc", disc), in(id1, ip1, "internal", internal)}}

	// Without Compute Engine only the shape is checked.
	got, err := c.checkUserEndpoints(r, [][]pscIn{{in("1", "10.0.0.9", "nope", disc)}}, 0, "endpoints")
	if err != nil || len(got) != 1 || got[0][0].Project != "p" || got[0][0].Kind != "CONNECTION_TYPE_DISCOVERY" {
		t.Fatalf("without compute: %v %+v", err, got)
	}
	s.SetNetworks(func() Networks { return cs })
	for name, bad := range map[string][][]pscIn{
		"no such rule":      {{in("1", "10.0.0.9", "nope", disc)}},
		"wrong attachment":  {{in(id0, ip0, "disc", internal)}},
		"wrong id":          {{in(id1, ip0, "disc", disc)}},
		"wrong address":     {{in(id0, "10.9.9.9", "disc", disc)}},
		"not an attachment": {{in(id0, ip0, "disc", "projects/p/regions/us-central1/serviceAttachments/other")}},
		"missing id":        {{in("", ip0, "disc", disc)}},
		"registered twice":  {{in(id0, ip0, "disc", disc)}, {in(id0, ip0, "disc", disc)}},
		"not an IP":         {{in(id0, "x", "disc", disc)}},
		"not a rule's name": {{{conn: userConn{ID: id0, IP: ip0, Rule: "disc", Network: "projects/p/global/networks/default", Attachment: disc}}}},
	} {
		if _, err := c.checkUserEndpoints(r, bad, 0, "endpoints"); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if r.UserEndpoints, err = c.checkUserEndpoints(r, good, 0, "endpoints"); err != nil {
		t.Fatalf("register: %v", err)
	}
	eps := c.valkeyUserEndpoints(r)
	if len(eps) != 1 || len(eps[0].GetConnections()) != 2 {
		t.Fatalf("endpoints = %v", eps)
	}
	pc := eps[0].GetConnections()[0].GetPscConnection()
	if pc.GetPscConnectionStatus() != memorystorepb.PscConnectionStatus_ACTIVE || pc.GetPort() != 6379 ||
		pc.GetConnectionType() != memorystorepb.ConnectionType_CONNECTION_TYPE_DISCOVERY ||
		pc.GetForwardingRule() != "projects/p/regions/us-central1/forwardingRules/disc" {
		t.Errorf("discovery connection = %v", pc)
	}
	if in := eps[0].GetConnections()[1].GetPscConnection(); in.Ports != nil || in.GetConnectionType() != memorystorepb.ConnectionType_CONNECTION_TYPE_UNSPECIFIED {
		t.Errorf("internal connection = %v", in)
	}
	if _, err := cs.Call("DELETE", "p", "regions/us-central1/forwardingRules/disc", nil, nil); err != nil {
		t.Fatal(err)
	}
	if st := c.valkeyUserEndpoints(r)[0].GetConnections()[0].GetPscConnection().GetPscConnectionStatus(); st != memorystorepb.PscConnectionStatus_NOT_FOUND {
		t.Errorf("after the rule's delete, status = %v", st)
	}

	// A Redis cluster's attachments and endpoints.
	rc := &clusterRecord{Name: "projects/p/locations/us-central1/clusters/c1", UID: "0123456789abcdef", ShardCount: 1,
		Nodes: []*clusterNode{{Server: "rc-0", Primary: true, port: 30002}}}
	ratts := attachmentsOf(rc)
	if len(ratts) != 2 || ratts[0].Link != "projects/p/regions/us-central1/serviceAttachments/c1-rc-0" {
		t.Fatalf("cluster attachments = %+v", ratts)
	}
	cc := &clusters{api: s, byName: map[string]*clusterRecord{}}
	s.publishAttachments(rc.Name, ratts)
	ipc, idc := rule("rcdisc", ratts[0].Link)
	if rc.UserEndpoints, err = cc.checkUserEndpoints(rc, [][]pscIn{{in(idc, ipc, "rcdisc", ratts[0].Link)}}, 0, "cluster_endpoints"); err != nil {
		t.Fatalf("register on the cluster: %v", err)
	}
	out := cc.render(rc)
	if len(out.GetPscServiceAttachments()) != 2 || len(out.GetClusterEndpoints()) != 1 ||
		out.GetClusterEndpoints()[0].GetConnections()[0].GetPscConnection().GetPscConnectionStatus() != clusterpb.PscConnectionStatus_PSC_CONNECTION_STATUS_ACTIVE {
		t.Errorf("cluster = %v", out)
	}

	// Limits.
	many := make([][]pscIn, 0)
	if _, err := c.checkUserEndpoints(r, many, 21, "endpoints"); err == nil || !strings.Contains(err.Error(), "20 VPC networks") {
		t.Errorf("21 networks: %v", err)
	}

	// The registry forgets a deleted instance's attachments.
	s.dropAttachments(r.Name)
	if _, _, ok := s.PSCAttachment(disc); ok {
		t.Error("a dropped attachment still resolves")
	}
	if _, _, ok := s.PSCAttachment(ratts[0].Link); !ok {
		t.Error("another instance's attachment was dropped")
	}
}

// TestClusterAutoEndpoints1578: a Redis cluster's automatically registered
// connections are listed in cluster_endpoints under psc_auto_connection
// before the user-registered ones, round-trip through an update, and
// name its psc_configs network only.
func TestClusterAutoEndpoints1578(t *testing.T) {
	net := "projects/p/global/networks/default"
	rc := &clusterRecord{Name: "projects/p/locations/us-central1/clusters/c1", UID: "0123456789abcdef", ShardCount: 1,
		PscConfigs: []string{net}, Nodes: []*clusterNode{{Server: "rc-0", Primary: true, port: 30002, addr: "10.0.0.5:6379"}}}
	rc.UserEndpoints = [][]userConn{{{ID: "7", IP: "10.1.0.2", Rule: "projects/p/regions/us-central1/forwardingRules/u",
		Project: "p", Network: "projects/p/global/networks/other", Attachment: "projects/p/regions/us-central1/serviceAttachments/c1-rc-0",
		Kind: clusterpb.ConnectionType_CONNECTION_TYPE_DISCOVERY.String()}}}
	cc := &clusters{byName: map[string]*clusterRecord{}}
	out := cc.render(rc)
	eps := out.GetClusterEndpoints()
	if len(eps) != 2 || len(eps[0].GetConnections()) != 1 || eps[1].GetConnections()[0].GetPscConnection().GetPscConnectionId() != "7" {
		t.Fatalf("cluster_endpoints = %v", eps)
	}
	pa := eps[0].GetConnections()[0].GetPscAutoConnection()
	pc := out.GetPscConnections()[0]
	if pa == nil || pa.GetNetwork() != net || pa.GetProjectId() != "p" || pa.GetAddress() != "10.0.0.5" ||
		pa.GetPscConnectionId() != pc.GetPscConnectionId() || pa.GetForwardingRule() != pc.GetForwardingRule() ||
		pa.GetServiceAttachment() != "projects/p/regions/us-central1/serviceAttachments/c1-rc-0" ||
		pa.GetConnectionType() != clusterpb.ConnectionType_CONNECTION_TYPE_DISCOVERY ||
		pa.GetPscConnectionStatus() != clusterpb.PscConnectionStatus_PSC_CONNECTION_STATUS_ACTIVE {
		t.Errorf("psc_auto_connection = %v (psc_connections %v)", pa, pc)
	}

	// What gcloud sends back, and what Terraform sends.
	back := clusterPSCIn(eps)
	if err := checkAutoEndpoints(back, rc.PscConfigs); err != nil {
		t.Errorf("round trip: %v", err)
	}
	if err := checkAutoEndpoints(nil, rc.PscConfigs); err != nil {
		t.Errorf("none: %v", err)
	}
	other := [][]pscIn{{{auto: true, network: "projects/p/global/networks/other", project: "p"}}}
	if err := checkAutoEndpoints(other, rc.PscConfigs); err == nil || !strings.Contains(err.Error(), "psc_configs") {
		t.Errorf("another network: %v", err)
	}
	if err := checkAutoEndpoints([][]pscIn{{{auto: true}}}, rc.PscConfigs); err == nil {
		t.Error("an empty connection was taken")
	}

	// Create.
	nets, err := createAutoEndpoints([][]pscIn{{{auto: true, network: "https://www.googleapis.com/compute/v1/" + net, project: "p"}}}, nil)
	if err != nil || len(nets) != 1 || nets[0] != net {
		t.Errorf("create from psc_auto_connection: %v, %v", nets, err)
	}
	if nets, err := createAutoEndpoints([][]pscIn{{{auto: true, network: net, project: "p"}}}, []string{net}); err != nil || len(nets) != 1 {
		t.Errorf("create with both forms of one network: %v, %v", nets, err)
	}
	if _, err := createAutoEndpoints(other, []string{net}); err == nil {
		t.Error("two networks were taken")
	}
	if _, err := createAutoEndpoints([][]pscIn{{{conn: userConn{ID: "1"}}}}, nil); err == nil {
		t.Error("a user-registered connection was taken on create")
	}
}
