package redisadmin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
)

// TestMemorystoreDiscoveryFields2473 (#2473): over Memorystore for Valkey's
// JSON API (v1beta here, v1 alike) an ACL policy answers its deprecated
// version, its latest revision's number, and a revision's snapshot its own;
// an instance with the policy applied answers aclPolicyInSync. Bodies that
// carry them back (gcloud's read-modify-write updates) are taken, the
// output fields ignored.
func TestMemorystoreDiscoveryFields2473(t *testing.T) {
	oldEvery := healthEvery
	healthEvery = time.Hour
	t.Cleanup(func() { healthEvery = oldEvery })
	s, _ := newHA(t)
	f := &vkNodes{t: t, nodes: map[string]*vkNode{}, byAddr: map[string]*vkNode{}}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s.EnableValkey(ctx, f, func(addr, _, _ string) ClusterNode { return vkConn{f, addr} }, nil)
	ms := NewMemorystoreServer(s)
	ops := NewOperationsServer(s)
	srv := httptest.NewServer(s.MemorystoreDiscoveryFields(NewMemorystoreRESTHandler(func(g grpc.ServiceRegistrar) {
		ms.Register(g)
		ms.RegisterV1Beta(g)
		ops.Register(g)
	})))
	defer srv.Close()
	get := func(path string) map[string]any {
		t.Helper()
		code, b := call(t, srv, http.MethodGet, path, "")
		var m map[string]any
		if code != http.StatusOK || json.Unmarshal([]byte(b), &m) != nil {
			t.Fatalf("GET %s = %d %s", path, code, b)
		}
		return m
	}
	waitOp := func(b string) {
		t.Helper()
		var op struct{ Name string }
		_ = json.Unmarshal([]byte(b), &op)
		for i := 0; i < 1000; i++ {
			if get("/memorystore/v1beta/" + op.Name)["done"] == true {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("operation %s not done", op.Name)
	}

	base := "/memorystore/v1beta/" + haParent
	policy := haParent + "/aclPolicies/pol1"
	code, b := call(t, srv, http.MethodPost, base+"/aclPolicies?aclPolicyId=pol1",
		`{"rules":[{"username":"reader","rule":"on >readerpass ~* +@read"}],"version":"7"}`)
	if code != http.StatusOK {
		t.Fatalf("create with version (output only, ignored) = %d %s", code, b)
	}
	if strings.Contains(b, `"done":false`) {
		waitOp(b)
	}
	if v := get("/memorystore/v1beta/" + policy)["version"]; v != "1" {
		t.Errorf("a new policy's version = %v, want \"1\"", v)
	}
	// gcloud's acl-policies update sends back what it read, version too.
	code, b = call(t, srv, http.MethodPatch, "/memorystore/v1beta/"+policy+"?updateMask=rules",
		`{"name":"`+policy+`","version":"1","rules":[{"username":"reader","rule":"on >readerpass ~* +@read"},{"username":"w","rule":"on >wpass ~* +@all"}]}`)
	if code != http.StatusOK {
		t.Fatalf("update with version = %d %s", code, b)
	}
	waitOp(b)
	if v := get("/memorystore/v1/" + policy)["version"]; v != "2" {
		t.Errorf("after an update the version = %v, want \"2\" (v1 too)", v)
	}
	if snap, _ := get("/memorystore/v1beta/" + policy + "/revisions/1")["snapshot"].(map[string]any); snap["version"] != "1" {
		t.Errorf("revision 1's snapshot version = %v, want \"1\"", snap["version"])
	}
	list := get("/memorystore/v1beta/" + haParent + "/aclPolicies")
	if ps, _ := list["aclPolicies"].([]any); len(ps) != 1 || ps[0].(map[string]any)["version"] != "2" {
		t.Errorf("list = %v; want the policy with version 2", list)
	}

	code, b = call(t, srv, http.MethodPost, base+"/instances?instanceId=vk-sync",
		`{"mode":"CLUSTER_DISABLED","replicaCount":0,"nodeType":"SHARED_CORE_NANO","aclPolicy":"`+policy+`","aclPolicyInSync":false,`+
			`"pscAutoConnections":[{"projectId":"test-project","network":"projects/test-project/global/networks/default"}]}`)
	if code != http.StatusOK {
		t.Fatalf("create instance with aclPolicyInSync (output only, ignored) = %d %s", code, b)
	}
	waitOp(b)
	inst := haParent + "/instances/vk-sync"
	if got := get("/memorystore/v1beta/" + inst); got["aclPolicyInSync"] != true {
		t.Errorf("an ACTIVE instance with its policy applied: aclPolicyInSync = %v, want true", got["aclPolicyInSync"])
	}
	code, b = call(t, srv, http.MethodPatch, "/memorystore/v1beta/"+inst+"?updateMask=labels", `{"name":"`+inst+`","aclPolicyInSync":true,"labels":{"a":"b"}}`)
	if code != http.StatusOK {
		t.Fatalf("update with aclPolicyInSync = %d %s", code, b)
	}
	waitOp(b)
	if got := get("/memorystore/v1/" + inst); got["labels"].(map[string]any)["a"] != "b" || got["aclPolicyInSync"] != true {
		t.Errorf("after the update: %v", got)
	}
}
