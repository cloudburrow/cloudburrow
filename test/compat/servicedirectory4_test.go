//go:build compat

package compat

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	pb "cloud.google.com/go/cloudquotas/apiv1/cloudquotaspb"
	servicedirectory "cloud.google.com/go/servicedirectory/apiv1"
	sdpb "cloud.google.com/go/servicedirectory/apiv1/servicedirectorypb"
	sdb1api "cloud.google.com/go/servicedirectory/apiv1beta1"
	sdb1 "cloud.google.com/go/servicedirectory/apiv1beta1/servicedirectorypb"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	locationpb "google.golang.org/genproto/googleapis/cloud/location"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// Service Directory round 4 (#2357): its own port, as Google serves it at
// servicedirectory.googleapis.com, and its quotas, through the official Go
// clients.

// EnvServiceDirectory is Service Directory's own port (gRPC and JSON).
const EnvServiceDirectory = "CLOUDBURROW_TEST_SERVICEDIRECTORY"

// covers: google.cloud.location.Locations/ListLocations, google.cloud.location.Locations/GetLocation, google.cloud.servicedirectory.v1.RegistrationService/CreateNamespace, google.cloud.servicedirectory.v1.RegistrationService/GetNamespace, google.cloud.servicedirectory.v1.RegistrationService/CreateService, google.cloud.servicedirectory.v1.RegistrationService/CreateEndpoint, google.cloud.servicedirectory.v1.RegistrationService/DeleteNamespace, google.cloud.servicedirectory.v1.LookupService/ResolveService, google.cloud.servicedirectory.v1beta1.RegistrationService/GetService
//
// TestServiceDirectoryOwnPort2357: the official Service Directory clients
// dialled at the port's bare address, with no servicedirectory.googleapis.com
// authority, get Service Directory's Locations (the regions, no global)
// over gRPC and JSON; v1 and v1beta1 work there over both transports at
// the paths Google's host takes (/v1/, /v1beta1/); and the Compute Engine
// port still answers the same records under /servicedirectory/.
func TestServiceDirectoryOwnPort2357(t *testing.T) {
	h := New(t)
	addr := h.Endpoint(EnvServiceDirectory) // skips without it
	ctx := h.Context()
	project := "projects/" + h.Project()
	g, err := servicedirectory.NewRegistrationClient(ctx, traceGRPCOpts(addr)...)
	if err != nil {
		t.Fatal(err)
	}
	r, err := servicedirectory.NewRegistrationRESTClient(ctx, option.WithEndpoint("http://"+addr), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	gl, err := servicedirectory.NewLookupClient(ctx, traceGRPCOpts(addr)...)
	if err != nil {
		t.Fatal(err)
	}
	rl, err := servicedirectory.NewLookupRESTClient(ctx, option.WithEndpoint("http://"+addr), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	b1, err := sdb1api.NewRegistrationClient(ctx, traceGRPCOpts(addr)...)
	if err != nil {
		t.Fatal(err)
	}
	b1r, err := sdb1api.NewRegistrationRESTClient(ctx, option.WithEndpoint("http://"+addr), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = g.Close()
		_ = r.Close()
		_ = gl.Close()
		_ = rl.Close()
		_ = b1.Close()
		_ = b1r.Close()
	})

	for transport, c := range map[string]*servicedirectory.RegistrationClient{"grpc": g, "rest": r} {
		ids := locationIDs(t, c.ListLocations(ctx, &locationpb.ListLocationsRequest{Name: project}).Next)
		if hasID(ids, "global") || !hasID(ids, "us-central1") {
			t.Errorf("%s: Locations at the port's address = %v; want Service Directory's regions, no global", transport, ids)
		}
		if _, err := c.GetLocation(ctx, &locationpb.GetLocationRequest{Name: project + "/locations/global"}); status.Code(err) != codes.NotFound && !sdHTTPCode(err, 404) {
			t.Errorf("%s: GetLocation of global = %v; want NOT_FOUND", transport, err)
		}
	}

	parent := project + "/locations/us-east1"
	id := "own-" + sdSuffix()
	ns := parent + "/namespaces/" + id
	t.Cleanup(func() { _ = g.DeleteNamespace(ctx, &sdpb.DeleteNamespaceRequest{Name: ns}) })
	if _, err := g.CreateNamespace(ctx, &sdpb.CreateNamespaceRequest{Parent: parent, NamespaceId: id, Namespace: &sdpb.Namespace{Labels: map[string]string{"k": "v"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.CreateService(ctx, &sdpb.CreateServiceRequest{Parent: ns, ServiceId: "web", Service: &sdpb.Service{Annotations: map[string]string{"p": "https"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.CreateEndpoint(ctx, &sdpb.CreateEndpointRequest{Parent: ns + "/services/web", EndpointId: "e1", Endpoint: &sdpb.Endpoint{Address: "10.9.0.1", Port: 443}}); err != nil {
		t.Fatal(err)
	}
	for transport, l := range map[string]*servicedirectory.LookupClient{"grpc": gl, "rest": rl} {
		res, err := l.ResolveService(ctx, &sdpb.ResolveServiceRequest{Name: ns + "/services/web"})
		if err != nil || len(res.GetService().GetEndpoints()) != 1 || res.GetService().GetEndpoints()[0].GetAddress() != "10.9.0.1" {
			t.Errorf("%s: ResolveService = %v, %v", transport, res, err)
		}
	}
	for transport, c := range map[string]*sdb1api.RegistrationClient{"grpc": b1, "rest": b1r} {
		v, err := c.GetService(ctx, &sdb1.GetServiceRequest{Name: ns + "/services/web"})
		if err != nil || v.GetMetadata()["p"] != "https" || v.GetCreateTime() == nil {
			t.Errorf("%s: v1beta1 GetService = %v, %v", transport, v, err)
		}
	}
	// The Compute Engine port answers the same records.
	compute := sdClients(t, h)["rest"].reg
	if n, err := compute.GetNamespace(ctx, &sdpb.GetNamespaceRequest{Name: ns}); err != nil || n.GetLabels()["k"] != "v" {
		t.Errorf("the Compute Engine port's GetNamespace = %v, %v", n, err)
	}
}

// sdHTTPCode is whether err is a JSON error of that HTTP status.
func sdHTTPCode(err error, code int) bool {
	var ge *googleapi.Error
	return errors.As(err, &ge) && ge.Code == code
}

// sdQuotaPreference grants id in region of the harness's project through
// the official Cloud Quotas client, and raises it back out of the way when
// the test ends (a preference cannot be deleted). The preference's ID is
// the quota's and region's, so a rerun updates the one an earlier run left
// rather than adding another for the same quota.
func sdQuotaPreference(t *testing.T, h *Harness, id, region string, value int64) {
	t.Helper()
	cq, _ := cloudQuotasClients(t, h)
	c := cq["grpc"]
	parent := "projects/" + h.Project() + "/locations/global"
	prefID := strings.ToLower("sd-" + strings.SplitN(id, "-", 2)[0] + "-" + region)
	set := func(v int64) error {
		pref := &pb.QuotaPreference{Name: parent + "/quotaPreferences/" + prefID, Service: "servicedirectory.googleapis.com", QuotaId: id,
			Dimensions: map[string]string{"region": region}, QuotaConfig: &pb.QuotaConfig{PreferredValue: v}, Justification: "compat", ContactEmail: "dev@example.com"}
		_, err := c.UpdateQuotaPreference(h.Context(), &pb.UpdateQuotaPreferenceRequest{AllowMissing: true,
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"quota_config.preferred_value"}}, QuotaPreference: pref,
			IgnoreSafetyChecks: []pb.QuotaSafetyCheck{pb.QuotaSafetyCheck_QUOTA_DECREASE_BELOW_USAGE, pb.QuotaSafetyCheck_QUOTA_DECREASE_PERCENTAGE_TOO_HIGH}})
		return err
	}
	if err := set(value); err != nil {
		t.Fatalf("preference for %s in %s: %v", id, region, err)
	}
	t.Cleanup(func() { _ = set(1 << 40) })
}

// sdExhausted is the quota refusal: RESOURCE_EXHAUSTED over gRPC, 413
// with RESOURCE_EXHAUSTED over JSON, naming the quota.
func sdExhausted(err error, title string) bool {
	if err == nil || !strings.Contains(err.Error(), title) {
		return false
	}
	if status.Code(err) == codes.ResourceExhausted {
		return true
	}
	var ge *googleapi.Error
	return errors.As(err, &ge) && ge.Code == http.StatusRequestEntityTooLarge && strings.Contains(ge.Body, `"RESOURCE_EXHAUSTED"`)
}

// covers: google.api.cloudquotas.v1.CloudQuotas/GetQuotaInfo, google.api.cloudquotas.v1.CloudQuotas/CreateQuotaPreference, google.cloud.servicedirectory.v1.RegistrationService/CreateNamespace, google.cloud.servicedirectory.v1.RegistrationService/CreateService, google.cloud.servicedirectory.v1.RegistrationService/CreateEndpoint, google.cloud.servicedirectory.v1.LookupService/ResolveService
//
// TestServiceDirectoryQuotas2357: Google's quotas page names Service
// Directory's five quotas with no default, so Cloud Quotas shows each as
// unlimited (-1) until a preference is granted; a granted preference is
// enforced: namespaces per project per region, services per namespace,
// endpoints per service, and the per-minute lookup and registration
// requests per region, each refused RESOURCE_EXHAUSTED over gRPC and 413
// over JSON (the page's), through the official clients.
func TestServiceDirectoryQuotas2357(t *testing.T) {
	h := New(t)
	addr := h.Endpoint(EnvServiceDirectory)
	// Cloud Quotas, on the served instance's Resource Manager, which the
	// served shard exports as LOGGING_RESOURCEMANAGER, so the Resource
	// Manager suite stays in storage (CI run 47374693358: this test
	// skipped in every shard).
	shardEndpoint(h, envLoggingResourceManager, EnvResourceManager)
	ctx := h.Context()
	cq, _ := cloudQuotasClients(t, h)
	qparent := "projects/" + h.Project() + "/locations/global/services/servicedirectory.googleapis.com/quotaInfos/"
	for _, id := range []string{"NAMESPACES-per-project-region", "SERVICES-per-namespace", "ENDPOINTS-per-service",
		"REGISTRATION-REQUESTS-per-minute-per-project-region", "LOOKUP-REQUESTS-per-minute-per-project-region"} {
		qi, err := cq["grpc"].GetQuotaInfo(ctx, &pb.GetQuotaInfoRequest{Name: qparent + id})
		if err != nil {
			t.Fatalf("quota info %s: %v", id, err)
		}
		if v := qi.GetDimensionsInfos()[0].GetDetails().GetValue(); v != -1 {
			t.Errorf("%s's value with no preference = %d, want -1 (unlimited: Google publishes none)", id, v)
		}
	}

	// A region of its own, so the preferences touch no other test.
	const region = "southamerica-west1"
	sdQuotaPreference(t, h, "NAMESPACES-per-project-region", region, 1)
	sdQuotaPreference(t, h, "SERVICES-per-namespace", region, 1)
	sdQuotaPreference(t, h, "ENDPOINTS-per-service", region, 1)
	g, err := servicedirectory.NewRegistrationClient(ctx, traceGRPCOpts(addr)...)
	if err != nil {
		t.Fatal(err)
	}
	r, err := servicedirectory.NewRegistrationRESTClient(ctx, option.WithEndpoint("http://"+addr), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	gl, err := servicedirectory.NewLookupClient(ctx, traceGRPCOpts(addr)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Close(); _ = r.Close(); _ = gl.Close() })
	parent := "projects/" + h.Project() + "/locations/" + region
	// A namespace an earlier run left would hold the one allowed.
	it := g.ListNamespaces(ctx, &sdpb.ListNamespacesRequest{Parent: parent})
	for n, err := it.Next(); err == nil; n, err = it.Next() {
		_ = g.DeleteNamespace(ctx, &sdpb.DeleteNamespaceRequest{Name: n.GetName()})
	}
	ns := parent + "/namespaces/q-" + sdSuffix()
	t.Cleanup(func() { _ = g.DeleteNamespace(ctx, &sdpb.DeleteNamespaceRequest{Name: ns}) })
	if _, err := g.CreateNamespace(ctx, &sdpb.CreateNamespaceRequest{Parent: parent, NamespaceId: ns[strings.LastIndex(ns, "/")+1:], Namespace: &sdpb.Namespace{}}); err != nil {
		t.Fatal(err)
	}
	for transport, c := range map[string]*servicedirectory.RegistrationClient{"grpc": g, "rest": r} {
		_, err := c.CreateNamespace(ctx, &sdpb.CreateNamespaceRequest{Parent: parent, NamespaceId: "q2-" + transport, Namespace: &sdpb.Namespace{}})
		if !sdExhausted(err, "Namespaces per project per region") {
			t.Errorf("%s: a second namespace = %v; want the quota's refusal", transport, err)
		}
	}
	if _, err := g.CreateService(ctx, &sdpb.CreateServiceRequest{Parent: ns, ServiceId: "web", Service: &sdpb.Service{}}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.CreateService(ctx, &sdpb.CreateServiceRequest{Parent: ns, ServiceId: "api", Service: &sdpb.Service{}}); !sdExhausted(err, "Services per namespace") {
		t.Errorf("a second service = %v", err)
	}
	if _, err := g.CreateEndpoint(ctx, &sdpb.CreateEndpointRequest{Parent: ns + "/services/web", EndpointId: "e1", Endpoint: &sdpb.Endpoint{Address: "10.8.0.1"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.CreateEndpoint(ctx, &sdpb.CreateEndpointRequest{Parent: ns + "/services/web", EndpointId: "e2", Endpoint: &sdpb.Endpoint{Address: "10.8.0.2"}}); !sdExhausted(err, "Endpoints per service") {
		t.Errorf("a second endpoint = %v", err)
	}

	// The per-minute quotas: three calls in one calendar minute pass a
	// value of 2 only if the minute turns between them, so up to ten.
	sdQuotaPreference(t, h, "LOOKUP-REQUESTS-per-minute-per-project-region", region, 2)
	refused := false
	for i := 0; i < 10 && !refused; i++ {
		_, err := gl.ResolveService(ctx, &sdpb.ResolveServiceRequest{Name: ns + "/services/web"})
		switch {
		case err == nil:
		case sdExhausted(err, "Lookup requests per minute per region"):
			refused = true
		default:
			t.Fatal(err)
		}
	}
	if !refused {
		t.Error("ResolveService was never refused past 2 lookup requests a minute")
	}
	sdQuotaPreference(t, h, "REGISTRATION-REQUESTS-per-minute-per-project-region", region, 2)
	refused = false
	for i := 0; i < 10 && !refused; i++ {
		_, err := r.GetNamespace(ctx, &sdpb.GetNamespaceRequest{Name: ns})
		switch {
		case err == nil:
		case sdExhausted(err, "Registration requests per minute per region"):
			refused = true
		default:
			t.Fatal(err)
		}
	}
	if !refused {
		t.Error("GetNamespace was never refused past 2 registration requests a minute")
	}
	// Another region's calls are not counted.
	if _, err := g.ListNamespaces(ctx, &sdpb.ListNamespacesRequest{Parent: "projects/" + h.Project() + "/locations/us-east1"}).Next(); err != nil && err != iterator.Done {
		t.Errorf("another region's list: %v", err)
	}
	// The preferences' cleanups, which raise them, run before the
	// namespace's deletion (t.Cleanup is last in, first out).
}
