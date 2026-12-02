//go:build compat

package compat

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/memorystore/apiv1/memorystorepb"
	"github.com/redis/go-redis/v9"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// covers: google.cloud.memorystore.v1.Memorystore/StartMigration, google.cloud.memorystore.v1.Memorystore/FinishMigration
//
// TestMemorystoreValkeyMigrationIntoTLS1524 (#1524), with cloud.google.com/
// go/memorystore/apiv1 and go-redis over TLS: a CLUSTER_DISABLED instance
// with in-transit encryption (SERVER_AUTHENTICATION) and a replica, 501
// before, migrates from a plain-TCP source: StartMigration completes with
// REPLICATION_ESTABLISHED, the source's keys, old and new, reach the
// instance's primary and its replica over TLS, and FinishMigration makes it
// ACTIVE, MIGRATED and writable over TLS. A source that asks for AUTH (an
// instance with token auth) fails the migration FAILED_PRECONDITION and the
// instance is ACTIVE again, ROLLED_BACK; a network attachment in another
// region is INVALID_ARGUMENT.
func TestMemorystoreValkeyMigrationIntoTLS1524(t *testing.T) {
	h := New(t)
	c, project := valkeyAdminClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	sfx := time.Now().UnixNano() % 1e7
	attachment := "projects/" + project + "/regions/us-central1/networkAttachments/mig"
	src := valkeyDisabled(t, ctx, c, project, fmt.Sprintf("migt-src-%d", sfx), nil)
	dst := valkeyDisabled(t, ctx, c, project, fmt.Sprintf("migt-dst-%d", sfx), func(in *memorystorepb.Instance) {
		in.TransitEncryptionMode = memorystorepb.Instance_SERVER_AUTHENTICATION
		in.ReplicaCount = proto.Int32(1)
	})
	sc := valkeyPrimary(t, src)
	tc := trustCA(t, valkeyCA(t, ctx, c, dst))
	dc := valkeyTLSPrimary(t, dst, tc)
	rc := redis.NewClient(&redis.Options{Addr: valkeyEndpoint(t, dst, memorystorepb.ConnectionType_CONNECTION_TYPE_READER), TLSConfig: tc})
	defer rc.Close()
	if err := sc.Set(ctx, "old", "1", 0).Err(); err != nil {
		t.Fatal(err)
	}
	host, ps, _ := net.SplitHostPort(valkeyEndpoint(t, src, memorystorepb.ConnectionType_CONNECTION_TYPE_PRIMARY))
	port, _ := strconv.Atoi(ps)

	_, err := c.StartMigration(ctx, &memorystorepb.StartMigrationRequest{Name: dst.GetName(),
		Source: &memorystorepb.StartMigrationRequest_SelfManagedSource{SelfManagedSource: &memorystorepb.SelfManagedSource{
			IpAddress: host, Port: int32(port), NetworkAttachment: "projects/" + project + "/regions/europe-west1/networkAttachments/mig"}}})
	if status.Code(err) != codes.InvalidArgument {
		t.Errorf("StartMigration with a network attachment in another region = %v, want INVALID_ARGUMENT", err)
	}

	op, err := c.StartMigration(ctx, &memorystorepb.StartMigrationRequest{Name: dst.GetName(),
		Source: &memorystorepb.StartMigrationRequest_SelfManagedSource{SelfManagedSource: &memorystorepb.SelfManagedSource{
			IpAddress: host, Port: int32(port), NetworkAttachment: attachment}}})
	if err != nil {
		t.Fatalf("StartMigration into an instance with in-transit encryption: %v", err)
	}
	inst, err := waitLRO(ctx, op)
	if err != nil {
		t.Fatalf("StartMigration operation: %v", err)
	}
	if inst.GetState() != memorystorepb.Instance_MIGRATING || inst.GetMigrationConfig().GetState() != memorystorepb.MigrationConfig_REPLICATION_ESTABLISHED {
		t.Errorf("migrating: state %v, migration_config %v", inst.GetState(), inst.GetMigrationConfig())
	}
	valkeyEventually(t, ctx, dc, "old", "1")
	if err := sc.Set(ctx, "new", "2", 0).Err(); err != nil {
		t.Fatal(err)
	}
	valkeyEventually(t, ctx, dc, "new", "2")
	valkeyEventually(t, ctx, rc, "new", "2")
	fop, err := c.FinishMigration(ctx, &memorystorepb.FinishMigrationRequest{Name: dst.GetName()})
	if err != nil {
		t.Fatalf("FinishMigration: %v", err)
	}
	if inst, err = waitLRO(ctx, fop); err != nil {
		t.Fatalf("FinishMigration operation: %v", err)
	}
	if inst.GetState() != memorystorepb.Instance_ACTIVE || inst.GetMigrationConfig().GetState() != memorystorepb.MigrationConfig_MIGRATED {
		t.Errorf("migrated: state %v, migration_config %v", inst.GetState(), inst.GetMigrationConfig())
	}
	if err := dc.Set(ctx, "mine", "3", 0).Err(); err != nil {
		t.Errorf("SET over TLS after the migration: %v", err)
	}
	valkeyEventually(t, ctx, rc, "mine", "3")

	// A source with AUTH: the operation fails and is rolled back.
	asrc := valkeyDisabled(t, ctx, c, project, fmt.Sprintf("migt-auth-%d", sfx), func(in *memorystorepb.Instance) {
		in.AuthorizationMode = memorystorepb.Instance_TOKEN_AUTH
	})
	adst := valkeyDisabled(t, ctx, c, project, fmt.Sprintf("migt-adst-%d", sfx), nil)
	ah, aps, _ := net.SplitHostPort(valkeyEndpoint(t, asrc, memorystorepb.ConnectionType_CONNECTION_TYPE_PRIMARY))
	ap, _ := strconv.Atoi(aps)
	aop, err := c.StartMigration(ctx, &memorystorepb.StartMigrationRequest{Name: adst.GetName(),
		Source: &memorystorepb.StartMigrationRequest_SelfManagedSource{SelfManagedSource: &memorystorepb.SelfManagedSource{
			IpAddress: ah, Port: int32(ap), NetworkAttachment: attachment}}})
	if err != nil {
		t.Fatalf("StartMigration from an AUTH source: %v", err)
	}
	if _, err := waitLRO(ctx, aop); status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "AUTH") {
		t.Errorf("a migration from a source with AUTH = %v, want FAILED_PRECONDITION naming AUTH", err)
	}
	got, err := c.GetInstance(ctx, &memorystorepb.GetInstanceRequest{Name: adst.GetName()})
	if err != nil || got.GetState() != memorystorepb.Instance_ACTIVE || got.GetMigrationConfig().GetState() != memorystorepb.MigrationConfig_ROLLED_BACK {
		t.Errorf("after the failed migration: state %v, migration_config %v (%v)", got.GetState(), got.GetMigrationConfig(), err)
	}
}
