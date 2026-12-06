package redisadmin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	redispb "cloud.google.com/go/redis/apiv1/redispb"
	rmpb "cloud.google.com/go/resourcemanager/apiv3/resourcemanagerpb"

	"github.com/cloudburrow/cloudburrow/internal/service/resourcemanager"
	"github.com/cloudburrow/cloudburrow/internal/store"
)

// TestInstanceTagBindings2457 (#2457): a Redis instance's tags, given on
// create over JSON (v1 and v1beta1), are Resource Manager tag bindings on
// //redis.googleapis.com/<name>, read by TagBindings and EffectiveTags,
// named by namespaced key and short value or by IDs; a key or value that
// does not exist refuses the create with nothing made or bound; without
// Resource Manager tags are refused (UNIMPLEMENTED); and a delete removes
// the bindings.
func TestInstanceTagBindings2457(t *testing.T) {
	reg := resourcemanager.New(store.NewMemory())
	mk := func(key, value string) (*rmpb.TagKey, *rmpb.TagValue) {
		k, err := reg.CreateTagKey(&rmpb.TagKey{Parent: resourcemanager.OrganizationName, ShortName: key}, false)
		if err != nil {
			t.Fatal(err)
		}
		v, err := reg.CreateTagValue(&rmpb.TagValue{Parent: k.GetName(), ShortName: value}, false)
		if err != nil {
			t.Fatal(err)
		}
		return k, v
	}
	env, prod := mk("env", "prod")
	team, core := mk("team", "core")

	s, _, _ := newCreating(t, store.NewMemory())
	tr := Transcoder()
	s.Register(tr)
	NewInstanceV1Beta1Server(s).Register(tr)
	srv := httptest.NewServer(s.DiscoveryFields(v1beta1JSON(tr)))
	defer srv.Close()

	// No Resource Manager: refused, nothing made.
	if code, b := call(t, srv, http.MethodPost, "/v1/"+parent+"/instances?instanceId=norm",
		`{"tier":"BASIC","memorySizeGb":1,"tags":{"`+env.GetNamespacedName()+`":"prod"}}`); code != http.StatusNotImplemented {
		t.Errorf("create with tags and no Resource Manager = %d %s; want 501", code, b)
	}
	s.SetTags(func() TagBinder { return reg })

	bindings := func(name string) map[string]string {
		t.Helper()
		bs, err := reg.TagBindings(RedisFullResourcePrefix + name)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for _, b := range bs {
			out[b.GetTagValue()] = b.GetTagValueNamespacedName()
		}
		return out
	}

	// A key or value that does not exist: INVALID_ARGUMENT, nothing made.
	for _, body := range []string{
		`{"tier":"BASIC","memorySizeGb":1,"tags":{"` + env.GetNamespacedName() + `":"prod","tagKeys/999":"x"}}`,
		`{"tier":"BASIC","memorySizeGb":1,"tags":{"` + env.GetNamespacedName() + `":"staging"}}`,
		`{"tier":"BASIC","memorySizeGb":1,"tags":{"` + env.GetName() + `":"` + core.GetName() + `"}}`,
	} {
		if code, b := call(t, srv, http.MethodPost, "/v1/"+parent+"/instances?instanceId=bad", body); code != http.StatusBadRequest {
			t.Errorf("create %s = %d %s; want 400", body, code, b)
		}
	}
	if _, err := s.GetInstance(context.Background(), &redispb.GetInstanceRequest{Name: parent + "/instances/bad"}); err == nil {
		t.Error("a refused create made the instance")
	}
	if got := bindings(parent + "/instances/bad"); len(got) != 0 {
		t.Errorf("a refused create bound %v", got)
	}

	// v1: namespaced key and short value; v1beta1: IDs.
	for _, c := range []struct{ version, id, tags string }{
		{"v1", "tagged", `{"` + env.GetNamespacedName() + `":"prod","` + team.GetNamespacedName() + `":"core"}`},
		{"v1beta1", "tagged-beta", `{"` + env.GetName() + `":"` + prod.GetName() + `"}`},
	} {
		code, b := call(t, srv, http.MethodPost, "/"+c.version+"/"+parent+"/instances?instanceId="+c.id,
			`{"tier":"BASIC","memorySizeGb":1,"tags":`+c.tags+`}`)
		if code != http.StatusOK {
			t.Fatalf("%s create = %d %s", c.version, code, b)
		}
	}
	name := parent + "/instances/tagged"
	if got := bindings(name); len(got) != 2 || got[prod.GetName()] != prod.GetNamespacedName() || got[core.GetName()] != core.GetNamespacedName() {
		t.Errorf("bindings on %s = %v; want env=prod and team=core", name, got)
	}
	if got := bindings(parent + "/instances/tagged-beta"); len(got) != 1 || got[prod.GetName()] == "" {
		t.Errorf("v1beta1 bindings = %v; want env=prod", got)
	}
	eff, err := reg.EffectiveTags(RedisFullResourcePrefix + name)
	if err != nil {
		t.Fatal(err)
	}
	if len(eff) != 2 {
		t.Errorf("effective tags = %v; want 2", eff)
	}

	// A delete removes them.
	for i := 0; i < 500; i++ {
		inst, err := s.GetInstance(context.Background(), &redispb.GetInstanceRequest{Name: name})
		if err == nil && inst.GetState() == redispb.Instance_READY {
			break
		}
	}
	op, err := s.DeleteInstance(context.Background(), &redispb.DeleteInstanceRequest{Name: name})
	if err != nil {
		t.Fatal(err)
	}
	if done := wait(t, s, op); done.GetError() != nil {
		t.Fatalf("delete: %v", done.GetError())
	}
	if got := bindings(name); len(got) != 0 {
		t.Errorf("after delete the bindings are %v; want none", got)
	}
	if got := bindings(parent + "/instances/tagged-beta"); len(got) != 1 {
		t.Errorf("another instance's bindings went with it: %v", got)
	}
}
