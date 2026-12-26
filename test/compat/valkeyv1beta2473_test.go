//go:build compat

package compat

import (
	"context"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	memorystore "cloud.google.com/go/memorystore/apiv1"
	memorystorepb "cloud.google.com/go/memorystore/apiv1/memorystorepb"
	memorystorebeta "cloud.google.com/go/memorystore/apiv1beta"
	memorystorebetapb "cloud.google.com/go/memorystore/apiv1beta/memorystorepb"
	"github.com/redis/go-redis/v9"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// valkeyBetaClient is Google's v1beta gRPC client on the admin endpoint.
func valkeyBetaClient(t *testing.T, h *Harness) (*memorystorebeta.Client, *memorystore.Client, string) {
	t.Helper()
	vc, project := valkeyAdminClient(t, h) // skips without the admin API
	endpoint := h.Endpoint(EnvMemorystoreAdmin)
	beta, err := memorystorebeta.NewClient(context.Background(), option.WithEndpoint(endpoint), option.WithoutAuthentication(), instanceGRPC(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = beta.Close() })
	return beta, vc, project
}

// covers: google.cloud.memorystore.v1beta.Memorystore/AddTokenAuthUser, google.cloud.memorystore.v1beta.Memorystore/GetTokenAuthUser, google.cloud.memorystore.v1beta.Memorystore/ListTokenAuthUsers, google.cloud.memorystore.v1beta.Memorystore/AddAuthToken, google.cloud.memorystore.v1beta.Memorystore/ListAuthTokens, google.cloud.memorystore.v1beta.Memorystore/GetAuthToken, google.cloud.memorystore.v1beta.Memorystore/DeleteAuthToken, google.cloud.memorystore.v1beta.Memorystore/DeleteTokenAuthUser, google.cloud.memorystore.v1beta.Memorystore/BackupInstance, google.cloud.memorystore.v1beta.Memorystore/GetBackupCollection, google.cloud.memorystore.v1beta.Memorystore/ListBackupCollections, google.cloud.memorystore.v1beta.Memorystore/GetBackup, google.cloud.memorystore.v1beta.Memorystore/ListBackups, google.cloud.memorystore.v1beta.Memorystore/ExportBackup, google.cloud.memorystore.v1beta.Memorystore/DeleteBackup, google.cloud.memorystore.v1beta.Memorystore/RescheduleMaintenance, google.cloud.memorystore.v1beta.Memorystore/CreateAclPolicy, google.cloud.memorystore.v1beta.Memorystore/GetAclPolicy, google.cloud.memorystore.v1beta.Memorystore/ListAclPolicies, google.cloud.memorystore.v1beta.Memorystore/UpdateAclPolicy, google.cloud.memorystore.v1beta.Memorystore/GetAclPolicyRevision, google.cloud.memorystore.v1beta.Memorystore/ListAclPolicyRevisions, google.cloud.memorystore.v1beta.Memorystore/DeleteAclPolicy, google.cloud.memorystore.v1beta.Memorystore/GetCertificateAuthority, google.cloud.memorystore.v1beta.Memorystore/GetSharedRegionalCertificateAuthority, google.cloud.memorystore.v1beta.Memorystore/StartMigration, google.cloud.memorystore.v1beta.Memorystore/FinishMigration
//
// TestValkeyV1BetaMethods2473 (#2473), with Google's gRPC client
// cloud.google.com/go/memorystore/apiv1beta and go-redis, every operation
// waited on with the v1beta client's own operation types:
//
//   - token auth on a TOKEN_AUTH instance: AddTokenAuthUser, Get/List
//     TokenAuthUsers, AddAuthToken (two tokens), List/GetAuthToken, whose
//     token writes a key; DeleteAuthToken, after which that token is
//     WRONGPASS; DeleteTokenAuthUser with force;
//   - backups: BackupInstance, Get/ListBackupCollections, Get/ListBackups,
//     ExportBackup into a bucket (the RDB file lands there), DeleteBackup;
//   - RescheduleMaintenance SPECIFIC_TIME moves a scheduled event;
//   - ACL policies: Create (ALREADY_EXISTS again), Get, List, Update (a
//     second rule; revision 2), Get/ListAclPolicyRevisions, Delete;
//   - GetCertificateAuthority of an instance with in-transit encryption,
//     whose CA the client trusts, and GetSharedRegionalCertificateAuthority;
//   - StartMigration of that instance from a plain one (REPLICATION_
//     ESTABLISHED, the source's keys reach it over TLS) and FinishMigration
//     (ACTIVE, MIGRATED, writable).
func TestValkeyV1BetaMethods2473(t *testing.T) {
	h := New(t)
	beta, vc, project := valkeyBetaClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	sc := instanceStorage(t, h)
	bh := bucket(t, h, sc)
	parent := "projects/" + project + "/locations/us-central1"
	sfx := time.Now().UnixNano() % 1e7

	// Token auth.
	inst := valkeyDisabled(t, ctx, vc, project, fmt.Sprintf("vb-tok-%d", sfx), func(in *memorystorepb.Instance) {
		in.AuthorizationMode = memorystorepb.Instance_TOKEN_AUTH
	})
	name := inst.GetName()
	uop, err := beta.AddTokenAuthUser(ctx, &memorystorebetapb.AddTokenAuthUserRequest{Instance: name, TokenAuthUser: "app"})
	if err != nil {
		t.Fatalf("v1beta AddTokenAuthUser: %v", err)
	}
	if _, err := waitLRO(ctx, uop); err != nil {
		t.Fatalf("v1beta AddTokenAuthUser operation: %v", err)
	}
	if md, err := uop.Metadata(); err != nil || md.GetApiVersion() != "v1beta" {
		t.Errorf("AddTokenAuthUser metadata = %v, %v; want api_version v1beta", md, err)
	}
	user := name + "/tokenAuthUsers/app"
	if u, err := beta.GetTokenAuthUser(ctx, &memorystorebetapb.GetTokenAuthUserRequest{Name: user}); err != nil || u.GetState() != memorystorebetapb.TokenAuthUser_ACTIVE {
		t.Errorf("v1beta GetTokenAuthUser = %v, %v", u, err)
	}
	if u, err := beta.ListTokenAuthUsers(ctx, &memorystorebetapb.ListTokenAuthUsersRequest{Parent: name}).Next(); err != nil || u.GetName() != user {
		t.Errorf("v1beta ListTokenAuthUsers = %v, %v", u, err)
	}
	top, err := beta.AddAuthToken(ctx, &memorystorebetapb.AddAuthTokenRequest{TokenAuthUser: user, AuthToken: &memorystorebetapb.AuthToken{}})
	if err != nil {
		t.Fatalf("v1beta AddAuthToken: %v", err)
	}
	if _, err := waitLRO(ctx, top); err != nil {
		t.Fatalf("v1beta AddAuthToken operation: %v", err)
	}
	var toks []*memorystorebetapb.AuthToken
	for it := beta.ListAuthTokens(ctx, &memorystorebetapb.ListAuthTokensRequest{Parent: user}); ; {
		tok, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatalf("v1beta ListAuthTokens: %v", err)
		}
		toks = append(toks, tok)
	}
	if len(toks) != 2 || toks[0].GetToken() == "" {
		t.Fatalf("v1beta ListAuthTokens = %v; want the user's first token and the added one", toks)
	}
	tok := toks[0]
	if got, err := beta.GetAuthToken(ctx, &memorystorebetapb.GetAuthTokenRequest{Name: tok.GetName()}); err != nil || got.GetToken() != tok.GetToken() {
		t.Errorf("v1beta GetAuthToken = %v, %v", got, err)
	}
	paddr := valkeyEndpoint(t, inst, memorystorepb.ConnectionType_CONNECTION_TYPE_PRIMARY)
	rc := redis.NewClient(&redis.Options{Addr: paddr, Username: "app", Password: tok.GetToken()})
	defer rc.Close()
	for i := 0; i < 5; i++ {
		if err := rc.Set(ctx, fmt.Sprintf("vb-%d", i), strconv.Itoa(i), 0).Err(); err != nil {
			t.Fatalf("SET with the v1beta-listed token: %v", err)
		}
	}

	// Backups.
	bop, err := beta.BackupInstance(ctx, &memorystorebetapb.BackupInstanceRequest{Name: name, BackupId: proto.String("first")})
	if err != nil {
		t.Fatalf("v1beta BackupInstance: %v", err)
	}
	if got, err := waitLRO(ctx, bop); err != nil || got.GetName() != name {
		t.Fatalf("v1beta BackupInstance operation = %v, %v", got, err)
	}
	colName := inst.GetBackupCollection()
	if col, err := beta.GetBackupCollection(ctx, &memorystorebetapb.GetBackupCollectionRequest{Name: colName}); err != nil ||
		col.GetInstance() != name || col.GetTotalBackupCount() != 1 {
		t.Errorf("v1beta GetBackupCollection = %v, %v", col, err)
	}
	found := false
	for it := beta.ListBackupCollections(ctx, &memorystorebetapb.ListBackupCollectionsRequest{Parent: parent}); ; {
		col, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatalf("v1beta ListBackupCollections: %v", err)
		}
		found = found || col.GetName() == colName
	}
	if !found {
		t.Errorf("v1beta ListBackupCollections has no %s", colName)
	}
	bname := colName + "/backups/first"
	b, err := beta.GetBackup(ctx, &memorystorebetapb.GetBackupRequest{Name: bname})
	if err != nil || len(b.GetBackupFiles()) != 1 || b.GetNodeType() != memorystorebetapb.Instance_SHARED_CORE_NANO ||
		b.GetState() != memorystorebetapb.Backup_ACTIVE || b.GetBackupType() != memorystorebetapb.Backup_ON_DEMAND {
		t.Fatalf("v1beta GetBackup = %v, %v", b, err)
	}
	if got, err := beta.ListBackups(ctx, &memorystorebetapb.ListBackupsRequest{Parent: colName}).Next(); err != nil || got.GetName() != bname {
		t.Errorf("v1beta ListBackups = %v, %v", got, err)
	}
	eop, err := beta.ExportBackup(ctx, &memorystorebetapb.ExportBackupRequest{Name: bname,
		Destination: &memorystorebetapb.ExportBackupRequest_GcsBucket{GcsBucket: bh.BucketName()}})
	if err != nil {
		t.Fatalf("v1beta ExportBackup: %v", err)
	}
	if _, err := waitLRO(ctx, eop); err != nil {
		t.Fatalf("v1beta ExportBackup operation: %v", err)
	}
	obj := "first/" + b.GetBackupFiles()[0].GetFileName()
	if attrs, err := bh.Object(obj).Attrs(ctx); err != nil || attrs.Size == 0 {
		t.Errorf("the exported RDB file gs://%s/%s = %v, %v", bh.BucketName(), obj, attrs, err)
	}
	dbop, err := beta.DeleteBackup(ctx, &memorystorebetapb.DeleteBackupRequest{Name: bname})
	if err != nil {
		t.Fatalf("v1beta DeleteBackup: %v", err)
	}
	if err := waitLRODone(ctx, dbop); err != nil {
		t.Fatalf("v1beta DeleteBackup operation: %v", err)
	}
	if _, err := beta.GetBackup(ctx, &memorystorebetapb.GetBackupRequest{Name: bname}); status.Code(err) != codes.NotFound {
		t.Errorf("v1beta GetBackup after delete = %v; want NOT_FOUND", err)
	}

	// The deleted token no longer logs in; the user goes with force.
	dop, err := beta.DeleteAuthToken(ctx, &memorystorebetapb.DeleteAuthTokenRequest{Name: tok.GetName()})
	if err != nil {
		t.Fatalf("v1beta DeleteAuthToken: %v", err)
	}
	if err := waitLRODone(ctx, dop); err != nil {
		t.Fatalf("v1beta DeleteAuthToken operation: %v", err)
	}
	gone := redis.NewClient(&redis.Options{Addr: paddr, Username: "app", Password: tok.GetToken(), MaxRetries: -1})
	defer gone.Close()
	if err := gone.Ping(ctx).Err(); err == nil || !strings.Contains(err.Error(), "WRONGPASS") {
		t.Errorf("PING with the token v1beta deleted = %v, want WRONGPASS", err)
	}
	duop, err := beta.DeleteTokenAuthUser(ctx, &memorystorebetapb.DeleteTokenAuthUserRequest{Name: user, Force: true})
	if err != nil {
		t.Fatalf("v1beta DeleteTokenAuthUser: %v", err)
	}
	if err := waitLRODone(ctx, duop); err != nil {
		t.Fatalf("v1beta DeleteTokenAuthUser operation: %v", err)
	}
	if _, err := beta.GetTokenAuthUser(ctx, &memorystorebetapb.GetTokenAuthUserRequest{Name: user}); status.Code(err) != codes.NotFound {
		t.Errorf("v1beta GetTokenAuthUser after delete = %v; want NOT_FOUND", err)
	}

	// RescheduleMaintenance.
	scheduleClusterMaintenance(t, h, name, "memorystore")
	got, err := vc.GetInstance(ctx, &memorystorepb.GetInstanceRequest{Name: name})
	if err != nil || got.GetMaintenanceSchedule() == nil {
		t.Fatalf("GetInstance after scheduling = %v, %v", got, err)
	}
	at := got.GetMaintenanceSchedule().GetStartTime().AsTime().Add(48 * time.Hour)
	rop, err := beta.RescheduleMaintenance(ctx, &memorystorebetapb.RescheduleMaintenanceRequest{Name: name,
		RescheduleType: memorystorebetapb.RescheduleMaintenanceRequest_SPECIFIC_TIME, ScheduleTime: timestamppb.New(at)})
	if err != nil {
		t.Fatalf("v1beta RescheduleMaintenance: %v", err)
	}
	if moved, err := waitLRO(ctx, rop); err != nil || !moved.GetMaintenanceSchedule().GetStartTime().AsTime().Equal(at) {
		t.Errorf("v1beta RescheduleMaintenance SPECIFIC_TIME = %v, %v; want it to start at %s", moved.GetMaintenanceSchedule(), err, at)
	}

	// ACL policies.
	pid := fmt.Sprintf("vbacl-%d", sfx)
	pname := parent + "/aclPolicies/" + pid
	reader := &memorystorebetapb.AclRule{Username: "reader", Rule: "on >readerpass ~app:* +@read +ping"}
	p, err := beta.CreateAclPolicy(ctx, &memorystorebetapb.CreateAclPolicyRequest{Parent: parent, AclPolicyId: pid,
		AclPolicy: &memorystorebetapb.AclPolicy{Rules: []*memorystorebetapb.AclRule{reader}}})
	if err != nil {
		t.Fatalf("v1beta CreateAclPolicy: %v", err)
	}
	t.Cleanup(func() {
		if op, err := vc.DeleteAclPolicy(context.Background(), &memorystorepb.DeleteAclPolicyRequest{Name: pname}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	if p.GetName() != pname || p.GetState() != memorystorebetapb.AclPolicy_ACTIVE || len(p.GetRules()) != 1 || p.GetEtag() == "" {
		t.Errorf("v1beta CreateAclPolicy = %v", p)
	}
	if _, err := beta.CreateAclPolicy(ctx, &memorystorebetapb.CreateAclPolicyRequest{Parent: parent, AclPolicyId: pid,
		AclPolicy: &memorystorebetapb.AclPolicy{Rules: []*memorystorebetapb.AclRule{reader}}}); status.Code(err) != codes.AlreadyExists {
		t.Errorf("v1beta CreateAclPolicy again = %v; want ALREADY_EXISTS", err)
	}
	if got, err := beta.GetAclPolicy(ctx, &memorystorebetapb.GetAclPolicyRequest{Name: pname}); err != nil || got.GetRules()[0].GetUsername() != "reader" {
		t.Errorf("v1beta GetAclPolicy = %v, %v", got, err)
	}
	found = false
	for it := beta.ListAclPolicies(ctx, &memorystorebetapb.ListAclPoliciesRequest{Parent: parent}); ; {
		x, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatalf("v1beta ListAclPolicies: %v", err)
		}
		found = found || x.GetName() == pname
	}
	if !found {
		t.Errorf("v1beta ListAclPolicies has no %s", pname)
	}
	writer := &memorystorebetapb.AclRule{Username: "writer", Rule: "on >writerpass ~app:* +@all"}
	upop, err := beta.UpdateAclPolicy(ctx, &memorystorebetapb.UpdateAclPolicyRequest{
		AclPolicy:  &memorystorebetapb.AclPolicy{Name: pname, Rules: []*memorystorebetapb.AclRule{reader, writer}},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"rules"}}})
	if err != nil {
		t.Fatalf("v1beta UpdateAclPolicy: %v", err)
	}
	if up, err := upop.Wait(ctx); err != nil || len(up.GetRules()) != 2 {
		t.Fatalf("v1beta UpdateAclPolicy's Wait = %v, %v", up, err)
	}
	if rev, err := beta.GetAclPolicyRevision(ctx, &memorystorebetapb.GetAclPolicyRevisionRequest{Name: pname + "/revisions/2"}); err != nil ||
		rev.GetRevisionNumber() != 2 || len(rev.GetSnapshot().GetRules()) != 2 {
		t.Errorf("v1beta GetAclPolicyRevision(2) = %v, %v", rev, err)
	}
	var nums []int64
	for it := beta.ListAclPolicyRevisions(ctx, &memorystorebetapb.ListAclPolicyRevisionsRequest{Parent: pname}); ; {
		x, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatalf("v1beta ListAclPolicyRevisions: %v", err)
		}
		nums = append(nums, x.GetRevisionNumber())
	}
	sort.Slice(nums, func(i, j int) bool { return nums[i] < nums[j] })
	if fmt.Sprint(nums) != "[1 2]" {
		t.Errorf("v1beta ListAclPolicyRevisions numbers = %v; want 1 and 2", nums)
	}
	dpop, err := beta.DeleteAclPolicy(ctx, &memorystorebetapb.DeleteAclPolicyRequest{Name: pname})
	if err == nil {
		err = dpop.Wait(ctx)
	}
	if err != nil {
		t.Fatalf("v1beta DeleteAclPolicy: %v", err)
	}
	if _, err := beta.GetAclPolicy(ctx, &memorystorebetapb.GetAclPolicyRequest{Name: pname}); status.Code(err) != codes.NotFound {
		t.Errorf("v1beta GetAclPolicy after delete = %v; want NOT_FOUND", err)
	}

	// Certificate authorities, then a migration into the TLS instance.
	src := valkeyDisabled(t, ctx, vc, project, fmt.Sprintf("vb-src-%d", sfx), nil)
	dst := valkeyDisabled(t, ctx, vc, project, fmt.Sprintf("vb-dst-%d", sfx), func(in *memorystorepb.Instance) {
		in.TransitEncryptionMode = memorystorepb.Instance_SERVER_AUTHENTICATION
	})
	ca, err := beta.GetCertificateAuthority(ctx, &memorystorebetapb.GetCertificateAuthorityRequest{Name: dst.GetName() + "/certificateAuthority"})
	if err != nil || len(ca.GetManagedServerCa().GetCaCerts()) == 0 {
		t.Fatalf("v1beta GetCertificateAuthority = %v, %v", ca, err)
	}
	var certs []string
	for _, ch := range ca.GetManagedServerCa().GetCaCerts() {
		certs = append(certs, ch.GetCertificates()...)
	}
	if v1 := valkeyCA(t, ctx, vc, dst); strings.Join(v1, "") != strings.Join(certs, "") {
		t.Errorf("v1beta GetCertificateAuthority's certificates differ from v1's")
	}
	if regional, err := beta.GetSharedRegionalCertificateAuthority(ctx, &memorystorebetapb.GetSharedRegionalCertificateAuthorityRequest{
		Name: parent + "/sharedRegionalCertificateAuthority"}); err != nil || len(regional.GetManagedServerCa().GetCaCerts()) == 0 {
		t.Errorf("v1beta GetSharedRegionalCertificateAuthority = %v, %v", regional, err)
	}
	dc := valkeyTLSPrimary(t, dst, trustCA(t, certs)) // trusting the v1beta answer's CA
	sc2 := valkeyPrimary(t, src)
	if err := sc2.Set(ctx, "old", "1", 0).Err(); err != nil {
		t.Fatal(err)
	}
	host, ps, _ := net.SplitHostPort(valkeyEndpoint(t, src, memorystorepb.ConnectionType_CONNECTION_TYPE_PRIMARY))
	port, _ := strconv.Atoi(ps)
	mop, err := beta.StartMigration(ctx, &memorystorebetapb.StartMigrationRequest{Name: dst.GetName(),
		Source: &memorystorebetapb.StartMigrationRequest_SelfManagedSource{SelfManagedSource: &memorystorebetapb.SelfManagedSource{
			IpAddress: host, Port: int32(port), NetworkAttachment: "projects/" + project + "/regions/us-central1/networkAttachments/mig"}}})
	if err != nil {
		t.Fatalf("v1beta StartMigration: %v", err)
	}
	mig, err := waitLRO(ctx, mop)
	if err != nil {
		t.Fatalf("v1beta StartMigration operation: %v", err)
	}
	if mig.GetState() != memorystorebetapb.Instance_MIGRATING || mig.GetMigrationConfig().GetState() != memorystorebetapb.MigrationConfig_REPLICATION_ESTABLISHED {
		t.Errorf("v1beta migrating: state %v, migration_config %v", mig.GetState(), mig.GetMigrationConfig())
	}
	valkeyEventually(t, ctx, dc, "old", "1")
	if err := sc2.Set(ctx, "new", "2", 0).Err(); err != nil {
		t.Fatal(err)
	}
	valkeyEventually(t, ctx, dc, "new", "2")
	fop, err := beta.FinishMigration(ctx, &memorystorebetapb.FinishMigrationRequest{Name: dst.GetName()})
	if err != nil {
		t.Fatalf("v1beta FinishMigration: %v", err)
	}
	if mig, err = waitLRO(ctx, fop); err != nil {
		t.Fatalf("v1beta FinishMigration operation: %v", err)
	}
	if mig.GetState() != memorystorebetapb.Instance_ACTIVE || mig.GetMigrationConfig().GetState() != memorystorebetapb.MigrationConfig_MIGRATED {
		t.Errorf("v1beta migrated: state %v, migration_config %v", mig.GetState(), mig.GetMigrationConfig())
	}
	if err := dc.Set(ctx, "mine", "3", 0).Err(); err != nil {
		t.Errorf("SET over TLS after the v1beta migration: %v", err)
	}
}

// covers: google.cloud.memorystore.v1beta.Memorystore/AddTokenAuthUser, google.cloud.memorystore.v1beta.Memorystore/ListTokenAuthUsers, google.cloud.memorystore.v1beta.Memorystore/GetTokenAuthUser, google.cloud.memorystore.v1beta.Memorystore/AddAuthToken, google.cloud.memorystore.v1beta.Memorystore/ListAuthTokens, google.cloud.memorystore.v1beta.Memorystore/GetAuthToken, google.cloud.memorystore.v1beta.Memorystore/DeleteAuthToken, google.cloud.memorystore.v1beta.Memorystore/DeleteTokenAuthUser, google.cloud.memorystore.v1beta.Memorystore/BackupInstance, google.cloud.memorystore.v1beta.Memorystore/ListBackupCollections, google.cloud.memorystore.v1beta.Memorystore/GetBackupCollection, google.cloud.memorystore.v1beta.Memorystore/ListBackups, google.cloud.memorystore.v1beta.Memorystore/GetBackup, google.cloud.memorystore.v1beta.Memorystore/ExportBackup, google.cloud.memorystore.v1beta.Memorystore/DeleteBackup, google.cloud.memorystore.v1beta.Memorystore/CreateAclPolicy, google.cloud.memorystore.v1beta.Memorystore/GetAclPolicy, google.cloud.memorystore.v1beta.Memorystore/ListAclPolicies, google.cloud.memorystore.v1beta.Memorystore/UpdateAclPolicy, google.cloud.memorystore.v1beta.Memorystore/GetAclPolicyRevision, google.cloud.memorystore.v1beta.Memorystore/ListAclPolicyRevisions, google.cloud.memorystore.v1beta.Memorystore/DeleteAclPolicy
//
// TestGcloudBetaMemorystore2473 (#2473): `gcloud beta memorystore`, which
// calls memorystore.googleapis.com/v1beta, through the configuration
// `cloudburrow gcloud-setup` writes, over a TOKEN_AUTH instance:
// instances create-token-auth-user, token-auth-users list and describe,
// create-auth-token, auth-tokens list, describe and delete, token-auth-users
// delete --force; instances backup, backup-collections list and describe,
// backups list, describe, export --gcs-bucket and delete; acl-policies
// create, describe (with its deprecated version, #2473), list, update (a
// read-modify-write that sends the version back), revisions list and
// describe, and delete.
func TestGcloudBetaMemorystore2473(t *testing.T) {
	h := New(t)
	vc, project := valkeyAdminClient(t, h) // skips without the admin API
	g := newGcloudSession(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	bh := bucket(t, h, instanceStorage(t, h))
	sfx := time.Now().UnixNano() % 1e7
	p, loc := "--project="+project, "--location=us-central1"
	parent := "projects/" + project + "/locations/us-central1"
	inst := valkeyDisabled(t, ctx, vc, project, fmt.Sprintf("gvb-%d", sfx), func(in *memorystorepb.Instance) {
		in.AuthorizationMode = memorystorepb.Instance_TOKEN_AUTH
	})
	id := inst.GetName()[strings.LastIndex(inst.GetName(), "/")+1:]
	user := inst.GetName() + "/tokenAuthUsers/app"

	// Token auth users and their tokens.
	g.must("beta", "memorystore", "instances", "create-token-auth-user", id, p, loc, "--token-auth-user=app")
	if got := g.must("beta", "memorystore", "instances", "token-auth-users", "list", "--instance="+id, p, loc, "--format=value(name)"); !strings.Contains(got, "app") {
		t.Errorf("beta token-auth-users list = %q", got)
	}
	if got := strings.TrimSpace(g.must("beta", "memorystore", "instances", "token-auth-users", "describe", user, "--format=value(state)")); got != "ACTIVE" {
		t.Errorf("beta token-auth-users describe state = %q", got)
	}
	g.must("beta", "memorystore", "instances", "token-auth-users", "create-auth-token", user)
	names := strings.Fields(g.must("beta", "memorystore", "instances", "token-auth-users", "auth-tokens", "list", "--token-auth-user="+user,
		"--format=value(name)"))
	if len(names) != 2 {
		t.Fatalf("beta auth-tokens list = %v; want two tokens", names)
	}
	tokName := names[0]
	if !strings.HasPrefix(tokName, "projects/") {
		tokName = user + "/authTokens/" + tokName
	}
	tok := strings.TrimSpace(g.must("beta", "memorystore", "instances", "token-auth-users", "auth-tokens", "describe", tokName, "--format=value(token)"))
	rc := redis.NewClient(&redis.Options{Addr: valkeyEndpoint(t, inst, memorystorepb.ConnectionType_CONNECTION_TYPE_PRIMARY), Username: "app", Password: tok})
	defer rc.Close()
	if err := rc.Set(ctx, "greeting", "hello", 0).Err(); err != nil {
		t.Fatalf("SET with the token gcloud beta described: %v", err)
	}

	// Backups.
	col := inst.GetBackupCollection()
	colID := col[strings.LastIndex(col, "/")+1:]
	g.must("beta", "memorystore", "instances", "backup", id, p, loc, "--backup-id=first")
	if got := g.must("beta", "memorystore", "backup-collections", "list", p, loc, "--format=value(name)"); !strings.Contains(got, colID) {
		t.Errorf("beta backup-collections list = %q, want %s", got, colID)
	}
	if got := strings.TrimSpace(g.must("beta", "memorystore", "backup-collections", "describe", colID, p, loc, "--format=value(instance)")); got != inst.GetName() {
		t.Errorf("beta backup-collections describe instance = %q", got)
	}
	if got := g.must("beta", "memorystore", "backup-collections", "backups", "list", "--backup-collection="+colID, p, loc, "--format=value(name)"); !strings.Contains(got, "first") {
		t.Errorf("beta backups list = %q", got)
	}
	file := strings.TrimSpace(g.must("beta", "memorystore", "backup-collections", "backups", "describe", "first", "--backup-collection="+colID, p, loc,
		"--format=value(backupFiles[0].fileName)"))
	if file == "" {
		t.Fatalf("beta backups describe has no backup file")
	}
	g.must("beta", "memorystore", "backup-collections", "backups", "export", "first", "--backup-collection="+colID, p, loc, "--gcs-bucket="+bh.BucketName())
	if attrs, err := bh.Object("first/" + file).Attrs(ctx); err != nil || attrs.Size == 0 {
		t.Errorf("gcloud beta's export gs://%s/first/%s = %v, %v", bh.BucketName(), file, attrs, err)
	}
	g.must("beta", "memorystore", "backup-collections", "backups", "delete", "first", "--backup-collection="+colID, p, loc, "--quiet")
	if _, err := vc.GetBackup(ctx, &memorystorepb.GetBackupRequest{Name: col + "/backups/first"}); status.Code(err) != codes.NotFound {
		t.Errorf("GetBackup after gcloud beta's delete = %v; want NOT_FOUND", err)
	}

	// Token and user deletes.
	g.must("beta", "memorystore", "instances", "token-auth-users", "auth-tokens", "delete", tokName, "--quiet")
	gone := redis.NewClient(&redis.Options{Addr: valkeyEndpoint(t, inst, memorystorepb.ConnectionType_CONNECTION_TYPE_PRIMARY), Username: "app", Password: tok, MaxRetries: -1})
	defer gone.Close()
	if err := gone.Ping(ctx).Err(); err == nil || !strings.Contains(err.Error(), "WRONGPASS") {
		t.Errorf("PING with the token gcloud beta deleted = %v, want WRONGPASS", err)
	}
	g.must("beta", "memorystore", "instances", "token-auth-users", "delete", user, "--force", "--quiet")
	if _, err := vc.GetTokenAuthUser(ctx, &memorystorepb.GetTokenAuthUserRequest{Name: user}); status.Code(err) != codes.NotFound {
		t.Errorf("GetTokenAuthUser after gcloud beta's delete = %v; want NOT_FOUND", err)
	}

	// ACL policies.
	pid := fmt.Sprintf("gvbacl-%d", sfx)
	pname := parent + "/aclPolicies/" + pid
	t.Cleanup(func() {
		if op, err := vc.DeleteAclPolicy(context.Background(), &memorystorepb.DeleteAclPolicyRequest{Name: pname}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	g.must("beta", "memorystore", "acl-policies", "create", pid, p, loc, "--rules=username=reader,rule=on >readerpass ~app:* +@read")
	if got := strings.TrimSpace(g.must("beta", "memorystore", "acl-policies", "describe", pid, p, loc, "--format=value(state,version)")); got != "ACTIVE\t1" {
		t.Errorf("beta acl-policies describe state and version = %q, want ACTIVE 1", got)
	}
	if got := g.must("beta", "memorystore", "acl-policies", "list", p, loc, "--format=value(name)"); !strings.Contains(got, pid) {
		t.Errorf("beta acl-policies list = %q", got)
	}
	g.must("beta", "memorystore", "acl-policies", "update", pid, p, loc,
		"--rules=username=reader,rule=on >readerpass ~app:* +@read", "--rules=username=writer,rule=on >writerpass ~app:* +@all")
	pol, err := vc.GetAclPolicy(ctx, &memorystorepb.GetAclPolicyRequest{Name: pname})
	if err != nil || len(pol.GetRules()) != 2 {
		t.Errorf("GetAclPolicy after gcloud beta's update = %v, %v", pol, err)
	}
	if got := g.must("beta", "memorystore", "acl-policies", "revisions", "list", "--acl-policy="+pname, "--format=value(revisionNumber)"); strings.Join(strings.Fields(got), ",") != "1,2" &&
		strings.Join(strings.Fields(got), ",") != "2,1" {
		t.Errorf("beta acl-policies revisions list = %q; want 1 and 2", got)
	}
	if got := strings.TrimSpace(g.must("beta", "memorystore", "acl-policies", "revisions", "describe", pname+"/revisions/2", "--format=value(snapshot.version)")); got != "2" {
		t.Errorf("beta acl-policies revisions describe 2's snapshot version = %q", got)
	}
	g.must("beta", "memorystore", "acl-policies", "delete", pid, p, loc, "--quiet")
	if _, err := vc.GetAclPolicy(ctx, &memorystorepb.GetAclPolicyRequest{Name: pname}); status.Code(err) != codes.NotFound {
		t.Errorf("GetAclPolicy after gcloud beta's delete = %v; want NOT_FOUND", err)
	}
}
