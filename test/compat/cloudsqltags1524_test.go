//go:build compat

package compat

import (
	"fmt"
	"net/http"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	rmpb "cloud.google.com/go/resourcemanager/apiv3/resourcemanagerpb"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"
	sqladmin "google.golang.org/api/sqladmin/v1"
)

// sqlTagValues are the values bound to resource, a full resource name.
func sqlTagValues(t *testing.T, h *Harness, c tagClients, resource string) []string {
	t.Helper()
	var out []string
	for it := c.bindings.ListTagBindings(h.Context(), &rmpb.ListTagBindingsRequest{Parent: resource}); ; {
		b, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatalf("ListTagBindings(%s): %v", resource, err)
		}
		out = append(out, b.GetTagValue())
	}
	sort.Strings(out)
	return out
}

// sqlExtraTagValue is a value of a third organization tag key, beside
// regionalTagValues' two.
func sqlExtraTagValue(t *testing.T, h *Harness, c tagClients) *rmpb.TagValue {
	t.Helper()
	ctx := h.Context()
	kop, err := c.keys.CreateTagKey(ctx, &rmpb.CreateTagKeyRequest{TagKey: &rmpb.TagKey{Parent: localOrg, ShortName: v1ID(h, "rextra-")}})
	if err != nil {
		t.Fatal(err)
	}
	k, err := kop.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	vop, err := c.values.CreateTagValue(ctx, &rmpb.CreateTagValueRequest{TagValue: &rmpb.TagValue{Parent: k.GetName(), ShortName: "v"}})
	if err != nil {
		t.Fatal(err)
	}
	v, err := vop.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if op, err := c.values.DeleteTagValue(ctx, &rmpb.DeleteTagValueRequest{Name: v.GetName()}); err == nil {
			_, _ = op.Wait(ctx)
		}
		if op, err := c.keys.DeleteTagKey(ctx, &rmpb.DeleteTagKeyRequest{Name: k.GetName()}); err == nil {
			_, _ = op.Wait(ctx)
		}
	})
	return v
}

// TestCloudSQLInstanceTags1524: DatabaseInstance.tags, through the official
// google.golang.org/api/sqladmin/v1 and Resource Manager clients, as
// https://docs.cloud.google.com/sql/docs/mysql/manage-tags documents them
// (read 2026-11-30):
//
//   - instances.insert with tags (one key by namespaced name with a value's
//     short name, one by permanent IDs) binds both values on the instance's
//     full resource name, //sqladmin.googleapis.com/projects/P/instances/I,
//     where ListTagBindings and ListEffectiveTags read them;
//   - instances.get answers no tags (the field is input only);
//   - a value that does not exist refuses the insert with 400, and no
//     instance is made;
//   - a patch with tags is 400 (immutable); a binding made through Resource
//     Manager afterwards is listed beside them;
//   - deleting the instance removes its bindings.
//
// covers: sql.instances.insert, sql.instances.get, sql.instances.patch, sql.instances.delete, google.cloud.resourcemanager.v3.TagBindings/ListTagBindings, google.cloud.resourcemanager.v3.TagBindings/ListEffectiveTags, google.cloud.resourcemanager.v3.TagBindings/CreateTagBinding
func TestCloudSQLInstanceTags1524(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvSQLAdmin) == "" || os.Getenv(EnvCloudSQL) == "" {
		t.Skip("needs --services cloudsql")
	}
	// Resource Manager as the sql shard's SQL_RESOURCEMANAGER: RESOURCEMANAGER
	// alone is exported only by the storage and iam shards, which serve no
	// Cloud SQL, so these ran in no shard (main CI 46893405408).
	shardEndpoint(h, envSQLResourceManager, EnvResourceManager)
	svc := sqlAdminService(t, h)
	project := h.Project()
	c := newTagClients(t, h)
	env, team := regionalTagValues(t, h, c)
	extra := sqlExtraTagValue(t, h, c)
	envKey := strings.TrimSuffix(env.GetNamespacedName(), "/v")
	name := fmt.Sprintf("tagged-%d", time.Now().UnixNano()%1e6)
	res := "//sqladmin.googleapis.com/projects/" + project + "/instances/" + name

	_, err := svc.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: name + "-bad", DatabaseVersion: "POSTGRES_17",
		RootPassword: pgRootPassword, Settings: &sqladmin.Settings{Tier: "db-custom-1-3840"},
		Tags: map[string]string{envKey: "no-such-value"}}).Do()
	if e, ok := err.(*googleapi.Error); !ok || e.Code != http.StatusBadRequest {
		t.Fatalf("insert with a value that does not exist: %v; want 400", err)
	}
	if _, err := svc.Instances.Get(project, name+"-bad").Do(); err == nil {
		t.Fatalf("the instance refused for its tags was made")
	}

	got := createSQLInstance(t, svc, project, &sqladmin.DatabaseInstance{Name: name, DatabaseVersion: "POSTGRES_17",
		RootPassword: pgRootPassword, Settings: &sqladmin.Settings{Tier: "db-custom-1-3840"},
		Tags: map[string]string{envKey: "v", team.GetParent(): team.GetName()}})
	if len(got.Tags) != 0 {
		t.Errorf("get answered tags %v; the field is input only", got.Tags)
	}
	want := []string{env.GetName(), team.GetName()}
	sort.Strings(want)
	if b := sqlTagValues(t, h, c, res); strings.Join(b, ",") != strings.Join(want, ",") {
		t.Fatalf("ListTagBindings(%s) = %v; want %v", res, b, want)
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

	_, err = svc.Instances.Patch(project, name, &sqladmin.DatabaseInstance{Tags: map[string]string{team.GetParent(): team.GetName()}}).Do()
	if e, ok := err.(*googleapi.Error); !ok || e.Code != http.StatusBadRequest {
		t.Errorf("patch of tags: %v; want 400 (immutable)", err)
	}
	op, err := c.bindings.CreateTagBinding(h.Context(), &rmpb.CreateTagBindingRequest{TagBinding: &rmpb.TagBinding{Parent: res, TagValue: extra.GetName()}})
	if err == nil {
		_, err = op.Wait(h.Context())
	}
	if err != nil {
		t.Fatalf("CreateTagBinding(%s): %v", res, err)
	}
	if b := sqlTagValues(t, h, c, res); len(b) != 3 {
		t.Errorf("ListTagBindings after attaching %s = %v; want 3", extra.GetName(), b)
	}

	d, err := svc.Instances.Delete(project, name).Do()
	if err != nil {
		t.Fatal(err)
	}
	waitSQLOp(t, svc, project, d)
	if b := sqlTagValues(t, h, c, res); len(b) != 0 {
		t.Errorf("ListTagBindings after the instance was deleted = %v; want none", b)
	}
}

// TestGcloudSQLInstanceTags1524: `gcloud sql instances create --tags`, as
// Google's manage-tags page creates an instance with a tag, then `gcloud
// resource-manager tags bindings list --parent=//sqladmin.googleapis.com/...
// --location=us-central1` lists it, detach and attach work through
// `tags bindings delete` and `create`, all through the configuration
// `cloudburrow gcloud-setup` writes.
// covers: sql.instances.insert, sql.instances.delete, google.cloud.resourcemanager.v3.TagBindings/ListTagBindings, google.cloud.resourcemanager.v3.TagBindings/CreateTagBinding, google.cloud.resourcemanager.v3.TagBindings/DeleteTagBinding
func TestGcloudSQLInstanceTags1524(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvCloudSQL) == "" {
		t.Skip("needs --services cloudsql")
	}
	// Resource Manager as the sql shard's SQL_RESOURCEMANAGER: RESOURCEMANAGER
	// alone is exported only by the storage and iam shards, which serve no
	// Cloud SQL, so these ran in no shard (main CI 46893405408).
	shardEndpoint(h, envSQLResourceManager, EnvResourceManager)
	c := newTagClients(t, h)
	g := newGcloudSession(t, h)
	env, team := regionalTagValues(t, h, c)
	name := fmt.Sprintf("gcloud-tags-%d", time.Now().UnixNano()%1e6)
	parent := "--parent=//sqladmin.googleapis.com/projects/" + g.project + "/instances/" + name
	loc := "--location=us-central1"

	g.must("sql", "instances", "create", name, "--project", g.project, "--database-version=POSTGRES_17",
		"--root-password=Root-pass1", "--tier=db-custom-1-3840", "--region=us-central1",
		"--tags="+env.GetParent()+"="+env.GetName(), "--quiet")
	defer g.run(nil, "sql", "instances", "delete", name, "--project", g.project, "--quiet")
	list := func() string {
		t.Helper()
		return strings.Join(strings.Fields(g.must("resource-manager", "tags", "bindings", "list", parent, loc, "--format=value(tagValue)")), ",")
	}
	if got := list(); got != env.GetName() {
		t.Fatalf("tags bindings list = %q; want %s", got, env.GetName())
	}
	g.must("resource-manager", "tags", "bindings", "create", "--tag-value="+team.GetNamespacedName(), parent, loc)
	g.must("resource-manager", "tags", "bindings", "delete", "--tag-value="+env.GetName(), parent, loc)
	if got := list(); got != team.GetName() {
		t.Errorf("after attaching %s and detaching %s: %q", team.GetName(), env.GetName(), got)
	}
	g.must("sql", "instances", "delete", name, "--project", g.project, "--quiet")
	if got := list(); got != "" {
		t.Errorf("tags bindings list after the instance was deleted = %q; want none", got)
	}
}
