package apierror

import (
	"encoding/json"
	"net/http/httptest"
	"strconv"
	"testing"

	"google.golang.org/grpc/codes"
)

func TestNamesMethod(t *testing.T) {
	for _, c := range []struct {
		method, msg string
		want        bool
	}{
		{"a.b.v1.Svc/CreateFoo", "method CreateFoo not implemented", true},
		{"a.b.v1.Svc/CreateFoo", "projects.locations.foos.createFoo is not served", true},
		{"a.b.v1.Svc/CreateFoo", "a.b.v1.Svc/CreateFoo is not served", true},
		{"a.b.v1.Svc/CreateFoo", "a.b.v1.Svc.CreateFoo is not served", true},
		{"a.b.v1.Svc/CreateFoo", "not implemented", false},
		{"a.b.v1.Svc/CreateFoo", "method CreateFooBar not implemented", false},
		{"a.b.v1.Svc/CreateFoo", "encryptionSpec is not supported", false},
		{"compute.instances.getScreenshot", "Not available locally: compute.instances.getScreenshot", true},
		{"compute.instances.getScreenshot", "instances.getScreenshot is not served", true},
		{"compute.instances.get", "instances.getScreenshot is not served", false},
		{"compute.instances.get", "regionInstances.get is not served", false},
		{"compute.instances.get", "POST /compute/v1/projects/p/zones/z/instances/x is not implemented", false},
		{"sts.token", "sts.token is not served", true},
		{"sts.token", "token exchange is not served", true},
		{"sts.token", "tokens are not served", false},
	} {
		if got := NamesMethod(c.msg, c.method); got != c.want {
			t.Errorf("NamesMethod(%q, %q) = %v, want %v", c.msg, c.method, got, c.want)
		}
	}
}

func TestNameMethod(t *testing.T) {
	const m = "gkehub.projects.locations.scopes.list"
	err := NameMethod(Unimplemented("GKE Hub's scopes are not served here"), m)
	if e := From(err); e.Code != codes.Unimplemented || e.Message != m+": GKE Hub's scopes are not served here" {
		t.Errorf("NameMethod = %v", err)
	}
	named := Unimplemented("scopes.list is not served")
	if got := NameMethod(named, m); got != error(named) {
		t.Errorf("NameMethod of a message naming the method = %v; want it unchanged", got)
	}
	nf := NotFound("no scope")
	if got := NameMethod(nf, m); got != error(nf) {
		t.Errorf("NameMethod of NOT_FOUND = %v; want it unchanged", got)
	}
	if NameMethod(nil, m) != nil {
		t.Error("NameMethod(nil) is not nil")
	}
}

func TestDiscoveryID(t *testing.T) {
	for _, c := range []struct{ method, path, want string }{
		{"GET", "projects/p/locations", "gkehub.projects.locations.list"},
		{"GET", "projects/p/locations/global", "gkehub.projects.locations.get"},
		{"POST", "projects/p/locations/global/scopes", "gkehub.projects.locations.scopes.create"},
		{"PATCH", "projects/p/locations/global/memberships/m/bindings/b", "gkehub.projects.locations.memberships.bindings.patch"},
		{"DELETE", "projects/p/locations/global/scopes/s", "gkehub.projects.locations.scopes.delete"},
		{"GET", "projects/p/locations/global/scopes:listPermitted", "gkehub.projects.locations.scopes.listPermitted"},
		{"POST", "projects/p/locations/global/scopes/s:setIamPolicy", "gkehub.projects.locations.scopes.setIamPolicy"},
		{"GET", "organizations/o/locations/global/fleets", "gkehub.organizations.locations.fleets.list"},
		{"POST", "projects/p/locations/global/scopes/s", ""},
		{"GET", "", ""},
	} {
		if got := DiscoveryID("gkehub", c.method, c.path); got != c.want {
			t.Errorf("DiscoveryID(%s %s) = %q, want %q", c.method, c.path, got, c.want)
		}
	}
}

func TestNameUnimplemented(t *testing.T) {
	const m = "compute.instances.getScreenshot"
	serve := func(code int, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		w := NameUnimplemented(rec, m)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
		w.Finish()
		return rec
	}
	rec := serve(501, `{"error":{"code":501,"message":"Not available locally: GET /x is not served","errors":[{"message":"Not available locally: GET /x is not served","reason":"notImplemented"}]}}`)
	var got struct {
		Error struct {
			Code    int
			Message string
			Errors  []struct{ Message, Reason string }
		}
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != 501 {
		t.Fatalf("501 = %d %s (%v)", rec.Code, rec.Body, err)
	}
	want := m + ": Not available locally: GET /x is not served"
	if got.Error.Message != want || len(got.Error.Errors) != 1 || got.Error.Errors[0].Message != want || got.Error.Errors[0].Reason != "notImplemented" {
		t.Errorf("501 body = %s; want its messages to start with %s", rec.Body, m)
	}
	if rec.Header().Get("Content-Length") != strconv.Itoa(rec.Body.Len()) {
		t.Errorf("Content-Length = %q for %d bytes", rec.Header().Get("Content-Length"), rec.Body.Len())
	}
	named := `{"error":{"code":501,"message":"instances.getScreenshot is not served"}}`
	if rec := serve(501, named); rec.Body.String() != named {
		t.Errorf("a 501 naming the method = %s; want it unchanged", rec.Body)
	}
	if rec := serve(404, `{"error":{"code":404,"message":"no"}}`); rec.Code != 404 || rec.Body.String() != `{"error":{"code":404,"message":"no"}}` {
		t.Errorf("404 = %d %s; want it unchanged", rec.Code, rec.Body)
	}
}
