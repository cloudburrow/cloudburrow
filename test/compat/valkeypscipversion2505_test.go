//go:build compat

package compat

import (
	"context"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	memorystore "cloud.google.com/go/memorystore/apiv1"
	memorystorepb "cloud.google.com/go/memorystore/apiv1/memorystorepb"
	memorystorebeta "cloud.google.com/go/memorystore/apiv1beta"
	memorystorebetapb "cloud.google.com/go/memorystore/apiv1beta/memorystorepb"
	"google.golang.org/api/option"
	"google.golang.org/protobuf/proto"
)

// TestValkeyPscIPVersion2505 (#2505): PscAutoConnection.ip_version
// (memorystore v1.9.0; v1 and v1beta discovery). Google documents it as
// "Optional. Immutable. The IP version used for the PSC auto-created
// endpoint. If not specified, defaults to IPV4."
//   - v1 gRPC, unset: the instance's PSC auto connections answer IPV4, with
//     IPv4 addresses a client connects to;
//   - v1beta gRPC, IPV4 asked as endpoints: answered IPV4, also by the
//     v1beta and v1 JSON (REST) clients;
//   - gcloud 594 beta memorystore instances create --endpoints with
//     ipVersion=ipv4: described as IPV4;
//
// IPV6 is TestValkeyPscIPv6_2513's (#2513), which needs Compute Engine's
// networks too.
//
// covers: google.cloud.memorystore.v1.Memorystore/CreateInstance, google.cloud.memorystore.v1beta.Memorystore/CreateInstance, google.cloud.memorystore.v1beta.Memorystore/GetInstance
func TestValkeyPscIPVersion2505(t *testing.T) {
	h := New(t)
	beta, vc, project := valkeyBetaClient(t, h) // skips without the admin API
	endpoint := h.Endpoint(EnvMemorystoreAdmin)
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()
	rest := "http://" + stripScheme(endpoint) + "/memorystore"
	v1REST, err := memorystore.NewRESTClient(ctx, option.WithEndpoint(rest), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	defer v1REST.Close()
	betaREST, err := memorystorebeta.NewRESTClient(ctx, option.WithEndpoint(rest), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	defer betaREST.Close()
	g := newGcloudSession(t, h)
	parent := "projects/" + project + "/locations/us-central1"
	network := "projects/" + project + "/global/networks/default"
	sfx := time.Now().UnixNano() % 1e7

	// v1 gRPC, ip_version unset.
	inst := valkeyDisabled(t, ctx, vc, project, fmt.Sprintf("vip-%d", sfx), nil)
	if len(inst.GetPscAutoConnections()) == 0 {
		t.Fatalf("no PSC auto connections: %v", inst)
	}
	for _, p := range inst.GetPscAutoConnections() {
		if p.GetIpVersion() != memorystorepb.IpVersion_IPV4 {
			t.Errorf("unset ip_version answered as %v; want IPV4", p.GetIpVersion())
		}
		if ip := net.ParseIP(p.GetIpAddress()); ip == nil || ip.To4() == nil {
			t.Errorf("IPV4 connection's ip_address %q is not IPv4", p.GetIpAddress())
		}
	}
	rc := valkeyPrimary(t, inst)
	if err := rc.Set(ctx, "ipv4", "yes", 0).Err(); err != nil {
		t.Fatalf("SET through the IPv4 endpoint: %v", err)
	}
	valkeyEventually(t, ctx, rc, "ipv4", "yes")

	// v1beta gRPC, IPV4 asked as endpoints.
	id := fmt.Sprintf("vipb-%d", sfx)
	name := parent + "/instances/" + id
	cop, err := beta.CreateInstance(ctx, &memorystorebetapb.CreateInstanceRequest{Parent: parent, InstanceId: id,
		Instance: &memorystorebetapb.Instance{Mode: memorystorebetapb.Instance_CLUSTER_DISABLED, ReplicaCount: proto.Int32(0),
			NodeType: memorystorebetapb.Instance_SHARED_CORE_NANO,
			Endpoints: []*memorystorebetapb.Instance_InstanceEndpoint{{Connections: []*memorystorebetapb.Instance_ConnectionDetail{{
				Connection: &memorystorebetapb.Instance_ConnectionDetail_PscAutoConnection{PscAutoConnection: &memorystorebetapb.PscAutoConnection{
					ProjectId: project, Network: network, IpVersion: memorystorebetapb.IpVersion_IPV4}}}}}}}})
	if err != nil {
		t.Fatalf("v1beta CreateInstance, IPV4: %v", err)
	}
	t.Cleanup(func() {
		if op, err := vc.DeleteInstance(context.Background(), &memorystorepb.DeleteInstanceRequest{Name: name}); err == nil {
			_ = waitLRODone(context.Background(), op)
		}
	})
	if _, err := cop.Wait(ctx); err != nil {
		t.Fatalf("v1beta CreateInstance's Wait: %v", err)
	}
	betaVersions := func(in *memorystorebetapb.Instance) []string {
		var out []string
		for _, e := range in.GetEndpoints() {
			for _, c := range e.GetConnections() {
				if p := c.GetPscAutoConnection(); p != nil {
					out = append(out, p.GetIpVersion().String())
				}
			}
		}
		return out
	}
	for _, c := range []struct {
		what string
		get  func() (*memorystorebetapb.Instance, error)
	}{
		{"v1beta gRPC", func() (*memorystorebetapb.Instance, error) {
			return beta.GetInstance(ctx, &memorystorebetapb.GetInstanceRequest{Name: name})
		}},
		{"v1beta REST", func() (*memorystorebetapb.Instance, error) {
			return betaREST.GetInstance(ctx, &memorystorebetapb.GetInstanceRequest{Name: name})
		}},
	} {
		got, err := c.get()
		if err != nil {
			t.Fatalf("%s GetInstance: %v", c.what, err)
		}
		vs := betaVersions(got)
		if len(vs) == 0 {
			t.Errorf("%s: no PSC auto connections in endpoints: %v", c.what, got)
		}
		for _, v := range vs {
			if v != "IPV4" {
				t.Errorf("%s endpoints' ip_version = %v; want IPV4 each", c.what, vs)
				break
			}
		}
	}
	if got, err := v1REST.GetInstance(ctx, &memorystorepb.GetInstanceRequest{Name: name}); err != nil ||
		got.GetEndpoints()[0].GetConnections()[0].GetPscAutoConnection().GetIpVersion() != memorystorepb.IpVersion_IPV4 {
		t.Errorf("v1 REST GetInstance = %v, %v; want IPV4", got, err)
	}

	// gcloud beta: --endpoints with ipVersion.
	gid := fmt.Sprintf("vipg-%d", sfx)
	gname := parent + "/instances/" + gid
	t.Cleanup(func() {
		if op, err := vc.DeleteInstance(context.Background(), &memorystorepb.DeleteInstanceRequest{Name: gname}); err == nil {
			_ = waitLRODone(context.Background(), op)
		}
	})
	p, loc := "--project="+project, "--location=us-central1"
	eps := func(v string) string {
		return `--endpoints=[{"connections":[{"pscAutoConnection":{"projectId":"` + project + `","network":"` + network + `","ipVersion":"` + v + `"}}]}]`
	}
	small := []string{p, loc, "--mode=cluster-disabled", "--shard-count=1", "--replica-count=0", "--node-type=shared-core-nano", "--quiet"}
	g.must(append([]string{"beta", "memorystore", "instances", "create", gid, eps("ipv4")}, small...)...)
	if got := strings.TrimSpace(g.must("beta", "memorystore", "instances", "describe", gid, p, loc,
		"--format=value(endpoints[0].connections[0].pscAutoConnection.ipVersion)")); got != "IPV4" {
		t.Errorf("gcloud beta describe's ipVersion = %q; want IPV4", got)
	}
}
