package assetinv

import (
	"context"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/asset/apiv1/assetpb"
	"cloud.google.com/go/iam/apiv1/iampb"

	"github.com/cloudburrow/cloudburrow/internal/iampolicy"
	"github.com/cloudburrow/cloudburrow/internal/store"
)

func TestTokens(t *testing.T) {
	// The query syntax page's tokenization examples.
	for in, want := range map[string][]string{
		"us-central1":           {"us", "central1"},
		"alex-2020@EXAMPLE.com": {"alex", "2020", "example", "com"},
		"google.com/cloud":      {"google", "com", "cloud"},
		"compute&storage":       {"compute&storage"},
		"ALEX_test@example.com": {"alex_test", "example", "com"},
		"instance/_my_vm_":      {"instance", "_my_vm_"},
		"$%^*-!":                nil,
		"compute*storage":       {"compute", "storage"},
	} {
		if got := Tokens(in); !reflect.DeepEqual(got, want) && !(len(got) == 0 && len(want) == 0) {
			t.Errorf("Tokens(%q) = %q, want %q", in, got, want)
		}
	}
}

func doc() Doc {
	r := Derive(Resource{Name: "//compute.googleapis.com/projects/p/zones/us-central1-a/instances/instance-1",
		AssetType: "compute.googleapis.com/Instance", Location: "us-central1-a", Ancestors: []string{"projects/123", "folders/9", "organizations/1"},
		Data: map[string]any{"name": "instance-1", "status": "RUNNING", "description": "An important instance",
			"labels": map[string]any{"env": "prod"}, "tags": map[string]any{"items": []any{"internal"}},
			"creationTimestamp": "2021-01-01T00:00:00Z"}})
	return SearchDoc(r.SearchResult())
}

func TestQueryMatches(t *testing.T) {
	d := doc()
	for q, want := range map[string]bool{
		"":                           true,
		"location:US-Central1-A":     true,
		`location:"us central1 a"`:   true,
		"location:(central1 us a)":   true,
		`location:(a "us central1")`: true,
		"location:us-central*":       true,
		"location=US-central1-a":     false,
		"location=us-central1":       false,
		"location=us-central1-a":     true,
		"name:instance-1":            true,
		"name:instance 1":            true,
		"labels:prod":                true,
		"labels:env":                 true,
		"labels.env:prod":            true,
		"labels.env:*":               true,
		"labels.team:*":              false,
		"labels.env=prod":            true,
		"networkTags:internal":       true,
		"state:RUNNING":              true,
		"NOT state:RUNNING":          false,
		"state:(RUNNING OR STOPPED)": true,
		"important":                  true,
		"Impor*":                     true,

		"Important location:(us-west1 OR global)": false,
		"createTime=1609459200":                   true,
		"createTime=2021-01-01":                   true,
		`createTime="2021-01-01T00:00:00"`:        true,
		"createTime>2020-12-31":                   true,
		"createTime<1609459200":                   false,
		"project:123":                             true,
		"folders:(9 OR 10)":                       true,
		"organization:1":                          true,
		"description:\"important instance\"":      true,
		"description:\"instance important\"":      false,
	} {
		p, err := Parse(q, ResourceGrammar)
		if err != nil {
			t.Errorf("Parse(%q): %v", q, err)
			continue
		}
		if got := p.Matches(d); got != want {
			t.Errorf("%q matches = %v, want %v", q, got, want)
		}
	}
}

func TestQueryRefused(t *testing.T) {
	for _, q := range []string{
		"state:(RUNNING STOPPED OR x)",
		"nosuch:x",
		"location>x",
		`name:"open`,
		"(name:x",
		"createTime>yesterday",
		"a:1 b:2",
	} {
		if _, err := Parse(q, ResourceGrammar); err == nil {
			t.Errorf("Parse(%q) succeeded", q)
		}
	}
	if _, err := Parse("NOT policy:x", IAMGrammar); err == nil {
		t.Error("NOT in an IAM search was accepted")
	}
	if _, err := Parse("policy=x", IAMGrammar); err == nil {
		t.Error("policy= was accepted")
	}
	long := "name:x"
	for i := 0; i < 10; i++ {
		long += " name:x"
	}
	if _, err := Parse(long, ResourceGrammar); err == nil {
		t.Error("11 comparisons were accepted")
	}
}

func TestIAMQuery(t *testing.T) {
	res := &assetpb.IamPolicySearchResult{Resource: "//cloudresourcemanager.googleapis.com/projects/p", Project: "projects/123"}
	b := &iampb.Binding{Role: "roles/storage.admin", Members: []string{"user:amy@example.com", "allUsers"}}
	d := BindingDoc(res, b, []string{"storage.buckets.update", "storage.objects.get"})
	for q, want := range map[string]bool{
		"policy:amy@example.com":                         true,
		`policy:"user:amy@example.com"`:                  true,
		"policy:roles/storage.admin":                     true,
		"policy:(roles/owner amy@example.com)":           false,
		"policy:(amy OR bola)":                           true,
		"policy.role.permissions:storage.buckets.update": true,
		"policy.role.permissions:upd*":                   true,
		"memberTypes:allUsers":                           true,
		"memberTypes:group":                              false,
		"roles=roles/storage.admin":                      true,
		"resource:p policy:amy":                          true,
		"buckets":                                        false, // free text skips permissions
	} {
		p, err := Parse(q, IAMGrammar)
		if err != nil {
			t.Errorf("Parse(%q): %v", q, err)
			continue
		}
		if got := p.Matches(d); got != want {
			t.Errorf("%q matches = %v, want %v", q, got, want)
		}
	}
	p, _ := Parse("policy.role.permissions:storage.buckets.update", IAMGrammar)
	if got := p.MatchedPermissions([]string{"storage.buckets.update", "storage.objects.get"}); !reflect.DeepEqual(got, []string{"storage.buckets.update"}) {
		t.Errorf("MatchedPermissions = %q", got)
	}
}

func TestParseTypes(t *testing.T) {
	f, err := ParseTypes([]string{"compute.googleapis.com.*"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !f.Matches("compute.googleapis.com/Instance") || f.Matches("storage.googleapis.com/Bucket") {
		t.Error("compute.googleapis.com.* is not a prefix")
	}
	f, _ = ParseTypes([]string{".*Instance"}, nil)
	if !f.Matches("sqladmin.googleapis.com/Instance") || f.Matches("compute.googleapis.com/InstanceGroup") {
		t.Error(".*Instance is not anchored")
	}
	if _, err := ParseTypes([]string{"nothing.*Here"}, nil); err == nil {
		t.Error("a regex matching no type was accepted")
	}
	if _, err := ParseTypes([]string{"new.googleapis.com/Thing"}, nil); err != nil {
		t.Errorf("a literal type was refused: %v", err)
	}
	if _, err := ParseTypes([]string{"("}, nil); err == nil {
		t.Error("an invalid regex was accepted")
	}
}

func TestHistory(t *testing.T) {
	h := &History{St: store.NewMemory()}
	mk := func(label string) *assetpb.Asset {
		a, err := Resource{Name: "//storage.googleapis.com/b", AssetType: "storage.googleapis.com/Bucket",
			Data:      map[string]any{"name": "b", "labels": map[string]any{"l": label}},
			IAMPolicy: &iampolicy.Stored{Bindings: []iampolicy.Binding{{Role: "roles/owner", Members: []string{"user:a@example.com"}}}}}.Asset(time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	t0 := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	steps := []struct {
		at    time.Time
		asset *assetpb.Asset
	}{{t0, mk("a")}, {t0.Add(time.Minute), mk("a")}, {t0.Add(2 * time.Minute), mk("b")}, {t0.Add(3 * time.Minute), nil}}
	for _, s := range steps {
		var as []*assetpb.Asset
		if s.asset != nil {
			as = append(as, s.asset)
		}
		if err := h.Record("projects/p", as, s.at, func(string) bool { return true }); err != nil {
			t.Fatal(err)
		}
	}
	vs, err := h.Versions("//storage.googleapis.com/b")
	if err != nil {
		t.Fatal(err)
	}
	if len(vs) != 3 || !vs[2].Deleted || !vs[0].End.Equal(t0.Add(2*time.Minute)) {
		t.Fatalf("versions = %+v", vs)
	}
	res, err := Window(vs, t0, t0.Add(time.Hour), assetpb.ContentType_RESOURCE)
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 3 || res[0].GetAsset().GetResource().GetData().AsMap()["labels"].(map[string]any)["l"] != "a" || !res[2].GetDeleted() {
		t.Fatalf("RESOURCE window = %v", res)
	}
	// The IAM policy never changed: one window, then the deletion.
	res, _ = Window(vs, t0, t0.Add(time.Hour), assetpb.ContentType_IAM_POLICY)
	if len(res) != 2 || res[0].GetWindow().GetEndTime().AsTime() != t0.Add(3*time.Minute) {
		t.Fatalf("IAM_POLICY window = %v", res)
	}
	if _, ok, _ := h.At("//storage.googleapis.com/b", t0.Add(90*time.Second)); !ok {
		t.Error("At found nothing")
	}
	if log, _ := h.Log(""); len(log) != 3 {
		t.Errorf("log = %v", log)
	}
}

func TestCondition(t *testing.T) {
	c, err := CompileCondition(`temporal_asset.deleted == false && temporal_asset.prior_asset_state == google.cloud.asset.v1.TemporalAsset.PriorAssetState.DOES_NOT_EXIST`)
	if err != nil {
		t.Fatal(err)
	}
	if !c.Eval(&assetpb.TemporalAsset{PriorAssetState: assetpb.TemporalAsset_DOES_NOT_EXIST}) {
		t.Error("a new asset did not match")
	}
	if c.Eval(&assetpb.TemporalAsset{PriorAssetState: assetpb.TemporalAsset_PRESENT}) {
		t.Error("an updated asset matched")
	}
	c, err = CompileCondition(`temporal_asset.asset.iam_policy.bindings.exists(b, b.members.exists(m, m == "allUsers"))`)
	if err != nil {
		t.Fatal(err)
	}
	if !c.Eval(&assetpb.TemporalAsset{Asset: &assetpb.Asset{IamPolicy: &iampb.Policy{Bindings: []*iampb.Binding{{Role: "r", Members: []string{"allUsers"}}}}}}) {
		t.Error("a public binding did not match")
	}
	if _, err := CompileCondition("temporal_asset.nosuch"); err == nil {
		t.Error("an unknown field compiled")
	}
	if _, err := CompileCondition(`"x"`); err == nil {
		t.Error("a string condition compiled")
	}
}

func TestRegistry(t *testing.T) {
	var r Registry
	r.Register(Source{Service: "x", Types: []string{"storage.googleapis.com/Bucket"}, List: func(_ context.Context, p string) []Resource {
		return []Resource{{Name: "//storage.googleapis.com/b-" + p, AssetType: "storage.googleapis.com/Bucket", Data: map[string]any{"timeCreated": "2026-01-02T03:04:05.123Z"}}}
	}})
	got := r.Project(context.Background(), "p", nil)
	if len(got) != 1 || got[0].Project != "p" || got[0].DisplayName != "b-p" || got[0].CreateTime.IsZero() {
		t.Fatalf("Project = %+v", got)
	}
	if got := r.Project(context.Background(), "p", func(t string) bool { return t == "compute.googleapis.com/Disk" }); len(got) != 0 {
		t.Errorf("a filtered type was listed: %v", got)
	}
}

// A tag binding's name holds an escaped slash, which a store key may not
// (#2366): its history records all the same.
func TestHistoryEscapedName(t *testing.T) {
	h := &History{St: store.NewMemory()}
	name := "//cloudresourcemanager.googleapis.com/tagBindings/%2F%2Fcloudresourcemanager.googleapis.com%2Fprojects%2F1/tagValues/2"
	a := &assetpb.Asset{Name: name, AssetType: "cloudresourcemanager.googleapis.com/TagBinding"}
	if err := h.Record("projects/p", []*assetpb.Asset{a}, time.Now(), func(string) bool { return true }); err != nil {
		t.Fatal(err)
	}
	if err := h.Record("projects/p", nil, time.Now().Add(time.Second), func(string) bool { return true }); err != nil {
		t.Fatal(err)
	}
	vs, err := h.Versions(name)
	if err != nil || len(vs) != 2 || !vs[1].Deleted {
		t.Fatalf("versions = %+v, %v", vs, err)
	}
}

// The sources read their services at once, sourceParallelism at a time
// (main CI 46831933133): the first sourceParallelism sources each wait
// until all of them are reading, which one at a time never are, and every
// source's resources are listed, sorted, whatever order they finish in.
func TestRegistryReadsSourcesAtOnce(t *testing.T) {
	var r Registry
	var mu sync.Mutex
	active, most := 0, 0
	all := make(chan struct{})
	var once sync.Once
	for i := 0; i < 2*sourceParallelism; i++ {
		name := fmt.Sprintf("//storage.googleapis.com/b-%02d", i)
		r.Register(Source{Service: "x", Types: []string{"storage.googleapis.com/Bucket"}, List: func(ctx context.Context, _ string) []Resource {
			mu.Lock()
			active++
			most = max(most, active)
			if active == sourceParallelism {
				once.Do(func() { close(all) })
			}
			mu.Unlock()
			defer func() { mu.Lock(); active--; mu.Unlock() }()
			if i < sourceParallelism {
				select {
				case <-all:
				case <-ctx.Done():
				}
			}
			return []Resource{{Name: name, AssetType: "storage.googleapis.com/Bucket"}}
		}})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	got := r.Project(ctx, "p", nil)
	if ctx.Err() != nil || most != sourceParallelism {
		t.Fatalf("at most %d sources read at once (%v), want %d", most, ctx.Err(), sourceParallelism)
	}
	if len(got) != 2*sourceParallelism {
		t.Fatalf("Project listed %d resources, want %d", len(got), 2*sourceParallelism)
	}
	for i, res := range got {
		if want := fmt.Sprintf("//storage.googleapis.com/b-%02d", i); res.Name != want {
			t.Errorf("resource %d = %s, want %s", i, res.Name, want)
		}
	}
}
