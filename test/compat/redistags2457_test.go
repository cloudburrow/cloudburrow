//go:build compat

package compat

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
	"testing"
	"time"

	redispb "cloud.google.com/go/redis/apiv1/redispb"
	rmpb "cloud.google.com/go/resourcemanager/apiv3/resourcemanagerpb"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	redisrest "google.golang.org/api/redis/v1"
)

// covers: google.cloud.redis.v1.CloudRedis/CreateInstance, google.cloud.redis.v1.CloudRedis/DeleteInstance, google.cloud.resourcemanager.v3.TagBindings/ListTagBindings, google.cloud.resourcemanager.v3.TagBindings/ListEffectiveTags
//
// TestRedisInstanceTags2457 (#2457): Memorystore for Redis Instance.tags
// ("Resource Manager tags to bind to this instance", input only, in
// redis.googleapis.com v1's discovery document) through Google's REST
// client google.golang.org/api/redis/v1, the official Resource Manager
// client cloud.google.com/go/resourcemanager/apiv3, and gcloud:
//
//   - instances.create with tags (one key by namespaced name with a
//     value's short name, one by permanent IDs) binds both values on
//     //redis.googleapis.com/projects/P/locations/L/instances/I, where
//     ListTagBindings and ListEffectiveTags (bound directly) read them;
//   - instances.get answers no tags (input only);
//   - a value that does not exist refuses the create with 400, and no
//     instance is made;
//   - a patch with tags is 400 (immutable);
//   - deleting the instance removes its bindings;
//   - `gcloud redis instances create --tags` binds its tag, which
//     `gcloud resource-manager tags bindings list --location` lists, and
//     `gcloud redis instances delete` removes it.
func TestRedisInstanceTags2457(t *testing.T) {
	h := New(t)
	v1grpc, project := memorystoreAdminClient(t, h) // skips without the admin API
	shardEndpoint(h, envMemorystoreResourceManager, EnvResourceManager)
	endpoint := h.Endpoint(EnvMemorystoreAdmin)
	v1, err := redisrest.NewService(h.Context(), option.WithEndpoint("http://"+endpoint+"/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	c := newTagClients(t, h)
	env, team := regionalTagValues(t, h, c)
	envKey := strings.TrimSuffix(env.GetNamespacedName(), "/v")
	parent := "projects/" + project + "/locations/us-central1"
	sfx := time.Now().UnixNano() % 1e7
	wait := func(name string) {
		t.Helper()
		for deadline := time.Now().Add(6 * time.Minute); ; time.Sleep(time.Second) {
			op, err := v1.Projects.Locations.Operations.Get(name).Context(h.Context()).Do()
			if err != nil {
				t.Fatalf("operations.get %s: %v", name, err)
			}
			if op.Done {
				if op.Error != nil {
					t.Fatalf("operation %s failed: %s", name, op.Error.Message)
				}
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("operation %s is not done", name)
			}
		}
	}
	bound := func(res string) []string {
		t.Helper()
		var out []string
		for it := c.bindings.ListTagBindings(h.Context(), &rmpb.ListTagBindingsRequest{Parent: res}); ; {
			b, err := it.Next()
			if err == iterator.Done {
				break
			}
			if err != nil {
				t.Fatalf("ListTagBindings(%s): %v", res, err)
			}
			out = append(out, b.GetTagValue())
		}
		sort.Strings(out)
		return out
	}

	// A value that does not exist: 400, nothing made.
	bad := fmt.Sprintf("rtag-bad-%d", sfx)
	_, err = v1.Projects.Locations.Instances.Create(parent, &redisrest.Instance{Tier: "BASIC", MemorySizeGb: 1,
		Tags: map[string]string{envKey: "no-such-value"}}).InstanceId(bad).Context(h.Context()).Do()
	if e, ok := err.(*googleapi.Error); !ok || e.Code != http.StatusBadRequest {
		t.Fatalf("create with a value that does not exist: %v; want 400", err)
	}
	if _, err := v1.Projects.Locations.Instances.Get(parent + "/instances/" + bad).Context(h.Context()).Do(); err == nil {
		t.Fatal("the instance refused for its tags was made")
	}

	id := fmt.Sprintf("rtag-%d", sfx)
	name := parent + "/instances/" + id
	res := "//redis.googleapis.com/" + name
	t.Cleanup(func() {
		if op, err := v1grpc.DeleteInstance(h.Context(), &redispb.DeleteInstanceRequest{Name: name}); err == nil {
			_ = waitLRODone(h.Context(), op)
		}
	})
	op, err := v1.Projects.Locations.Instances.Create(parent, &redisrest.Instance{Tier: "BASIC", MemorySizeGb: 1,
		Tags: map[string]string{envKey: "v", team.GetParent(): team.GetName()}}).InstanceId(id).Context(h.Context()).Do()
	if err != nil {
		t.Fatalf("instances.create with tags: %v", err)
	}
	wait(op.Name)
	want := []string{env.GetName(), team.GetName()}
	sort.Strings(want)
	if got := bound(res); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("ListTagBindings(%s) = %v; want %v", res, got, want)
	}
	effective := map[string]bool{}
	for it := c.bindings.ListEffectiveTags(h.Context(), &rmpb.ListEffectiveTagsRequest{Parent: res}); ; {
		e, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		effective[e.GetTagValue()] = e.GetInherited()
	}
	for _, v := range want {
		if inh, ok := effective[v]; !ok || inh {
			t.Errorf("ListEffectiveTags(%s) = %v; want %s bound directly", res, effective, v)
		}
	}
	got, err := v1.Projects.Locations.Instances.Get(name).Context(h.Context()).Do()
	if err != nil || len(got.Tags) != 0 {
		t.Errorf("instances.get = tags %v, %v; want none (input only)", got.Tags, err)
	}
	_, err = v1.Projects.Locations.Instances.Patch(name, &redisrest.Instance{Tags: map[string]string{envKey: "v"}}).
		UpdateMask("labels").Context(h.Context()).Do()
	if e, ok := err.(*googleapi.Error); !ok || e.Code != http.StatusBadRequest {
		t.Errorf("patch with tags: %v; want 400 (immutable)", err)
	}
	dop, err := v1.Projects.Locations.Instances.Delete(name).Context(h.Context()).Do()
	if err != nil {
		t.Fatalf("instances.delete: %v", err)
	}
	wait(dop.Name)
	if got := bound(res); len(got) != 0 {
		t.Errorf("ListTagBindings after the delete = %v; want none", got)
	}

	// gcloud.
	g := newGcloudSession(t, h)
	gid := fmt.Sprintf("rtag-g-%d", sfx)
	gparent := "--parent=//redis.googleapis.com/" + parent + "/instances/" + gid
	loc, p, region := "--location=us-central1", "--project="+project, "--region=us-central1"
	t.Cleanup(func() { _, _ = g.run(nil, "redis", "instances", "delete", gid, p, region, "--quiet") })
	g.must("redis", "instances", "create", gid, p, region, "--size=1", "--tier=basic",
		"--tags="+team.GetParent()+"="+team.GetName(), "--quiet")
	list := func() string {
		t.Helper()
		return strings.Join(strings.Fields(g.must("resource-manager", "tags", "bindings", "list", gparent, loc, "--format=value(tagValue)")), ",")
	}
	if got := list(); got != team.GetName() {
		t.Fatalf("gcloud tags bindings list = %q; want %s", got, team.GetName())
	}
	g.must("redis", "instances", "delete", gid, p, region, "--quiet")
	if got := list(); got != "" {
		t.Errorf("gcloud tags bindings list after the delete = %q; want none", got)
	}
}
