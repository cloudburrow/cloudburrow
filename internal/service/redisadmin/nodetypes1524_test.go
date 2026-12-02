package redisadmin

import (
	"context"
	"testing"
	"time"

	memorystorepb "cloud.google.com/go/memorystore/apiv1/memorystorepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// TestValkeyNodeTypes (#1524): every node type of Google's node
// specification is taken, at its total node capacity; custom-pico,
// custom-micro and custom-mini only in CLUSTER_DISABLED mode, at create
// and update.
func TestValkeyNodeTypes(t *testing.T) {
	want := map[memorystorepb.Instance_NodeType]float64{
		memorystorepb.Instance_SHARED_CORE_NANO: 1.4, memorystorepb.Instance_CUSTOM_PICO: 1.25,
		memorystorepb.Instance_CUSTOM_MICRO: 2.5, memorystorepb.Instance_CUSTOM_MINI: 3.75,
		memorystorepb.Instance_STANDARD_SMALL: 6.5, memorystorepb.Instance_HIGHMEM_MEDIUM: 13,
		memorystorepb.Instance_HIGHCPU_MEDIUM: 13, memorystorepb.Instance_STANDARD_LARGE: 26,
		memorystorepb.Instance_HIGHMEM_XLARGE: 58, memorystorepb.Instance_HIGHMEM_2XLARGE: 110,
	}
	for v := range memorystorepb.Instance_NodeType_name {
		nt := memorystorepb.Instance_NodeType(v)
		if nt == memorystorepb.Instance_NODE_TYPE_UNSPECIFIED {
			continue
		}
		if _, ok := want[nt]; !ok {
			t.Errorf("node type %s is in the proto but not in Google's node specification as this test has it", nt)
		}
		if err := checkValkeyNodeType(memorystorepb.Instance_CLUSTER_DISABLED, nt); err != nil {
			t.Errorf("CLUSTER_DISABLED %s: %v", nt, err)
		}
		err := checkValkeyNodeType(memorystorepb.Instance_CLUSTER, nt)
		if clusterDisabledOnly[nt] != (status.Code(err) == codes.InvalidArgument) {
			t.Errorf("CLUSTER %s: %v", nt, err)
		}
	}
	for nt, gb := range want {
		if valkeyNodeSizes[nt] != gb {
			t.Errorf("valkeyNodeSizes[%s] = %v, want %v", nt, valkeyNodeSizes[nt], gb)
		}
	}
	if err := checkValkeyNodeType(memorystorepb.Instance_CLUSTER, 99); status.Code(err) != codes.InvalidArgument {
		t.Errorf("node type 99: %v", err)
	}

	s, _ := newHA(t)
	f := &vkNodes{t: t, nodes: map[string]*vkNode{}, byAddr: map[string]*vkNode{}}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s.EnableValkey(ctx, f, func(addr, _, _ string) ClusterNode { return vkConn{f, addr} }, nil)
	ms := NewMemorystoreServer(s)
	psc := []*memorystorepb.PscAutoConnection{{ProjectId: "test-project", Network: "projects/test-project/global/networks/default"}}
	if _, err := ms.CreateInstance(ctx, &memorystorepb.CreateInstanceRequest{Parent: haParent, InstanceId: "vk-pico-cluster", Instance: &memorystorepb.Instance{
		ShardCount: 1, NodeType: memorystorepb.Instance_CUSTOM_PICO, PscAutoConnections: psc}}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("CreateInstance of CUSTOM_PICO in CLUSTER mode: %v", err)
	}
	name := haParent + "/instances/vk-micro"
	if _, err := ms.CreateInstance(ctx, &memorystorepb.CreateInstanceRequest{Parent: haParent, InstanceId: "vk-micro", Instance: &memorystorepb.Instance{
		Mode: memorystorepb.Instance_CLUSTER_DISABLED, ReplicaCount: proto.Int32(0), NodeType: memorystorepb.Instance_CUSTOM_MICRO, PscAutoConnections: psc}}); err != nil {
		t.Fatal(err)
	}
	var inst *memorystorepb.Instance
	for i := 0; i < 500; i++ {
		if inst, _ = ms.GetInstance(ctx, &memorystorepb.GetInstanceRequest{Name: name}); inst.GetState() == memorystorepb.Instance_ACTIVE {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if inst.GetState() != memorystorepb.Instance_ACTIVE || inst.GetNodeType() != memorystorepb.Instance_CUSTOM_MICRO || inst.GetNodeConfig().GetSizeGb() != 2.5 {
		t.Fatalf("instance %v", inst)
	}
	if _, err := ms.UpdateInstance(ctx, &memorystorepb.UpdateInstanceRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"node_type"}},
		Instance: &memorystorepb.Instance{Name: name, NodeType: memorystorepb.Instance_HIGHMEM_2XLARGE}}); err != nil {
		t.Fatalf("UpdateInstance to HIGHMEM_2XLARGE: %v", err)
	}
	for i := 0; i < 500; i++ {
		if inst, _ = ms.GetInstance(ctx, &memorystorepb.GetInstanceRequest{Name: name}); inst.GetState() == memorystorepb.Instance_ACTIVE {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if inst.GetNodeType() != memorystorepb.Instance_HIGHMEM_2XLARGE || inst.GetNodeConfig().GetSizeGb() != 110 {
		t.Fatalf("updated instance %v", inst)
	}
}
