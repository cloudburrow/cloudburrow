//go:build browser

package browser

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	memorystore "cloud.google.com/go/memorystore/apiv1"
	memorystorepb "cloud.google.com/go/memorystore/apiv1/memorystorepb"
	cluster "cloud.google.com/go/redis/cluster/apiv1"
	clusterpb "cloud.google.com/go/redis/cluster/apiv1/clusterpb"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/proto"
)

// TestMemorystoreTurnOnTokenAuthThroughThePage1524 (#1524), in the
// memorystore shard. A Redis cluster and a Valkey instance made without
// auth offer Edit auth mode on their pages, as Google's Security card does
// (Auth Mode, Token Auth, Update). Choosing Token Auth and confirming with
// the ID turns token auth on: GetCluster and GetInstance answer it,
// ListTokenAuthUsers lists the default user, and the page's Token auth tab
// shows the default user with its token and no longer offers Edit auth mode.
func TestMemorystoreTurnOnTokenAuthThroughThePage1524(t *testing.T) {
	needService(t, "memorystore-clusters")
	needService(t, "memorystore-valkey")
	addr := strings.TrimSpace(os.Getenv(envMemorystoreAdmin))
	project := strings.TrimSpace(os.Getenv(envMemorystoreProject))
	if addr == "" || project == "" {
		t.Skipf("%s and %s are not set: every change is read back through the admin API itself", envMemorystoreAdmin, envMemorystoreProject)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	opts := []option.ClientOption{option.WithEndpoint(addr), option.WithoutAuthentication(), instanceGRPC(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials()))}
	cc, err := cluster.NewCloudRedisClusterClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cc.Close() })
	vc, err := memorystore.NewClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = vc.Close() })
	sfx := time.Now().UnixNano() % 1e7
	parent := "projects/" + project + "/locations/us-central1"
	cid, vid := fmt.Sprintf("br-clon-%d", sfx), fmt.Sprintf("br-vkon-%d", sfx)
	cname, vname := parent+"/clusters/"+cid, parent+"/instances/"+vid
	t.Cleanup(func() {
		bg := context.Background()
		if op, err := cc.DeleteCluster(bg, &clusterpb.DeleteClusterRequest{Name: cname}); err == nil {
			_ = op.Wait(bg)
		}
		if op, err := vc.DeleteInstance(bg, &memorystorepb.DeleteInstanceRequest{Name: vname}); err == nil {
			_ = op.Wait(bg)
		}
	})
	cop, err := cc.CreateCluster(ctx, &clusterpb.CreateClusterRequest{Parent: parent, ClusterId: cid, Cluster: &clusterpb.Cluster{
		ShardCount: proto.Int32(1), NodeType: clusterpb.NodeType_REDIS_SHARED_CORE_NANO}})
	if err != nil {
		t.Fatalf("CreateCluster: %v", err)
	}
	vop, err := vc.CreateInstance(ctx, &memorystorepb.CreateInstanceRequest{Parent: parent, InstanceId: vid, Instance: &memorystorepb.Instance{
		Mode: memorystorepb.Instance_CLUSTER_DISABLED, NodeType: memorystorepb.Instance_SHARED_CORE_NANO,
		PscAutoConnections: []*memorystorepb.PscAutoConnection{{ProjectId: project, Network: "projects/" + project + "/global/networks/default"}}}})
	if err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}
	if _, err := cop.Wait(ctx); err != nil {
		t.Fatalf("CreateCluster operation: %v", err)
	}
	if _, err := vop.Wait(ctx); err != nil {
		t.Fatalf("CreateInstance operation: %v", err)
	}

	p := open(t)
	q := "?project=" + project
	turnOn := func(screen, id string) {
		t.Helper()
		p.navigate("/" + screen + q)
		p.clickText("#view tbody a", id)
		p.waitFor(`document.querySelector("#view .page-actions") !== null`)
		if p.findAction("Add token auth user") != "" {
			t.Errorf("%s without token auth offers Add token auth user", id)
		}
		p.pageAction("Edit auth mode", map[string]string{"authMode": "Token Auth"}, id)
		p.navigate("/" + screen + q)
		p.clickText("#view tbody a", id)
		p.waitFor(`document.querySelector("#view .page-actions") !== null`)
		if p.findAction("Edit auth mode") != "" {
			t.Errorf("%s with token auth still offers Edit auth mode", id)
		}
		p.clickText("#view [role=tab]", "Token auth")
		p.waitFor(`[...document.querySelectorAll("#view tbody tr")].some((r) => r.textContent.includes("default"))`)
	}

	turnOn("memorystore-clusters", cid)
	if cl, err := cc.GetCluster(ctx, &clusterpb.GetClusterRequest{Name: cname}); err != nil ||
		cl.GetAuthorizationMode() != clusterpb.AuthorizationMode_AUTH_MODE_TOKEN_AUTH {
		t.Errorf("after Edit auth mode, GetCluster = %v, %v", cl.GetAuthorizationMode(), err)
	}
	if u, err := cc.ListTokenAuthUsers(ctx, &clusterpb.ListTokenAuthUsersRequest{Parent: cname}).Next(); err != nil || u.GetName() != cname+"/tokenAuthUsers/default" {
		t.Errorf("after Edit auth mode, ListTokenAuthUsers = %v, %v", u, err)
	}

	turnOn("memorystore-valkey", vid)
	if in, err := vc.GetInstance(ctx, &memorystorepb.GetInstanceRequest{Name: vname}); err != nil ||
		in.GetAuthorizationMode() != memorystorepb.Instance_TOKEN_AUTH {
		t.Errorf("after Edit auth mode, GetInstance = %v, %v", in.GetAuthorizationMode(), err)
	}
	if u, err := vc.ListTokenAuthUsers(ctx, &memorystorepb.ListTokenAuthUsersRequest{Parent: vname}).Next(); err != nil || u.GetName() != vname+"/tokenAuthUsers/default" {
		t.Errorf("after Edit auth mode, ListTokenAuthUsers = %v, %v", u, err)
	}
}
