package sqladmin

import (
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// fakeTags is Resource Manager's bindings: value "bad" is unknown.
type fakeTags struct {
	mu    sync.Mutex
	bound map[string]map[string]string
}

func (f *fakeTags) BindTags(resource string, tags map[string]string, validateOnly bool) error {
	for k, v := range tags {
		if v == "bad" {
			return status.Errorf(codes.InvalidArgument, "tags: tag value %q of tag key %q does not exist", v, k)
		}
	}
	if validateOnly {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.bound == nil {
		f.bound = map[string]map[string]string{}
	}
	f.bound[resource] = tags
	return nil
}

func (f *fakeTags) UnbindTags(resource string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.bound, resource)
	return nil
}

func (f *fakeTags) on(resource string) map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.bound[resource]
}

// DatabaseInstance.tags (#1524) are bound through Resource Manager on the
// instance's full resource name when it is inserted, refused when one does
// not resolve, never answered by get, immutable on patch, and unbound when
// the instance is deleted.
func TestInstanceTagsAreBindings(t *testing.T) {
	srv := NewServer("", newFake())
	srv.EnableInstanceWrites(newFakeProv(), "")
	tags := &fakeTags{}
	srv.SetTagBinder(func() TagBinder { return tags })
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	base := ts.URL + "/v1/projects/proj/instances"
	res := "//sqladmin.googleapis.com/projects/proj/instances/tagged"

	code, body := call(t, "POST", base, `{"name":"untagged","databaseVersion":"POSTGRES_17","settings":{"tier":"db-custom-1-3840"},`+
		`"tags":{"tagKeys/1":"bad"}}`)
	if code != 400 || !strings.Contains(body, "does not exist") {
		t.Fatalf("insert with an unknown value = %d %s; want 400", code, body)
	}
	if code, _ := call(t, "GET", base+"/untagged", ""); code != 404 {
		t.Fatalf("an instance refused for its tags was kept: get = %d", code)
	}

	code, body = call(t, "POST", base, `{"name":"tagged","databaseVersion":"POSTGRES_17","settings":{"tier":"db-custom-1-3840"},`+
		`"tags":{"tagKeys/1":"tagValues/2","123/env":"prod"}}`)
	if code != 200 {
		t.Fatalf("insert = %d %s", code, body)
	}
	if got := tags.on(res); got["tagKeys/1"] != "tagValues/2" || got["123/env"] != "prod" || len(got) != 2 {
		t.Fatalf("bindings on %s = %v", res, got)
	}
	in := getRunnable(t, base+"/tagged")
	if _, ok := in["tags"]; ok {
		t.Errorf("get answered the input-only tags: %v", in["tags"])
	}
	code, body = call(t, "PATCH", base+"/tagged", `{"tags":{"tagKeys/1":"tagValues/3"}}`)
	if code != 400 || !strings.Contains(body, "immutable") {
		t.Errorf("patch of tags = %d %s; want 400", code, body)
	}
	if code, body := call(t, "DELETE", base+"/tagged", ""); code != 200 {
		t.Fatalf("delete = %d %s", code, body)
	}
	for i := 0; i < 200 && tags.on(res) != nil; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if got := tags.on(res); got != nil {
		t.Errorf("bindings after delete = %v", got)
	}
}

// Without Resource Manager, tags are refused 501 rather than dropped.
func TestInstanceTagsWithoutResourceManager(t *testing.T) {
	srv := NewServer("", newFake())
	srv.EnableInstanceWrites(newFakeProv(), "")
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	code, body := call(t, "POST", ts.URL+"/v1/projects/proj/instances", `{"name":"tg","databaseVersion":"POSTGRES_17",`+
		`"settings":{"tier":"db-custom-1-3840"},"tags":{"tagKeys/1":"tagValues/2"}}`)
	if code != 501 || !strings.Contains(body, "tags") {
		t.Fatalf("insert = %d %s; want 501 naming tags", code, body)
	}
}
