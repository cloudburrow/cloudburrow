//go:build compat

package compat

import (
	"context"
	"fmt"
	"testing"
	"time"

	memorystorepb "cloud.google.com/go/memorystore/apiv1/memorystorepb"
	"github.com/redis/go-redis/v9"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// valkeySignsIn waits until user signs in at inst's endpoint of kind
// (ok) or is refused (!ok).
func valkeySignsIn(t *testing.T, ctx context.Context, inst *memorystorepb.Instance, kind memorystorepb.ConnectionType, user, pass string, ok bool) {
	t.Helper()
	addr := valkeyEndpoint(t, inst, kind)
	var err error
	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(time.Second) {
		rc := redis.NewClient(&redis.Options{Addr: addr, Username: user, Password: pass, MaxRetries: -1})
		err = rc.Ping(ctx).Err()
		_ = rc.Close()
		if (err == nil) == ok {
			return
		}
	}
	t.Errorf("sign-in as %s at the %s endpoint = %v; want success %v", user, kind, err, ok)
}

// covers: google.cloud.memorystore.v1.Memorystore/UpdateInstance, google.cloud.memorystore.v1.Memorystore/CreateAclPolicy
//
// TestMemorystoreValkeyACLPolicyWithShape1524: with the official
// cloud.google.com/go/memorystore/apiv1 client, an instance's acl_policy is
// changed in the same UpdateInstance as its replica_count, then as its
// engine_version (both were 501 before #1524): after the first, the
// policy's user signs in at the primary endpoint (a node that was there)
// and at the reader endpoint (the replica the update added); after the
// second, which attaches another policy while the nodes roll to
// VALKEY_9_0, the new policy's user signs in and the old one's is refused.
func TestMemorystoreValkeyACLPolicyWithShape1524(t *testing.T) {
	h := New(t)
	c, project := valkeyAdminClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	sfx := time.Now().UnixNano() % 1e7
	parent := "projects/" + project + "/locations/us-central1"
	policy := func(id string, rule *memorystorepb.AclRule) string {
		t.Helper()
		name := parent + "/aclPolicies/" + id
		if _, err := c.CreateAclPolicy(ctx, &memorystorepb.CreateAclPolicyRequest{Parent: parent, AclPolicyId: id,
			AclPolicy: &memorystorepb.AclPolicy{Rules: []*memorystorepb.AclRule{rule}}}); err != nil {
			t.Fatalf("CreateAclPolicy %s: %v", id, err)
		}
		t.Cleanup(func() {
			if op, err := c.DeleteAclPolicy(context.Background(), &memorystorepb.DeleteAclPolicyRequest{Name: name}); err == nil {
				_ = op.Wait(context.Background())
			}
		})
		return name
	}
	readers := policy(fmt.Sprintf("aclr-%d", sfx), &memorystorepb.AclRule{Username: "reader", Rule: "on >readerpass ~app:* +@read +ping"})
	writers := policy(fmt.Sprintf("aclw-%d", sfx), &memorystorepb.AclRule{Username: "writer", Rule: "on >writerpass ~app:* +@all"})

	inst := valkeyDisabled(t, ctx, c, project, fmt.Sprintf("aclshape-%d", sfx), func(in *memorystorepb.Instance) {
		in.EngineVersion = "VALKEY_8_0"
	})
	update := func(what string, in *memorystorepb.Instance, paths ...string) *memorystorepb.Instance {
		t.Helper()
		in.Name = inst.GetName()
		op, err := c.UpdateInstance(ctx, &memorystorepb.UpdateInstanceRequest{Instance: in, UpdateMask: &fieldmaskpb.FieldMask{Paths: paths}})
		if err != nil {
			t.Fatalf("UpdateInstance %s: %v", what, err)
		}
		got, err := waitValkeyOp(t, h, op)
		if err != nil {
			t.Fatalf("UpdateInstance %s operation: %v", what, err)
		}
		return got
	}

	got := update("acl_policy and replica_count", &memorystorepb.Instance{AclPolicy: proto.String(readers), ReplicaCount: proto.Int32(1)},
		"acl_policy", "replica_count")
	if got.GetAclPolicy() != readers || got.GetReplicaCount() != 1 || got.GetAclPolicyInfo().GetAppliedAclPolicy() != readers {
		t.Fatalf("after acl_policy and replica_count: acl_policy %q, replica_count %d, acl_policy_info %v",
			got.GetAclPolicy(), got.GetReplicaCount(), got.GetAclPolicyInfo())
	}
	valkeySignsIn(t, ctx, got, memorystorepb.ConnectionType_CONNECTION_TYPE_PRIMARY, "reader", "readerpass", true)
	valkeySignsIn(t, ctx, got, memorystorepb.ConnectionType_CONNECTION_TYPE_READER, "reader", "readerpass", true)
	rc := redis.NewClient(&redis.Options{Addr: valkeyEndpoint(t, got, memorystorepb.ConnectionType_CONNECTION_TYPE_PRIMARY),
		Username: "reader", Password: "readerpass", MaxRetries: -1})
	if err := rc.Set(ctx, "app:k", "v", 0).Err(); err == nil {
		t.Errorf("SET as reader succeeded; want NOPERM")
	}
	_ = rc.Close()

	got = update("acl_policy and engine_version", &memorystorepb.Instance{AclPolicy: proto.String(writers), EngineVersion: "VALKEY_9_0"},
		"acl_policy", "engine_version")
	if got.GetAclPolicy() != writers || got.GetEngineVersion() != "VALKEY_9_0" {
		t.Fatalf("after acl_policy and engine_version: acl_policy %q, engine_version %s", got.GetAclPolicy(), got.GetEngineVersion())
	}
	valkeySignsIn(t, ctx, got, memorystorepb.ConnectionType_CONNECTION_TYPE_PRIMARY, "writer", "writerpass", true)
	valkeySignsIn(t, ctx, got, memorystorepb.ConnectionType_CONNECTION_TYPE_READER, "writer", "writerpass", true)
	valkeySignsIn(t, ctx, got, memorystorepb.ConnectionType_CONNECTION_TYPE_PRIMARY, "reader", "readerpass", false)
	wc := redis.NewClient(&redis.Options{Addr: valkeyEndpoint(t, got, memorystorepb.ConnectionType_CONNECTION_TYPE_PRIMARY),
		Username: "writer", Password: "writerpass", MaxRetries: -1})
	defer wc.Close()
	if err := wc.Set(ctx, "app:k", "v", 0).Err(); err != nil {
		t.Errorf("SET as writer: %v", err)
	}
	// Detached for the cleanup's DeleteAclPolicy.
	update("acl_policy cleared", &memorystorepb.Instance{AclPolicy: proto.String("")}, "acl_policy")
}
