//go:build compat

package compat

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/iam/apiv1/iampb"
	servicedirectory "cloud.google.com/go/servicedirectory/apiv1"
	sdpb "cloud.google.com/go/servicedirectory/apiv1/servicedirectorypb"
	sdbeta "cloud.google.com/go/servicedirectory/apiv1beta1"
	sdb1 "cloud.google.com/go/servicedirectory/apiv1beta1/servicedirectorypb"
	"github.com/googleapis/gax-go/v2/apierror"
	dnsv1 "google.golang.org/api/dns/v1"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/cloudburrow/cloudburrow/internal/resource"
)

// Service Directory (#2357) is served on its own port since round 4
// (servicedirectory4_test.go) and on the Compute Engine port: gRPC beside
// the other networking APIs and JSON under /servicedirectory/, which these
// clients use.

// sdClients are the official v1 Registration and Lookup clients over gRPC
// and over REST, by transport.
func sdClients(t *testing.T, h *Harness) map[string]struct {
	reg    *servicedirectory.RegistrationClient
	lookup *servicedirectory.LookupClient
} {
	t.Helper()
	addr := h.Endpoint(EnvCompute) // skips without it
	ctx := h.Context()
	out := map[string]struct {
		reg    *servicedirectory.RegistrationClient
		lookup *servicedirectory.LookupClient
	}{}
	g, err := servicedirectory.NewRegistrationClient(ctx, traceGRPCOpts(addr)...)
	if err != nil {
		t.Fatal(err)
	}
	gl, err := servicedirectory.NewLookupClient(ctx, traceGRPCOpts(addr)...)
	if err != nil {
		t.Fatal(err)
	}
	rest := []option.ClientOption{option.WithEndpoint("http://" + addr + "/servicedirectory"), option.WithoutAuthentication()}
	r, err := servicedirectory.NewRegistrationRESTClient(ctx, rest...)
	if err != nil {
		t.Fatal(err)
	}
	rl, err := servicedirectory.NewLookupRESTClient(ctx, rest...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Close(); _ = gl.Close(); _ = r.Close(); _ = rl.Close() })
	out["grpc"] = struct {
		reg    *servicedirectory.RegistrationClient
		lookup *servicedirectory.LookupClient
	}{g, gl}
	out["rest"] = struct {
		reg    *servicedirectory.RegistrationClient
		lookup *servicedirectory.LookupClient
	}{r, rl}
	return out
}

// sdAlreadyExists is ALREADY_EXISTS over gRPC, and its HTTP 409 with that
// status over REST.
func sdAlreadyExists(err error) bool {
	if status.Code(err) == codes.AlreadyExists {
		return true
	}
	var ae *apierror.APIError
	return errors.As(err, &ae) && ae.HTTPCode() == 409 && strings.Contains(err.Error(), "already exists")
}

func sdSuffix() string { return strconv.FormatInt(time.Now().UnixNano()%1e7, 10) }

// TestServiceDirectoryThroughTheGoClient (#2357), the official
// cloud.google.com/go/servicedirectory/apiv1 client over gRPC and REST:
// namespaces, services and endpoints made, read, listed with filters,
// order_by and pages, updated with masks and deleted (a namespace's
// deletion taking its services and endpoints); ResolveService with
// max_endpoints and endpoint_filter; the documented refusals (an ID that
// is not RFC 1035, a duplicate, a location that is not a region, 65
// labels, 2,001 characters of a service's annotations, an address with a
// port, a port past 65535, a network named by project ID, a changed
// network); IAM policies on namespaces and services; and the regions.
// covers: google.cloud.servicedirectory.v1.RegistrationService/CreateNamespace, google.cloud.servicedirectory.v1.RegistrationService/GetNamespace, google.cloud.servicedirectory.v1.RegistrationService/ListNamespaces, google.cloud.servicedirectory.v1.RegistrationService/UpdateNamespace, google.cloud.servicedirectory.v1.RegistrationService/DeleteNamespace, google.cloud.servicedirectory.v1.RegistrationService/CreateService, google.cloud.servicedirectory.v1.RegistrationService/GetService, google.cloud.servicedirectory.v1.RegistrationService/ListServices, google.cloud.servicedirectory.v1.RegistrationService/UpdateService, google.cloud.servicedirectory.v1.RegistrationService/DeleteService, google.cloud.servicedirectory.v1.RegistrationService/CreateEndpoint, google.cloud.servicedirectory.v1.RegistrationService/GetEndpoint, google.cloud.servicedirectory.v1.RegistrationService/ListEndpoints, google.cloud.servicedirectory.v1.RegistrationService/UpdateEndpoint, google.cloud.servicedirectory.v1.RegistrationService/DeleteEndpoint, google.cloud.servicedirectory.v1.RegistrationService/GetIamPolicy, google.cloud.servicedirectory.v1.RegistrationService/SetIamPolicy, google.cloud.servicedirectory.v1.RegistrationService/TestIamPermissions, google.cloud.servicedirectory.v1.LookupService/ResolveService
func TestServiceDirectoryThroughTheGoClient(t *testing.T) {
	h := New(t)
	ctx := h.Context()
	p := h.Project()
	number := strconv.FormatInt(resource.ProjectNumber(p), 10)
	for transport, c := range sdClients(t, h) {
		t.Run(transport, func(t *testing.T) {
			reg, lookup := c.reg, c.lookup
			parent := "projects/" + p + "/locations/us-east1"
			id := "ct-" + transport + "-" + sdSuffix()
			ns := parent + "/namespaces/" + id
			t.Cleanup(func() { _ = reg.DeleteNamespace(ctx, &sdpb.DeleteNamespaceRequest{Name: ns}) })

			for name, req := range map[string]*sdpb.CreateNamespaceRequest{
				"an ID with an upper case letter": {Parent: parent, NamespaceId: "Bad", Namespace: &sdpb.Namespace{}},
				"the global location":             {Parent: "projects/" + p + "/locations/global", NamespaceId: id, Namespace: &sdpb.Namespace{}},
			} {
				if _, err := reg.CreateNamespace(ctx, req); status.Code(err) != codes.InvalidArgument {
					t.Errorf("%s: %v", name, err)
				}
			}
			many := map[string]string{}
			for i := 0; i < 65; i++ {
				many[fmt.Sprintf("k%d", i)] = "v"
			}
			if _, err := reg.CreateNamespace(ctx, &sdpb.CreateNamespaceRequest{Parent: parent, NamespaceId: id, Namespace: &sdpb.Namespace{Labels: many}}); status.Code(err) != codes.InvalidArgument {
				t.Errorf("65 labels: %v", err)
			}
			n, err := reg.CreateNamespace(ctx, &sdpb.CreateNamespaceRequest{Parent: parent, NamespaceId: id, Namespace: &sdpb.Namespace{Labels: map[string]string{"team": "a"}}})
			if err != nil || n.GetName() != ns || n.GetUid() == "" || n.GetLabels()["team"] != "a" {
				t.Fatalf("CreateNamespace: %v %v", n, err)
			}
			// Over REST a duplicate is HTTP 409 ALREADY_EXISTS, which the
			// client's code mapping reads as ABORTED, as it does Google's.
			if _, err := reg.CreateNamespace(ctx, &sdpb.CreateNamespaceRequest{Parent: parent, NamespaceId: id, Namespace: &sdpb.Namespace{}}); !sdAlreadyExists(err) {
				t.Errorf("a duplicate: %v", err)
			}
			// The project's number names the same namespace.
			if got, err := reg.GetNamespace(ctx, &sdpb.GetNamespaceRequest{Name: "projects/" + number + "/locations/us-east1/namespaces/" + id}); err != nil || got.GetUid() != n.GetUid() {
				t.Errorf("GetNamespace by the project's number: %v %v", got, err)
			}
			u, err := reg.UpdateNamespace(ctx, &sdpb.UpdateNamespaceRequest{Namespace: &sdpb.Namespace{Name: ns, Labels: map[string]string{"team": "b"}},
				UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"labels"}}})
			if err != nil || u.GetLabels()["team"] != "b" {
				t.Errorf("UpdateNamespace: %v %v", u, err)
			}
			found := false
			for it := reg.ListNamespaces(ctx, &sdpb.ListNamespacesRequest{Parent: parent, Filter: "labels.team=b", OrderBy: "name desc"}); ; {
				x, err := it.Next()
				if err == iterator.Done {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				found = found || x.GetName() == ns
			}
			if !found {
				t.Error("ListNamespaces with labels.team=b does not list the namespace")
			}

			if _, err := reg.CreateService(ctx, &sdpb.CreateServiceRequest{Parent: ns, ServiceId: "web",
				Service: &sdpb.Service{Annotations: map[string]string{"k": strings.Repeat("x", 2000)}}}); status.Code(err) != codes.InvalidArgument {
				t.Errorf("2,001 characters of annotations: %v", err)
			}
			svc, err := reg.CreateService(ctx, &sdpb.CreateServiceRequest{Parent: ns, ServiceId: "web",
				Service: &sdpb.Service{Annotations: map[string]string{"example.com/protocol": "https"}}})
			if err != nil || svc.GetName() != ns+"/services/web" || svc.GetUid() == "" {
				t.Fatalf("CreateService: %v %v", svc, err)
			}
			if _, err := reg.CreateService(ctx, &sdpb.CreateServiceRequest{Parent: ns, ServiceId: "api", Service: &sdpb.Service{}}); err != nil {
				t.Fatal(err)
			}
			var list []*sdpb.Service
			next, err := iterator.NewPager(reg.ListServices(ctx, &sdpb.ListServicesRequest{Parent: ns}), 1, "").NextPage(&list)
			if err != nil || len(list) != 1 || next == "" {
				t.Errorf("ListServices, a page of one: %v %q %v", list, next, err)
			}
			if v, err := reg.UpdateService(ctx, &sdpb.UpdateServiceRequest{Service: &sdpb.Service{Name: svc.GetName(), Annotations: map[string]string{"tier": "front"}},
				UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"annotations"}}}); err != nil || v.GetAnnotations()["tier"] != "front" || len(v.GetAnnotations()) != 1 {
				t.Errorf("UpdateService: %v %v", v, err)
			}

			network := "projects/" + number + "/locations/global/networks/default"
			for name, e := range map[string]*sdpb.Endpoint{
				"an address with a port":        {Address: "10.0.0.1:80"},
				"a port past 65535":             {Address: "10.0.0.1", Port: 65536},
				"a network named by project ID": {Address: "10.0.0.1", Network: "projects/" + p + "/locations/global/networks/default"},
			} {
				if _, err := reg.CreateEndpoint(ctx, &sdpb.CreateEndpointRequest{Parent: svc.GetName(), EndpointId: "bad", Endpoint: e}); status.Code(err) != codes.InvalidArgument {
					t.Errorf("%s: %v", name, err)
				}
			}
			for i, a := range []string{"10.0.0.1", "10.0.0.2", "2001:db8::3"} {
				e, err := reg.CreateEndpoint(ctx, &sdpb.CreateEndpointRequest{Parent: svc.GetName(), EndpointId: fmt.Sprintf("e%d", i+1),
					Endpoint: &sdpb.Endpoint{Address: a, Port: int32(8080 + i), Network: network, Annotations: map[string]string{"zone": fmt.Sprint(i)}}})
				if err != nil || e.GetAddress() != a || e.GetNetwork() != network || e.GetUid() == "" {
					t.Fatalf("CreateEndpoint %s: %v %v", a, e, err)
				}
			}
			e1 := svc.GetName() + "/endpoints/e1"
			if _, err := reg.UpdateEndpoint(ctx, &sdpb.UpdateEndpointRequest{Endpoint: &sdpb.Endpoint{Name: e1, Network: "projects/" + number + "/locations/global/networks/other"},
				UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"network"}}}); status.Code(err) != codes.InvalidArgument {
				t.Errorf("a changed network: %v", err)
			}
			if e, err := reg.UpdateEndpoint(ctx, &sdpb.UpdateEndpointRequest{Endpoint: &sdpb.Endpoint{Name: e1, Port: 9000},
				UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"port"}}}); err != nil || e.GetPort() != 9000 || e.GetAddress() != "10.0.0.1" {
				t.Errorf("UpdateEndpoint: %v %v", e, err)
			}
			if e, err := reg.GetEndpoint(ctx, &sdpb.GetEndpointRequest{Name: e1}); err != nil || e.GetPort() != 9000 {
				t.Errorf("GetEndpoint: %v %v", e, err)
			}
			var addrs []string
			for it := reg.ListEndpoints(ctx, &sdpb.ListEndpointsRequest{Parent: svc.GetName(), Filter: "port>8080", OrderBy: "port desc"}); ; {
				x, err := it.Next()
				if err == iterator.Done {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				addrs = append(addrs, x.GetAddress())
			}
			if strings.Join(addrs, " ") != "10.0.0.1 2001:db8::3 10.0.0.2" {
				t.Errorf("ListEndpoints port>8080 by port desc: %v", addrs)
			}

			r, err := lookup.ResolveService(ctx, &sdpb.ResolveServiceRequest{Name: svc.GetName(), MaxEndpoints: 2})
			if err != nil || len(r.GetService().GetEndpoints()) != 2 || r.GetService().GetAnnotations()["tier"] != "front" {
				t.Errorf("ResolveService max_endpoints 2: %v %v", r, err)
			}
			r, err = lookup.ResolveService(ctx, &sdpb.ResolveServiceRequest{Name: svc.GetName(), EndpointFilter: "annotations.zone=2"})
			if err != nil || len(r.GetService().GetEndpoints()) != 1 || r.GetService().GetEndpoints()[0].GetAddress() != "2001:db8::3" {
				t.Errorf("ResolveService endpoint_filter: %v %v", r, err)
			}

			// IAM on the namespace and the service.
			for _, res := range []string{ns, svc.GetName()} {
				pol, err := reg.SetIamPolicy(ctx, &iampb.SetIamPolicyRequest{Resource: res, Policy: &iampb.Policy{Bindings: []*iampb.Binding{
					{Role: "roles/servicedirectory.viewer", Members: []string{"user:viewer@example.com"}}}}})
				if err != nil || len(pol.GetEtag()) == 0 {
					t.Fatalf("SetIamPolicy %s: %v %v", res, pol, err)
				}
				got, err := reg.GetIamPolicy(ctx, &iampb.GetIamPolicyRequest{Resource: res})
				if err != nil || len(got.GetBindings()) != 1 || got.GetBindings()[0].GetMembers()[0] != "user:viewer@example.com" {
					t.Errorf("GetIamPolicy %s: %v %v", res, got, err)
				}
				if _, err := reg.SetIamPolicy(ctx, &iampb.SetIamPolicyRequest{Resource: res, Policy: &iampb.Policy{Etag: []byte("BwXstale="),
					Bindings: got.GetBindings()}}); status.Code(err) != codes.Aborted {
					t.Errorf("a stale etag on %s: %v", res, err)
				}
				tp, err := reg.TestIamPermissions(ctx, &iampb.TestIamPermissionsRequest{Resource: res, Permissions: []string{"servicedirectory.services.get"}})
				if err != nil || len(tp.GetPermissions()) != 1 {
					t.Errorf("TestIamPermissions %s: %v %v", res, tp, err)
				}
			}

			if err := reg.DeleteEndpoint(ctx, &sdpb.DeleteEndpointRequest{Name: svc.GetName() + "/endpoints/e2"}); err != nil {
				t.Fatal(err)
			}
			if err := reg.DeleteService(ctx, &sdpb.DeleteServiceRequest{Name: ns + "/services/api"}); err != nil {
				t.Fatal(err)
			}
			if err := reg.DeleteNamespace(ctx, &sdpb.DeleteNamespaceRequest{Name: ns}); err != nil {
				t.Fatal(err)
			}
			if _, err := reg.GetEndpoint(ctx, &sdpb.GetEndpointRequest{Name: e1}); status.Code(err) != codes.NotFound {
				t.Errorf("an endpoint after its namespace's deletion: %v", err)
			}
		})
	}
}

// TestServiceDirectoryV1Beta1ThroughTheGoClient (#2357): the v1beta1
// client, over gRPC, reads and writes the same records as v1, with
// metadata for annotations and create and update times; a workload,
// which no API makes, has no policy (NOT_FOUND).
// covers: google.cloud.servicedirectory.v1beta1.RegistrationService/CreateNamespace, google.cloud.servicedirectory.v1beta1.RegistrationService/GetNamespace, google.cloud.servicedirectory.v1beta1.RegistrationService/ListNamespaces, google.cloud.servicedirectory.v1beta1.RegistrationService/UpdateNamespace, google.cloud.servicedirectory.v1beta1.RegistrationService/DeleteNamespace, google.cloud.servicedirectory.v1beta1.RegistrationService/CreateService, google.cloud.servicedirectory.v1beta1.RegistrationService/GetService, google.cloud.servicedirectory.v1beta1.RegistrationService/ListServices, google.cloud.servicedirectory.v1beta1.RegistrationService/UpdateService, google.cloud.servicedirectory.v1beta1.RegistrationService/DeleteService, google.cloud.servicedirectory.v1beta1.RegistrationService/CreateEndpoint, google.cloud.servicedirectory.v1beta1.RegistrationService/GetEndpoint, google.cloud.servicedirectory.v1beta1.RegistrationService/ListEndpoints, google.cloud.servicedirectory.v1beta1.RegistrationService/UpdateEndpoint, google.cloud.servicedirectory.v1beta1.RegistrationService/DeleteEndpoint, google.cloud.servicedirectory.v1beta1.RegistrationService/GetIamPolicy, google.cloud.servicedirectory.v1beta1.RegistrationService/SetIamPolicy, google.cloud.servicedirectory.v1beta1.RegistrationService/TestIamPermissions, google.cloud.servicedirectory.v1beta1.LookupService/ResolveService
func TestServiceDirectoryV1Beta1ThroughTheGoClient(t *testing.T) {
	h := New(t)
	addr := h.Endpoint(EnvCompute)
	ctx := h.Context()
	reg, err := sdbeta.NewRegistrationClient(ctx, traceGRPCOpts(addr)...)
	if err != nil {
		t.Fatal(err)
	}
	lookup, err := sdbeta.NewLookupClient(ctx, traceGRPCOpts(addr)...)
	if err != nil {
		t.Fatal(err)
	}
	v1 := sdClients(t, h)["grpc"].reg
	t.Cleanup(func() { _ = reg.Close(); _ = lookup.Close() })
	parent := "projects/" + h.Project() + "/locations/us-west1"
	id := "ctb-" + sdSuffix()
	ns := parent + "/namespaces/" + id
	t.Cleanup(func() { _ = reg.DeleteNamespace(ctx, &sdb1.DeleteNamespaceRequest{Name: ns}) })
	n, err := reg.CreateNamespace(ctx, &sdb1.CreateNamespaceRequest{Parent: parent, NamespaceId: id, Namespace: &sdb1.Namespace{}})
	if err != nil || n.GetCreateTime() == nil || n.GetUpdateTime() == nil {
		t.Fatalf("CreateNamespace: %v %v", n, err)
	}
	if _, err := reg.UpdateNamespace(ctx, &sdb1.UpdateNamespaceRequest{Namespace: &sdb1.Namespace{Name: ns, Labels: map[string]string{"a": "b"}},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"labels"}}}); err != nil {
		t.Fatal(err)
	}
	if got, err := reg.GetNamespace(ctx, &sdb1.GetNamespaceRequest{Name: ns}); err != nil || got.GetLabels()["a"] != "b" {
		t.Errorf("GetNamespace: %v %v", got, err)
	}
	if _, err := reg.ListNamespaces(ctx, &sdb1.ListNamespacesRequest{Parent: parent}).Next(); err != nil {
		t.Errorf("ListNamespaces: %v", err)
	}
	svc, err := reg.CreateService(ctx, &sdb1.CreateServiceRequest{Parent: ns, ServiceId: "db", Service: &sdb1.Service{Metadata: map[string]string{"engine": "pg"}}})
	if err != nil {
		t.Fatal(err)
	}
	if v, err := v1.GetService(ctx, &sdpb.GetServiceRequest{Name: svc.GetName()}); err != nil || v.GetAnnotations()["engine"] != "pg" {
		t.Errorf("v1 reads v1beta1's metadata as annotations: %v %v", v, err)
	}
	u, err := reg.UpdateService(ctx, &sdb1.UpdateServiceRequest{Service: &sdb1.Service{Name: svc.GetName(), Metadata: map[string]string{"engine": "mysql"}},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"metadata"}}})
	if err != nil || u.GetMetadata()["engine"] != "mysql" || u.GetUpdateTime().AsTime().Before(u.GetCreateTime().AsTime()) {
		t.Errorf("UpdateService: %v %v", u, err)
	}
	if _, err := reg.GetService(ctx, &sdb1.GetServiceRequest{Name: svc.GetName()}); err != nil {
		t.Error(err)
	}
	if _, err := reg.ListServices(ctx, &sdb1.ListServicesRequest{Parent: ns, Filter: "metadata.engine=mysql"}).Next(); err != nil {
		t.Errorf("ListServices metadata.engine=mysql: %v", err)
	}
	e, err := reg.CreateEndpoint(ctx, &sdb1.CreateEndpointRequest{Parent: svc.GetName(), EndpointId: "primary",
		Endpoint: &sdb1.Endpoint{Address: "10.1.2.3", Port: 5432, Metadata: map[string]string{"role": "primary"}}})
	if err != nil || e.GetCreateTime() == nil {
		t.Fatalf("CreateEndpoint: %v %v", e, err)
	}
	if _, err := reg.UpdateEndpoint(ctx, &sdb1.UpdateEndpointRequest{Endpoint: &sdb1.Endpoint{Name: e.GetName(), Address: "10.1.2.4"},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"address"}}}); err != nil {
		t.Fatal(err)
	}
	if got, err := reg.GetEndpoint(ctx, &sdb1.GetEndpointRequest{Name: e.GetName()}); err != nil || got.GetAddress() != "10.1.2.4" {
		t.Errorf("GetEndpoint: %v %v", got, err)
	}
	if _, err := reg.ListEndpoints(ctx, &sdb1.ListEndpointsRequest{Parent: svc.GetName(), Filter: "metadata.role=primary"}).Next(); err != nil {
		t.Errorf("ListEndpoints: %v", err)
	}
	r, err := lookup.ResolveService(ctx, &sdb1.ResolveServiceRequest{Name: svc.GetName()})
	if err != nil || len(r.GetService().GetEndpoints()) != 1 || r.GetService().GetEndpoints()[0].GetMetadata()["role"] != "primary" {
		t.Errorf("ResolveService: %v %v", r, err)
	}
	if _, err := reg.SetIamPolicy(ctx, &iampb.SetIamPolicyRequest{Resource: svc.GetName(), Policy: &iampb.Policy{Bindings: []*iampb.Binding{
		{Role: "roles/servicedirectory.editor", Members: []string{"user:b@example.com"}}}}}); err != nil {
		t.Fatal(err)
	}
	if got, err := v1.GetIamPolicy(ctx, &iampb.GetIamPolicyRequest{Resource: svc.GetName()}); err != nil || len(got.GetBindings()) != 1 {
		t.Errorf("v1 reads v1beta1's policy: %v %v", got, err)
	}
	if _, err := reg.GetIamPolicy(ctx, &iampb.GetIamPolicyRequest{Resource: ns + "/workloads/w"}); status.Code(err) != codes.NotFound {
		t.Errorf("a workload's policy: %v", err)
	}
	if _, err := reg.TestIamPermissions(ctx, &iampb.TestIamPermissionsRequest{Resource: ns, Permissions: []string{"servicedirectory.namespaces.get"}}); err != nil {
		t.Error(err)
	}
	if err := reg.DeleteEndpoint(ctx, &sdb1.DeleteEndpointRequest{Name: e.GetName()}); err != nil {
		t.Fatal(err)
	}
	if err := reg.DeleteService(ctx, &sdb1.DeleteServiceRequest{Name: svc.GetName()}); err != nil {
		t.Fatal(err)
	}
	if err := reg.DeleteNamespace(ctx, &sdb1.DeleteNamespaceRequest{Name: ns}); err != nil {
		t.Fatal(err)
	}
}

// TestServiceDirectoryZoneThroughTheGoClients (#2357): a private Cloud DNS
// zone bound to a namespace (dns/v1's serviceDirectoryConfig) through the
// official clients: the namespace URL comes back in its v1 form, a record
// of one's own is refused, a second zone of the namespace is refused, and
// deleting the namespace leaves the zone with its namespace's
// deletionTime.
func TestServiceDirectoryZoneThroughTheGoClients(t *testing.T) {
	h := New(t)
	ctx := h.Context()
	dns := dnsClient(t, h)
	reg := sdClients(t, h)["grpc"].reg
	p := h.Project()
	sfx := sdSuffix()
	ns := "projects/" + p + "/locations/us-central1/namespaces/ctz-" + sfx
	zone, domain := "ct-sdzone-"+sfx, "sd"+sfx+".internal."
	t.Cleanup(func() {
		_ = reg.DeleteNamespace(ctx, &sdpb.DeleteNamespaceRequest{Name: ns})
		dnsDeleteZone(dns, p, zone)
	})
	if _, err := reg.CreateNamespace(ctx, &sdpb.CreateNamespaceRequest{Parent: "projects/" + p + "/locations/us-central1", NamespaceId: "ctz-" + sfx,
		Namespace: &sdpb.Namespace{}}); err != nil {
		t.Fatal(err)
	}
	sdc := &dnsv1.ManagedZoneServiceDirectoryConfig{Namespace: &dnsv1.ManagedZoneServiceDirectoryConfigNamespace{
		NamespaceUrl: "https://servicedirectory.googleapis.com/v1/" + ns}}
	if _, err := dns.ManagedZones.Create(p, &dnsv1.ManagedZone{Name: zone + "-pub", DnsName: domain, Description: "", ServiceDirectoryConfig: sdc}).Do(); func() int {
		c, _ := dnsErr(err)
		return c
	}() != 400 {
		t.Errorf("a public Service Directory zone: %v", err)
	}
	mz, err := dns.ManagedZones.Create(p, &dnsv1.ManagedZone{Name: zone, DnsName: domain, Description: "", Visibility: "private",
		PrivateVisibilityConfig: &dnsv1.ManagedZonePrivateVisibilityConfig{Networks: []*dnsv1.ManagedZonePrivateVisibilityConfigNetwork{
			{NetworkUrl: "projects/" + p + "/global/networks/default"}}},
		ServiceDirectoryConfig: sdc}).Do()
	if err != nil || mz.ServiceDirectoryConfig == nil || mz.ServiceDirectoryConfig.Namespace.NamespaceUrl != "https://servicedirectory.googleapis.com/v1/"+ns {
		t.Fatalf("the Service Directory zone: %+v %v", mz, err)
	}
	if _, err := dns.ManagedZones.Create(p, &dnsv1.ManagedZone{Name: zone + "-2", DnsName: "b" + domain, Description: "", Visibility: "private",
		ServiceDirectoryConfig: sdc}).Do(); func() int { c, _ := dnsErr(err); return c }() != 400 {
		t.Errorf("a second zone of the namespace: %v", err)
	}
	if _, err := dns.ResourceRecordSets.Create(p, zone, &dnsv1.ResourceRecordSet{Name: "x." + domain, Type: "A", Ttl: 30, Rrdatas: []string{"10.0.0.1"}}).Do(); func() int {
		c, _ := dnsErr(err)
		return c
	}() != 400 {
		t.Errorf("a record of one's own: %v", err)
	}
	if err := reg.DeleteNamespace(ctx, &sdpb.DeleteNamespaceRequest{Name: ns}); err != nil {
		t.Fatal(err)
	}
	got, err := dns.ManagedZones.Get(p, zone).Do()
	if err != nil || got.ServiceDirectoryConfig.Namespace.DeletionTime == "" {
		t.Errorf("the zone after its namespace's deletion: %+v %v", got, err)
	}
}

// TestGcloudServiceDirectory (#2357): gcloud service-directory, through
// gcloud-setup's servicedirectory override alone: namespaces create,
// describe, list, update and delete; services create, describe, list,
// update, resolve and delete; endpoints create, describe, list, update and
// delete; add-iam-policy-binding and get-iam-policy on a namespace and a
// service; locations list. The official client reads back what gcloud
// made.
func TestGcloudServiceDirectory(t *testing.T) {
	h := New(t)
	reg := sdClients(t, h)["grpc"].reg
	ctx := h.Context()
	gcloud := gcloudBinary(t)
	cli := os.Getenv(EnvCLI)
	if cli == "" {
		t.Skipf("%s is not set", EnvCLI)
	}
	gdir := t.TempDir()
	name := gcloudSetup(t, cli, gdir)
	conf, _ := os.ReadFile(filepath.Join(gdir, "configurations", "config_"+name))
	if !strings.Contains(string(conf), "servicedirectory = http://") {
		t.Fatalf("the configuration has no servicedirectory override:\n%s", conf)
	}
	// Since round 4, Service Directory's own port, as Google's host.
	if own := strings.TrimSpace(os.Getenv(EnvServiceDirectory)); own != "" && !strings.Contains(string(conf), "servicedirectory = http://"+own+"/\n") {
		t.Fatalf("the servicedirectory override is not Service Directory's own port %s:\n%s", own, conf)
	}
	run := func(args ...string) (string, error) {
		cmd := exec.Command(gcloud, append(args, "--project", h.Project(), "--quiet")...)
		cmd.Env = append(gcloudTargetEnv(toolEnv()), "CLOUDSDK_CONFIG="+gdir, "CLOUDSDK_ACTIVE_CONFIG_NAME="+name)
		b, err := cmd.CombinedOutput()
		return string(b), err
	}
	gc := func(args ...string) string {
		t.Helper()
		out, err := run(args...)
		if err != nil {
			t.Fatalf("gcloud %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return out
	}
	p := h.Project()
	const loc = "us-east4"
	ns := "gc-" + sdSuffix()
	full := "projects/" + p + "/locations/" + loc + "/namespaces/" + ns
	t.Cleanup(func() { _ = reg.DeleteNamespace(ctx, &sdpb.DeleteNamespaceRequest{Name: full}) })
	at := []string{"--location", loc}
	sv := append([]string{"--namespace", ns}, at...)
	ep := append([]string{"--service", "web"}, sv...)

	// gcloud prints locations list's response whole, not one row per
	// location.
	if out := gc("service-directory", "locations", "list", "--format=json"); !strings.Contains(out, `"locationId": "`+loc+`"`) {
		t.Errorf("locations list: %q", out)
	}
	gc(append([]string{"service-directory", "namespaces", "create", ns, "--labels", "team=a"}, at...)...)
	if out := gc(append([]string{"service-directory", "namespaces", "describe", ns, "--format=value(name,labels)"}, at...)...); !strings.Contains(out, full) || !strings.Contains(out, "team=a") {
		t.Errorf("namespaces describe: %q", out)
	}
	if out := gc(append([]string{"service-directory", "namespaces", "list", "--format=value(name)"}, at...)...); !strings.Contains(out, full) {
		t.Errorf("namespaces list: %q", out)
	}
	gc(append([]string{"service-directory", "namespaces", "update", ns, "--labels", "team=b"}, at...)...)
	if n, err := reg.GetNamespace(ctx, &sdpb.GetNamespaceRequest{Name: full}); err != nil || n.GetLabels()["team"] != "b" {
		t.Errorf("after namespaces update: %v %v", n, err)
	}
	if out, err := run(append([]string{"service-directory", "namespaces", "create", "Bad_Name"}, at...)...); err == nil {
		t.Errorf("namespaces create of an invalid ID succeeded:\n%s", out)
	}

	gc(append([]string{"service-directory", "services", "create", "web", "--annotations", "protocol=https"}, sv...)...)
	if out := gc(append([]string{"service-directory", "services", "describe", "web", "--format=value(annotations)"}, sv...)...); !strings.Contains(out, "protocol=https") {
		t.Errorf("services describe: %q", out)
	}
	if out := gc(append([]string{"service-directory", "services", "list", "--format=value(name)"}, sv...)...); !strings.Contains(out, full+"/services/web") {
		t.Errorf("services list: %q", out)
	}
	gc(append([]string{"service-directory", "services", "update", "web", "--annotations", "protocol=grpc"}, sv...)...)

	gc(append([]string{"service-directory", "endpoints", "create", "e1", "--address", "10.2.0.1", "--port", "443", "--annotations", "zone=a"}, ep...)...)
	gc(append([]string{"service-directory", "endpoints", "create", "e2", "--address", "10.2.0.2", "--port", "443"}, ep...)...)
	if out := gc(append([]string{"service-directory", "endpoints", "describe", "e1", "--format=value(address,port)"}, ep...)...); !strings.Contains(out, "10.2.0.1") || !strings.Contains(out, "443") {
		t.Errorf("endpoints describe: %q", out)
	}
	if out := gc(append([]string{"service-directory", "endpoints", "list", "--format=value(address)"}, ep...)...); !strings.Contains(out, "10.2.0.2") {
		t.Errorf("endpoints list: %q", out)
	}
	gc(append([]string{"service-directory", "endpoints", "update", "e1", "--port", "8443"}, ep...)...)
	if e, err := reg.GetEndpoint(ctx, &sdpb.GetEndpointRequest{Name: full + "/services/web/endpoints/e1"}); err != nil || e.GetPort() != 8443 || e.GetAddress() != "10.2.0.1" {
		t.Errorf("after endpoints update: %v %v", e, err)
	}
	if out := gc(append([]string{"service-directory", "services", "resolve", "web", "--max-endpoints", "1", "--format=json"}, sv...)...); !strings.Contains(out, "protocol") || strings.Count(out, `"address"`) != 1 {
		t.Errorf("services resolve --max-endpoints 1: %s", out)
	}

	gc(append([]string{"service-directory", "namespaces", "add-iam-policy-binding", ns, "--member", "user:a@example.com", "--role", "roles/servicedirectory.viewer"}, at...)...)
	if out := gc(append([]string{"service-directory", "namespaces", "get-iam-policy", ns, "--format=json"}, at...)...); !strings.Contains(out, "user:a@example.com") {
		t.Errorf("namespaces get-iam-policy: %s", out)
	}
	gc(append([]string{"service-directory", "services", "add-iam-policy-binding", "web", "--member", "user:b@example.com", "--role", "roles/servicedirectory.editor"}, sv...)...)
	if pol, err := reg.GetIamPolicy(ctx, &iampb.GetIamPolicyRequest{Resource: full + "/services/web"}); err != nil || len(pol.GetBindings()) != 1 {
		t.Errorf("the service's policy gcloud set: %v %v", pol, err)
	}

	gc(append([]string{"service-directory", "endpoints", "delete", "e2"}, ep...)...)
	gc(append([]string{"service-directory", "services", "delete", "web"}, sv...)...)
	gc(append([]string{"service-directory", "namespaces", "delete", ns}, at...)...)
	if _, err := reg.GetNamespace(ctx, &sdpb.GetNamespaceRequest{Name: full}); status.Code(err) != codes.NotFound {
		t.Errorf("after namespaces delete: %v", err)
	}
}

// TestTerraformServiceDirectory (#2357): hashicorp/google's
// google_service_directory_namespace, _service and _endpoint (with its
// network), and the namespace's and service's IAM members, apply, read back
// through the official client, plan clean, update in place and destroy;
// google-beta's google_dns_managed_zone binds a private zone to the
// namespace (service_directory_config) and plans clean.
func TestTerraformServiceDirectory(t *testing.T) {
	h := New(t)
	reg := sdClients(t, h)["grpc"].reg
	dns := dnsClient(t, h)
	m := newTFModule(t)
	sfx := sdSuffix()
	number := strconv.FormatInt(resource.ProjectNumber(m.project), 10)
	conf := func(port int, team string) string {
		return fmt.Sprintf(`
terraform {
  required_providers {
    google      = { source = "hashicorp/google", version = %[5]q }
    google-beta = { source = "hashicorp/google-beta", version = %[5]q }
  }
}

resource "google_compute_network" "n" {
  project                 = %[1]q
  name                    = "tf-sdnet-%[2]s"
  auto_create_subnetworks = false
}

resource "google_service_directory_namespace" "ns" {
  project      = %[1]q
  namespace_id = "tf-ns-%[2]s"
  location     = "us-central1"
  labels       = { team = %[4]q }
}

resource "google_service_directory_service" "svc" {
  service_id = "web"
  namespace  = google_service_directory_namespace.ns.id
  metadata   = { protocol = "https" }
}

resource "google_service_directory_endpoint" "ep" {
  endpoint_id = "e1"
  service     = google_service_directory_service.svc.id
  address     = "10.3.0.1"
  port        = %[3]d
  network     = "projects/%[6]s/locations/global/networks/${google_compute_network.n.name}"
  metadata    = { zone = "a" }
}

resource "google_service_directory_namespace_iam_member" "ns" {
  name   = google_service_directory_namespace.ns.name
  role   = "roles/servicedirectory.viewer"
  member = "user:viewer@example.com"
}

resource "google_service_directory_service_iam_member" "svc" {
  name   = google_service_directory_service.svc.name
  role   = "roles/servicedirectory.editor"
  member = "user:editor@example.com"
}

resource "google_dns_managed_zone" "sd" {
  provider    = google-beta
  project     = %[1]q
  name        = "tf-sdzone-%[2]s"
  dns_name    = "tfsd%[2]s.internal."
  description = "Service Directory zone"
  visibility  = "private"
  private_visibility_config {
    networks {
      network_url = google_compute_network.n.id
    }
  }
  service_directory_config {
    namespace {
      namespace_url = google_service_directory_namespace.ns.id
    }
  }
}
`, m.project, sfx, port, team, googleProviderVersion, number)
	}
	write := func(body string) {
		if err := os.WriteFile(filepath.Join(m.dir, "main.tf"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(conf(443, "a"))
	m.must("init", "-input=false", "-no-color")
	m.apply()
	ns := "projects/" + m.project + "/locations/us-central1/namespaces/tf-ns-" + sfx
	if n, err := reg.GetNamespace(h.Context(), &sdpb.GetNamespaceRequest{Name: ns}); err != nil || n.GetLabels()["team"] != "a" {
		t.Fatalf("the namespace Terraform made: %v %v", n, err)
	}
	if v, err := reg.GetService(h.Context(), &sdpb.GetServiceRequest{Name: ns + "/services/web"}); err != nil || v.GetAnnotations()["protocol"] != "https" {
		t.Fatalf("the service Terraform made: %v %v", v, err)
	}
	e, err := reg.GetEndpoint(h.Context(), &sdpb.GetEndpointRequest{Name: ns + "/services/web/endpoints/e1"})
	if err != nil || e.GetPort() != 443 || e.GetNetwork() != "projects/"+number+"/locations/global/networks/tf-sdnet-"+sfx {
		t.Fatalf("the endpoint Terraform made: %v %v", e, err)
	}
	for res, member := range map[string]string{ns: "user:viewer@example.com", ns + "/services/web": "user:editor@example.com"} {
		pol, err := reg.GetIamPolicy(h.Context(), &iampb.GetIamPolicyRequest{Resource: res})
		if err != nil || len(pol.GetBindings()) != 1 || pol.GetBindings()[0].GetMembers()[0] != member {
			t.Errorf("the policy of %s: %v %v", res, pol, err)
		}
	}
	if mz, err := dns.ManagedZones.Get(m.project, "tf-sdzone-"+sfx).Do(); err != nil || mz.ServiceDirectoryConfig == nil ||
		mz.ServiceDirectoryConfig.Namespace.NamespaceUrl != "https://servicedirectory.googleapis.com/v1/"+ns {
		t.Errorf("the Service Directory zone Terraform made: %+v %v", mz, err)
	}
	m.planClean()
	write(conf(8443, "b"))
	m.apply()
	if e, err := reg.GetEndpoint(h.Context(), &sdpb.GetEndpointRequest{Name: ns + "/services/web/endpoints/e1"}); err != nil || e.GetPort() != 8443 {
		t.Errorf("the endpoint after the update: %v %v", e, err)
	}
	if n, err := reg.GetNamespace(h.Context(), &sdpb.GetNamespaceRequest{Name: ns}); err != nil || n.GetLabels()["team"] != "b" {
		t.Errorf("the namespace after the update: %v %v", n, err)
	}
	m.planClean()
	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	if _, err := reg.GetNamespace(h.Context(), &sdpb.GetNamespaceRequest{Name: ns}); status.Code(err) != codes.NotFound {
		t.Errorf("the namespace after destroy: %v", err)
	}
}
