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

	clusterpb "cloud.google.com/go/redis/cluster/apiv1/clusterpb"
	"github.com/redis/go-redis/v9"
	"google.golang.org/api/option"
	redisbeta "google.golang.org/api/redis/v1beta1"
)

// covers: google.cloud.redis.cluster.v1beta1.CloudRedisCluster/CreateAclPolicy, google.cloud.redis.cluster.v1beta1.CloudRedisCluster/GetAclPolicy, google.cloud.redis.cluster.v1beta1.CloudRedisCluster/ListAclPolicies, google.cloud.redis.cluster.v1beta1.CloudRedisCluster/UpdateAclPolicy, google.cloud.redis.cluster.v1beta1.CloudRedisCluster/DeleteAclPolicy, google.cloud.redis.cluster.v1beta1.CloudRedisCluster/GetAclPolicyRevision, google.cloud.redis.cluster.v1beta1.CloudRedisCluster/ListAclPolicyRevisions, google.cloud.redis.cluster.v1beta1.CloudRedisCluster/AddTokenAuthUser, google.cloud.redis.cluster.v1beta1.CloudRedisCluster/GetTokenAuthUser, google.cloud.redis.cluster.v1beta1.CloudRedisCluster/ListTokenAuthUsers, google.cloud.redis.cluster.v1beta1.CloudRedisCluster/DeleteTokenAuthUser, google.cloud.redis.cluster.v1beta1.CloudRedisCluster/AddAuthToken, google.cloud.redis.cluster.v1beta1.CloudRedisCluster/GetAuthToken, google.cloud.redis.cluster.v1beta1.CloudRedisCluster/ListAuthTokens, google.cloud.redis.cluster.v1beta1.CloudRedisCluster/DeleteAuthToken, google.cloud.redis.cluster.v1beta1.CloudRedisCluster/BackupCluster, google.cloud.redis.cluster.v1beta1.CloudRedisCluster/GetBackupCollection, google.cloud.redis.cluster.v1beta1.CloudRedisCluster/GetBackup, google.cloud.redis.cluster.v1beta1.CloudRedisCluster/ListBackups, google.cloud.redis.cluster.v1beta1.CloudRedisCluster/ExportBackup, google.cloud.redis.cluster.v1beta1.CloudRedisCluster/DeleteBackup, google.cloud.redis.cluster.v1beta1.CloudRedisCluster/GetClusterCertificateAuthority, google.cloud.redis.cluster.v1beta1.CloudRedisCluster/GetSharedRegionalCertificateAuthority, google.cloud.redis.cluster.v1beta1.CloudRedisCluster/RescheduleClusterMaintenance, google.cloud.redis.cluster.v1beta1.CloudRedisCluster/CreateCluster, google.cloud.redis.cluster.v1beta1.CloudRedisCluster/UpdateCluster
//
// TestRedisClusterOperationsV1Beta1 (#2623), in the memorystore shard:
// Google's discovery client of redis.googleapis.com/v1beta1
// (google.golang.org/api/redis/v1beta1, the only Go client of that
// version) drives every Redis Cluster method v1beta1 shares with v1 but
// the CRUD TestRedisClusterV1Beta1 covers, on one cluster of 2 shards
// with in-transit encryption on Google's shared regional CA, token auth
// and an ACL policy, each operation waited on through v1beta1's
// operations.get:
//   - ACL policies: create, get, list; the policy's user reads app:* only
//     (NOPERM on a write); patch of rules (revision 2) lets it write;
//     revisions get and list (2); delete of an attached policy is refused
//     (400, FAILED_PRECONDITION), and once the cluster is patched to drop
//     it, the delete succeeds and the user no longer logs in;
//   - the shared regional CA (locations.getSharedRegionalCertificateAuthority)
//     is the cluster's own (clusters.getCertificateAuthority), and a TLS
//     client trusting it reaches the cluster;
//   - token auth: addTokenAuthUser, addAuthToken, get and list of users and
//     tokens; the listed token logs in and a wrong one is WRONGPASS; a
//     deleted token no longer logs in; the user is deleted with force;
//   - backups: clusters.backup keeps a file per shard in the cluster's
//     backup collection (get), backups get and list, export to a bucket
//     writes each file, delete leaves a 404;
//   - rescheduleClusterMaintenance: 400 with nothing scheduled; once an
//     event is scheduled (CloudBurrow's control endpoint) SPECIFIC_TIME
//     more than 14 days after it is 400, and ten days on moves
//     maintenanceSchedule.startTime there.
func TestRedisClusterOperationsV1Beta1(t *testing.T) {
	h := New(t)
	c, project := redisClusterAdminClient(t, h) // skips without the admin API
	endpoint := h.Endpoint(EnvMemorystoreAdmin)
	if endpoint == "" {
		t.Skip("no Memorystore admin endpoint")
	}
	sc := instanceStorage(t, h)
	bh := bucket(t, h, sc)
	svc, err := redisbeta.NewService(h.Context(), option.WithEndpoint("http://"+endpoint+"/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	sfx := time.Now().UnixNano() % 1e8
	parent := "projects/" + project + "/locations/us-central1"
	wait := func(what string) func(*redisbeta.Operation, error) *redisbeta.Operation {
		return func(op *redisbeta.Operation, err error) *redisbeta.Operation {
			t.Helper()
			if err != nil {
				t.Fatalf("%s: %v", what, err)
			}
			for deadline := time.Now().Add(5 * time.Minute); !op.Done; time.Sleep(time.Second) {
				if time.Now().After(deadline) {
					t.Fatalf("%s: operation %s is not done", what, op.Name)
				}
				if op, err = svc.Projects.Locations.Operations.Get(op.Name).Context(ctx).Do(); err != nil {
					t.Fatalf("%s: operations.get: %v", what, err)
				}
			}
			if op.Error != nil {
				t.Fatalf("%s: operation failed: %v", what, op.Error.Message)
			}
			return op
		}
	}
	// opErr is an operation's start error or its failure.
	opErr := func(op *redisbeta.Operation, err error) error {
		for err == nil && !op.Done {
			time.Sleep(time.Second)
			op, err = svc.Projects.Locations.Operations.Get(op.Name).Context(ctx).Do()
		}
		if err == nil && op.Error != nil {
			return fmt.Errorf("operation failed: %d %s", op.Error.Code, op.Error.Message)
		}
		return err
	}

	// ACL policy.
	pol, err := svc.Projects.Locations.AclPolicies.Create(parent, &redisbeta.AclPolicy{Rules: []*redisbeta.AclRule{
		{Username: "reader", Rule: "on >readerpass ~app:* +@read +ping +cluster|slots +cluster|shards"}}}).
		AclPolicyId(fmt.Sprintf("b1-acl-%d", sfx)).Context(ctx).Do()
	if err != nil {
		t.Fatalf("v1beta1 aclPolicies.create: %v", err)
	}
	polName := parent + "/aclPolicies/" + fmt.Sprintf("b1-acl-%d", sfx)
	if pol.Name != polName {
		t.Errorf("aclPolicies.create named %q, want %q", pol.Name, polName)
	}
	t.Cleanup(func() {
		if _, err := svc.Projects.Locations.AclPolicies.Delete(polName).Context(context.Background()).Do(); err == nil {
			time.Sleep(2 * time.Second)
		}
	})
	if got, err := svc.Projects.Locations.AclPolicies.Get(polName).Context(ctx).Do(); err != nil || len(got.Rules) != 1 || got.Rules[0].Username != "reader" {
		t.Errorf("v1beta1 aclPolicies.get = %+v, %v", got, err)
	}
	if list, err := svc.Projects.Locations.AclPolicies.List(parent).Context(ctx).Do(); err != nil || !hasAclPolicy(list.AclPolicies, polName) {
		t.Errorf("v1beta1 aclPolicies.list = %+v, %v", list, err)
	}

	// The cluster.
	id := fmt.Sprintf("b1ops-%d", sfx)
	name := parent + "/clusters/" + id
	t.Cleanup(func() {
		if op, err := c.DeleteCluster(context.Background(), &clusterpb.DeleteClusterRequest{Name: name}); err == nil {
			_ = waitLRODone(context.Background(), op)
		}
	})
	createOp, err := svc.Projects.Locations.Clusters.Create(parent, &redisbeta.Cluster{
		ShardCount: 2, NodeType: "REDIS_SHARED_CORE_NANO", AuthorizationMode: "AUTH_MODE_TOKEN_AUTH", AclPolicy: polName,
		TransitEncryptionMode: "TRANSIT_ENCRYPTION_MODE_SERVER_AUTHENTICATION", ServerCaMode: "SERVER_CA_MODE_GOOGLE_MANAGED_SHARED_CA",
		PscConfigs:        []*redisbeta.PscConfig{{Network: "projects/" + project + "/global/networks/default"}},
		MaintenancePolicy: &redisbeta.ClusterMaintenancePolicy{WeeklyMaintenanceWindow: []*redisbeta.ClusterWeeklyMaintenanceWindow{{Day: "SUNDAY", StartTime: &redisbeta.TimeOfDay{Hours: 3}}}},
	}).ClusterId(id).Context(ctx).Do()
	wait("v1beta1 clusters.create")(createOp, err)
	cl, err := svc.Projects.Locations.Clusters.Get(name).Context(ctx).Do()
	if err != nil || cl.State != "ACTIVE" || cl.AclPolicy != polName || cl.BackupCollection == "" || len(cl.DiscoveryEndpoints) == 0 {
		t.Fatalf("v1beta1 clusters.get = %+v, %v", cl, err)
	}
	addr := net.JoinHostPort(cl.DiscoveryEndpoints[0].Address, strconv.Itoa(int(cl.DiscoveryEndpoints[0].Port)))

	// The certificate authorities.
	regional, err := svc.Projects.Locations.GetSharedRegionalCertificateAuthority(parent + "/sharedRegionalCertificateAuthority").Context(ctx).Do()
	if err != nil || regional.ManagedServerCa == nil || len(regional.ManagedServerCa.CaCerts) == 0 || len(regional.ManagedServerCa.CaCerts[0].Certificates) == 0 {
		t.Fatalf("v1beta1 getSharedRegionalCertificateAuthority = %+v, %v", regional, err)
	}
	certs := regional.ManagedServerCa.CaCerts[0].Certificates
	own, err := svc.Projects.Locations.Clusters.GetCertificateAuthority(name + "/certificateAuthority").Context(ctx).Do()
	if err != nil || own.ManagedServerCa == nil || len(own.ManagedServerCa.CaCerts) == 0 || own.ManagedServerCa.CaCerts[0].Certificates[0] != certs[0] {
		t.Errorf("v1beta1 clusters.getCertificateAuthority of a shared CA cluster = %+v, %v; want the region's", own, err)
	}
	tc := trustCA(t, certs)
	client := func(user, pass string) *redis.ClusterClient {
		rc := redis.NewClusterClient(&redis.ClusterOptions{Addrs: []string{addr}, Username: user, Password: pass, TLSConfig: tc, MaxRetries: -1})
		t.Cleanup(func() { rc.Close() })
		return rc
	}

	// Token auth.
	wait("v1beta1 clusters.addTokenAuthUser")(svc.Projects.Locations.Clusters.AddTokenAuthUser(name, &redisbeta.AddTokenAuthUserRequest{TokenAuthUser: "app"}).Context(ctx).Do())
	user := name + "/tokenAuthUsers/app"
	wait("v1beta1 tokenAuthUsers.addAuthToken")(svc.Projects.Locations.Clusters.TokenAuthUsers.AddAuthToken(user, &redisbeta.AddAuthTokenRequest{AuthToken: &redisbeta.AuthToken{}}).Context(ctx).Do())
	if u, err := svc.Projects.Locations.Clusters.TokenAuthUsers.Get(user).Context(ctx).Do(); err != nil || u.State != "ACTIVE" {
		t.Errorf("v1beta1 tokenAuthUsers.get = %+v, %v", u, err)
	}
	if l, err := svc.Projects.Locations.Clusters.TokenAuthUsers.List(name).Context(ctx).Do(); err != nil {
		t.Errorf("v1beta1 tokenAuthUsers.list: %v", err)
	} else {
		var names []string
		for _, u := range l.TokenAuthUsers {
			names = append(names, u.Name)
		}
		if !strings.Contains(strings.Join(names, ","), user) {
			t.Errorf("v1beta1 tokenAuthUsers.list = %v; want %s among them", names, user)
		}
	}
	toks, err := svc.Projects.Locations.Clusters.TokenAuthUsers.AuthTokens.List(user).Context(ctx).Do()
	if err != nil || len(toks.AuthTokens) == 0 || toks.AuthTokens[0].Token == "" {
		t.Fatalf("v1beta1 authTokens.list = %+v, %v", toks, err)
	}
	tok := toks.AuthTokens[0]
	if got, err := svc.Projects.Locations.Clusters.TokenAuthUsers.AuthTokens.Get(tok.Name).Context(ctx).Do(); err != nil || got.Token != tok.Token {
		t.Errorf("v1beta1 authTokens.get = %+v, %v", got, err)
	}
	if err := client("app", "not-the-token").Set(ctx, "x", "1", 0).Err(); err == nil || !strings.Contains(err.Error(), "WRONGPASS") {
		t.Errorf("SET with a wrong token = %v, want WRONGPASS", err)
	}
	app := client("app", tok.Token)
	clusterKeys(t, h, app, "b1", 20, true)
	if err := app.Set(ctx, "app:greeting", "hello", 0).Err(); err != nil {
		t.Fatalf("SET app:greeting with the token over TLS: %v", err)
	}

	// The ACL policy's user, then a second revision.
	reader := client("reader", "readerpass")
	if v, err := reader.Get(ctx, "app:greeting").Result(); err != nil || v != "hello" {
		t.Errorf("the policy's user GET app:greeting = %q, %v", v, err)
	}
	if err := reader.Set(ctx, "app:other", "x", 0).Err(); err == nil || !strings.Contains(err.Error(), "NOPERM") {
		t.Errorf("the policy's user SET = %v, want NOPERM", err)
	}
	wait("v1beta1 aclPolicies.patch")(svc.Projects.Locations.AclPolicies.Patch(polName, &redisbeta.AclPolicy{Rules: []*redisbeta.AclRule{
		{Username: "reader", Rule: "on >readerpass ~app:* +@read +@write +ping +cluster|slots +cluster|shards"}}}).UpdateMask("rules").Context(ctx).Do())
	eventuallyTrue(t, "the policy's user writes after the patch", func() bool { return reader.Set(ctx, "app:other", "x", 0).Err() == nil })
	if rev, err := svc.Projects.Locations.AclPolicies.Revisions.Get(polName + "/revisions/2").Context(ctx).Do(); err != nil || rev.RevisionNumber != 2 ||
		rev.Snapshot == nil || len(rev.Snapshot.Rules) != 1 || !strings.Contains(rev.Snapshot.Rules[0].Rule, "+@write") {
		t.Errorf("v1beta1 aclPolicies.revisions.get = %+v, %v", rev, err)
	}
	if revs, err := svc.Projects.Locations.AclPolicies.Revisions.List(polName).Context(ctx).Do(); err != nil || len(revs.AclPolicyRevisions) != 2 {
		t.Errorf("v1beta1 aclPolicies.revisions.list = %+v, %v; want 2 revisions", revs, err)
	}
	if _, err := svc.Projects.Locations.AclPolicies.Delete(polName).Context(ctx).Do(); googleapiCode(err) != 400 {
		t.Errorf("v1beta1 aclPolicies.delete of an attached policy = %v; want 400 (FAILED_PRECONDITION)", err)
	}

	// Backups.
	wait("v1beta1 clusters.backup")(svc.Projects.Locations.Clusters.Backup(name, &redisbeta.BackupClusterRequest{BackupId: "first"}).Context(ctx).Do())
	col, err := svc.Projects.Locations.BackupCollections.Get(cl.BackupCollection).Context(ctx).Do()
	if err != nil || col.Cluster != name {
		t.Fatalf("v1beta1 backupCollections.get = %+v, %v", col, err)
	}
	bname := cl.BackupCollection + "/backups/first"
	b, err := svc.Projects.Locations.BackupCollections.Backups.Get(bname).Context(ctx).Do()
	if err != nil || b.State != "ACTIVE" || len(b.BackupFiles) != 2 || b.ShardCount != 2 {
		t.Fatalf("v1beta1 backups.get = %+v, %v", b, err)
	}
	if l, err := svc.Projects.Locations.BackupCollections.Backups.List(cl.BackupCollection).Context(ctx).Do(); err != nil || len(l.Backups) != 1 || l.Backups[0].Name != bname {
		t.Errorf("v1beta1 backups.list = %+v, %v", l, err)
	}
	wait("v1beta1 backups.export")(svc.Projects.Locations.BackupCollections.Backups.Export(bname, &redisbeta.ExportBackupRequest{GcsBucket: bh.BucketName()}).Context(ctx).Do())
	for _, f := range b.BackupFiles {
		if _, err := bh.Object("first/" + f.FileName).Attrs(ctx); err != nil {
			t.Errorf("exported %s: %v", f.FileName, err)
		}
	}
	wait("v1beta1 backups.delete")(svc.Projects.Locations.BackupCollections.Backups.Delete(bname).Context(ctx).Do())
	if _, err := svc.Projects.Locations.BackupCollections.Backups.Get(bname).Context(ctx).Do(); googleapiCode(err) != 404 {
		t.Errorf("v1beta1 backups.get of a deleted backup = %v; want 404", err)
	}

	// Maintenance.
	resched := func(typ string, at time.Time) error {
		req := &redisbeta.RescheduleClusterMaintenanceRequest{RescheduleType: typ}
		if !at.IsZero() {
			req.ScheduleTime = at.UTC().Format(time.RFC3339)
		}
		return opErr(svc.Projects.Locations.Clusters.RescheduleClusterMaintenance(name, req).Context(ctx).Do())
	}
	if err := resched("IMMEDIATE", time.Time{}); googleapiCode(err) != 400 {
		t.Errorf("v1beta1 rescheduleClusterMaintenance with nothing scheduled = %v; want 400 (FAILED_PRECONDITION)", err)
	}
	scheduleClusterMaintenance(t, h, name, "")
	got, err := svc.Projects.Locations.Clusters.Get(name).Context(ctx).Do()
	if err != nil || got.MaintenanceSchedule == nil {
		t.Fatalf("v1beta1 clusters.get after scheduling = %+v, %v", got, err)
	}
	orig, err := time.Parse(time.RFC3339Nano, got.MaintenanceSchedule.StartTime)
	if err != nil || orig.Weekday() != time.Sunday || orig.Hour() != 3 {
		t.Fatalf("v1beta1 maintenanceSchedule.startTime = %q, %v; want a Sunday 03:00 UTC", got.MaintenanceSchedule.StartTime, err)
	}
	if err := resched("SPECIFIC_TIME", orig.Add(15*24*time.Hour)); googleapiCode(err) != 400 {
		t.Errorf("v1beta1 SPECIFIC_TIME 15 days on = %v; want 400 (INVALID_ARGUMENT)", err)
	}
	at := orig.Add(10 * 24 * time.Hour)
	if err := resched("SPECIFIC_TIME", at); err != nil {
		t.Fatalf("v1beta1 rescheduleClusterMaintenance SPECIFIC_TIME: %v", err)
	}
	if got, err := svc.Projects.Locations.Clusters.Get(name).Context(ctx).Do(); err != nil || got.MaintenanceSchedule == nil ||
		!sameTime(got.MaintenanceSchedule.StartTime, at) {
		t.Errorf("after the v1beta1 reschedule, maintenanceSchedule = %+v, %v; want start %s", got.MaintenanceSchedule, err, at)
	}

	// Token deletions.
	wait("v1beta1 authTokens.delete")(svc.Projects.Locations.Clusters.TokenAuthUsers.AuthTokens.Delete(tok.Name).Context(ctx).Do())
	gone := redis.NewClient(&redis.Options{Addr: addr, Username: "app", Password: tok.Token, TLSConfig: tc, MaxRetries: -1})
	defer gone.Close()
	if err := gone.Ping(ctx).Err(); err == nil || !strings.Contains(err.Error(), "WRONGPASS") {
		t.Errorf("PING with a deleted token = %v, want WRONGPASS", err)
	}
	wait("v1beta1 tokenAuthUsers.delete")(svc.Projects.Locations.Clusters.TokenAuthUsers.Delete(user).Force(true).Context(ctx).Do())
	if _, err := svc.Projects.Locations.Clusters.TokenAuthUsers.Get(user).Context(ctx).Do(); googleapiCode(err) != 404 {
		t.Errorf("v1beta1 tokenAuthUsers.get of a deleted user = %v; want 404", err)
	}

	// Detach the policy, then delete it.
	wait("v1beta1 clusters.patch aclPolicy")(svc.Projects.Locations.Clusters.Patch(name, &redisbeta.Cluster{}).UpdateMask("aclPolicy").Context(ctx).Do())
	eventuallyTrue(t, "the policy's user no longer logs in once detached", func() bool { return reader.Ping(ctx).Err() != nil })
	if _, err := svc.Projects.Locations.AclPolicies.Delete(polName).Context(ctx).Do(); err != nil {
		t.Errorf("v1beta1 aclPolicies.delete: %v", err)
	}
	eventuallyTrue(t, "the deleted policy is gone", func() bool {
		_, err := svc.Projects.Locations.AclPolicies.Get(polName).Context(ctx).Do()
		return googleapiCode(err) == 404
	})
}

func hasAclPolicy(ps []*redisbeta.AclPolicy, name string) bool {
	for _, p := range ps {
		if p.Name == name {
			return true
		}
	}
	return false
}

func sameTime(s string, want time.Time) bool {
	got, err := time.Parse(time.RFC3339Nano, s)
	return err == nil && got.Equal(want)
}
