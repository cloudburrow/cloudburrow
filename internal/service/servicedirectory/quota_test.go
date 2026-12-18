package servicedirectory

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	sdpb "cloud.google.com/go/servicedirectory/apiv1/servicedirectorypb"
	"google.golang.org/grpc/codes"

	"github.com/cloudburrow/cloudburrow/internal/quotalimit"
	"github.com/cloudburrow/cloudburrow/internal/sched"
)

// fakeQuotas grants project-wide or per-region values, as Cloud Quotas'
// preferences do.
type fakeQuotas map[string]int64 // quotaID or quotaID/region

func (f fakeQuotas) Value(_, service, id string, dims map[string]string) (int64, bool) {
	if service != ServiceName {
		return 0, false
	}
	if v, ok := f[id+"/"+dims["region"]]; ok {
		return v, true
	}
	v, ok := f[id]
	return v, ok
}

// TestQuotasUnlimitedWithoutAPreference: Google publishes no default, so
// with no preference nothing is refused.
func TestQuotasUnlimitedWithoutAPreference(t *testing.T) {
	quotalimit.Use(nil)
	_, a, _, _ := newTest(t, "")
	ctx := context.Background()
	for _, id := range []string{"a", "b", "c", "d"} {
		if _, err := a.CreateNamespace(ctx, &sdpb.CreateNamespaceRequest{Parent: parent, NamespaceId: id, Namespace: &sdpb.Namespace{}}); err != nil {
			t.Fatal(err)
		}
	}
}

// TestAllocationQuotas: a granted value of each allocation quota refuses
// the next create, RESOURCE_EXHAUSTED with Google's quota message.
func TestAllocationQuotas(t *testing.T) {
	quotalimit.Use(fakeQuotas{QuotaNamespaces + "/us-east1": 2, QuotaServices: 1, QuotaEndpoints: 2})
	t.Cleanup(func() { quotalimit.Use(nil) })
	s, a, _, _ := newTest(t, "")
	ctx := context.Background()
	for _, id := range []string{"a", "b"} {
		if _, err := a.CreateNamespace(ctx, &sdpb.CreateNamespaceRequest{Parent: parent, NamespaceId: id, Namespace: &sdpb.Namespace{}}); err != nil {
			t.Fatal(err)
		}
	}
	_, err := a.CreateNamespace(ctx, &sdpb.CreateNamespaceRequest{Parent: parent, NamespaceId: "c", Namespace: &sdpb.Namespace{}})
	if code(err) != codes.ResourceExhausted || !strings.Contains(err.Error(), "Quota exceeded for quota metric 'Namespaces' and limit 'Namespaces per project per region' of service 'servicedirectory.googleapis.com' for consumer 'project_number:111'") {
		t.Fatalf("third namespace: %v", err)
	}
	// Another region is not counted, and the project's number names the
	// same project.
	if _, err := a.CreateNamespace(ctx, &sdpb.CreateNamespaceRequest{Parent: "projects/p1/locations/us-west1", NamespaceId: "c", Namespace: &sdpb.Namespace{}}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.CreateNamespace(ctx, &sdpb.CreateNamespaceRequest{Parent: "projects/111/locations/us-east1", NamespaceId: "d", Namespace: &sdpb.Namespace{}}); code(err) != codes.ResourceExhausted {
		t.Fatalf("by number: %v", err)
	}
	ns := parent + "/namespaces/a"
	if _, err := a.CreateService(ctx, &sdpb.CreateServiceRequest{Parent: ns, ServiceId: "s1", Service: &sdpb.Service{}}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.CreateService(ctx, &sdpb.CreateServiceRequest{Parent: ns, ServiceId: "s2", Service: &sdpb.Service{}}); code(err) != codes.ResourceExhausted {
		t.Fatalf("second service: %v", err)
	}
	// Per namespace: another namespace has room.
	if _, err := a.CreateService(ctx, &sdpb.CreateServiceRequest{Parent: parent + "/namespaces/b", ServiceId: "s2", Service: &sdpb.Service{}}); err != nil {
		t.Fatal(err)
	}
	svc := ns + "/services/s1"
	for _, id := range []string{"e1", "e2"} {
		if _, err := a.CreateEndpoint(ctx, &sdpb.CreateEndpointRequest{Parent: svc, EndpointId: id, Endpoint: &sdpb.Endpoint{}}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.CreateEndpoint(ctx, &sdpb.CreateEndpointRequest{Parent: svc, EndpointId: "e3", Endpoint: &sdpb.Endpoint{}}); code(err) != codes.ResourceExhausted {
		t.Fatalf("third endpoint: %v", err)
	}
	if got := s.Usage("p1", QuotaEndpoints, "us-east1"); got != 2 {
		t.Errorf("endpoints usage = %d, want 2", got)
	}
	if got := s.Usage("111", QuotaNamespaces, "us-east1"); got != 2 {
		t.Errorf("namespaces usage = %d, want 2", got)
	}
}

// TestRateQuotas: registration and lookup requests are counted apart, per
// region and minute, through the interceptor the gRPC server and the
// JSON transcoder share; the JSON API answers 413.
func TestRateQuotas(t *testing.T) {
	quotalimit.Use(fakeQuotas{QuotaRegistration: 3, QuotaLookup: 1})
	t.Cleanup(func() { quotalimit.Use(nil) })
	s, _, _, _ := newTest(t, "")
	h := NewRESTHandler(s, nil)
	do := func(method, path, body string) (int, string) {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		b, _ := io.ReadAll(w.Result().Body)
		return w.Code, string(b)
	}
	if c, b := do("POST", "/v1/"+parent+"/namespaces?namespaceId=n1", "{}"); c != 200 {
		t.Fatalf("create: %d %s", c, b)
	}
	if c, b := do("POST", "/servicedirectory/v1/"+parent+"/namespaces/n1/services?serviceId=s", "{}"); c != 200 {
		t.Fatalf("create service: %d %s", c, b)
	}
	if c, b := do("POST", "/v1/"+parent+"/namespaces/n1/services/s:resolve", "{}"); c != 200 {
		t.Fatalf("resolve: %d %s", c, b)
	}
	if c, b := do("POST", "/v1/"+parent+"/namespaces/n1/services/s:resolve", "{}"); c != http.StatusRequestEntityTooLarge ||
		!strings.Contains(b, `"RESOURCE_EXHAUSTED"`) || !strings.Contains(b, "Lookup requests per minute per region") || strings.Contains(b, "429") {
		t.Fatalf("second resolve: %d %s", c, b)
	}
	if c, b := do("GET", "/v1/"+parent+"/namespaces/n1", ""); c != 200 {
		t.Fatalf("third registration request: %d %s", c, b)
	}
	if c, b := do("GET", "/v1/"+parent+"/namespaces", ""); c != http.StatusRequestEntityTooLarge || !strings.Contains(b, "Registration requests per minute per region") {
		t.Fatalf("fourth registration request: %d %s", c, b)
	}
	// Another region has its own minute; Locations are not charged.
	if c, b := do("GET", "/v1/projects/p1/locations/us-west1/namespaces", ""); c != 200 {
		t.Fatalf("other region: %d %s", c, b)
	}
	if c, b := do("GET", "/v1/projects/p1/locations", ""); c != 200 {
		t.Fatalf("locations: %d %s", c, b)
	}
	s.ResetRates()
	if c, b := do("GET", "/v1/"+parent+"/namespaces", ""); c != 200 {
		t.Fatalf("after reset: %d %s", c, b)
	}
}

// TestRateQuotaMinuteIsRolling (#3220): a rate quota's minute is Google's
// rolling window from the first request
// (https://docs.cloud.google.com/docs/quotas/overview), so a lookup just
// before the clock's whole minute and one just after are one minute.
func TestRateQuotaMinuteIsRolling(t *testing.T) {
	quotalimit.Use(fakeQuotas{QuotaLookup: 1})
	t.Cleanup(func() { quotalimit.Use(nil) })
	clock := sched.NewFakeClock(time.Date(2026, 12, 1, 10, 0, 59, 900_000_000, time.UTC))
	s, err := New(Options{Now: clock.Now, ProjectNumber: func(string) string { return "111" }})
	if err != nil {
		t.Fatal(err)
	}
	resolve := func() error { return s.chargeRate(QuotaLookup, "p1", "us-east1") }
	first := clock.Now()
	if err := resolve(); err != nil {
		t.Fatalf("first lookup: %v", err)
	}
	clock.Advance(200 * time.Millisecond) // 10:01:00.1
	if err := resolve(); code(err) != codes.ResourceExhausted {
		t.Fatalf("a lookup past the clock's whole minute = %v; want RESOURCE_EXHAUSTED", err)
	}
	clock.Advance(first.Add(time.Minute).Sub(clock.Now()))
	if err := resolve(); err != nil {
		t.Fatalf("a minute after the first lookup: %v", err)
	}
}
