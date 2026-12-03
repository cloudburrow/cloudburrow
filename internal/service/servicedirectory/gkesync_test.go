package servicedirectory

import (
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"google.golang.org/grpc/codes"
)

// TestSyncGKE2357: two clusters of a fleet register one service, each its
// own endpoints; the API cannot change, delete or add to what they
// registered, nor delete the namespace; a service made through the API is
// left alone and reported; a cluster's withdrawal takes its endpoints,
// and the last one's the service, leaving the namespace.
func TestSyncGKE2357(t *testing.T) {
	s, _, _, _ := newTest(t, "")
	ns := "projects/fh/locations/us-central1/namespaces/web"
	net := "projects/123/locations/global/networks/default"
	m1, m2 := "projects/fh/locations/us-central1/memberships/c1", "projects/fh/locations/us-central1/memberships/c2"
	reg := func(cluster, addr string) []GKERegistration {
		return []GKERegistration{{Namespace: ns, Service: "front", Endpoints: []Endpoint{{Name: cluster + "-11111", Address: addr, Port: 80, Network: net,
			Annotations: map[string]string{"tier": "a"}}}}}
	}
	if p, err := s.SyncGKE(m1, reg("c1", "10.0.0.1")); err != nil || len(p) != 0 {
		t.Fatalf("sync c1: %v %v", p, err)
	}
	if p, err := s.SyncGKE(m2, reg("c2", "10.0.0.2")); err != nil || len(p) != 0 {
		t.Fatalf("sync c2: %v %v", p, err)
	}
	_, eps, err := s.Resolve(ns + "/services/front")
	if err != nil || len(eps) != 2 {
		t.Fatalf("resolve = %v %v", eps, err)
	}
	code := func(err error) codes.Code { return apierror.From(err).Code }
	if _, err := s.UpdateEndpoint(&Endpoint{Name: ns + "/services/front/endpoints/c1-11111", Address: "10.9.9.9"}, []string{"address"}); code(err) != codes.FailedPrecondition {
		t.Errorf("update endpoint: %v", err)
	}
	if err := s.DeleteEndpoint(ns + "/services/front/endpoints/c1-11111"); code(err) != codes.FailedPrecondition {
		t.Errorf("delete endpoint: %v", err)
	}
	if _, err := s.UpdateService(&Service{Name: ns + "/services/front", Annotations: map[string]string{"x": "y"}}, []string{"annotations"}); code(err) != codes.FailedPrecondition ||
		!strings.Contains(err.Error(), "Service Directory for GKE") {
		t.Errorf("update service: %v", err)
	}
	if _, err := s.CreateEndpoint(ns+"/services/front", "mine", &Endpoint{Address: "10.0.0.9"}); code(err) != codes.FailedPrecondition {
		t.Errorf("add endpoint: %v", err)
	}
	if err := s.DeleteService(ns + "/services/front"); code(err) != codes.FailedPrecondition {
		t.Errorf("delete service: %v", err)
	}
	if err := s.DeleteNamespace(ns); code(err) != codes.FailedPrecondition {
		t.Errorf("delete namespace: %v", err)
	}
	// A service made through the API is not taken over.
	if _, err := s.CreateService(ns, "mine", &Service{}); err != nil {
		t.Fatal(err)
	}
	p, err := s.SyncGKE(m1, append(reg("c1", "10.0.0.3"), GKERegistration{Namespace: ns, Service: "mine"}))
	if err != nil || len(p) != 1 || !strings.Contains(p[0], "through the API") {
		t.Errorf("sync over an API service: %v %v", p, err)
	}
	e, _ := s.GetEndpoint(ns + "/services/front/endpoints/c1-11111")
	if e == nil || e.Address != "10.0.0.3" {
		t.Errorf("c1's endpoint after its address changed = %+v", e)
	}
	// Withdrawals.
	if _, err := s.SyncGKE(m1, nil); err != nil {
		t.Fatal(err)
	}
	if _, eps, _ := s.Resolve(ns + "/services/front"); len(eps) != 1 || !strings.HasSuffix(eps[0].Name, "c2-11111") {
		t.Errorf("after c1 left: %v", eps)
	}
	if got := s.GKEMemberships(); len(got) != 1 || got[0] != m2 {
		t.Errorf("memberships = %v", got)
	}
	if _, err := s.SyncGKE(m2, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetService(ns + "/services/front"); code(err) != codes.NotFound {
		t.Errorf("service after the last cluster left: %v", err)
	}
	if _, err := s.GetNamespace(ns); err != nil {
		t.Errorf("namespace after: %v", err)
	}
	// A Kubernetes namespace Service Directory cannot name.
	if p, _ := s.SyncGKE(m1, []GKERegistration{{Namespace: "projects/fh/locations/us-central1/namespaces/1abc", Service: "x"}}); len(p) != 1 {
		t.Errorf("bad namespace problems = %v", p)
	}
}
