//go:build compat

package compat

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	redispb "cloud.google.com/go/redis/apiv1/redispb"
	redisbeta "cloud.google.com/go/redis/apiv1beta1"
	redisbetapb "cloud.google.com/go/redis/apiv1beta1/redispb"
	"google.golang.org/api/option"
	redisbetarest "google.golang.org/api/redis/v1beta1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// covers: google.cloud.redis.v1beta1.CloudRedis/CreateInstance, google.cloud.redis.v1beta1.CloudRedis/GetInstance, google.cloud.redis.v1beta1.CloudRedis/ListInstances, google.cloud.redis.v1beta1.CloudRedis/UpdateInstance, google.cloud.redis.v1beta1.CloudRedis/GetInstanceAuthString, google.cloud.redis.v1beta1.CloudRedis/DeleteInstance
//
// TestRedisInstancesV1Beta1 (#2433): Google's official Go gRPC client of
// google.cloud.redis.v1beta1 (cloud.google.com/go/redis/apiv1beta1)
// creates a Basic instance, waits on its operation (whose response the
// client unmarshals as v1beta1's Instance, and whose metadata, read back
// over gRPC's Operations service, is google.cloud.common's with
// api_version v1beta1), reads, lists and updates it and reads its AUTH
// string; Google's REST client of redis.googleapis.com/v1beta1
// (google.golang.org/api/redis/v1beta1) reads it too; the v1 client reads
// the same instance; and the v1beta1 client deletes it.
func TestRedisInstancesV1Beta1(t *testing.T) {
	h := New(t)
	v1, project := memorystoreAdminClient(t, h) // skips without the admin API
	endpoint := h.Endpoint(EnvMemorystoreAdmin)
	if endpoint == "" {
		t.Skip("no Memorystore admin endpoint")
	}
	c, err := redisbeta.NewCloudRedisClient(h.Context(), option.WithEndpoint(endpoint), option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	rest, err := redisbetarest.NewService(h.Context(), option.WithEndpoint("http://"+endpoint+"/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	id := fmt.Sprintf("ib-%d", time.Now().UnixNano()%1e8)
	parent := "projects/" + project + "/locations/us-central1"
	name := parent + "/instances/" + id
	t.Cleanup(func() {
		if op, err := v1.DeleteInstance(h.Context(), &redispb.DeleteInstanceRequest{Name: name}); err == nil {
			_ = waitLRODone(h.Context(), op)
		}
	})
	ctx := memorystoreWait(t)
	op, err := c.CreateInstance(ctx, &redisbetapb.CreateInstanceRequest{Parent: parent, InstanceId: id,
		Instance: &redisbetapb.Instance{Tier: redisbetapb.Instance_BASIC, MemorySizeGb: 1, AuthEnabled: true, DisplayName: "beta"}})
	if err != nil {
		t.Fatalf("v1beta1 CreateInstance: %v", err)
	}
	inst, err := op.Wait(ctx)
	if err != nil {
		t.Fatalf("waiting on the v1beta1 create: %v", err)
	}
	if inst.GetName() != name || inst.GetState() != redisbetapb.Instance_READY || inst.GetDisplayName() != "beta" {
		t.Errorf("created = %v", inst)
	}
	got, err := c.LROClient.GetOperation(h.Context(), &longrunningpb.GetOperationRequest{Name: op.Name()})
	if err != nil {
		t.Fatalf("gRPC GetOperation: %v", err)
	}
	if got.GetMetadata().GetTypeUrl() != "type.googleapis.com/google.cloud.common.OperationMetadata" ||
		got.GetResponse().GetTypeUrl() != "type.googleapis.com/google.cloud.redis.v1beta1.Instance" {
		t.Errorf("the v1beta1 operation over gRPC names %s and %s", got.GetMetadata().GetTypeUrl(), got.GetResponse().GetTypeUrl())
	}
	// op.Metadata() is not asserted: v1beta1's proto declares
	// metadata_type google.protobuf.Any, so the generated client unmarshals
	// the metadata as an Any of an Any, which Google's documented
	// google.cloud.common.OperationMetadata (discovery's
	// GoogleCloudCommonOperationMetadata) is not either; the typing is
	// checked through GetOperation above.

	if g, err := c.GetInstance(h.Context(), &redisbetapb.GetInstanceRequest{Name: name}); err != nil || g.GetMemorySizeGb() != 1 || !g.GetAuthEnabled() {
		t.Errorf("v1beta1 GetInstance = %v, %v", g, err)
	}
	r, err := rest.Projects.Locations.Instances.Get(name).Context(h.Context()).Do()
	if err != nil || r.State != "READY" || r.Tier != "BASIC" || r.Host == "" {
		t.Errorf("REST v1beta1 instances.get = %+v, %v", r, err)
	}
	if v, err := v1.GetInstance(h.Context(), &redispb.GetInstanceRequest{Name: name}); err != nil || v.GetHost() != r.Host || v.GetPort() != int32(r.Port) {
		t.Errorf("v1 GetInstance of the v1beta1 instance = %v, %v", v, err)
	}
	found := false
	for it := c.ListInstances(h.Context(), &redisbetapb.ListInstancesRequest{Parent: parent}); ; {
		i, err := it.Next()
		if err != nil {
			break
		}
		found = found || i.GetName() == name
	}
	if !found {
		t.Errorf("v1beta1 ListInstances does not list %s", name)
	}
	auth, err := c.GetInstanceAuthString(authed(t, h, h.Context()), &redisbetapb.GetInstanceAuthStringRequest{Name: name})
	if err != nil || auth.GetAuthString() == "" {
		t.Errorf("v1beta1 GetInstanceAuthString = %v, %v", auth, err)
	}

	uop, err := c.UpdateInstance(ctx, &redisbetapb.UpdateInstanceRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"display_name", "labels"}},
		Instance: &redisbetapb.Instance{Name: name, DisplayName: "beta2", Labels: map[string]string{"api": "v1beta1"}}})
	if err != nil {
		t.Fatalf("v1beta1 UpdateInstance: %v", err)
	}
	if u, err := uop.Wait(ctx); err != nil || u.GetDisplayName() != "beta2" || u.GetLabels()["api"] != "v1beta1" {
		t.Errorf("after the v1beta1 update = %v, %v", u, err)
	}
	rop, err := rest.Projects.Locations.Operations.Get(uop.Name()).Context(h.Context()).Do()
	if err != nil || !strings.Contains(string(rop.Metadata), `"type.googleapis.com/google.cloud.common.OperationMetadata"`) ||
		!strings.Contains(string(rop.Metadata), `"apiVersion":"v1beta1"`) {
		t.Errorf("REST v1beta1 operations.get = %+v, %v", rop, err)
	}

	dop, err := c.DeleteInstance(ctx, &redisbetapb.DeleteInstanceRequest{Name: name})
	if err != nil {
		t.Fatalf("v1beta1 DeleteInstance: %v", err)
	}
	if err := dop.Wait(ctx); err != nil {
		t.Fatalf("waiting on the v1beta1 delete: %v", err)
	}
	if _, err := c.GetInstance(h.Context(), &redisbetapb.GetInstanceRequest{Name: name}); status.Code(err) != codes.NotFound {
		t.Errorf("v1beta1 GetInstance after delete: %v; want NotFound", err)
	}
}

// covers: google.cloud.redis.v1beta1.CloudRedis/CreateInstance, google.cloud.redis.v1beta1.CloudRedis/GetInstance, google.cloud.redis.v1beta1.CloudRedis/ListInstances, google.cloud.redis.v1beta1.CloudRedis/UpdateInstance, google.cloud.redis.v1beta1.CloudRedis/DeleteInstance
//
// TestGcloudBetaRedisInstances (#2433): `gcloud beta redis instances`,
// which calls redis.googleapis.com/v1beta1, creates a Basic instance,
// describes and lists it, resizes and relabels it and deletes it,
// through the configuration `cloudburrow gcloud-setup` writes, waiting on
// each operation as gcloud does; the official v1 gRPC client reads each
// change back.
func TestGcloudBetaRedisInstances(t *testing.T) {
	h := New(t)
	c, _ := memorystoreAdminClient(t, h) // skips without the admin API
	g := newGcloudSession(t, h)
	ctx := h.Context()
	id := fmt.Sprintf("gbi-%d", time.Now().UnixNano()%1e8)
	p, region := "--project="+g.project, "--region=us-central1"
	name := "projects/" + g.project + "/locations/us-central1/instances/" + id
	t.Cleanup(func() {
		if op, err := c.DeleteInstance(h.Context(), &redispb.DeleteInstanceRequest{Name: name}); err == nil {
			_ = waitLRODone(h.Context(), op)
		}
	})
	g.must("beta", "redis", "instances", "create", id, p, region, "--size=1", "--tier=basic", "--labels=env=dev")
	inst, err := c.GetInstance(ctx, &redispb.GetInstanceRequest{Name: name})
	if err != nil {
		t.Fatalf("GetInstance: %v", err)
	}
	if inst.GetState() != redispb.Instance_READY || inst.GetMemorySizeGb() != 1 || inst.GetLabels()["env"] != "dev" {
		t.Errorf("the created instance reads back as %v", inst)
	}
	if got := g.must("beta", "redis", "instances", "describe", id, p, region, "--format=value(state,host,port,memorySizeGb)"); !strings.Contains(got, fmt.Sprintf("READY\t%s\t%d\t1", inst.GetHost(), inst.GetPort())) {
		t.Errorf("describe = %q", got)
	}
	if got := g.must("beta", "redis", "instances", "list", p, region, "--format=value(name)"); !strings.Contains(got, id) {
		t.Errorf("list = %q", got)
	}
	// gcloud beta calls v1beta1: its HTTP log names the path. The log
	// holds the request headers, so it is not printed.
	if out, err := g.run(nil, "beta", "redis", "instances", "describe", id, p, region, "--log-http", "--format=value(name)"); err != nil ||
		!strings.Contains(out, "/v1beta1/projects/"+g.project+"/locations/us-central1/instances/"+id) {
		t.Errorf("gcloud beta redis instances describe did not call /v1beta1/ (err %v)", err)
	}
	g.must("beta", "redis", "instances", "update", id, p, region, "--size=2", "--update-labels=env=prod")
	if inst, err := c.GetInstance(ctx, &redispb.GetInstanceRequest{Name: name}); err != nil || inst.GetMemorySizeGb() != 2 || inst.GetLabels()["env"] != "prod" {
		t.Errorf("after update, GetInstance = %v, %v", inst, err)
	}
	g.must("beta", "redis", "instances", "delete", id, p, region, "--quiet")
	if _, err := c.GetInstance(ctx, &redispb.GetInstanceRequest{Name: name}); status.Code(err) != codes.NotFound {
		t.Errorf("GetInstance after delete: %v; want NotFound", err)
	}
}
