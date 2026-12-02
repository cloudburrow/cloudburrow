//go:build compat

package compat

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	memorystorepb "cloud.google.com/go/memorystore/apiv1/memorystorepb"
	clusterpb "cloud.google.com/go/redis/cluster/apiv1/clusterpb"
	"github.com/redis/go-redis/v9"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// ignoreDone is err, nil for the end of a listing.
func ignoreDone(err error) error {
	if errors.Is(err, iterator.Done) {
		return nil
	}
	return err
}

// tokenAuthAPI is what the token auth checks need of either admin API: the
// Redis Cluster API's and Memorystore for Valkey's have the same methods on
// their own messages.
type tokenAuthAPI struct {
	// users lists owner's token auth users' IDs.
	users func(ctx context.Context, owner string) ([]string, error)
	// tokens lists a user's tokens' names and values.
	tokens                                     func(ctx context.Context, user string) (names, values []string, err error)
	addUser, addToken, deleteToken, deleteUser func(ctx context.Context, name string) error
	// mode sets the owner's authorization mode: disabled, iam or token.
	mode func(ctx context.Context, owner, to string) error
}

// checkTokenAuthTurnedOn checks an owner (a cluster or an instance) whose
// token auth was just turned on by an update, as Google's
// manage-basic-auth pages document it (read 2026-12-01): a connection
// opened before still works; a new one without a token is NOAUTH; the
// default user exists with a token, which logs in alone (AUTH <token>),
// and cannot be deleted; a user made with AddTokenAuthUser has its first
// token already; a user has at most two tokens and keeps one; and the mode
// cannot be changed again.
func checkTokenAuthTurnedOn(t *testing.T, h *Harness, api tokenAuthAPI, owner, addr string, before *redis.Client) {
	t.Helper()
	ctx := memorystoreWait(t)
	if v, err := before.Get(ctx, "before").Result(); err != nil || v != "1" {
		t.Errorf("the connection opened before token auth was turned on: GET = %q, %v; want it unaffected", v, err)
	}
	none := redis.NewClient(&redis.Options{Addr: addr, MaxRetries: -1})
	defer none.Close()
	if err := none.Set(ctx, "x", "1", 0).Err(); err == nil || !strings.Contains(err.Error(), "NOAUTH") {
		t.Errorf("a new connection without a token: SET = %v, want NOAUTH", err)
	}
	users, err := api.users(ctx, owner)
	if err != nil || len(users) != 1 || users[0] != "default" {
		t.Fatalf("token auth users after turning token auth on = %v, %v; want [default]", users, err)
	}
	def := owner + "/tokenAuthUsers/default"
	_, defTok, err := api.tokens(ctx, def)
	if err != nil || len(defTok) != 1 || defTok[0] == "" {
		t.Fatalf("the default user's tokens = %v, %v; want the one generated", defTok, err)
	}
	asDefault := redis.NewClient(&redis.Options{Addr: addr, Password: defTok[0]})
	defer asDefault.Close()
	if err := asDefault.Set(ctx, "after", "2", 0).Err(); err != nil {
		t.Errorf("SET as the default user, AUTH <token>: %v", err)
	}
	if v, err := asDefault.Get(ctx, "before").Result(); err != nil || v != "1" {
		t.Errorf("GET before as the default user = %q, %v; want the data kept", v, err)
	}
	if err := api.deleteUser(ctx, def); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("DeleteTokenAuthUser of the default user = %v, want FAILED_PRECONDITION", err)
	}

	if err := api.addUser(ctx, owner); err != nil {
		t.Fatalf("AddTokenAuthUser app: %v", err)
	}
	app := owner + "/tokenAuthUsers/app"
	_, appTok, err := api.tokens(ctx, app)
	if err != nil || len(appTok) != 1 {
		t.Fatalf("app's tokens after AddTokenAuthUser = %v, %v; want its first one generated", appTok, err)
	}
	asApp := redis.NewClient(&redis.Options{Addr: addr, Username: "app", Password: appTok[0]})
	defer asApp.Close()
	if v, err := asApp.Get(ctx, "after").Result(); err != nil || v != "2" {
		t.Errorf("GET as app, AUTH app <token> = %q, %v", v, err)
	}
	if err := api.addToken(ctx, app); err != nil {
		t.Fatalf("AddAuthToken, app's second: %v", err)
	}
	if err := api.addToken(ctx, app); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("AddAuthToken, app's third = %v, want FAILED_PRECONDITION", err)
	}
	names, _, err := api.tokens(ctx, app)
	if err != nil || len(names) != 2 {
		t.Fatalf("app's tokens = %v, %v; want 2", names, err)
	}
	if err := api.deleteToken(ctx, names[0]); err != nil {
		t.Fatalf("DeleteAuthToken of one of two: %v", err)
	}
	if err := api.deleteToken(ctx, names[1]); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("DeleteAuthToken of the user's only token = %v, want FAILED_PRECONDITION", err)
	}
	for _, to := range []string{"disabled", "iam"} {
		if err := api.mode(ctx, owner, to); status.Code(err) != codes.InvalidArgument {
			t.Errorf("authorization_mode from token auth to %s = %v, want INVALID_ARGUMENT", to, err)
		}
	}
}

// covers: google.cloud.redis.cluster.v1.CloudRedisCluster/UpdateCluster, google.cloud.redis.cluster.v1.CloudRedisCluster/ListTokenAuthUsers, google.cloud.redis.cluster.v1.CloudRedisCluster/ListAuthTokens, google.cloud.redis.cluster.v1.CloudRedisCluster/AddTokenAuthUser, google.cloud.redis.cluster.v1.CloudRedisCluster/AddAuthToken, google.cloud.redis.cluster.v1.CloudRedisCluster/DeleteAuthToken, google.cloud.redis.cluster.v1.CloudRedisCluster/DeleteTokenAuthUser
//
// TestMemorystoreRedisClusterTurnOnTokenAuth1524 (#1524), with
// cloud.google.com/go/redis/cluster/apiv1 and go-redis: a cluster created
// with AUTH_MODE_DISABLED is given AUTH_MODE_TOKEN_AUTH by UpdateCluster
// (was 501), and then behaves as checkTokenAuthTurnedOn says.
func TestMemorystoreRedisClusterTurnOnTokenAuth1524(t *testing.T) {
	h := New(t)
	c, project := redisClusterAdminClient(t, h)
	parent := "projects/" + project + "/locations/us-central1"
	id := fmt.Sprintf("compat-clon-%d", time.Now().UnixNano()%1e8)
	name := parent + "/clusters/" + id
	op, err := c.CreateCluster(h.Context(), &clusterpb.CreateClusterRequest{Parent: parent, ClusterId: id, Cluster: &clusterpb.Cluster{
		ShardCount: proto.Int32(1), NodeType: clusterpb.NodeType_REDIS_SHARED_CORE_NANO}})
	if err != nil {
		t.Fatalf("CreateCluster: %v", err)
	}
	t.Cleanup(func() {
		if op, err := c.DeleteCluster(h.Context(), &clusterpb.DeleteClusterRequest{Name: name}); err == nil {
			_ = waitLRODone(h.Context(), op)
		}
	})
	cl, err := waitLRO(memorystoreWait(t), op)
	if err != nil {
		t.Fatalf("CreateCluster operation: %v", err)
	}
	ep := cl.GetDiscoveryEndpoints()[0]
	addr := net.JoinHostPort(ep.GetAddress(), strconv.Itoa(int(ep.GetPort())))
	before := redis.NewClient(&redis.Options{Addr: addr, PoolSize: 1, ConnMaxIdleTime: -1, ConnMaxLifetime: 0})
	defer before.Close()
	if err := before.Set(h.Context(), "before", "1", 0).Err(); err != nil {
		t.Fatalf("SET before turning token auth on: %v", err)
	}
	mode := func(ctx context.Context, owner, to string) error {
		m := map[string]clusterpb.AuthorizationMode{"disabled": clusterpb.AuthorizationMode_AUTH_MODE_DISABLED,
			"iam": clusterpb.AuthorizationMode_AUTH_MODE_IAM_AUTH, "token": clusterpb.AuthorizationMode_AUTH_MODE_TOKEN_AUTH}[to]
		op, err := c.UpdateCluster(ctx, &clusterpb.UpdateClusterRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"authorization_mode"}},
			Cluster: &clusterpb.Cluster{Name: owner, AuthorizationMode: m}})
		if err != nil {
			return err
		}
		_, err = op.Wait(ctx)
		return err
	}
	if err := mode(memorystoreWait(t), name, "token"); err != nil {
		t.Fatalf("UpdateCluster authorization_mode AUTH_MODE_TOKEN_AUTH: %v", err)
	}
	if got, err := c.GetCluster(h.Context(), &clusterpb.GetClusterRequest{Name: name}); err != nil ||
		got.GetAuthorizationMode() != clusterpb.AuthorizationMode_AUTH_MODE_TOKEN_AUTH {
		t.Fatalf("GetCluster after the update = %v, %v", got.GetAuthorizationMode(), err)
	}
	checkTokenAuthTurnedOn(t, h, tokenAuthAPI{
		users: func(ctx context.Context, owner string) ([]string, error) {
			var out []string
			for it := c.ListTokenAuthUsers(ctx, &clusterpb.ListTokenAuthUsersRequest{Parent: owner}); ; {
				u, err := it.Next()
				if err != nil {
					return out, ignoreDone(err)
				}
				out = append(out, u.GetName()[strings.LastIndex(u.GetName(), "/")+1:])
			}
		},
		tokens: func(ctx context.Context, user string) (names, values []string, err error) {
			for it := c.ListAuthTokens(ctx, &clusterpb.ListAuthTokensRequest{Parent: user}); ; {
				tk, err := it.Next()
				if err != nil {
					return names, values, ignoreDone(err)
				}
				names, values = append(names, tk.GetName()), append(values, tk.GetToken())
			}
		},
		addUser: func(ctx context.Context, owner string) error {
			op, err := c.AddTokenAuthUser(ctx, &clusterpb.AddTokenAuthUserRequest{Cluster: owner, TokenAuthUser: "app"})
			if err == nil {
				_, err = op.Wait(ctx)
			}
			return err
		},
		addToken: func(ctx context.Context, user string) error {
			op, err := c.AddAuthToken(ctx, &clusterpb.AddAuthTokenRequest{TokenAuthUser: user, AuthToken: &clusterpb.AuthToken{}})
			if err == nil {
				_, err = op.Wait(ctx)
			}
			return err
		},
		deleteToken: func(ctx context.Context, name string) error {
			op, err := c.DeleteAuthToken(ctx, &clusterpb.DeleteAuthTokenRequest{Name: name})
			if err == nil {
				err = op.Wait(ctx)
			}
			return err
		},
		deleteUser: func(ctx context.Context, name string) error {
			op, err := c.DeleteTokenAuthUser(ctx, &clusterpb.DeleteTokenAuthUserRequest{Name: name, Force: true})
			if err == nil {
				err = op.Wait(ctx)
			}
			return err
		},
		mode: mode,
	}, name, addr, before)
}

// covers: google.cloud.memorystore.v1.Memorystore/UpdateInstance, google.cloud.memorystore.v1.Memorystore/ListTokenAuthUsers, google.cloud.memorystore.v1.Memorystore/ListAuthTokens, google.cloud.memorystore.v1.Memorystore/AddTokenAuthUser, google.cloud.memorystore.v1.Memorystore/AddAuthToken, google.cloud.memorystore.v1.Memorystore/DeleteAuthToken, google.cloud.memorystore.v1.Memorystore/DeleteTokenAuthUser
//
// TestMemorystoreValkeyTurnOnTokenAuth1524 (#1524), with
// cloud.google.com/go/memorystore/apiv1 and go-redis: a CLUSTER_DISABLED
// instance with a replica, created with AUTH_DISABLED, is given TOKEN_AUTH
// by UpdateInstance (was 400, immutable), and then behaves as
// checkTokenAuthTurnedOn says; its replica still replicates, now with the
// service's own password, and the reader endpoint serves a key written
// after the change to the default user's token.
func TestMemorystoreValkeyTurnOnTokenAuth1524(t *testing.T) {
	h := New(t)
	c, project := valkeyAdminClient(t, h)
	parent := "projects/" + project + "/locations/us-central1"
	id := fmt.Sprintf("compat-vkon-%d", time.Now().UnixNano()%1e8)
	name := parent + "/instances/" + id
	op, err := c.CreateInstance(h.Context(), &memorystorepb.CreateInstanceRequest{Parent: parent, InstanceId: id, Instance: &memorystorepb.Instance{
		Mode: memorystorepb.Instance_CLUSTER_DISABLED, ReplicaCount: proto.Int32(1), NodeType: memorystorepb.Instance_SHARED_CORE_NANO,
		PscAutoConnections: []*memorystorepb.PscAutoConnection{{ProjectId: project, Network: "projects/" + project + "/global/networks/default"}}}})
	if err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}
	t.Cleanup(func() {
		if op, err := c.DeleteInstance(h.Context(), &memorystorepb.DeleteInstanceRequest{Name: name}); err == nil {
			_ = waitLRODone(h.Context(), op)
		}
	})
	inst, err := waitLRO(memorystoreWait(t), op)
	if err != nil {
		t.Fatalf("CreateInstance operation: %v", err)
	}
	addr := valkeyEndpoint(t, inst, memorystorepb.ConnectionType_CONNECTION_TYPE_PRIMARY)
	before := redis.NewClient(&redis.Options{Addr: addr, PoolSize: 1, ConnMaxIdleTime: -1})
	defer before.Close()
	if err := before.Set(h.Context(), "before", "1", 0).Err(); err != nil {
		t.Fatalf("SET before turning token auth on: %v", err)
	}
	mode := func(ctx context.Context, owner, to string) error {
		m := map[string]memorystorepb.Instance_AuthorizationMode{"disabled": memorystorepb.Instance_AUTH_DISABLED,
			"iam": memorystorepb.Instance_IAM_AUTH, "token": memorystorepb.Instance_TOKEN_AUTH}[to]
		op, err := c.UpdateInstance(ctx, &memorystorepb.UpdateInstanceRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"authorization_mode"}},
			Instance: &memorystorepb.Instance{Name: owner, AuthorizationMode: m}})
		if err != nil {
			return err
		}
		_, err = op.Wait(ctx)
		return err
	}
	if err := mode(memorystoreWait(t), name, "token"); err != nil {
		t.Fatalf("UpdateInstance authorization_mode TOKEN_AUTH: %v", err)
	}
	if got, err := c.GetInstance(h.Context(), &memorystorepb.GetInstanceRequest{Name: name}); err != nil ||
		got.GetAuthorizationMode() != memorystorepb.Instance_TOKEN_AUTH {
		t.Fatalf("GetInstance after the update = %v, %v", got.GetAuthorizationMode(), err)
	}
	checkTokenAuthTurnedOn(t, h, tokenAuthAPI{
		users: func(ctx context.Context, owner string) ([]string, error) {
			var out []string
			for it := c.ListTokenAuthUsers(ctx, &memorystorepb.ListTokenAuthUsersRequest{Parent: owner}); ; {
				u, err := it.Next()
				if err != nil {
					return out, ignoreDone(err)
				}
				out = append(out, u.GetName()[strings.LastIndex(u.GetName(), "/")+1:])
			}
		},
		tokens: func(ctx context.Context, user string) (names, values []string, err error) {
			for it := c.ListAuthTokens(ctx, &memorystorepb.ListAuthTokensRequest{Parent: user}); ; {
				tk, err := it.Next()
				if err != nil {
					return names, values, ignoreDone(err)
				}
				names, values = append(names, tk.GetName()), append(values, tk.GetToken())
			}
		},
		addUser: func(ctx context.Context, owner string) error {
			op, err := c.AddTokenAuthUser(ctx, &memorystorepb.AddTokenAuthUserRequest{Instance: owner, TokenAuthUser: "app"})
			if err == nil {
				_, err = op.Wait(ctx)
			}
			return err
		},
		addToken: func(ctx context.Context, user string) error {
			op, err := c.AddAuthToken(ctx, &memorystorepb.AddAuthTokenRequest{TokenAuthUser: user, AuthToken: &memorystorepb.AuthToken{}})
			if err == nil {
				_, err = op.Wait(ctx)
			}
			return err
		},
		deleteToken: func(ctx context.Context, name string) error {
			op, err := c.DeleteAuthToken(ctx, &memorystorepb.DeleteAuthTokenRequest{Name: name})
			if err == nil {
				err = op.Wait(ctx)
			}
			return err
		},
		deleteUser: func(ctx context.Context, name string) error {
			op, err := c.DeleteTokenAuthUser(ctx, &memorystorepb.DeleteTokenAuthUserRequest{Name: name, Force: true})
			if err == nil {
				err = op.Wait(ctx)
			}
			return err
		},
		mode: mode,
	}, name, addr, before)

	// The replica replicates with the service's own password: a key the
	// default user writes is read from the reader endpoint.
	toks := c.ListAuthTokens(h.Context(), &memorystorepb.ListAuthTokensRequest{Parent: name + "/tokenAuthUsers/default"})
	tk, err := toks.Next()
	if err != nil {
		t.Fatalf("ListAuthTokens of default: %v", err)
	}
	w := redis.NewClient(&redis.Options{Addr: addr, Password: tk.GetToken()})
	defer w.Close()
	if err := w.Set(h.Context(), "replicated", "yes", 0).Err(); err != nil {
		t.Fatalf("SET replicated: %v", err)
	}
	reader := redis.NewClient(&redis.Options{Addr: valkeyEndpoint(t, inst, memorystorepb.ConnectionType_CONNECTION_TYPE_READER), Password: tk.GetToken()})
	defer reader.Close()
	var v string
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		if v, _ = reader.Get(h.Context(), "replicated").Result(); v == "yes" {
			break
		}
	}
	if v != "yes" {
		t.Errorf("the reader GET replicated = %q, want yes (replicated after token auth was turned on)", v)
	}
}

// TestGcloudMemorystoreTurnOnTokenAuth1524 (#1524): through the
// configuration `cloudburrow` writes, the command Google's Valkey
// manage-basic-auth page gives: gcloud memorystore instances update
// --authorization-mode=token-auth turns token auth on; token-auth-users list
// then lists the default user, and the token auth-tokens list prints for it
// logs a go-redis client in with AUTH <token>; --authorization-mode=
// auth-disabled afterwards is refused. (Redis Cluster's page has you run
// gcloud beta redis clusters update --auth-mode=token-auth, on v1beta1,
// which is not served; GA's update takes --auth-mode but sends no update
// mask for it, so it is refused, INVALID_ARGUMENT, here.)
// covers: google.cloud.memorystore.v1.Memorystore/UpdateInstance, google.cloud.memorystore.v1.Memorystore/ListTokenAuthUsers, google.cloud.memorystore.v1.Memorystore/ListAuthTokens
func TestGcloudMemorystoreTurnOnTokenAuth1524(t *testing.T) {
	h := New(t)
	vc, _ := valkeyAdminClient(t, h) // skips without the admin API
	g := newGcloudSession(t, h)
	sfx := time.Now().UnixNano() % 1e8
	p := "--project=" + g.project
	loc := "--location=us-central1"

	vid := fmt.Sprintf("gvkon-%d", sfx)
	vname := "projects/" + g.project + "/locations/us-central1/instances/" + vid
	t.Cleanup(func() {
		if op, err := vc.DeleteInstance(h.Context(), &memorystorepb.DeleteInstanceRequest{Name: vname}); err == nil {
			_ = waitLRODone(h.Context(), op)
		}
	})
	g.must("memorystore", "instances", "create", vid, p, loc, "--shard-count=1", "--replica-count=0", "--node-type=shared-core-nano",
		"--psc-auto-connections=network=projects/"+g.project+"/global/networks/default,projectId="+g.project)
	g.must("memorystore", "instances", "update", vid, p, loc, "--authorization-mode=token-auth")
	if got := strings.TrimSpace(g.must("memorystore", "instances", "token-auth-users", "list", "--instance="+vid, p, loc, "--format=value(name)")); !strings.HasSuffix(got, "/tokenAuthUsers/default") {
		t.Errorf("memorystore instances token-auth-users list = %q, want the default user", got)
	}
	vtok := strings.TrimSpace(g.must("memorystore", "instances", "token-auth-users", "auth-tokens", "list", "--token-auth-user=default",
		"--instance="+vid, p, loc, "--format=value(token)"))
	inst, err := vc.GetInstance(h.Context(), &memorystorepb.GetInstanceRequest{Name: vname})
	if err != nil || vtok == "" || inst.GetAuthorizationMode() != memorystorepb.Instance_TOKEN_AUTH {
		t.Fatalf("GetInstance = %v, %v; default token %q", inst.GetAuthorizationMode(), err, vtok)
	}
	vep := inst.GetDiscoveryEndpoints()[0]
	c2 := redis.NewClusterClient(&redis.ClusterOptions{Addrs: []string{net.JoinHostPort(vep.GetAddress(), strconv.Itoa(int(vep.GetPort())))}, Password: vtok})
	defer c2.Close()
	if err := c2.Set(h.Context(), "k", "v", 0).Err(); err != nil {
		t.Errorf("SET on the instance with the default user's token gcloud listed: %v", err)
	}
	if out, err := g.run(nil, "memorystore", "instances", "update", vid, p, loc, "--authorization-mode=auth-disabled"); err == nil {
		t.Errorf("memorystore instances update --authorization-mode=auth-disabled after token auth succeeded: %s", out)
	}
}
