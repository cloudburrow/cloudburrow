package compute

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"google.golang.org/api/option"
	sn "google.golang.org/api/servicenetworking/v1"

	"github.com/cloudburrow/cloudburrow/internal/resource"
)

// The Service Networking API (#2476) through Google's discovery client:
// connections.create makes the network's servicenetworking-googleapis-com
// peering, list reads it by the project's number, create with other
// ranges is refused with Google's message, patch replaces the ranges (and
// keeps one a producer uses unless forced), deleteConnection is refused
// while a producer holds an address and removes the peering after;
// searchRange finds a free block inside the reserved ranges; peered DNS
// domains are created, listed and deleted; an unserved method is 501.
func TestServiceNetworkingAPI(t *testing.T) {
	s, err := New(Options{})
	if err != nil {
		t.Fatal(err)
	}
	const project = "sn-api"
	if _, err := s.Call("POST", project, "global/networks", nil, map[string]any{"name": "app", "autoCreateSubnetworks": false}); err != nil {
		t.Fatal(err)
	}
	for i, n := range []string{"psa-a", "psa-b"} {
		if _, err := s.Call("POST", project, "global/addresses", nil, map[string]any{"name": n, "addressType": "INTERNAL", "purpose": "VPC_PEERING",
			"network": "global/networks/app", "address": []string{"10.90.0.0", "10.91.0.0"}[i], "prefixLength": float64(16)}); err != nil {
			t.Fatal(err)
		}
	}
	rel := "projects/" + project + "/global/networks/app"
	var users []string
	s.SetServiceNetworkingUsers(func(network string) []string {
		if network == rel {
			return users
		}
		return nil
	})
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !ServiceNetworkingHandles(r.URL.Path) {
			http.NotFound(w, r)
			return
		}
		s.ServiceNetworkingHandler().ServeHTTP(w, r)
	}))
	defer hs.Close()
	ctx := context.Background()
	c, err := sn.NewService(ctx, option.WithEndpoint(hs.URL+"/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	numbered := "projects/" + strconv.FormatInt(resource.ProjectNumber(project), 10) + "/global/networks/app"
	const parent = "services/servicenetworking.googleapis.com"
	wait := func(op *sn.Operation, err error) *sn.Operation {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		got, err := c.Operations.Get(op.Name).Do()
		if err != nil || !got.Done {
			t.Fatalf("operation %s: %+v, %v", op.Name, got, err)
		}
		return got
	}
	if _, ok := s.ConnectedRanges(rel)["psa-a"]; ok {
		t.Fatal("an allocated range counts as connected before the connection")
	}
	op := wait(c.Services.Connections.Create(parent, &sn.Connection{Network: numbered, ReservedPeeringRanges: []string{"psa-a"}}).Do())
	if op.Error != nil {
		t.Fatalf("create: %+v", op.Error)
	}
	l, err := c.Services.Connections.List(parent).Network(numbered).Do()
	if err != nil || len(l.Connections) != 1 {
		t.Fatalf("list = %+v, %v", l, err)
	}
	if got := l.Connections[0]; got.Network != numbered || got.Peering != ServiceNetworkingPeering || got.Service != parent ||
		strings.Join(got.ReservedPeeringRanges, ",") != "psa-a" {
		t.Errorf("connection = %+v", got)
	}
	if _, ok := s.ConnectedRanges(rel)["psa-a"]; !ok {
		t.Error("the connected range is not connected")
	}
	// A project ID names the network too.
	if l, err := c.Services.Connections.List(parent).Network(rel).Do(); err != nil || len(l.Connections) != 1 {
		t.Errorf("list by project ID = %+v, %v", l, err)
	}
	// Create again with other ranges: Google's refusal, which Terraform's
	// update_on_creation_fail matches.
	op = wait(c.Services.Connections.Create(parent, &sn.Connection{Network: numbered, ReservedPeeringRanges: []string{"psa-a", "psa-b"}}).Do())
	if op.Error == nil || op.Error.Message != "Cannot modify allocated ranges in CreateConnection. Please use UpdateConnection." {
		t.Errorf("create over a connection: %+v", op.Error)
	}
	op = wait(c.Services.Connections.Create(parent, &sn.Connection{Network: numbered, ReservedPeeringRanges: []string{"nope"}}).Do())
	if op.Error == nil || !strings.Contains(op.Error.Message, "'nope' not found") {
		t.Errorf("create with an unallocated range: %+v", op.Error)
	}
	op = wait(c.Services.Connections.Patch(parent+"/connections/-", &sn.Connection{Network: numbered, ReservedPeeringRanges: []string{"psa-a", "psa-b"}}).
		UpdateMask("reservedPeeringRanges").Do())
	if op.Error != nil {
		t.Fatalf("patch: %+v", op.Error)
	}
	if r, _ := s.ServiceNetworkingRanges(rel); strings.Join(r, ",") != "psa-a,psa-b" {
		t.Errorf("ranges after patch = %v", r)
	}
	// searchRange: a free /24 inside the reserved ranges, past a used one.
	users = []string{"10.90.0.3"}
	op = wait(c.Services.SearchRange(parent, &sn.SearchRangeRequest{Network: numbered, IpPrefixLength: 24}).Do())
	if op.Error != nil || !strings.Contains(string(op.Response), `"ipCidrRange":"10.90.1.0/24"`) {
		t.Errorf("searchRange = %s, %+v", op.Response, op.Error)
	}
	// Dropping psa-a, which a producer uses, needs force.
	op = wait(c.Services.Connections.Patch(parent+"/connections/-", &sn.Connection{Network: numbered, ReservedPeeringRanges: []string{"psa-b"}}).
		UpdateMask("reservedPeeringRanges").Do())
	if op.Error == nil {
		t.Error("a range in use was dropped without force")
	}
	op = wait(c.Services.Connections.DeleteConnection(parent+"/connections/"+ServiceNetworkingPeering, &sn.DeleteConnectionRequest{ConsumerNetwork: numbered}).Do())
	if op.Error == nil || !strings.Contains(op.Error.Message, "Producer services (e.g. CloudSQL, Cloud Memstore, etc.) are still using this connection.") {
		t.Errorf("delete in use: %+v", op.Error)
	}
	// Peered DNS domains.
	dparent := parent + "/" + numbered
	wait(c.Services.Projects.Global.Networks.PeeredDnsDomains.Create(dparent, &sn.PeeredDnsDomain{Name: "corp", DnsSuffix: "corp.example."}).Do())
	if dl, err := c.Services.Projects.Global.Networks.PeeredDnsDomains.List(dparent).Do(); err != nil || len(dl.PeeredDnsDomains) != 1 ||
		dl.PeeredDnsDomains[0].DnsSuffix != "corp.example." {
		t.Errorf("peered DNS domains = %+v, %v", dl, err)
	}
	if _, err := c.Services.Projects.Global.Networks.PeeredDnsDomains.Create(dparent, &sn.PeeredDnsDomain{Name: "bad", DnsSuffix: "nodot"}).Do(); err == nil {
		t.Error("a DNS suffix without its dot was accepted")
	}
	wait(c.Services.Projects.Global.Networks.PeeredDnsDomains.Delete(dparent + "/peeredDnsDomains/corp").Do())
	// Delete once no producer uses it: the peering goes.
	users = nil
	op = wait(c.Services.Connections.DeleteConnection(parent+"/connections/"+ServiceNetworkingPeering, &sn.DeleteConnectionRequest{ConsumerNetwork: numbered}).Do())
	if op.Error != nil {
		t.Fatalf("delete: %+v", op.Error)
	}
	if _, ok := s.ServiceNetworkingRanges(rel); ok {
		t.Error("the connection survived deleteConnection")
	}
	if l, err := c.Services.Connections.List(parent).Network(numbered).Do(); err != nil || len(l.Connections) != 0 {
		t.Errorf("list after delete = %+v, %v", l, err)
	}
	// validate is served (#2489): the network is no longer peered.
	v, err := c.Services.Validate(parent, &sn.ValidateConsumerConfigRequest{ConsumerNetwork: numbered, ValidateNetwork: true}).Do()
	if err != nil || v.ValidationError != "NETWORK_NOT_PEERED" {
		t.Errorf("validate after delete = %+v %v, want NETWORK_NOT_PEERED", v, err)
	}
	// A path that is no method of the API answers 501.
	if resp, err := http.Post(hs.URL+"/v1/"+parent+":bogus", "application/json", strings.NewReader("{}")); err != nil ||
		resp.StatusCode != http.StatusNotImplemented {
		t.Errorf("POST %s:bogus = %v %v, want 501", parent, resp, err)
	} else {
		resp.Body.Close()
	}
	// Another service is refused.
	if _, err := c.Services.Connections.List("services/other.googleapis.com").Network(numbered).Do(); err == nil {
		t.Error("another service's connections were listed")
	}
}
