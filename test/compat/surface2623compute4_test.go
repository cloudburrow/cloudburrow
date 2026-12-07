//go:build compat

package compat

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"math/big"
	"net/http"
	"sort"
	"strings"
	"testing"
	"time"

	certificatemanager "cloud.google.com/go/certificatemanager/apiv1"
	"cloud.google.com/go/certificatemanager/apiv1/certificatemanagerpb"
	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	computev1 "google.golang.org/api/compute/v1"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/protobuf/proto"
)

// The #2623 surface audit, part 4: the Compute Engine methods the audit
// listed as served with no official-SDK test, by resource family, through
// the official cloud.google.com/go/compute/apiv1 REST clients (and
// google.golang.org/api/compute/v1 for the legacy health checks, which the
// apiv1 module has no client for). Each test checks the method against
// the v1 REST reference's behaviour and documented limits.

// cs4 is one test's Compute Engine context.
type cs4 struct {
	t    *testing.T
	ctx  context.Context
	p    string
	opts []option.ClientOption
	sfx  string
}

func newCS4(t *testing.T, h *Harness, timeout time.Duration) cs4 {
	opts := computeOpts(t, h) // skips without Compute Engine
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	t.Cleanup(cancel)
	return cs4{t: t, ctx: ctx, p: h.Project(), opts: opts, sfx: fmt.Sprint(time.Now().UnixNano() % 1e7)}
}

// n is a resource name unique to the run.
func (c cs4) n(s string) string { return "s4-" + s + "-" + c.sfx }

// ok waits on a mutation, failing the test on an error: c.ok(what)(client.Insert(...)).
func (c cs4) ok(what string) func(*computeapi.Operation, error) {
	return func(op *computeapi.Operation, err error) {
		c.t.Helper()
		if err != nil {
			c.t.Fatalf("%s: %v", what, err)
		}
		if err := op.Wait(c.ctx); err != nil {
			c.t.Fatalf("%s: %v", what, err)
		}
	}
}

// code is an error's HTTP status, 0 for none.
func (c cs4) code(err error) int { return computeCode(err) }

// collect drains an iterator.
func collect[T any](t *testing.T, what string, it interface{ Next() (T, error) }) []T {
	t.Helper()
	var out []T
	for {
		v, err := it.Next()
		if err == iterator.Done {
			return out
		}
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		out = append(out, v)
	}
}

// names are the names of listed resources.
func names[T interface{ GetName() string }](l []T) map[string]bool {
	out := map[string]bool{}
	for _, v := range l {
		out[v.GetName()] = true
	}
	return out
}

// testIam checks a testIamPermissions answer: with IAM enforcement off,
// every permission asked for is held, in order.
func testIam(t *testing.T, what string, got *computepb.TestPermissionsResponse, err error, want ...string) {
	t.Helper()
	if err != nil || strings.Join(got.GetPermissions(), ",") != strings.Join(want, ",") {
		t.Errorf("%s.testIamPermissions = %v, %v; want %v", what, got.GetPermissions(), err, want)
	}
}

// selfSignedPEM is a self-signed ECDSA P-256 certificate for host and
// its key, as PEM.
func selfSignedPEM(t *testing.T, host string) (string, string) {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: host},
		DNSNames: []string{host}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
	if err != nil {
		t.Fatal(err)
	}
	return pemPair(t, tls.Certificate{Certificate: [][]byte{der}, PrivateKey: k})
}

// covers: compute.healthChecks.list, compute.healthChecks.aggregatedList, compute.healthChecks.patch, compute.healthChecks.update, compute.healthChecks.testIamPermissions, compute.regionHealthChecks.get, compute.regionHealthChecks.list, compute.regionHealthChecks.patch, compute.regionHealthChecks.update, compute.regionHealthChecks.testIamPermissions, compute.httpHealthChecks.list, compute.httpHealthChecks.update, compute.httpHealthChecks.testIamPermissions, compute.httpsHealthChecks.list, compute.httpsHealthChecks.update, compute.httpsHealthChecks.testIamPermissions
//
// TestComputeHealthChecksSurface2623 (#2623): health checks as the
// healthChecks, regionHealthChecks, httpHealthChecks and httpsHealthChecks
// v1 references describe them. A global and a regional health check are
// listed, aggregated under "global" and "regions/us-central1", patched (a
// JSON merge: the fields not given are kept) and updated (a replacement:
// the fields not given return to Google's defaults, a 5 s interval and
// timeout and thresholds of 2); a timeout longer than the interval, an
// interval past 300 s and a renamed resource are refused (400). The legacy
// HTTP and HTTPS health checks are listed and updated the same way (port
// 80 and 443 by default). testIamPermissions answers each permission asked
// for, and an unknown health check is 404.
func TestComputeHealthChecksSurface2623(t *testing.T) {
	h := New(t)
	c := newCS4(t, h, 3*time.Minute)
	const region = "us-central1"
	hcs, err := computeapi.NewHealthChecksRESTClient(c.ctx, c.opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hcs.Close() })
	rhcs, err := computeapi.NewRegionHealthChecksRESTClient(c.ctx, c.opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rhcs.Close() })

	g, r := c.n("hc"), c.n("rhc")
	c.ok("healthChecks.insert")(hcs.Insert(c.ctx, &computepb.InsertHealthCheckRequest{Project: c.p, HealthCheckResource: &computepb.HealthCheck{
		Name: proto.String(g), Type: proto.String("HTTP"), CheckIntervalSec: proto.Int32(10), TimeoutSec: proto.Int32(4),
		HealthyThreshold: proto.Int32(3), HttpHealthCheck: &computepb.HTTPHealthCheck{Port: proto.Int32(8080), RequestPath: proto.String("/healthz")}}}))
	later(t, func(ctx context.Context) (*computeapi.Operation, error) {
		return hcs.Delete(ctx, &computepb.DeleteHealthCheckRequest{Project: c.p, HealthCheck: g})
	})
	c.ok("regionHealthChecks.insert")(rhcs.Insert(c.ctx, &computepb.InsertRegionHealthCheckRequest{Project: c.p, Region: region,
		HealthCheckResource: &computepb.HealthCheck{Name: proto.String(r), Type: proto.String("TCP"), CheckIntervalSec: proto.Int32(20),
			TimeoutSec: proto.Int32(10), TcpHealthCheck: &computepb.TCPHealthCheck{Port: proto.Int32(5432)}}}))
	later(t, func(ctx context.Context) (*computeapi.Operation, error) {
		return rhcs.Delete(ctx, &computepb.DeleteRegionHealthCheckRequest{Project: c.p, Region: region, HealthCheck: r})
	})

	if l := names(collect[*computepb.HealthCheck](t, "healthChecks.list", hcs.List(c.ctx, &computepb.ListHealthChecksRequest{Project: c.p}))); !l[g] || l[r] {
		t.Errorf("healthChecks.list = %v; want %s and not the regional %s", l, g, r)
	}
	if l := collect[*computepb.HealthCheck](t, "healthChecks.list (filtered)", hcs.List(c.ctx, &computepb.ListHealthChecksRequest{Project: c.p,
		Filter: proto.String("name = " + g)})); len(l) != 1 || l[0].GetName() != g {
		t.Errorf("healthChecks.list filtered by name = %v", names(l))
	}
	scopes := map[string]map[string]bool{}
	for _, pr := range collect[computeapi.HealthChecksScopedListPair](t, "healthChecks.aggregatedList",
		hcs.AggregatedList(c.ctx, &computepb.AggregatedListHealthChecksRequest{Project: c.p})) {
		scopes[pr.Key] = names(pr.Value.GetHealthChecks())
	}
	if !scopes["global"][g] || !scopes["regions/"+region][r] {
		t.Errorf("healthChecks.aggregatedList = %v; want %s under global and %s under regions/%s", scopes, g, r, region)
	}

	// patch: a merge, the rest kept.
	c.ok("healthChecks.patch")(hcs.Patch(c.ctx, &computepb.PatchHealthCheckRequest{Project: c.p, HealthCheck: g,
		HealthCheckResource: &computepb.HealthCheck{Description: proto.String("patched"), UnhealthyThreshold: proto.Int32(5)}}))
	got, err := hcs.Get(c.ctx, &computepb.GetHealthCheckRequest{Project: c.p, HealthCheck: g})
	if err != nil || got.GetDescription() != "patched" || got.GetUnhealthyThreshold() != 5 || got.GetHealthyThreshold() != 3 ||
		got.GetCheckIntervalSec() != 10 || got.GetHttpHealthCheck().GetPort() != 8080 || got.GetHttpHealthCheck().GetRequestPath() != "/healthz" {
		t.Errorf("after patch: %v %v", got, err)
	}
	if _, err := hcs.Patch(c.ctx, &computepb.PatchHealthCheckRequest{Project: c.p, HealthCheck: g,
		HealthCheckResource: &computepb.HealthCheck{TimeoutSec: proto.Int32(30)}}); c.code(err) != http.StatusBadRequest {
		t.Errorf("a timeout longer than the interval: %v; want 400", err)
	}
	// update: a replacement, the rest Google's defaults.
	c.ok("healthChecks.update")(hcs.Update(c.ctx, &computepb.UpdateHealthCheckRequest{Project: c.p, HealthCheck: g,
		HealthCheckResource: &computepb.HealthCheck{Name: proto.String(g), Type: proto.String("TCP"), TcpHealthCheck: &computepb.TCPHealthCheck{Port: proto.Int32(443)}}}))
	got, err = hcs.Get(c.ctx, &computepb.GetHealthCheckRequest{Project: c.p, HealthCheck: g})
	if err != nil || got.GetType() != "TCP" || got.GetTcpHealthCheck().GetPort() != 443 || got.HttpHealthCheck != nil ||
		got.GetCheckIntervalSec() != 5 || got.GetTimeoutSec() != 5 || got.GetHealthyThreshold() != 2 || got.GetUnhealthyThreshold() != 2 || got.GetDescription() != "" {
		t.Errorf("after update: %v %v", got, err)
	}
	if _, err := hcs.Update(c.ctx, &computepb.UpdateHealthCheckRequest{Project: c.p, HealthCheck: g,
		HealthCheckResource: &computepb.HealthCheck{Name: proto.String(g + "-x"), Type: proto.String("TCP")}}); c.code(err) != http.StatusBadRequest {
		t.Errorf("renaming by update: %v; want 400", err)
	}
	if _, err := hcs.Update(c.ctx, &computepb.UpdateHealthCheckRequest{Project: c.p, HealthCheck: g,
		HealthCheckResource: &computepb.HealthCheck{Name: proto.String(g), Type: proto.String("TCP"), CheckIntervalSec: proto.Int32(301), TimeoutSec: proto.Int32(5)}}); c.code(err) != http.StatusBadRequest {
		t.Errorf("an interval of 301 s: %v; want 400", err)
	}
	if _, err := hcs.Patch(c.ctx, &computepb.PatchHealthCheckRequest{Project: c.p, HealthCheck: c.n("none"),
		HealthCheckResource: &computepb.HealthCheck{Description: proto.String("x")}}); c.code(err) != http.StatusNotFound {
		t.Errorf("patching a missing health check: %v; want 404", err)
	}
	tp, err := hcs.TestIamPermissions(c.ctx, &computepb.TestIamPermissionsHealthCheckRequest{Project: c.p, Resource: g,
		TestPermissionsRequestResource: &computepb.TestPermissionsRequest{Permissions: []string{"compute.healthChecks.get", "compute.healthChecks.update"}}})
	testIam(t, "healthChecks", tp, err, "compute.healthChecks.get", "compute.healthChecks.update")
	if _, err := hcs.TestIamPermissions(c.ctx, &computepb.TestIamPermissionsHealthCheckRequest{Project: c.p, Resource: c.n("none"),
		TestPermissionsRequestResource: &computepb.TestPermissionsRequest{Permissions: []string{"compute.healthChecks.get"}}}); c.code(err) != http.StatusNotFound {
		t.Errorf("testIamPermissions on a missing health check: %v; want 404", err)
	}

	// The regional health check.
	rg, err := rhcs.Get(c.ctx, &computepb.GetRegionHealthCheckRequest{Project: c.p, Region: region, HealthCheck: r})
	if err != nil || rg.GetType() != "TCP" || rg.GetTcpHealthCheck().GetPort() != 5432 || !strings.HasSuffix(rg.GetRegion(), "/regions/"+region) {
		t.Fatalf("regionHealthChecks.get: %v %v", rg, err)
	}
	if _, err := rhcs.Get(c.ctx, &computepb.GetRegionHealthCheckRequest{Project: c.p, Region: "us-east1", HealthCheck: r}); c.code(err) != http.StatusNotFound {
		t.Errorf("the regional health check in another region: %v; want 404", err)
	}
	if l := names(collect[*computepb.HealthCheck](t, "regionHealthChecks.list", rhcs.List(c.ctx, &computepb.ListRegionHealthChecksRequest{Project: c.p, Region: region}))); !l[r] || l[g] {
		t.Errorf("regionHealthChecks.list = %v; want %s only of the two", l, r)
	}
	c.ok("regionHealthChecks.patch")(rhcs.Patch(c.ctx, &computepb.PatchRegionHealthCheckRequest{Project: c.p, Region: region, HealthCheck: r,
		HealthCheckResource: &computepb.HealthCheck{TcpHealthCheck: &computepb.TCPHealthCheck{Port: proto.Int32(5433)}}}))
	if rg, err := rhcs.Get(c.ctx, &computepb.GetRegionHealthCheckRequest{Project: c.p, Region: region, HealthCheck: r}); err != nil ||
		rg.GetTcpHealthCheck().GetPort() != 5433 || rg.GetCheckIntervalSec() != 20 || rg.GetTimeoutSec() != 10 {
		t.Errorf("after the regional patch: %v %v", rg, err)
	}
	c.ok("regionHealthChecks.update")(rhcs.Update(c.ctx, &computepb.UpdateRegionHealthCheckRequest{Project: c.p, Region: region, HealthCheck: r,
		HealthCheckResource: &computepb.HealthCheck{Name: proto.String(r), Type: proto.String("HTTPS"), HttpsHealthCheck: &computepb.HTTPSHealthCheck{}}}))
	if rg, err := rhcs.Get(c.ctx, &computepb.GetRegionHealthCheckRequest{Project: c.p, Region: region, HealthCheck: r}); err != nil ||
		rg.GetType() != "HTTPS" || rg.GetHttpsHealthCheck().GetPort() != 443 || rg.GetHttpsHealthCheck().GetRequestPath() != "/" || rg.GetCheckIntervalSec() != 5 {
		t.Errorf("after the regional update: %v %v", rg, err)
	}
	if _, err := rhcs.Update(c.ctx, &computepb.UpdateRegionHealthCheckRequest{Project: c.p, Region: region, HealthCheck: r,
		HealthCheckResource: &computepb.HealthCheck{Name: proto.String(r), Type: proto.String("QUIC")}}); c.code(err) != http.StatusBadRequest {
		t.Errorf("an unknown type: %v; want 400", err)
	}
	tp, err = rhcs.TestIamPermissions(c.ctx, &computepb.TestIamPermissionsRegionHealthCheckRequest{Project: c.p, Region: region, Resource: r,
		TestPermissionsRequestResource: &computepb.TestPermissionsRequest{Permissions: []string{"compute.regionHealthChecks.use"}}})
	testIam(t, "regionHealthChecks", tp, err, "compute.regionHealthChecks.use")

	// The legacy health checks, through the generated discovery client.
	legacy, err := computev1.NewService(c.ctx, append(c.opts, option.WithEndpoint("http://"+h.Endpoint(EnvCompute)+"/compute/v1/"))...)
	if err != nil {
		t.Fatal(err)
	}
	hh, hs := c.n("http"), c.n("https")
	waitV1 := func(what string, op *computev1.Operation, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if op.Status != "DONE" || op.Error != nil {
			t.Fatalf("%s: %v", what, op)
		}
	}
	op, err := legacy.HttpHealthChecks.Insert(c.p, &computev1.HttpHealthCheck{Name: hh, RequestPath: "/ping", CheckIntervalSec: 15, TimeoutSec: 3}).Context(c.ctx).Do()
	waitV1("httpHealthChecks.insert", op, err)
	t.Cleanup(func() { _, _ = legacy.HttpHealthChecks.Delete(c.p, hh).Do() })
	op, err = legacy.HttpsHealthChecks.Insert(c.p, &computev1.HttpsHealthCheck{Name: hs, Host: "example.com"}).Context(c.ctx).Do()
	waitV1("httpsHealthChecks.insert", op, err)
	t.Cleanup(func() { _, _ = legacy.HttpsHealthChecks.Delete(c.p, hs).Do() })

	hl, err := legacy.HttpHealthChecks.List(c.p).Context(c.ctx).Do()
	found := false
	for _, it := range hl.Items {
		if it.Name == hh {
			found = it.Port == 80 && it.RequestPath == "/ping" && it.CheckIntervalSec == 15
		}
	}
	if err != nil || !found {
		t.Errorf("httpHealthChecks.list: %v %v", hl, err)
	}
	sl, err := legacy.HttpsHealthChecks.List(c.p).Filter("name = " + hs).Context(c.ctx).Do()
	if err != nil || len(sl.Items) != 1 || sl.Items[0].Port != 443 || sl.Items[0].Host != "example.com" {
		t.Errorf("httpsHealthChecks.list filtered: %v %v", sl, err)
	}
	op, err = legacy.HttpHealthChecks.Update(c.p, hh, &computev1.HttpHealthCheck{Name: hh, Port: 8081}).Context(c.ctx).Do()
	waitV1("httpHealthChecks.update", op, err)
	if g, err := legacy.HttpHealthChecks.Get(c.p, hh).Context(c.ctx).Do(); err != nil || g.Port != 8081 || g.RequestPath != "/" || g.CheckIntervalSec != 5 || g.TimeoutSec != 5 {
		t.Errorf("after httpHealthChecks.update: %+v %v", g, err)
	}
	if _, err := legacy.HttpHealthChecks.Update(c.p, hh, &computev1.HttpHealthCheck{Name: hh, Port: 70000}).Context(c.ctx).Do(); c.code(err) != http.StatusBadRequest {
		t.Errorf("port 70000: %v; want 400", err)
	}
	op, err = legacy.HttpsHealthChecks.Update(c.p, hs, &computev1.HttpsHealthCheck{Name: hs, RequestPath: "/secure", HealthyThreshold: 4}).Context(c.ctx).Do()
	waitV1("httpsHealthChecks.update", op, err)
	if g, err := legacy.HttpsHealthChecks.Get(c.p, hs).Context(c.ctx).Do(); err != nil || g.Port != 443 || g.RequestPath != "/secure" || g.HealthyThreshold != 4 || g.Host != "" {
		t.Errorf("after httpsHealthChecks.update: %+v %v", g, err)
	}
	if _, err := legacy.HttpsHealthChecks.Update(c.p, hs, &computev1.HttpsHealthCheck{Name: hs, RequestPath: "secure"}).Context(c.ctx).Do(); c.code(err) != http.StatusBadRequest {
		t.Errorf("a request path without a leading slash: %v; want 400", err)
	}
	for _, tc := range []struct {
		what string
		call func(...googleapi.CallOption) (*computev1.TestPermissionsResponse, error)
	}{
		{"httpHealthChecks", legacy.HttpHealthChecks.TestIamPermissions(c.p, hh, &computev1.TestPermissionsRequest{Permissions: []string{"compute.httpHealthChecks.get"}}).Context(c.ctx).Do},
		{"httpsHealthChecks", legacy.HttpsHealthChecks.TestIamPermissions(c.p, hs, &computev1.TestPermissionsRequest{Permissions: []string{"compute.httpsHealthChecks.get"}}).Context(c.ctx).Do},
	} {
		got, err := tc.call()
		if err != nil || len(got.Permissions) != 1 || got.Permissions[0] != "compute."+tc.what+".get" {
			t.Errorf("%s.testIamPermissions: %v %v", tc.what, got, err)
		}
	}
	if _, err := legacy.HttpHealthChecks.TestIamPermissions(c.p, c.n("none"), &computev1.TestPermissionsRequest{Permissions: []string{"compute.httpHealthChecks.get"}}).Context(c.ctx).Do(); c.code(err) != http.StatusNotFound {
		t.Errorf("testIamPermissions on a missing legacy health check: %v; want 404", err)
	}
}

// covers: compute.urlMaps.list, compute.urlMaps.aggregatedList, compute.urlMaps.patch, compute.urlMaps.testIamPermissions, compute.regionUrlMaps.insert, compute.regionUrlMaps.get, compute.regionUrlMaps.list, compute.regionUrlMaps.patch, compute.regionUrlMaps.update, compute.regionUrlMaps.validate, compute.regionUrlMaps.delete, compute.targetHttpProxies.list, compute.targetHttpProxies.aggregatedList, compute.targetHttpProxies.patch, compute.targetHttpProxies.setUrlMap, compute.regionTargetHttpProxies.insert, compute.regionTargetHttpProxies.get, compute.regionTargetHttpProxies.list, compute.regionTargetHttpProxies.setUrlMap, compute.regionTargetHttpProxies.delete, compute.targetGrpcProxies.list, compute.targetGrpcProxies.patch
//
// TestComputeURLMapsAndHTTPProxiesSurface2623 (#2623): URL maps and
// target HTTP and gRPC proxies as the urlMaps, regionUrlMaps,
// targetHttpProxies, regionTargetHttpProxies and targetGrpcProxies v1
// references describe them. Global and regional URL maps of EXTERNAL_MANAGED
// backend services are listed, aggregated by scope, patched (a host rule
// added; a stale fingerprint is 412) and updated; validate loads a map
// and runs its tests (a test expecting the wrong service fails, a path
// matcher no host rule's name resolves fails to load) without storing
// it; a map naming another scope's service is refused. Target HTTP
// proxies, global and regional, are listed, aggregated, patched and moved
// to another URL map by setUrlMap; a URL map of another scope is refused
// (400) and a URL map in use cannot be deleted. A target gRPC proxy of an
// INTERNAL_SELF_MANAGED GRPC backend service is listed and patched
// (validateForProxyless refuses a URL map with a redirect).
func TestComputeURLMapsAndHTTPProxiesSurface2623(t *testing.T) {
	h := New(t)
	c := newCS4(t, h, 3*time.Minute)
	const region = "us-central1"
	bss, err := computeapi.NewBackendServicesRESTClient(c.ctx, c.opts...)
	if err != nil {
		t.Fatal(err)
	}
	rbss, _ := computeapi.NewRegionBackendServicesRESTClient(c.ctx, c.opts...)
	ums, _ := computeapi.NewUrlMapsRESTClient(c.ctx, c.opts...)
	rums, _ := computeapi.NewRegionUrlMapsRESTClient(c.ctx, c.opts...)
	thps, _ := computeapi.NewTargetHttpProxiesRESTClient(c.ctx, c.opts...)
	rthps, _ := computeapi.NewRegionTargetHttpProxiesRESTClient(c.ctx, c.opts...)
	tgps, _ := computeapi.NewTargetGrpcProxiesRESTClient(c.ctx, c.opts...)
	for _, cl := range []interface{ Close() error }{bss, rbss, ums, rums, thps, rthps, tgps} {
		t.Cleanup(func() { _ = cl.Close() })
	}
	gbs := func(name, scheme, protocol string) string {
		c.ok("backendServices.insert " + name)(bss.Insert(c.ctx, &computepb.InsertBackendServiceRequest{Project: c.p, BackendServiceResource: &computepb.BackendService{
			Name: proto.String(name), LoadBalancingScheme: proto.String(scheme), Protocol: proto.String(protocol)}}))
		later(t, func(ctx context.Context) (*computeapi.Operation, error) {
			return bss.Delete(ctx, &computepb.DeleteBackendServiceRequest{Project: c.p, BackendService: name})
		})
		return "projects/" + c.p + "/global/backendServices/" + name
	}
	web, api := gbs(c.n("web"), "EXTERNAL_MANAGED", "HTTP"), gbs(c.n("api"), "EXTERNAL_MANAGED", "HTTP")
	grpcSvc := gbs(c.n("grpc"), "INTERNAL_SELF_MANAGED", "GRPC")
	rweb := "projects/" + c.p + "/regions/" + region + "/backendServices/" + c.n("rweb")
	c.ok("regionBackendServices.insert")(rbss.Insert(c.ctx, &computepb.InsertRegionBackendServiceRequest{Project: c.p, Region: region,
		BackendServiceResource: &computepb.BackendService{Name: proto.String(c.n("rweb")), LoadBalancingScheme: proto.String("EXTERNAL_MANAGED"), Protocol: proto.String("HTTP")}}))
	later(t, func(ctx context.Context) (*computeapi.Operation, error) {
		return rbss.Delete(ctx, &computepb.DeleteRegionBackendServiceRequest{Project: c.p, Region: region, BackendService: c.n("rweb")})
	})
	c.ok("regionBackendServices.insert (second)")(rbss.Insert(c.ctx, &computepb.InsertRegionBackendServiceRequest{Project: c.p, Region: region,
		BackendServiceResource: &computepb.BackendService{Name: proto.String(c.n("rapi")), LoadBalancingScheme: proto.String("EXTERNAL_MANAGED"), Protocol: proto.String("HTTP")}}))
	later(t, func(ctx context.Context) (*computeapi.Operation, error) {
		return rbss.Delete(ctx, &computepb.DeleteRegionBackendServiceRequest{Project: c.p, Region: region, BackendService: c.n("rapi")})
	})

	// Global URL maps.
	m1, m2 := c.n("map1"), c.n("map2")
	for _, m := range []string{m1, m2} {
		c.ok("urlMaps.insert " + m)(ums.Insert(c.ctx, &computepb.InsertUrlMapRequest{Project: c.p, UrlMapResource: &computepb.UrlMap{
			Name: proto.String(m), DefaultService: proto.String(web)}}))
		later(t, func(ctx context.Context) (*computeapi.Operation, error) {
			return ums.Delete(ctx, &computepb.DeleteUrlMapRequest{Project: c.p, UrlMap: m})
		})
	}
	if l := names(collect[*computepb.UrlMap](t, "urlMaps.list", ums.List(c.ctx, &computepb.ListUrlMapsRequest{Project: c.p}))); !l[m1] || !l[m2] {
		t.Errorf("urlMaps.list = %v; want %s and %s", l, m1, m2)
	}
	g, err := ums.Get(c.ctx, &computepb.GetUrlMapRequest{Project: c.p, UrlMap: m1})
	if err != nil {
		t.Fatal(err)
	}
	pm := &computepb.PathMatcher{Name: proto.String("paths"), DefaultService: proto.String(web),
		PathRules: []*computepb.PathRule{{Paths: []string{"/api/*"}, Service: proto.String(api)}}}
	if _, err := ums.Patch(c.ctx, &computepb.PatchUrlMapRequest{Project: c.p, UrlMap: m1, UrlMapResource: &computepb.UrlMap{
		Fingerprint: proto.String("c3RhbGU="), HostRules: []*computepb.HostRule{{Hosts: []string{"*"}, PathMatcher: proto.String("paths")}},
		PathMatchers: []*computepb.PathMatcher{pm}}}); c.code(err) != http.StatusPreconditionFailed {
		t.Errorf("urlMaps.patch with a stale fingerprint: %v; want 412", err)
	}
	c.ok("urlMaps.patch")(ums.Patch(c.ctx, &computepb.PatchUrlMapRequest{Project: c.p, UrlMap: m1, UrlMapResource: &computepb.UrlMap{
		Fingerprint: g.Fingerprint, HostRules: []*computepb.HostRule{{Hosts: []string{"*"}, PathMatcher: proto.String("paths")}},
		PathMatchers: []*computepb.PathMatcher{pm}}}))
	if g2, err := ums.Get(c.ctx, &computepb.GetUrlMapRequest{Project: c.p, UrlMap: m1}); err != nil || len(g2.GetPathMatchers()) != 1 ||
		!strings.HasSuffix(g2.GetDefaultService(), "/global/backendServices/"+c.n("web")) || g2.GetFingerprint() == g.GetFingerprint() {
		t.Errorf("after urlMaps.patch: %v %v", g2, err)
	}
	if _, err := ums.Patch(c.ctx, &computepb.PatchUrlMapRequest{Project: c.p, UrlMap: m1, UrlMapResource: &computepb.UrlMap{
		DefaultService: proto.String(rweb)}}); c.code(err) != http.StatusBadRequest {
		t.Errorf("a global URL map naming a regional backend service: %v; want 400", err)
	}
	scopes := map[string]map[string]bool{}
	for _, pr := range collect[computeapi.UrlMapsScopedListPair](t, "urlMaps.aggregatedList", ums.AggregatedList(c.ctx, &computepb.AggregatedListUrlMapsRequest{Project: c.p})) {
		scopes[pr.Key] = names(pr.Value.GetUrlMaps())
	}
	if !scopes["global"][m1] || !scopes["global"][m2] {
		t.Errorf("urlMaps.aggregatedList = %v", scopes)
	}
	tp, err := ums.TestIamPermissions(c.ctx, &computepb.TestIamPermissionsUrlMapRequest{Project: c.p, Resource: m1,
		TestPermissionsRequestResource: &computepb.TestPermissionsRequest{Permissions: []string{"compute.urlMaps.use"}}})
	testIam(t, "urlMaps", tp, err, "compute.urlMaps.use")

	// Regional URL maps.
	rm := c.n("rmap")
	rmap := &computepb.UrlMap{Name: proto.String(rm), DefaultService: proto.String(rweb),
		Tests: []*computepb.UrlMapTest{{Host: proto.String("example.com"), Path: proto.String("/"), Service: proto.String(rweb)}}}
	v, err := rums.Validate(c.ctx, &computepb.ValidateRegionUrlMapRequest{Project: c.p, Region: region, UrlMap: rm,
		RegionUrlMapsValidateRequestResource: &computepb.RegionUrlMapsValidateRequest{Resource: rmap}})
	if err != nil || !v.GetResult().GetLoadSucceeded() || !v.GetResult().GetTestPassed() {
		t.Errorf("regionUrlMaps.validate of a good map: %v %v", v, err)
	}
	if _, err := rums.Get(c.ctx, &computepb.GetRegionUrlMapRequest{Project: c.p, Region: region, UrlMap: rm}); c.code(err) != http.StatusNotFound {
		t.Errorf("validate stored the map: %v; want 404", err)
	}
	bad := &computepb.UrlMap{Name: proto.String(rm), DefaultService: proto.String(rweb),
		Tests: []*computepb.UrlMapTest{{Host: proto.String("example.com"), Path: proto.String("/"),
			Service: proto.String("projects/" + c.p + "/regions/" + region + "/backendServices/" + c.n("rapi"))}}}
	if v, err := rums.Validate(c.ctx, &computepb.ValidateRegionUrlMapRequest{Project: c.p, Region: region, UrlMap: rm,
		RegionUrlMapsValidateRequestResource: &computepb.RegionUrlMapsValidateRequest{Resource: bad}}); err != nil || !v.GetResult().GetLoadSucceeded() ||
		v.GetResult().GetTestPassed() || len(v.GetResult().GetTestFailures()) != 1 {
		t.Errorf("regionUrlMaps.validate of a failing test: %v %v", v, err)
	}
	unloadable := &computepb.UrlMap{Name: proto.String(rm), DefaultService: proto.String(rweb),
		HostRules: []*computepb.HostRule{{Hosts: []string{"*"}, PathMatcher: proto.String("missing")}}}
	if v, err := rums.Validate(c.ctx, &computepb.ValidateRegionUrlMapRequest{Project: c.p, Region: region, UrlMap: rm,
		RegionUrlMapsValidateRequestResource: &computepb.RegionUrlMapsValidateRequest{Resource: unloadable}}); err != nil || v.GetResult().GetLoadSucceeded() ||
		len(v.GetResult().GetLoadErrors()) == 0 {
		t.Errorf("regionUrlMaps.validate of a map that does not load: %v %v", v, err)
	}
	if _, err := rums.Insert(c.ctx, &computepb.InsertRegionUrlMapRequest{Project: c.p, Region: region, UrlMapResource: &computepb.UrlMap{
		Name: proto.String(rm), DefaultService: proto.String(web)}}); c.code(err) != http.StatusBadRequest {
		t.Errorf("a regional URL map naming a global backend service: %v; want 400", err)
	}
	c.ok("regionUrlMaps.insert")(rums.Insert(c.ctx, &computepb.InsertRegionUrlMapRequest{Project: c.p, Region: region, UrlMapResource: rmap}))
	later(t, func(ctx context.Context) (*computeapi.Operation, error) {
		return rums.Delete(ctx, &computepb.DeleteRegionUrlMapRequest{Project: c.p, Region: region, UrlMap: rm})
	})
	if _, err := rums.Insert(c.ctx, &computepb.InsertRegionUrlMapRequest{Project: c.p, Region: region, UrlMapResource: rmap}); c.code(err) != http.StatusConflict {
		t.Errorf("a second regional URL map of the name: %v; want 409", err)
	}
	rg, err := rums.Get(c.ctx, &computepb.GetRegionUrlMapRequest{Project: c.p, Region: region, UrlMap: rm})
	if err != nil || !strings.HasSuffix(rg.GetRegion(), "/regions/"+region) || len(rg.GetTests()) != 1 {
		t.Fatalf("regionUrlMaps.get: %v %v", rg, err)
	}
	if l := names(collect[*computepb.UrlMap](t, "regionUrlMaps.list", rums.List(c.ctx, &computepb.ListRegionUrlMapsRequest{Project: c.p, Region: region}))); !l[rm] || l[m1] {
		t.Errorf("regionUrlMaps.list = %v", l)
	}
	c.ok("regionUrlMaps.patch")(rums.Patch(c.ctx, &computepb.PatchRegionUrlMapRequest{Project: c.p, Region: region, UrlMap: rm,
		UrlMapResource: &computepb.UrlMap{Description: proto.String("patched"), Fingerprint: rg.Fingerprint}}))
	rg2, err := rums.Get(c.ctx, &computepb.GetRegionUrlMapRequest{Project: c.p, Region: region, UrlMap: rm})
	if err != nil || rg2.GetDescription() != "patched" || len(rg2.GetTests()) != 1 {
		t.Errorf("after regionUrlMaps.patch: %v %v", rg2, err)
	}
	if _, err := rums.Update(c.ctx, &computepb.UpdateRegionUrlMapRequest{Project: c.p, Region: region, UrlMap: rm,
		UrlMapResource: &computepb.UrlMap{Name: proto.String(rm), DefaultService: proto.String(rweb), Fingerprint: rg.Fingerprint}}); c.code(err) != http.StatusPreconditionFailed {
		t.Errorf("regionUrlMaps.update with the old fingerprint: %v; want 412", err)
	}
	c.ok("regionUrlMaps.update")(rums.Update(c.ctx, &computepb.UpdateRegionUrlMapRequest{Project: c.p, Region: region, UrlMap: rm,
		UrlMapResource: &computepb.UrlMap{Name: proto.String(rm), DefaultService: proto.String(rweb), Fingerprint: rg2.Fingerprint}}))
	if rg3, err := rums.Get(c.ctx, &computepb.GetRegionUrlMapRequest{Project: c.p, Region: region, UrlMap: rm}); err != nil || rg3.GetDescription() != "" || len(rg3.GetTests()) != 0 {
		t.Errorf("after regionUrlMaps.update: %v %v", rg3, err)
	}

	// Global target HTTP proxies.
	px := c.n("proxy")
	c.ok("targetHttpProxies.insert")(thps.Insert(c.ctx, &computepb.InsertTargetHttpProxyRequest{Project: c.p, TargetHttpProxyResource: &computepb.TargetHttpProxy{
		Name: proto.String(px), UrlMap: proto.String("global/urlMaps/" + m1)}}))
	later(t, func(ctx context.Context) (*computeapi.Operation, error) {
		return thps.Delete(ctx, &computepb.DeleteTargetHttpProxyRequest{Project: c.p, TargetHttpProxy: px})
	})
	if l := names(collect[*computepb.TargetHttpProxy](t, "targetHttpProxies.list", thps.List(c.ctx, &computepb.ListTargetHttpProxiesRequest{Project: c.p}))); !l[px] {
		t.Errorf("targetHttpProxies.list = %v", l)
	}
	c.ok("targetHttpProxies.setUrlMap")(thps.SetUrlMap(c.ctx, &computepb.SetUrlMapTargetHttpProxyRequest{Project: c.p, TargetHttpProxy: px,
		UrlMapReferenceResource: &computepb.UrlMapReference{UrlMap: proto.String("global/urlMaps/" + m2)}}))
	gp, err := thps.Get(c.ctx, &computepb.GetTargetHttpProxyRequest{Project: c.p, TargetHttpProxy: px})
	if err != nil || !strings.HasSuffix(gp.GetUrlMap(), "/global/urlMaps/"+m2) {
		t.Fatalf("after setUrlMap: %v %v", gp, err)
	}
	if _, err := thps.SetUrlMap(c.ctx, &computepb.SetUrlMapTargetHttpProxyRequest{Project: c.p, TargetHttpProxy: px,
		UrlMapReferenceResource: &computepb.UrlMapReference{UrlMap: proto.String("projects/" + c.p + "/regions/" + region + "/urlMaps/" + rm)}}); c.code(err) != http.StatusBadRequest {
		t.Errorf("a global proxy's regional URL map: %v; want 400", err)
	}
	if _, err := thps.SetUrlMap(c.ctx, &computepb.SetUrlMapTargetHttpProxyRequest{Project: c.p, TargetHttpProxy: px,
		UrlMapReferenceResource: &computepb.UrlMapReference{UrlMap: proto.String("global/urlMaps/" + c.n("none"))}}); c.code(err) != http.StatusNotFound {
		t.Errorf("a URL map that does not exist: %v; want 404", err)
	}
	if _, err := ums.Delete(c.ctx, &computepb.DeleteUrlMapRequest{Project: c.p, UrlMap: m2}); c.code(err) != http.StatusBadRequest {
		t.Errorf("deleting the URL map in use: %v; want 400", err)
	}
	c.ok("targetHttpProxies.patch")(thps.Patch(c.ctx, &computepb.PatchTargetHttpProxyRequest{Project: c.p, TargetHttpProxy: px,
		TargetHttpProxyResource: &computepb.TargetHttpProxy{HttpKeepAliveTimeoutSec: proto.Int32(900), Fingerprint: gp.Fingerprint}}))
	if gp2, err := thps.Get(c.ctx, &computepb.GetTargetHttpProxyRequest{Project: c.p, TargetHttpProxy: px}); err != nil || gp2.GetHttpKeepAliveTimeoutSec() != 900 ||
		!strings.HasSuffix(gp2.GetUrlMap(), "/global/urlMaps/"+m2) {
		t.Errorf("after targetHttpProxies.patch: %v %v", gp2, err)
	}
	if _, err := thps.Patch(c.ctx, &computepb.PatchTargetHttpProxyRequest{Project: c.p, TargetHttpProxy: px,
		TargetHttpProxyResource: &computepb.TargetHttpProxy{HttpKeepAliveTimeoutSec: proto.Int32(1201)}}); c.code(err) != http.StatusBadRequest {
		t.Errorf("a keepalive of 1201 s: %v; want 400", err)
	}

	// Regional target HTTP proxies.
	rpx := c.n("rproxy")
	c.ok("regionTargetHttpProxies.insert")(rthps.Insert(c.ctx, &computepb.InsertRegionTargetHttpProxyRequest{Project: c.p, Region: region,
		TargetHttpProxyResource: &computepb.TargetHttpProxy{Name: proto.String(rpx), UrlMap: proto.String("regions/" + region + "/urlMaps/" + rm)}}))
	if _, err := rthps.Insert(c.ctx, &computepb.InsertRegionTargetHttpProxyRequest{Project: c.p, Region: region,
		TargetHttpProxyResource: &computepb.TargetHttpProxy{Name: proto.String(rpx + "-g"), UrlMap: proto.String("global/urlMaps/" + m1)}}); c.code(err) != http.StatusBadRequest {
		t.Errorf("a regional proxy's global URL map: %v; want 400", err)
	}
	rp, err := rthps.Get(c.ctx, &computepb.GetRegionTargetHttpProxyRequest{Project: c.p, Region: region, TargetHttpProxy: rpx})
	if err != nil || !strings.HasSuffix(rp.GetUrlMap(), "/regions/"+region+"/urlMaps/"+rm) || !strings.HasSuffix(rp.GetRegion(), "/regions/"+region) {
		t.Fatalf("regionTargetHttpProxies.get: %v %v", rp, err)
	}
	if l := names(collect[*computepb.TargetHttpProxy](t, "regionTargetHttpProxies.list", rthps.List(c.ctx, &computepb.ListRegionTargetHttpProxiesRequest{Project: c.p, Region: region}))); !l[rpx] || l[px] {
		t.Errorf("regionTargetHttpProxies.list = %v", l)
	}
	scopesP := map[string]map[string]bool{}
	for _, pr := range collect[computeapi.TargetHttpProxiesScopedListPair](t, "targetHttpProxies.aggregatedList",
		thps.AggregatedList(c.ctx, &computepb.AggregatedListTargetHttpProxiesRequest{Project: c.p})) {
		scopesP[pr.Key] = names(pr.Value.GetTargetHttpProxies())
	}
	if !scopesP["global"][px] || !scopesP["regions/"+region][rpx] {
		t.Errorf("targetHttpProxies.aggregatedList = %v", scopesP)
	}
	rm2 := c.n("rmap2")
	c.ok("regionUrlMaps.insert (second)")(rums.Insert(c.ctx, &computepb.InsertRegionUrlMapRequest{Project: c.p, Region: region, UrlMapResource: &computepb.UrlMap{
		Name: proto.String(rm2), DefaultService: proto.String(rweb)}}))
	later(t, func(ctx context.Context) (*computeapi.Operation, error) {
		return rums.Delete(ctx, &computepb.DeleteRegionUrlMapRequest{Project: c.p, Region: region, UrlMap: rm2})
	})
	c.ok("regionTargetHttpProxies.setUrlMap")(rthps.SetUrlMap(c.ctx, &computepb.SetUrlMapRegionTargetHttpProxyRequest{Project: c.p, Region: region,
		TargetHttpProxy: rpx, UrlMapReferenceResource: &computepb.UrlMapReference{UrlMap: proto.String("regions/" + region + "/urlMaps/" + rm2)}}))
	if rp, err := rthps.Get(c.ctx, &computepb.GetRegionTargetHttpProxyRequest{Project: c.p, Region: region, TargetHttpProxy: rpx}); err != nil ||
		!strings.HasSuffix(rp.GetUrlMap(), "/urlMaps/"+rm2) {
		t.Errorf("after regionTargetHttpProxies.setUrlMap: %v %v", rp, err)
	}
	// The first regional map is free now: deleted, as is the proxy.
	c.ok("regionUrlMaps.delete")(rums.Delete(c.ctx, &computepb.DeleteRegionUrlMapRequest{Project: c.p, Region: region, UrlMap: rm}))
	if _, err := rums.Delete(c.ctx, &computepb.DeleteRegionUrlMapRequest{Project: c.p, Region: region, UrlMap: rm2}); c.code(err) != http.StatusBadRequest {
		t.Errorf("deleting the regional URL map in use: %v; want 400", err)
	}
	c.ok("regionTargetHttpProxies.delete")(rthps.Delete(c.ctx, &computepb.DeleteRegionTargetHttpProxyRequest{Project: c.p, Region: region, TargetHttpProxy: rpx}))
	if _, err := rthps.Get(c.ctx, &computepb.GetRegionTargetHttpProxyRequest{Project: c.p, Region: region, TargetHttpProxy: rpx}); c.code(err) != http.StatusNotFound {
		t.Errorf("a deleted regional proxy: %v; want 404", err)
	}

	// A target gRPC proxy.
	gm, gm2 := c.n("gmap"), c.n("gmap2")
	c.ok("urlMaps.insert (gRPC)")(ums.Insert(c.ctx, &computepb.InsertUrlMapRequest{Project: c.p, UrlMapResource: &computepb.UrlMap{
		Name: proto.String(gm), DefaultService: proto.String(grpcSvc)}}))
	later(t, func(ctx context.Context) (*computeapi.Operation, error) {
		return ums.Delete(ctx, &computepb.DeleteUrlMapRequest{Project: c.p, UrlMap: gm})
	})
	c.ok("urlMaps.insert (gRPC, redirect)")(ums.Insert(c.ctx, &computepb.InsertUrlMapRequest{Project: c.p, UrlMapResource: &computepb.UrlMap{
		Name: proto.String(gm2), DefaultUrlRedirect: &computepb.HttpRedirectAction{HostRedirect: proto.String("example.com")}}}))
	later(t, func(ctx context.Context) (*computeapi.Operation, error) {
		return ums.Delete(ctx, &computepb.DeleteUrlMapRequest{Project: c.p, UrlMap: gm2})
	})
	gpx := c.n("gproxy")
	c.ok("targetGrpcProxies.insert")(tgps.Insert(c.ctx, &computepb.InsertTargetGrpcProxyRequest{Project: c.p, TargetGrpcProxyResource: &computepb.TargetGrpcProxy{
		Name: proto.String(gpx), UrlMap: proto.String("global/urlMaps/" + gm)}}))
	later(t, func(ctx context.Context) (*computeapi.Operation, error) {
		return tgps.Delete(ctx, &computepb.DeleteTargetGrpcProxyRequest{Project: c.p, TargetGrpcProxy: gpx})
	})
	if l := names(collect[*computepb.TargetGrpcProxy](t, "targetGrpcProxies.list", tgps.List(c.ctx, &computepb.ListTargetGrpcProxiesRequest{Project: c.p}))); !l[gpx] {
		t.Errorf("targetGrpcProxies.list = %v", l)
	}
	gg, err := tgps.Get(c.ctx, &computepb.GetTargetGrpcProxyRequest{Project: c.p, TargetGrpcProxy: gpx})
	if err != nil || gg.GetValidateForProxyless() {
		t.Fatalf("targetGrpcProxies.get: %v %v", gg, err)
	}
	c.ok("targetGrpcProxies.patch")(tgps.Patch(c.ctx, &computepb.PatchTargetGrpcProxyRequest{Project: c.p, TargetGrpcProxy: gpx,
		TargetGrpcProxyResource: &computepb.TargetGrpcProxy{ValidateForProxyless: proto.Bool(true), Description: proto.String("proxyless"), Fingerprint: gg.Fingerprint}}))
	if gg2, err := tgps.Get(c.ctx, &computepb.GetTargetGrpcProxyRequest{Project: c.p, TargetGrpcProxy: gpx}); err != nil || !gg2.GetValidateForProxyless() ||
		gg2.GetDescription() != "proxyless" || !strings.HasSuffix(gg2.GetUrlMap(), "/urlMaps/"+gm) {
		t.Errorf("after targetGrpcProxies.patch: %v %v", gg2, err)
	}
	if _, err := tgps.Patch(c.ctx, &computepb.PatchTargetGrpcProxyRequest{Project: c.p, TargetGrpcProxy: gpx,
		TargetGrpcProxyResource: &computepb.TargetGrpcProxy{UrlMap: proto.String("global/urlMaps/" + gm2)}}); c.code(err) != http.StatusBadRequest {
		t.Errorf("a proxyless gRPC proxy's URL map with a redirect: %v; want 400", err)
	}
}

// covers: compute.sslCertificates.list, compute.sslCertificates.aggregatedList, compute.regionSslCertificates.list, compute.sslPolicies.list, compute.sslPolicies.aggregatedList, compute.sslPolicies.listAvailableFeatures, compute.sslPolicies.testIamPermissions, compute.regionSslPolicies.list, compute.regionSslPolicies.listAvailableFeatures, compute.regionSslPolicies.testIamPermissions, compute.targetHttpsProxies.list, compute.targetHttpsProxies.aggregatedList, compute.targetHttpsProxies.setSslCertificates, compute.targetHttpsProxies.setUrlMap, compute.targetHttpsProxies.setCertificateMap, compute.regionTargetHttpsProxies.list, compute.regionTargetHttpsProxies.patch, compute.regionTargetHttpsProxies.setSslCertificates, compute.regionTargetHttpsProxies.setUrlMap, compute.targetSslProxies.list, compute.targetSslProxies.setBackendService, compute.targetSslProxies.setSslCertificates, compute.targetSslProxies.setSslPolicy, compute.targetSslProxies.setCertificateMap, compute.targetSslProxies.testIamPermissions, compute.targetTcpProxies.list, compute.targetTcpProxies.aggregatedList, compute.targetTcpProxies.setBackendService, compute.targetTcpProxies.setProxyHeader, compute.targetTcpProxies.testIamPermissions, compute.regionTargetTcpProxies.list
//
// TestComputeTLSAndStreamProxiesSurface2623 (#2623): SSL certificates,
// SSL policies and the target HTTPS, SSL and TCP proxies, as their v1
// references and load-balancing/docs/ssl-certificates describe them.
// Self-managed certificates, global and regional, are listed and
// aggregated (the private key never returned); SSL policies are listed
// and aggregated, listAvailableFeatures names the CUSTOM profile's
// features (a CUSTOM policy of one of them is made; one not listed is
// refused). A global target HTTPS proxy takes up to 15 certificates by
// setSslCertificates (16, none, or a regional one are 400), a new URL map
// by setUrlMap, and a Certificate Manager map by setCertificateMap (a
// map that does not exist is 404; clearing it with no certificates left is
// refused). A regional target HTTPS proxy is listed, patched and given
// certificates and a URL map of its region. A target SSL proxy and target
// TCP proxies (global and regional) are listed, aggregated and moved to
// another backend service of the right protocol (an HTTP one is 400), a
// proxy header set (PROXY_V1; an unknown one is 400), an SSL policy set
// and cleared, and testIamPermissions answers what was asked.
func TestComputeTLSAndStreamProxiesSurface2623(t *testing.T) {
	h := New(t)
	c := newCS4(t, h, 3*time.Minute)
	const region = "us-central1"
	certs, err := computeapi.NewSslCertificatesRESTClient(c.ctx, c.opts...)
	if err != nil {
		t.Fatal(err)
	}
	rcerts, _ := computeapi.NewRegionSslCertificatesRESTClient(c.ctx, c.opts...)
	pols, _ := computeapi.NewSslPoliciesRESTClient(c.ctx, c.opts...)
	rpols, _ := computeapi.NewRegionSslPoliciesRESTClient(c.ctx, c.opts...)
	bss, _ := computeapi.NewBackendServicesRESTClient(c.ctx, c.opts...)
	rbss, _ := computeapi.NewRegionBackendServicesRESTClient(c.ctx, c.opts...)
	ums, _ := computeapi.NewUrlMapsRESTClient(c.ctx, c.opts...)
	rums, _ := computeapi.NewRegionUrlMapsRESTClient(c.ctx, c.opts...)
	https, _ := computeapi.NewTargetHttpsProxiesRESTClient(c.ctx, c.opts...)
	rhttps, _ := computeapi.NewRegionTargetHttpsProxiesRESTClient(c.ctx, c.opts...)
	ssls, _ := computeapi.NewTargetSslProxiesRESTClient(c.ctx, c.opts...)
	tcps, _ := computeapi.NewTargetTcpProxiesRESTClient(c.ctx, c.opts...)
	rtcps, _ := computeapi.NewRegionTargetTcpProxiesRESTClient(c.ctx, c.opts...)
	cm, err := certificatemanager.NewRESTClient(c.ctx, c.opts...)
	if err != nil {
		t.Fatal(err)
	}
	for _, cl := range []interface{ Close() error }{certs, rcerts, pols, rpols, bss, rbss, ums, rums, https, rhttps, ssls, tcps, rtcps, cm} {
		t.Cleanup(func() { _ = cl.Close() })
	}
	global := func(coll, name string) string { return "projects/" + c.p + "/global/" + coll + "/" + name }
	regional := func(coll, name string) string {
		return "projects/" + c.p + "/regions/" + region + "/" + coll + "/" + name
	}

	// Certificates: 16 global ones (one past a proxy's limit) and a
	// regional one.
	crt, key := selfSignedPEM(t, "s4.example.com")
	var gcerts []string
	for i := 0; i < 16; i++ {
		name := c.n(fmt.Sprintf("crt%d", i))
		c.ok("sslCertificates.insert")(certs.Insert(c.ctx, &computepb.InsertSslCertificateRequest{Project: c.p, SslCertificateResource: &computepb.SslCertificate{
			Name: proto.String(name), Certificate: proto.String(crt), PrivateKey: proto.String(key)}}))
		later(t, func(ctx context.Context) (*computeapi.Operation, error) {
			return certs.Delete(ctx, &computepb.DeleteSslCertificateRequest{Project: c.p, SslCertificate: name})
		})
		gcerts = append(gcerts, global("sslCertificates", name))
	}
	rcrt := c.n("rcrt")
	c.ok("regionSslCertificates.insert")(rcerts.Insert(c.ctx, &computepb.InsertRegionSslCertificateRequest{Project: c.p, Region: region,
		SslCertificateResource: &computepb.SslCertificate{Name: proto.String(rcrt), Certificate: proto.String(crt), PrivateKey: proto.String(key)}}))
	later(t, func(ctx context.Context) (*computeapi.Operation, error) {
		return rcerts.Delete(ctx, &computepb.DeleteRegionSslCertificateRequest{Project: c.p, Region: region, SslCertificate: rcrt})
	})
	cl := collect[*computepb.SslCertificate](t, "sslCertificates.list", certs.List(c.ctx, &computepb.ListSslCertificatesRequest{Project: c.p,
		Filter: proto.String("name = " + c.n("crt0"))}))
	if len(cl) != 1 || cl[0].GetPrivateKey() != "" || cl[0].GetType() != "SELF_MANAGED" || !strings.Contains(cl[0].GetCertificate(), "BEGIN CERTIFICATE") {
		t.Errorf("sslCertificates.list filtered: %v", cl)
	}
	if l := names(collect[*computepb.SslCertificate](t, "regionSslCertificates.list", rcerts.List(c.ctx, &computepb.ListRegionSslCertificatesRequest{Project: c.p, Region: region}))); !l[rcrt] || l[c.n("crt0")] {
		t.Errorf("regionSslCertificates.list = %v", l)
	}
	scopes := map[string]map[string]bool{}
	for _, pr := range collect[computeapi.SslCertificatesScopedListPair](t, "sslCertificates.aggregatedList",
		certs.AggregatedList(c.ctx, &computepb.AggregatedListSslCertificatesRequest{Project: c.p})) {
		scopes[pr.Key] = names(pr.Value.GetSslCertificates())
		for _, sc := range pr.Value.GetSslCertificates() {
			if sc.GetPrivateKey() != "" {
				t.Errorf("aggregatedList returned %s's private key", sc.GetName())
			}
		}
	}
	if !scopes["global"][c.n("crt15")] || !scopes["regions/"+region][rcrt] {
		t.Errorf("sslCertificates.aggregatedList = %v", sortedKeys4(scopes))
	}

	// SSL policies.
	feats, err := pols.ListAvailableFeatures(c.ctx, &computepb.ListAvailableFeaturesSslPoliciesRequest{Project: c.p})
	if err != nil || len(feats.GetFeatures()) == 0 {
		t.Fatalf("sslPolicies.listAvailableFeatures: %v %v", feats, err)
	}
	hasFeat := map[string]bool{}
	for _, f := range feats.GetFeatures() {
		hasFeat[f] = true
	}
	if !hasFeat["TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256"] || !hasFeat["TLS_RSA_WITH_AES_128_GCM_SHA256"] {
		t.Errorf("sslPolicies.listAvailableFeatures = %v", feats.GetFeatures())
	}
	rfeats, err := rpols.ListAvailableFeatures(c.ctx, &computepb.ListAvailableFeaturesRegionSslPoliciesRequest{Project: c.p, Region: region})
	if err != nil || strings.Join(rfeats.GetFeatures(), ",") != strings.Join(feats.GetFeatures(), ",") {
		t.Errorf("regionSslPolicies.listAvailableFeatures = %v %v", rfeats, err)
	}
	pol, rpol := c.n("pol"), c.n("rpol")
	c.ok("sslPolicies.insert")(pols.Insert(c.ctx, &computepb.InsertSslPolicyRequest{Project: c.p, SslPolicyResource: &computepb.SslPolicy{
		Name: proto.String(pol), Profile: proto.String("CUSTOM"), MinTlsVersion: proto.String("TLS_1_2"),
		CustomFeatures: []string{feats.GetFeatures()[0]}}}))
	later(t, func(ctx context.Context) (*computeapi.Operation, error) {
		return pols.Delete(ctx, &computepb.DeleteSslPolicyRequest{Project: c.p, SslPolicy: pol})
	})
	if _, err := pols.Insert(c.ctx, &computepb.InsertSslPolicyRequest{Project: c.p, SslPolicyResource: &computepb.SslPolicy{
		Name: proto.String(pol + "-x"), Profile: proto.String("CUSTOM"), CustomFeatures: []string{"TLS_NOT_A_SUITE"}}}); c.code(err) != http.StatusBadRequest {
		t.Errorf("a CUSTOM feature not available: %v; want 400", err)
	}
	c.ok("regionSslPolicies.insert")(rpols.Insert(c.ctx, &computepb.InsertRegionSslPolicyRequest{Project: c.p, Region: region,
		SslPolicyResource: &computepb.SslPolicy{Name: proto.String(rpol), Profile: proto.String("MODERN")}}))
	later(t, func(ctx context.Context) (*computeapi.Operation, error) {
		return rpols.Delete(ctx, &computepb.DeleteRegionSslPolicyRequest{Project: c.p, Region: region, SslPolicy: rpol})
	})
	pl := collect[*computepb.SslPolicy](t, "sslPolicies.list", pols.List(c.ctx, &computepb.ListSslPoliciesRequest{Project: c.p}))
	if l := names(pl); !l[pol] || l[rpol] {
		t.Errorf("sslPolicies.list = %v", l)
	}
	for _, p := range pl {
		if p.GetName() == pol && (p.GetMinTlsVersion() != "TLS_1_2" || len(p.GetEnabledFeatures()) != 1) {
			t.Errorf("the CUSTOM policy as listed: %v", p)
		}
	}
	if l := names(collect[*computepb.SslPolicy](t, "regionSslPolicies.list", rpols.List(c.ctx, &computepb.ListRegionSslPoliciesRequest{Project: c.p, Region: region}))); !l[rpol] || l[pol] {
		t.Errorf("regionSslPolicies.list = %v", l)
	}
	pscopes := map[string]map[string]bool{}
	for _, pr := range collect[computeapi.SslPoliciesScopedListPair](t, "sslPolicies.aggregatedList",
		pols.AggregatedList(c.ctx, &computepb.AggregatedListSslPoliciesRequest{Project: c.p})) {
		pscopes[pr.Key] = names(pr.Value.GetSslPolicies())
	}
	if !pscopes["global"][pol] || !pscopes["regions/"+region][rpol] {
		t.Errorf("sslPolicies.aggregatedList = %v", pscopes)
	}
	// apiv1 has no sslPolicies.testIamPermissions: the discovery client.
	legacy, err := computev1.NewService(c.ctx, append(c.opts, option.WithEndpoint("http://"+h.Endpoint(EnvCompute)+"/compute/v1/"))...)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := legacy.SslPolicies.TestIamPermissions(c.p, pol, &computev1.TestPermissionsRequest{Permissions: []string{"compute.sslPolicies.use"}}).Context(c.ctx).Do(); err != nil ||
		strings.Join(got.Permissions, ",") != "compute.sslPolicies.use" {
		t.Errorf("sslPolicies.testIamPermissions: %v %v", got, err)
	}
	if got, err := legacy.RegionSslPolicies.TestIamPermissions(c.p, region, rpol, &computev1.TestPermissionsRequest{
		Permissions: []string{"compute.regionSslPolicies.get", "compute.regionSslPolicies.use"}}).Context(c.ctx).Do(); err != nil ||
		strings.Join(got.Permissions, ",") != "compute.regionSslPolicies.get,compute.regionSslPolicies.use" {
		t.Errorf("regionSslPolicies.testIamPermissions: %v %v", got, err)
	}
	if _, err := legacy.SslPolicies.TestIamPermissions(c.p, pol, &computev1.TestPermissionsRequest{Permissions: []string{"compute.*"}}).Context(c.ctx).Do(); c.code(err) != http.StatusBadRequest {
		t.Errorf("a wildcard permission: %v; want 400", err)
	}
	var tp *computepb.TestPermissionsResponse

	// Backend services and URL maps for the proxies.
	gbs := func(name, scheme, protocol string) string {
		c.ok("backendServices.insert " + name)(bss.Insert(c.ctx, &computepb.InsertBackendServiceRequest{Project: c.p, BackendServiceResource: &computepb.BackendService{
			Name: proto.String(name), LoadBalancingScheme: proto.String(scheme), Protocol: proto.String(protocol)}}))
		later(t, func(ctx context.Context) (*computeapi.Operation, error) {
			return bss.Delete(ctx, &computepb.DeleteBackendServiceRequest{Project: c.p, BackendService: name})
		})
		return global("backendServices", name)
	}
	web := gbs(c.n("web"), "EXTERNAL_MANAGED", "HTTP")
	sslA, sslB := gbs(c.n("ssla"), "EXTERNAL_MANAGED", "SSL"), gbs(c.n("sslb"), "EXTERNAL_MANAGED", "TCP")
	tcpA, tcpB := gbs(c.n("tcpa"), "EXTERNAL_MANAGED", "TCP"), gbs(c.n("tcpb"), "EXTERNAL_MANAGED", "TCP")
	rweb, rtcp := c.n("rweb"), c.n("rtcp")
	for _, b := range []struct{ name, proto string }{{rweb, "HTTP"}, {rtcp, "TCP"}} {
		c.ok("regionBackendServices.insert " + b.name)(rbss.Insert(c.ctx, &computepb.InsertRegionBackendServiceRequest{Project: c.p, Region: region,
			BackendServiceResource: &computepb.BackendService{Name: proto.String(b.name), LoadBalancingScheme: proto.String("INTERNAL_MANAGED"), Protocol: proto.String(b.proto)}}))
		later(t, func(ctx context.Context) (*computeapi.Operation, error) {
			return rbss.Delete(ctx, &computepb.DeleteRegionBackendServiceRequest{Project: c.p, Region: region, BackendService: b.name})
		})
	}
	m1, m2 := c.n("map1"), c.n("map2")
	for _, m := range []string{m1, m2} {
		c.ok("urlMaps.insert " + m)(ums.Insert(c.ctx, &computepb.InsertUrlMapRequest{Project: c.p, UrlMapResource: &computepb.UrlMap{
			Name: proto.String(m), DefaultService: proto.String(web)}}))
		later(t, func(ctx context.Context) (*computeapi.Operation, error) {
			return ums.Delete(ctx, &computepb.DeleteUrlMapRequest{Project: c.p, UrlMap: m})
		})
	}
	rm1, rm2 := c.n("rmap1"), c.n("rmap2")
	for _, m := range []string{rm1, rm2} {
		c.ok("regionUrlMaps.insert " + m)(rums.Insert(c.ctx, &computepb.InsertRegionUrlMapRequest{Project: c.p, Region: region, UrlMapResource: &computepb.UrlMap{
			Name: proto.String(m), DefaultService: proto.String(regional("backendServices", rweb))}}))
		later(t, func(ctx context.Context) (*computeapi.Operation, error) {
			return rums.Delete(ctx, &computepb.DeleteRegionUrlMapRequest{Project: c.p, Region: region, UrlMap: m})
		})
	}

	// A global target HTTPS proxy.
	hp := c.n("https")
	c.ok("targetHttpsProxies.insert")(https.Insert(c.ctx, &computepb.InsertTargetHttpsProxyRequest{Project: c.p, TargetHttpsProxyResource: &computepb.TargetHttpsProxy{
		Name: proto.String(hp), UrlMap: proto.String(global("urlMaps", m1)), SslCertificates: gcerts[:1]}}))
	later(t, func(ctx context.Context) (*computeapi.Operation, error) {
		return https.Delete(ctx, &computepb.DeleteTargetHttpsProxyRequest{Project: c.p, TargetHttpsProxy: hp})
	})
	if l := names(collect[*computepb.TargetHttpsProxy](t, "targetHttpsProxies.list", https.List(c.ctx, &computepb.ListTargetHttpsProxiesRequest{Project: c.p}))); !l[hp] {
		t.Errorf("targetHttpsProxies.list = %v", l)
	}
	c.ok("targetHttpsProxies.setSslCertificates (15)")(https.SetSslCertificates(c.ctx, &computepb.SetSslCertificatesTargetHttpsProxyRequest{Project: c.p, TargetHttpsProxy: hp,
		TargetHttpsProxiesSetSslCertificatesRequestResource: &computepb.TargetHttpsProxiesSetSslCertificatesRequest{SslCertificates: gcerts[:15]}}))
	if g, err := https.Get(c.ctx, &computepb.GetTargetHttpsProxyRequest{Project: c.p, TargetHttpsProxy: hp}); err != nil || len(g.GetSslCertificates()) != 15 {
		t.Errorf("after setSslCertificates: %v %v", g, err)
	}
	for what, l := range map[string][]string{"16 certificates": gcerts, "no certificate": nil, "a regional certificate": {regional("sslCertificates", rcrt)}} {
		if _, err := https.SetSslCertificates(c.ctx, &computepb.SetSslCertificatesTargetHttpsProxyRequest{Project: c.p, TargetHttpsProxy: hp,
			TargetHttpsProxiesSetSslCertificatesRequestResource: &computepb.TargetHttpsProxiesSetSslCertificatesRequest{SslCertificates: l}}); c.code(err) != http.StatusBadRequest {
			t.Errorf("setSslCertificates with %s: %v; want 400", what, err)
		}
	}
	c.ok("targetHttpsProxies.setUrlMap")(https.SetUrlMap(c.ctx, &computepb.SetUrlMapTargetHttpsProxyRequest{Project: c.p, TargetHttpsProxy: hp,
		UrlMapReferenceResource: &computepb.UrlMapReference{UrlMap: proto.String(global("urlMaps", m2))}}))
	if g, err := https.Get(c.ctx, &computepb.GetTargetHttpsProxyRequest{Project: c.p, TargetHttpsProxy: hp}); err != nil || !strings.HasSuffix(g.GetUrlMap(), "/urlMaps/"+m2) {
		t.Errorf("after targetHttpsProxies.setUrlMap: %v %v", g, err)
	}
	mapID := c.n("cmap")
	mop, err := cm.CreateCertificateMap(c.ctx, &certificatemanagerpb.CreateCertificateMapRequest{Parent: "projects/" + c.p + "/locations/global", CertificateMapId: mapID})
	if err != nil {
		t.Fatal(err)
	}
	cmap, err := mop.Wait(c.ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if op, err := cm.DeleteCertificateMap(context.Background(), &certificatemanagerpb.DeleteCertificateMapRequest{Name: cmap.GetName()}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	mapURL := "//certificatemanager.googleapis.com/" + cmap.GetName()
	c.ok("targetHttpsProxies.setCertificateMap")(https.SetCertificateMap(c.ctx, &computepb.SetCertificateMapTargetHttpsProxyRequest{Project: c.p, TargetHttpsProxy: hp,
		TargetHttpsProxiesSetCertificateMapRequestResource: &computepb.TargetHttpsProxiesSetCertificateMapRequest{CertificateMap: proto.String(mapURL)}}))
	if g, err := https.Get(c.ctx, &computepb.GetTargetHttpsProxyRequest{Project: c.p, TargetHttpsProxy: hp}); err != nil || g.GetCertificateMap() != mapURL {
		t.Errorf("after setCertificateMap: %v %v", g, err)
	}
	if _, err := https.SetCertificateMap(c.ctx, &computepb.SetCertificateMapTargetHttpsProxyRequest{Project: c.p, TargetHttpsProxy: hp,
		TargetHttpsProxiesSetCertificateMapRequestResource: &computepb.TargetHttpsProxiesSetCertificateMapRequest{
			CertificateMap: proto.String("//certificatemanager.googleapis.com/projects/" + c.p + "/locations/global/certificateMaps/" + c.n("none"))}}); c.code(err) != http.StatusNotFound {
		t.Errorf("a certificate map that does not exist: %v; want 404", err)
	}
	c.ok("targetHttpsProxies.setCertificateMap (cleared)")(https.SetCertificateMap(c.ctx, &computepb.SetCertificateMapTargetHttpsProxyRequest{Project: c.p, TargetHttpsProxy: hp,
		TargetHttpsProxiesSetCertificateMapRequestResource: &computepb.TargetHttpsProxiesSetCertificateMapRequest{}}))
	if g, err := https.Get(c.ctx, &computepb.GetTargetHttpsProxyRequest{Project: c.p, TargetHttpsProxy: hp}); err != nil || g.GetCertificateMap() != "" || len(g.GetSslCertificates()) != 15 {
		t.Errorf("after clearing the certificate map: %v %v", g, err)
	}

	// A regional target HTTPS proxy.
	rhp := c.n("rhttps")
	c.ok("regionTargetHttpsProxies.insert")(rhttps.Insert(c.ctx, &computepb.InsertRegionTargetHttpsProxyRequest{Project: c.p, Region: region,
		TargetHttpsProxyResource: &computepb.TargetHttpsProxy{Name: proto.String(rhp), UrlMap: proto.String(regional("urlMaps", rm1)),
			SslCertificates: []string{regional("sslCertificates", rcrt)}}}))
	later(t, func(ctx context.Context) (*computeapi.Operation, error) {
		return rhttps.Delete(ctx, &computepb.DeleteRegionTargetHttpsProxyRequest{Project: c.p, Region: region, TargetHttpsProxy: rhp})
	})
	if l := names(collect[*computepb.TargetHttpsProxy](t, "regionTargetHttpsProxies.list", rhttps.List(c.ctx, &computepb.ListRegionTargetHttpsProxiesRequest{Project: c.p, Region: region}))); !l[rhp] || l[hp] {
		t.Errorf("regionTargetHttpsProxies.list = %v", l)
	}
	if _, err := rhttps.SetSslCertificates(c.ctx, &computepb.SetSslCertificatesRegionTargetHttpsProxyRequest{Project: c.p, Region: region, TargetHttpsProxy: rhp,
		RegionTargetHttpsProxiesSetSslCertificatesRequestResource: &computepb.RegionTargetHttpsProxiesSetSslCertificatesRequest{SslCertificates: gcerts[:1]}}); c.code(err) != http.StatusBadRequest {
		t.Errorf("a regional proxy's global certificate: %v; want 400", err)
	}
	c.ok("regionTargetHttpsProxies.setSslCertificates")(rhttps.SetSslCertificates(c.ctx, &computepb.SetSslCertificatesRegionTargetHttpsProxyRequest{Project: c.p, Region: region, TargetHttpsProxy: rhp,
		RegionTargetHttpsProxiesSetSslCertificatesRequestResource: &computepb.RegionTargetHttpsProxiesSetSslCertificatesRequest{SslCertificates: []string{rcrt}}}))
	c.ok("regionTargetHttpsProxies.setUrlMap")(rhttps.SetUrlMap(c.ctx, &computepb.SetUrlMapRegionTargetHttpsProxyRequest{Project: c.p, Region: region, TargetHttpsProxy: rhp,
		UrlMapReferenceResource: &computepb.UrlMapReference{UrlMap: proto.String(regional("urlMaps", rm2))}}))
	rg, err := rhttps.Get(c.ctx, &computepb.GetRegionTargetHttpsProxyRequest{Project: c.p, Region: region, TargetHttpsProxy: rhp})
	if err != nil || !strings.HasSuffix(rg.GetUrlMap(), "/urlMaps/"+rm2) || len(rg.GetSslCertificates()) != 1 || !strings.HasSuffix(rg.GetSslCertificates()[0], "/regions/"+region+"/sslCertificates/"+rcrt) {
		t.Fatalf("after the regional setters: %v %v", rg, err)
	}
	c.ok("regionTargetHttpsProxies.patch")(rhttps.Patch(c.ctx, &computepb.PatchRegionTargetHttpsProxyRequest{Project: c.p, Region: region, TargetHttpsProxy: rhp,
		TargetHttpsProxyResource: &computepb.TargetHttpsProxy{SslPolicy: proto.String(regional("sslPolicies", rpol)), Fingerprint: rg.Fingerprint}}))
	if rg2, err := rhttps.Get(c.ctx, &computepb.GetRegionTargetHttpsProxyRequest{Project: c.p, Region: region, TargetHttpsProxy: rhp}); err != nil ||
		!strings.HasSuffix(rg2.GetSslPolicy(), "/sslPolicies/"+rpol) || !strings.HasSuffix(rg2.GetUrlMap(), "/urlMaps/"+rm2) {
		t.Errorf("after regionTargetHttpsProxies.patch: %v %v", rg2, err)
	}
	if _, err := rhttps.Patch(c.ctx, &computepb.PatchRegionTargetHttpsProxyRequest{Project: c.p, Region: region, TargetHttpsProxy: rhp,
		TargetHttpsProxyResource: &computepb.TargetHttpsProxy{SslPolicy: proto.String(global("sslPolicies", pol))}}); c.code(err) != http.StatusBadRequest {
		t.Errorf("a regional proxy's global SSL policy: %v; want 400", err)
	}
	hscopes := map[string]map[string]bool{}
	for _, pr := range collect[computeapi.TargetHttpsProxiesScopedListPair](t, "targetHttpsProxies.aggregatedList",
		https.AggregatedList(c.ctx, &computepb.AggregatedListTargetHttpsProxiesRequest{Project: c.p})) {
		hscopes[pr.Key] = names(pr.Value.GetTargetHttpsProxies())
	}
	if !hscopes["global"][hp] || !hscopes["regions/"+region][rhp] {
		t.Errorf("targetHttpsProxies.aggregatedList = %v", hscopes)
	}

	// A target SSL proxy.
	sp := c.n("ssl")
	c.ok("targetSslProxies.insert")(ssls.Insert(c.ctx, &computepb.InsertTargetSslProxyRequest{Project: c.p, TargetSslProxyResource: &computepb.TargetSslProxy{
		Name: proto.String(sp), Service: proto.String(sslA), SslCertificates: gcerts[:1]}}))
	later(t, func(ctx context.Context) (*computeapi.Operation, error) {
		return ssls.Delete(ctx, &computepb.DeleteTargetSslProxyRequest{Project: c.p, TargetSslProxy: sp})
	})
	if l := names(collect[*computepb.TargetSslProxy](t, "targetSslProxies.list", ssls.List(c.ctx, &computepb.ListTargetSslProxiesRequest{Project: c.p}))); !l[sp] {
		t.Errorf("targetSslProxies.list = %v", l)
	}
	c.ok("targetSslProxies.setBackendService")(ssls.SetBackendService(c.ctx, &computepb.SetBackendServiceTargetSslProxyRequest{Project: c.p, TargetSslProxy: sp,
		TargetSslProxiesSetBackendServiceRequestResource: &computepb.TargetSslProxiesSetBackendServiceRequest{Service: proto.String(sslB)}}))
	if _, err := ssls.SetBackendService(c.ctx, &computepb.SetBackendServiceTargetSslProxyRequest{Project: c.p, TargetSslProxy: sp,
		TargetSslProxiesSetBackendServiceRequestResource: &computepb.TargetSslProxiesSetBackendServiceRequest{Service: proto.String(web)}}); c.code(err) != http.StatusBadRequest {
		t.Errorf("an SSL proxy's HTTP backend service: %v; want 400", err)
	}
	c.ok("targetSslProxies.setSslCertificates")(ssls.SetSslCertificates(c.ctx, &computepb.SetSslCertificatesTargetSslProxyRequest{Project: c.p, TargetSslProxy: sp,
		TargetSslProxiesSetSslCertificatesRequestResource: &computepb.TargetSslProxiesSetSslCertificatesRequest{SslCertificates: gcerts[1:3]}}))
	if _, err := ssls.SetSslCertificates(c.ctx, &computepb.SetSslCertificatesTargetSslProxyRequest{Project: c.p, TargetSslProxy: sp,
		TargetSslProxiesSetSslCertificatesRequestResource: &computepb.TargetSslProxiesSetSslCertificatesRequest{SslCertificates: gcerts}}); c.code(err) != http.StatusBadRequest {
		t.Errorf("an SSL proxy's 16 certificates: %v; want 400", err)
	}
	c.ok("targetSslProxies.setSslPolicy")(ssls.SetSslPolicy(c.ctx, &computepb.SetSslPolicyTargetSslProxyRequest{Project: c.p, TargetSslProxy: sp,
		SslPolicyReferenceResource: &computepb.SslPolicyReference{SslPolicy: proto.String(global("sslPolicies", pol))}}))
	c.ok("targetSslProxies.setCertificateMap")(ssls.SetCertificateMap(c.ctx, &computepb.SetCertificateMapTargetSslProxyRequest{Project: c.p, TargetSslProxy: sp,
		TargetSslProxiesSetCertificateMapRequestResource: &computepb.TargetSslProxiesSetCertificateMapRequest{CertificateMap: proto.String(mapURL)}}))
	g, err := ssls.Get(c.ctx, &computepb.GetTargetSslProxyRequest{Project: c.p, TargetSslProxy: sp})
	if err != nil || !strings.HasSuffix(g.GetService(), "/backendServices/"+c.n("sslb")) || len(g.GetSslCertificates()) != 2 ||
		!strings.HasSuffix(g.GetSslPolicy(), "/sslPolicies/"+pol) || g.GetCertificateMap() != mapURL {
		t.Errorf("after the SSL proxy's setters: %v %v", g, err)
	}
	c.ok("targetSslProxies.setSslPolicy (cleared)")(ssls.SetSslPolicy(c.ctx, &computepb.SetSslPolicyTargetSslProxyRequest{Project: c.p, TargetSslProxy: sp,
		SslPolicyReferenceResource: &computepb.SslPolicyReference{}}))
	if g, err := ssls.Get(c.ctx, &computepb.GetTargetSslProxyRequest{Project: c.p, TargetSslProxy: sp}); err != nil || g.GetSslPolicy() != "" {
		t.Errorf("after clearing the SSL policy: %v %v", g, err)
	}
	tp, err = ssls.TestIamPermissions(c.ctx, &computepb.TestIamPermissionsTargetSslProxyRequest{Project: c.p, Resource: sp,
		TestPermissionsRequestResource: &computepb.TestPermissionsRequest{Permissions: []string{"compute.targetSslProxies.use"}}})
	testIam(t, "targetSslProxies", tp, err, "compute.targetSslProxies.use")

	// Target TCP proxies.
	tpx, rtpx := c.n("tcp"), c.n("rtcp")
	c.ok("targetTcpProxies.insert")(tcps.Insert(c.ctx, &computepb.InsertTargetTcpProxyRequest{Project: c.p, TargetTcpProxyResource: &computepb.TargetTcpProxy{
		Name: proto.String(tpx), Service: proto.String(tcpA)}}))
	later(t, func(ctx context.Context) (*computeapi.Operation, error) {
		return tcps.Delete(ctx, &computepb.DeleteTargetTcpProxyRequest{Project: c.p, TargetTcpProxy: tpx})
	})
	c.ok("regionTargetTcpProxies.insert")(rtcps.Insert(c.ctx, &computepb.InsertRegionTargetTcpProxyRequest{Project: c.p, Region: region,
		TargetTcpProxyResource: &computepb.TargetTcpProxy{Name: proto.String(rtpx), Service: proto.String(regional("backendServices", rtcp))}}))
	later(t, func(ctx context.Context) (*computeapi.Operation, error) {
		return rtcps.Delete(ctx, &computepb.DeleteRegionTargetTcpProxyRequest{Project: c.p, Region: region, TargetTcpProxy: rtpx})
	})
	if l := names(collect[*computepb.TargetTcpProxy](t, "targetTcpProxies.list", tcps.List(c.ctx, &computepb.ListTargetTcpProxiesRequest{Project: c.p}))); !l[tpx] || l[rtpx] {
		t.Errorf("targetTcpProxies.list = %v", l)
	}
	if l := names(collect[*computepb.TargetTcpProxy](t, "regionTargetTcpProxies.list", rtcps.List(c.ctx, &computepb.ListRegionTargetTcpProxiesRequest{Project: c.p, Region: region}))); !l[rtpx] || l[tpx] {
		t.Errorf("regionTargetTcpProxies.list = %v", l)
	}
	tscopes := map[string]map[string]bool{}
	for _, pr := range collect[computeapi.TargetTcpProxiesScopedListPair](t, "targetTcpProxies.aggregatedList",
		tcps.AggregatedList(c.ctx, &computepb.AggregatedListTargetTcpProxiesRequest{Project: c.p})) {
		tscopes[pr.Key] = names(pr.Value.GetTargetTcpProxies())
	}
	if !tscopes["global"][tpx] || !tscopes["regions/"+region][rtpx] {
		t.Errorf("targetTcpProxies.aggregatedList = %v", tscopes)
	}
	c.ok("targetTcpProxies.setBackendService")(tcps.SetBackendService(c.ctx, &computepb.SetBackendServiceTargetTcpProxyRequest{Project: c.p, TargetTcpProxy: tpx,
		TargetTcpProxiesSetBackendServiceRequestResource: &computepb.TargetTcpProxiesSetBackendServiceRequest{Service: proto.String(tcpB)}}))
	if _, err := tcps.SetBackendService(c.ctx, &computepb.SetBackendServiceTargetTcpProxyRequest{Project: c.p, TargetTcpProxy: tpx,
		TargetTcpProxiesSetBackendServiceRequestResource: &computepb.TargetTcpProxiesSetBackendServiceRequest{Service: proto.String(sslA)}}); c.code(err) != http.StatusBadRequest {
		t.Errorf("a TCP proxy's SSL backend service: %v; want 400", err)
	}
	c.ok("targetTcpProxies.setProxyHeader")(tcps.SetProxyHeader(c.ctx, &computepb.SetProxyHeaderTargetTcpProxyRequest{Project: c.p, TargetTcpProxy: tpx,
		TargetTcpProxiesSetProxyHeaderRequestResource: &computepb.TargetTcpProxiesSetProxyHeaderRequest{ProxyHeader: proto.String("PROXY_V1")}}))
	if _, err := tcps.SetProxyHeader(c.ctx, &computepb.SetProxyHeaderTargetTcpProxyRequest{Project: c.p, TargetTcpProxy: tpx,
		TargetTcpProxiesSetProxyHeaderRequestResource: &computepb.TargetTcpProxiesSetProxyHeaderRequest{ProxyHeader: proto.String("PROXY_V2")}}); c.code(err) != http.StatusBadRequest {
		t.Errorf("proxy header PROXY_V2: %v; want 400", err)
	}
	if g, err := tcps.Get(c.ctx, &computepb.GetTargetTcpProxyRequest{Project: c.p, TargetTcpProxy: tpx}); err != nil ||
		!strings.HasSuffix(g.GetService(), "/backendServices/"+c.n("tcpb")) || g.GetProxyHeader() != "PROXY_V1" {
		t.Errorf("after the TCP proxy's setters: %v %v", g, err)
	}
	tp, err = tcps.TestIamPermissions(c.ctx, &computepb.TestIamPermissionsTargetTcpProxyRequest{Project: c.p, Resource: tpx,
		TestPermissionsRequestResource: &computepb.TestPermissionsRequest{Permissions: []string{"compute.targetTcpProxies.get"}}})
	testIam(t, "targetTcpProxies", tp, err, "compute.targetTcpProxies.get")
	if _, err := tcps.TestIamPermissions(c.ctx, &computepb.TestIamPermissionsTargetTcpProxyRequest{Project: c.p, Resource: c.n("none"),
		TestPermissionsRequestResource: &computepb.TestPermissionsRequest{Permissions: []string{"compute.targetTcpProxies.get"}}}); c.code(err) != http.StatusNotFound {
		t.Errorf("testIamPermissions on a missing proxy: %v; want 404", err)
	}
}

// sortedKeys4 are a map's keys, sorted.
func sortedKeys4[V any](m map[string]V) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// covers: compute.backendServices.list, compute.backendServices.aggregatedList, compute.backendServices.listUsable, compute.backendServices.update, compute.backendServices.getIamPolicy, compute.backendServices.setIamPolicy, compute.backendServices.testIamPermissions, compute.backendServices.setEdgeSecurityPolicy, compute.backendBuckets.list, compute.backendBuckets.aggregatedList, compute.backendBuckets.listUsable, compute.backendBuckets.getIamPolicy, compute.backendBuckets.setIamPolicy, compute.backendBuckets.testIamPermissions, compute.backendBuckets.setEdgeSecurityPolicy, compute.regionBackendServices.list, compute.regionBackendServices.listUsable, compute.regionBackendServices.update, compute.regionBackendServices.getHealth, compute.regionBackendServices.getIamPolicy, compute.regionBackendServices.setIamPolicy, compute.regionBackendServices.testIamPermissions, compute.regionBackendServices.setSecurityPolicy, compute.securityPolicies.aggregatedList, compute.securityPolicies.patch, compute.regionSecurityPolicies.list, compute.regionSecurityPolicies.patch, compute.regionSecurityPolicies.setLabels, compute.networkEdgeSecurityServices.aggregatedList, compute.networkEndpointGroups.list, compute.networkEndpointGroups.testIamPermissions, compute.globalNetworkEndpointGroups.list, compute.regionNetworkEndpointGroups.list
//
// TestComputeBackendsAndSecurityPoliciesSurface2623 (#2623): backend
// services, backend buckets, network endpoint groups and Cloud Armor
// security policies, as their v1 references and
// armor/docs/network-edge-policies describe them. Backend services and
// buckets are listed, listed as usable, aggregated by scope, and updated
// (a replacement: what is not given returns to its default); their allow
// policies are set (a stale etag is 409) and read; testIamPermissions
// answers what was asked. An edge security policy (CLOUD_ARMOR_EDGE) is
// set on a backend service and a bucket and cleared (a backend policy
// there is 400). A regional backend service's getHealth reports a hybrid
// network endpoint group's endpoint (a group that is not its backend is
// 400); a regional EXTERNAL_MANAGED backend service takes a CLOUD_ARMOR
// policy, a regional EXTERNAL one (a passthrough Network Load Balancer's)
// a CLOUD_ARMOR_NETWORK policy and not a CLOUD_ARMOR one, an INTERNAL one
// none (#2623: the scheme was not checked on insert and patch, and
// network edge policies were refused). Security policies are patched,
// listed, aggregated and relabelled (a stale label fingerprint is 412; a
// ninth user-defined field is 400); network edge security services are
// aggregated; network endpoint groups of every scope are listed.
func TestComputeBackendsAndSecurityPoliciesSurface2623(t *testing.T) {
	h := New(t)
	c := newCS4(t, h, 3*time.Minute)
	const region, zone = "us-central1", "us-central1-a"
	bss, err := computeapi.NewBackendServicesRESTClient(c.ctx, c.opts...)
	if err != nil {
		t.Fatal(err)
	}
	rbss, _ := computeapi.NewRegionBackendServicesRESTClient(c.ctx, c.opts...)
	bbs, _ := computeapi.NewBackendBucketsRESTClient(c.ctx, c.opts...)
	sps, _ := computeapi.NewSecurityPoliciesRESTClient(c.ctx, c.opts...)
	rsps, _ := computeapi.NewRegionSecurityPoliciesRESTClient(c.ctx, c.opts...)
	ness, _ := computeapi.NewNetworkEdgeSecurityServicesRESTClient(c.ctx, c.opts...)
	negs, _ := computeapi.NewNetworkEndpointGroupsRESTClient(c.ctx, c.opts...)
	gnegs, _ := computeapi.NewGlobalNetworkEndpointGroupsRESTClient(c.ctx, c.opts...)
	rnegs, _ := computeapi.NewRegionNetworkEndpointGroupsRESTClient(c.ctx, c.opts...)
	rhcs, _ := computeapi.NewRegionHealthChecksRESTClient(c.ctx, c.opts...)
	for _, cl := range []interface{ Close() error }{bss, rbss, bbs, sps, rsps, ness, negs, gnegs, rnegs, rhcs} {
		t.Cleanup(func() { _ = cl.Close() })
	}
	regional := func(coll, name string) string {
		return "projects/" + c.p + "/regions/" + region + "/" + coll + "/" + name
	}

	// Security policies of each kind.
	pol := func(name, typ string, regionalPol bool) string {
		p := &computepb.SecurityPolicy{Name: proto.String(name), Type: proto.String(typ)}
		if regionalPol {
			c.ok("regionSecurityPolicies.insert " + name)(rsps.Insert(c.ctx, &computepb.InsertRegionSecurityPolicyRequest{Project: c.p, Region: region, SecurityPolicyResource: p}))
			later(t, func(ctx context.Context) (*computeapi.Operation, error) {
				return rsps.Delete(ctx, &computepb.DeleteRegionSecurityPolicyRequest{Project: c.p, Region: region, SecurityPolicy: name})
			})
			return regional("securityPolicies", name)
		}
		c.ok("securityPolicies.insert " + name)(sps.Insert(c.ctx, &computepb.InsertSecurityPolicyRequest{Project: c.p, SecurityPolicyResource: p}))
		later(t, func(ctx context.Context) (*computeapi.Operation, error) {
			return sps.Delete(ctx, &computepb.DeleteSecurityPolicyRequest{Project: c.p, SecurityPolicy: name})
		})
		return "projects/" + c.p + "/global/securityPolicies/" + name
	}
	armor, edge := pol(c.n("armor"), "CLOUD_ARMOR", false), pol(c.n("edge"), "CLOUD_ARMOR_EDGE", false)
	rarmor, rnet := pol(c.n("rarmor"), "CLOUD_ARMOR", true), pol(c.n("rnet"), "CLOUD_ARMOR_NETWORK", true)

	sp, err := sps.Get(c.ctx, &computepb.GetSecurityPolicyRequest{Project: c.p, SecurityPolicy: c.n("armor")})
	if err != nil {
		t.Fatal(err)
	}
	c.ok("securityPolicies.patch")(sps.Patch(c.ctx, &computepb.PatchSecurityPolicyRequest{Project: c.p, SecurityPolicy: c.n("armor"),
		SecurityPolicyResource: &computepb.SecurityPolicy{Description: proto.String("patched"), Fingerprint: sp.Fingerprint,
			AdaptiveProtectionConfig: &computepb.SecurityPolicyAdaptiveProtectionConfig{Layer7DdosDefenseConfig: &computepb.SecurityPolicyAdaptiveProtectionConfigLayer7DdosDefenseConfig{Enable: proto.Bool(true)}}}}))
	if sp2, err := sps.Get(c.ctx, &computepb.GetSecurityPolicyRequest{Project: c.p, SecurityPolicy: c.n("armor")}); err != nil || sp2.GetDescription() != "patched" ||
		!sp2.GetAdaptiveProtectionConfig().GetLayer7DdosDefenseConfig().GetEnable() || sp2.GetType() != "CLOUD_ARMOR" || len(sp2.GetRules()) == 0 {
		t.Errorf("after securityPolicies.patch: %v %v", sp2, err)
	}
	if _, err := sps.Patch(c.ctx, &computepb.PatchSecurityPolicyRequest{Project: c.p, SecurityPolicy: c.n("armor"),
		SecurityPolicyResource: &computepb.SecurityPolicy{Type: proto.String("CLOUD_ARMOR_EDGE")}}); c.code(err) != http.StatusBadRequest {
		t.Errorf("changing a policy's type: %v; want 400", err)
	}
	if _, err := sps.Patch(c.ctx, &computepb.PatchSecurityPolicyRequest{Project: c.p, SecurityPolicy: c.n("armor"),
		SecurityPolicyResource: &computepb.SecurityPolicy{Description: proto.String("x"), Fingerprint: sp.Fingerprint}}); c.code(err) != http.StatusPreconditionFailed {
		t.Errorf("securityPolicies.patch with a stale fingerprint: %v; want 412", err)
	}
	var udfs []*computepb.SecurityPolicyUserDefinedField
	for i := 0; i < 9; i++ {
		udfs = append(udfs, &computepb.SecurityPolicyUserDefinedField{Name: proto.String(fmt.Sprintf("f%d", i)), Base: proto.String("IPV4"),
			Offset: proto.Int32(int32(i)), Size: proto.Int32(1)})
	}
	rn, err := rsps.Get(c.ctx, &computepb.GetRegionSecurityPolicyRequest{Project: c.p, Region: region, SecurityPolicy: c.n("rnet")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rsps.Patch(c.ctx, &computepb.PatchRegionSecurityPolicyRequest{Project: c.p, Region: region, SecurityPolicy: c.n("rnet"),
		SecurityPolicyResource: &computepb.SecurityPolicy{UserDefinedFields: udfs}}); c.code(err) != http.StatusBadRequest {
		t.Errorf("nine user-defined fields: %v; want 400", err)
	}
	c.ok("regionSecurityPolicies.patch")(rsps.Patch(c.ctx, &computepb.PatchRegionSecurityPolicyRequest{Project: c.p, Region: region, SecurityPolicy: c.n("rnet"),
		SecurityPolicyResource: &computepb.SecurityPolicy{UserDefinedFields: udfs[:8], Description: proto.String("eight"), Fingerprint: rn.Fingerprint}}))
	rn2, err := rsps.Get(c.ctx, &computepb.GetRegionSecurityPolicyRequest{Project: c.p, Region: region, SecurityPolicy: c.n("rnet")})
	if err != nil || len(rn2.GetUserDefinedFields()) != 8 || rn2.GetDescription() != "eight" || rn2.GetType() != "CLOUD_ARMOR_NETWORK" {
		t.Fatalf("after regionSecurityPolicies.patch: %v %v", rn2, err)
	}
	if _, err := rsps.SetLabels(c.ctx, &computepb.SetLabelsRegionSecurityPolicyRequest{Project: c.p, Region: region, Resource: c.n("rnet"),
		RegionSetLabelsRequestResource: &computepb.RegionSetLabelsRequest{Labels: map[string]string{"env": "test"}, LabelFingerprint: proto.String("c3RhbGU=")}}); c.code(err) != http.StatusPreconditionFailed {
		t.Errorf("setLabels with a stale fingerprint: %v; want 412", err)
	}
	c.ok("regionSecurityPolicies.setLabels")(rsps.SetLabels(c.ctx, &computepb.SetLabelsRegionSecurityPolicyRequest{Project: c.p, Region: region, Resource: c.n("rnet"),
		RegionSetLabelsRequestResource: &computepb.RegionSetLabelsRequest{Labels: map[string]string{"env": "test"}, LabelFingerprint: rn2.LabelFingerprint}}))
	if rn3, err := rsps.Get(c.ctx, &computepb.GetRegionSecurityPolicyRequest{Project: c.p, Region: region, SecurityPolicy: c.n("rnet")}); err != nil ||
		rn3.GetLabels()["env"] != "test" || rn3.GetLabelFingerprint() == rn2.GetLabelFingerprint() {
		t.Errorf("after setLabels: %v %v", rn3, err)
	}
	if l := names(collect[*computepb.SecurityPolicy](t, "regionSecurityPolicies.list", rsps.List(c.ctx, &computepb.ListRegionSecurityPoliciesRequest{Project: c.p, Region: region}))); !l[c.n("rnet")] || !l[c.n("rarmor")] || l[c.n("armor")] {
		t.Errorf("regionSecurityPolicies.list = %v", l)
	}
	spScopes := map[string]map[string]bool{}
	for _, pr := range collect[computeapi.SecurityPoliciesScopedListPair](t, "securityPolicies.aggregatedList",
		sps.AggregatedList(c.ctx, &computepb.AggregatedListSecurityPoliciesRequest{Project: c.p})) {
		spScopes[pr.Key] = names(pr.Value.GetSecurityPolicies())
	}
	if !spScopes["global"][c.n("armor")] || !spScopes["global"][c.n("edge")] || !spScopes["regions/"+region][c.n("rnet")] {
		t.Errorf("securityPolicies.aggregatedList = %v", spScopes)
	}
	nes := c.n("nes")
	c.ok("networkEdgeSecurityServices.insert")(ness.Insert(c.ctx, &computepb.InsertNetworkEdgeSecurityServiceRequest{Project: c.p, Region: region,
		NetworkEdgeSecurityServiceResource: &computepb.NetworkEdgeSecurityService{Name: proto.String(nes), SecurityPolicy: proto.String(rnet)}}))
	later(t, func(ctx context.Context) (*computeapi.Operation, error) {
		return ness.Delete(ctx, &computepb.DeleteNetworkEdgeSecurityServiceRequest{Project: c.p, Region: region, NetworkEdgeSecurityService: nes})
	})
	nesScopes := map[string]map[string]bool{}
	for _, pr := range collect[computeapi.NetworkEdgeSecurityServicesScopedListPair](t, "networkEdgeSecurityServices.aggregatedList",
		ness.AggregatedList(c.ctx, &computepb.AggregatedListNetworkEdgeSecurityServicesRequest{Project: c.p})) {
		nesScopes[pr.Key] = names(pr.Value.GetNetworkEdgeSecurityServices())
	}
	if !nesScopes["regions/"+region][nes] {
		t.Errorf("networkEdgeSecurityServices.aggregatedList = %v", nesScopes)
	}

	// Global backend services.
	web := c.n("web")
	c.ok("backendServices.insert")(bss.Insert(c.ctx, &computepb.InsertBackendServiceRequest{Project: c.p, BackendServiceResource: &computepb.BackendService{
		Name: proto.String(web), LoadBalancingScheme: proto.String("EXTERNAL_MANAGED"), Protocol: proto.String("HTTPS"), TimeoutSec: proto.Int32(90),
		SessionAffinity: proto.String("CLIENT_IP"), Description: proto.String("first")}}))
	later(t, func(ctx context.Context) (*computeapi.Operation, error) {
		return bss.Delete(ctx, &computepb.DeleteBackendServiceRequest{Project: c.p, BackendService: web})
	})
	if l := names(collect[*computepb.BackendService](t, "backendServices.list", bss.List(c.ctx, &computepb.ListBackendServicesRequest{Project: c.p}))); !l[web] {
		t.Errorf("backendServices.list = %v", l)
	}
	if l := names(collect[*computepb.BackendService](t, "backendServices.listUsable", bss.ListUsable(c.ctx, &computepb.ListUsableBackendServicesRequest{Project: c.p}))); !l[web] {
		t.Errorf("backendServices.listUsable = %v", l)
	}
	bs, err := bss.Get(c.ctx, &computepb.GetBackendServiceRequest{Project: c.p, BackendService: web})
	if err != nil {
		t.Fatal(err)
	}
	c.ok("backendServices.update")(bss.Update(c.ctx, &computepb.UpdateBackendServiceRequest{Project: c.p, BackendService: web,
		BackendServiceResource: &computepb.BackendService{Name: proto.String(web), LoadBalancingScheme: proto.String("EXTERNAL_MANAGED"), Protocol: proto.String("HTTP"),
			Fingerprint: bs.Fingerprint}}))
	if bs2, err := bss.Get(c.ctx, &computepb.GetBackendServiceRequest{Project: c.p, BackendService: web}); err != nil || bs2.GetProtocol() != "HTTP" ||
		bs2.GetSessionAffinity() != "NONE" || bs2.GetDescription() != "" || bs2.GetTimeoutSec() != 30 {
		t.Errorf("after backendServices.update: %v %v", bs2, err)
	}
	if _, err := bss.Update(c.ctx, &computepb.UpdateBackendServiceRequest{Project: c.p, BackendService: web,
		BackendServiceResource: &computepb.BackendService{Name: proto.String(web), Protocol: proto.String("HTTP"), Fingerprint: bs.Fingerprint}}); c.code(err) != http.StatusPreconditionFailed {
		t.Errorf("backendServices.update with a stale fingerprint: %v; want 412", err)
	}
	if _, err := bss.Update(c.ctx, &computepb.UpdateBackendServiceRequest{Project: c.p, BackendService: web,
		BackendServiceResource: &computepb.BackendService{Name: proto.String(web), LoadBalancingScheme: proto.String("INTERNAL")}}); c.code(err) != http.StatusBadRequest {
		t.Errorf("a global INTERNAL backend service: %v; want 400", err)
	}
	c.ok("backendServices.setEdgeSecurityPolicy")(bss.SetEdgeSecurityPolicy(c.ctx, &computepb.SetEdgeSecurityPolicyBackendServiceRequest{Project: c.p, BackendService: web,
		SecurityPolicyReferenceResource: &computepb.SecurityPolicyReference{SecurityPolicy: proto.String(edge)}}))
	if bs3, err := bss.Get(c.ctx, &computepb.GetBackendServiceRequest{Project: c.p, BackendService: web}); err != nil || !strings.HasSuffix(bs3.GetEdgeSecurityPolicy(), "/securityPolicies/"+c.n("edge")) {
		t.Errorf("after setEdgeSecurityPolicy: %v %v", bs3, err)
	}
	if _, err := bss.SetEdgeSecurityPolicy(c.ctx, &computepb.SetEdgeSecurityPolicyBackendServiceRequest{Project: c.p, BackendService: web,
		SecurityPolicyReferenceResource: &computepb.SecurityPolicyReference{SecurityPolicy: proto.String(armor)}}); c.code(err) != http.StatusBadRequest {
		t.Errorf("a backend security policy as the edge policy: %v; want 400", err)
	}
	c.ok("backendServices.setEdgeSecurityPolicy (cleared)")(bss.SetEdgeSecurityPolicy(c.ctx, &computepb.SetEdgeSecurityPolicyBackendServiceRequest{Project: c.p, BackendService: web,
		SecurityPolicyReferenceResource: &computepb.SecurityPolicyReference{}}))
	if bs4, err := bss.Get(c.ctx, &computepb.GetBackendServiceRequest{Project: c.p, BackendService: web}); err != nil || bs4.GetEdgeSecurityPolicy() != "" {
		t.Errorf("after clearing the edge policy: %v %v", bs4, err)
	}
	pol0, err := bss.GetIamPolicy(c.ctx, &computepb.GetIamPolicyBackendServiceRequest{Project: c.p, Resource: web})
	if err != nil || len(pol0.GetBindings()) != 0 {
		t.Fatalf("backendServices.getIamPolicy: %v %v", pol0, err)
	}
	binding := []*computepb.Binding{{Role: proto.String("roles/compute.loadBalancerServiceUser"), Members: []string{"user:dev@example.com"}}}
	set, err := bss.SetIamPolicy(c.ctx, &computepb.SetIamPolicyBackendServiceRequest{Project: c.p, Resource: web,
		GlobalSetPolicyRequestResource: &computepb.GlobalSetPolicyRequest{Policy: &computepb.Policy{Bindings: binding, Etag: pol0.Etag}}})
	if err != nil || len(set.GetBindings()) != 1 || set.GetEtag() == pol0.GetEtag() {
		t.Fatalf("backendServices.setIamPolicy: %v %v", set, err)
	}
	if _, err := bss.SetIamPolicy(c.ctx, &computepb.SetIamPolicyBackendServiceRequest{Project: c.p, Resource: web,
		GlobalSetPolicyRequestResource: &computepb.GlobalSetPolicyRequest{Policy: &computepb.Policy{Bindings: binding, Etag: pol0.Etag}}}); c.code(err) != http.StatusConflict {
		t.Errorf("setIamPolicy with a stale etag: %v; want 409", err)
	}
	if got, err := bss.GetIamPolicy(c.ctx, &computepb.GetIamPolicyBackendServiceRequest{Project: c.p, Resource: web}); err != nil ||
		len(got.GetBindings()) != 1 || got.GetBindings()[0].GetMembers()[0] != "user:dev@example.com" {
		t.Errorf("getIamPolicy after set: %v %v", got, err)
	}
	tp, err := bss.TestIamPermissions(c.ctx, &computepb.TestIamPermissionsBackendServiceRequest{Project: c.p, Resource: web,
		TestPermissionsRequestResource: &computepb.TestPermissionsRequest{Permissions: []string{"compute.backendServices.use"}}})
	testIam(t, "backendServices", tp, err, "compute.backendServices.use")

	// Backend buckets.
	bucket := c.n("bkt")
	c.ok("backendBuckets.insert")(bbs.Insert(c.ctx, &computepb.InsertBackendBucketRequest{Project: c.p, BackendBucketResource: &computepb.BackendBucket{
		Name: proto.String(bucket), BucketName: proto.String(bucket)}}))
	later(t, func(ctx context.Context) (*computeapi.Operation, error) {
		return bbs.Delete(ctx, &computepb.DeleteBackendBucketRequest{Project: c.p, BackendBucket: bucket})
	})
	if l := names(collect[*computepb.BackendBucket](t, "backendBuckets.list", bbs.List(c.ctx, &computepb.ListBackendBucketsRequest{Project: c.p}))); !l[bucket] {
		t.Errorf("backendBuckets.list = %v", l)
	}
	if l := names(collect[*computepb.BackendBucket](t, "backendBuckets.listUsable", bbs.ListUsable(c.ctx, &computepb.ListUsableBackendBucketsRequest{Project: c.p}))); !l[bucket] {
		t.Errorf("backendBuckets.listUsable = %v", l)
	}
	bbScopes := map[string]map[string]bool{}
	for _, pr := range collect[computeapi.BackendBucketsScopedListPair](t, "backendBuckets.aggregatedList",
		bbs.AggregatedList(c.ctx, &computepb.AggregatedListBackendBucketsRequest{Project: c.p})) {
		bbScopes[pr.Key] = names(pr.Value.GetBackendBuckets())
	}
	if !bbScopes["global"][bucket] {
		t.Errorf("backendBuckets.aggregatedList = %v", bbScopes)
	}
	c.ok("backendBuckets.setEdgeSecurityPolicy")(bbs.SetEdgeSecurityPolicy(c.ctx, &computepb.SetEdgeSecurityPolicyBackendBucketRequest{Project: c.p, BackendBucket: bucket,
		SecurityPolicyReferenceResource: &computepb.SecurityPolicyReference{SecurityPolicy: proto.String(edge)}}))
	if bb, err := bbs.Get(c.ctx, &computepb.GetBackendBucketRequest{Project: c.p, BackendBucket: bucket}); err != nil || !strings.HasSuffix(bb.GetEdgeSecurityPolicy(), "/securityPolicies/"+c.n("edge")) {
		t.Errorf("after the bucket's setEdgeSecurityPolicy: %v %v", bb, err)
	}
	if _, err := bbs.SetEdgeSecurityPolicy(c.ctx, &computepb.SetEdgeSecurityPolicyBackendBucketRequest{Project: c.p, BackendBucket: bucket,
		SecurityPolicyReferenceResource: &computepb.SecurityPolicyReference{SecurityPolicy: proto.String(armor)}}); c.code(err) != http.StatusBadRequest {
		t.Errorf("a backend security policy on a bucket: %v; want 400", err)
	}
	c.ok("backendBuckets.setEdgeSecurityPolicy (cleared)")(bbs.SetEdgeSecurityPolicy(c.ctx, &computepb.SetEdgeSecurityPolicyBackendBucketRequest{Project: c.p, BackendBucket: bucket,
		SecurityPolicyReferenceResource: &computepb.SecurityPolicyReference{}}))
	bset, err := bbs.SetIamPolicy(c.ctx, &computepb.SetIamPolicyBackendBucketRequest{Project: c.p, Resource: bucket,
		GlobalSetPolicyRequestResource: &computepb.GlobalSetPolicyRequest{Bindings: binding}})
	if err != nil || len(bset.GetBindings()) != 1 {
		t.Fatalf("backendBuckets.setIamPolicy: %v %v", bset, err)
	}
	if got, err := bbs.GetIamPolicy(c.ctx, &computepb.GetIamPolicyBackendBucketRequest{Project: c.p, Resource: bucket}); err != nil ||
		len(got.GetBindings()) != 1 || got.GetEtag() != bset.GetEtag() {
		t.Errorf("backendBuckets.getIamPolicy: %v %v", got, err)
	}
	tp, err = bbs.TestIamPermissions(c.ctx, &computepb.TestIamPermissionsBackendBucketRequest{Project: c.p, Resource: bucket,
		TestPermissionsRequestResource: &computepb.TestPermissionsRequest{Permissions: []string{"compute.backendBuckets.use", "compute.backendBuckets.get"}}})
	testIam(t, "backendBuckets", tp, err, "compute.backendBuckets.use", "compute.backendBuckets.get")
	if _, err := bbs.GetIamPolicy(c.ctx, &computepb.GetIamPolicyBackendBucketRequest{Project: c.p, Resource: c.n("none")}); c.code(err) != http.StatusNotFound {
		t.Errorf("getIamPolicy of a missing bucket: %v; want 404", err)
	}

	// Network endpoint groups: a zonal hybrid one with an endpoint, a
	// global internet one and a regional serverless-free internet one.
	neg, gneg, rneg := c.n("hyb"), c.n("gneg"), c.n("rneg")
	c.ok("networkEndpointGroups.insert")(negs.Insert(c.ctx, &computepb.InsertNetworkEndpointGroupRequest{Project: c.p, Zone: zone,
		NetworkEndpointGroupResource: &computepb.NetworkEndpointGroup{Name: proto.String(neg), NetworkEndpointType: proto.String("NON_GCP_PRIVATE_IP_PORT"),
			Network: proto.String("global/networks/default"), DefaultPort: proto.Int32(80)}}))
	later(t, func(ctx context.Context) (*computeapi.Operation, error) {
		return negs.Delete(ctx, &computepb.DeleteNetworkEndpointGroupRequest{Project: c.p, Zone: zone, NetworkEndpointGroup: neg})
	})
	c.ok("networkEndpointGroups.attachNetworkEndpoints")(negs.AttachNetworkEndpoints(c.ctx, &computepb.AttachNetworkEndpointsNetworkEndpointGroupRequest{Project: c.p, Zone: zone,
		NetworkEndpointGroup: neg, NetworkEndpointGroupsAttachEndpointsRequestResource: &computepb.NetworkEndpointGroupsAttachEndpointsRequest{
			NetworkEndpoints: []*computepb.NetworkEndpoint{{IpAddress: proto.String("192.0.2.10"), Port: proto.Int32(80)}}}}))
	c.ok("globalNetworkEndpointGroups.insert")(gnegs.Insert(c.ctx, &computepb.InsertGlobalNetworkEndpointGroupRequest{Project: c.p,
		NetworkEndpointGroupResource: &computepb.NetworkEndpointGroup{Name: proto.String(gneg), NetworkEndpointType: proto.String("INTERNET_FQDN_PORT")}}))
	later(t, func(ctx context.Context) (*computeapi.Operation, error) {
		return gnegs.Delete(ctx, &computepb.DeleteGlobalNetworkEndpointGroupRequest{Project: c.p, NetworkEndpointGroup: gneg})
	})
	c.ok("regionNetworkEndpointGroups.insert")(rnegs.Insert(c.ctx, &computepb.InsertRegionNetworkEndpointGroupRequest{Project: c.p, Region: region,
		NetworkEndpointGroupResource: &computepb.NetworkEndpointGroup{Name: proto.String(rneg), NetworkEndpointType: proto.String("INTERNET_FQDN_PORT"),
			Network: proto.String("global/networks/default")}}))
	later(t, func(ctx context.Context) (*computeapi.Operation, error) {
		return rnegs.Delete(ctx, &computepb.DeleteRegionNetworkEndpointGroupRequest{Project: c.p, Region: region, NetworkEndpointGroup: rneg})
	})
	if l := names(collect[*computepb.NetworkEndpointGroup](t, "networkEndpointGroups.list", negs.List(c.ctx, &computepb.ListNetworkEndpointGroupsRequest{Project: c.p, Zone: zone}))); !l[neg] || l[gneg] || l[rneg] {
		t.Errorf("networkEndpointGroups.list = %v", l)
	}
	if l := names(collect[*computepb.NetworkEndpointGroup](t, "globalNetworkEndpointGroups.list", gnegs.List(c.ctx, &computepb.ListGlobalNetworkEndpointGroupsRequest{Project: c.p}))); !l[gneg] || l[neg] {
		t.Errorf("globalNetworkEndpointGroups.list = %v", l)
	}
	if l := names(collect[*computepb.NetworkEndpointGroup](t, "regionNetworkEndpointGroups.list", rnegs.List(c.ctx, &computepb.ListRegionNetworkEndpointGroupsRequest{Project: c.p, Region: region}))); !l[rneg] || l[neg] {
		t.Errorf("regionNetworkEndpointGroups.list = %v", l)
	}
	tp, err = negs.TestIamPermissions(c.ctx, &computepb.TestIamPermissionsNetworkEndpointGroupRequest{Project: c.p, Zone: zone, Resource: neg,
		TestPermissionsRequestResource: &computepb.TestPermissionsRequest{Permissions: []string{"compute.networkEndpointGroups.use"}}})
	testIam(t, "networkEndpointGroups", tp, err, "compute.networkEndpointGroups.use")

	// Regional backend services.
	rhc, rweb, rext, rint := c.n("rhc"), c.n("rweb"), c.n("rext"), c.n("rint")
	c.ok("regionHealthChecks.insert")(rhcs.Insert(c.ctx, &computepb.InsertRegionHealthCheckRequest{Project: c.p, Region: region,
		HealthCheckResource: &computepb.HealthCheck{Name: proto.String(rhc), Type: proto.String("TCP"), TcpHealthCheck: &computepb.TCPHealthCheck{Port: proto.Int32(80)}}}))
	later(t, func(ctx context.Context) (*computeapi.Operation, error) {
		return rhcs.Delete(ctx, &computepb.DeleteRegionHealthCheckRequest{Project: c.p, Region: region, HealthCheck: rhc})
	})
	negRel := "projects/" + c.p + "/zones/" + zone + "/networkEndpointGroups/" + neg
	for _, b := range []*computepb.BackendService{
		{Name: proto.String(rweb), LoadBalancingScheme: proto.String("EXTERNAL_MANAGED"), Protocol: proto.String("HTTP"), HealthChecks: []string{regional("healthChecks", rhc)},
			Backends: []*computepb.Backend{{Group: proto.String(negRel), BalancingMode: proto.String("RATE"), MaxRatePerEndpoint: proto.Float32(100)}}},
		{Name: proto.String(rext), LoadBalancingScheme: proto.String("EXTERNAL"), Protocol: proto.String("TCP")},
		{Name: proto.String(rint), LoadBalancingScheme: proto.String("INTERNAL"), Protocol: proto.String("TCP")},
	} {
		name := b.GetName()
		c.ok("regionBackendServices.insert " + name)(rbss.Insert(c.ctx, &computepb.InsertRegionBackendServiceRequest{Project: c.p, Region: region, BackendServiceResource: b}))
		later(t, func(ctx context.Context) (*computeapi.Operation, error) {
			return rbss.Delete(ctx, &computepb.DeleteRegionBackendServiceRequest{Project: c.p, Region: region, BackendService: name})
		})
	}
	if _, err := rbss.Insert(c.ctx, &computepb.InsertRegionBackendServiceRequest{Project: c.p, Region: region, BackendServiceResource: &computepb.BackendService{
		Name: proto.String(rint + "-x"), LoadBalancingScheme: proto.String("INTERNAL"), Protocol: proto.String("TCP"), SecurityPolicy: proto.String(rnet)}}); c.code(err) != http.StatusBadRequest {
		t.Errorf("an INTERNAL backend service made with a security policy: %v; want 400", err)
	}
	if l := names(collect[*computepb.BackendService](t, "regionBackendServices.list", rbss.List(c.ctx, &computepb.ListRegionBackendServicesRequest{Project: c.p, Region: region}))); !l[rweb] || !l[rext] || l[web] {
		t.Errorf("regionBackendServices.list = %v", l)
	}
	if l := names(collect[*computepb.BackendService](t, "regionBackendServices.listUsable", rbss.ListUsable(c.ctx, &computepb.ListUsableRegionBackendServicesRequest{Project: c.p, Region: region}))); !l[rweb] || !l[rint] {
		t.Errorf("regionBackendServices.listUsable = %v", l)
	}
	bsScopes := map[string]map[string]bool{}
	for _, pr := range collect[computeapi.BackendServicesScopedListPair](t, "backendServices.aggregatedList",
		bss.AggregatedList(c.ctx, &computepb.AggregatedListBackendServicesRequest{Project: c.p})) {
		bsScopes[pr.Key] = names(pr.Value.GetBackendServices())
	}
	if !bsScopes["global"][web] || !bsScopes["regions/"+region][rweb] || !bsScopes["regions/"+region][rext] {
		t.Errorf("backendServices.aggregatedList = %v", bsScopes)
	}
	health, err := rbss.GetHealth(c.ctx, &computepb.GetHealthRegionBackendServiceRequest{Project: c.p, Region: region, BackendService: rweb,
		ResourceGroupReferenceResource: &computepb.ResourceGroupReference{Group: proto.String(negRel)}})
	if err != nil || len(health.GetHealthStatus()) != 1 || health.GetHealthStatus()[0].GetIpAddress() != "192.0.2.10" || health.GetHealthStatus()[0].GetPort() != 80 ||
		(health.GetHealthStatus()[0].GetHealthState() != "HEALTHY" && health.GetHealthStatus()[0].GetHealthState() != "UNHEALTHY") {
		t.Errorf("regionBackendServices.getHealth: %v %v", health, err)
	}
	if _, err := rbss.GetHealth(c.ctx, &computepb.GetHealthRegionBackendServiceRequest{Project: c.p, Region: region, BackendService: rext,
		ResourceGroupReferenceResource: &computepb.ResourceGroupReference{Group: proto.String(negRel)}}); c.code(err) != http.StatusBadRequest {
		t.Errorf("getHealth of a group that is not a backend: %v; want 400", err)
	}
	c.ok("regionBackendServices.setSecurityPolicy (EXTERNAL_MANAGED)")(rbss.SetSecurityPolicy(c.ctx, &computepb.SetSecurityPolicyRegionBackendServiceRequest{Project: c.p, Region: region,
		BackendService: rweb, SecurityPolicyReferenceResource: &computepb.SecurityPolicyReference{SecurityPolicy: proto.String(rarmor)}}))
	c.ok("regionBackendServices.setSecurityPolicy (EXTERNAL)")(rbss.SetSecurityPolicy(c.ctx, &computepb.SetSecurityPolicyRegionBackendServiceRequest{Project: c.p, Region: region,
		BackendService: rext, SecurityPolicyReferenceResource: &computepb.SecurityPolicyReference{SecurityPolicy: proto.String(rnet)}}))
	for _, bad := range []struct{ what, bs, pol string }{
		{"a passthrough backend service's CLOUD_ARMOR policy", rext, rarmor},
		{"an application backend service's CLOUD_ARMOR_NETWORK policy", rweb, rnet},
		{"an INTERNAL backend service's policy", rint, rnet},
		{"a regional backend service's global policy", rweb, armor},
	} {
		if _, err := rbss.SetSecurityPolicy(c.ctx, &computepb.SetSecurityPolicyRegionBackendServiceRequest{Project: c.p, Region: region,
			BackendService: bad.bs, SecurityPolicyReferenceResource: &computepb.SecurityPolicyReference{SecurityPolicy: proto.String(bad.pol)}}); c.code(err) != http.StatusBadRequest {
			t.Errorf("%s: %v; want 400", bad.what, err)
		}
	}
	rw, err := rbss.Get(c.ctx, &computepb.GetRegionBackendServiceRequest{Project: c.p, Region: region, BackendService: rweb})
	if err != nil || !strings.HasSuffix(rw.GetSecurityPolicy(), "/securityPolicies/"+c.n("rarmor")) {
		t.Fatalf("after the regional setSecurityPolicy: %v %v", rw, err)
	}
	if re, err := rbss.Get(c.ctx, &computepb.GetRegionBackendServiceRequest{Project: c.p, Region: region, BackendService: rext}); err != nil ||
		!strings.HasSuffix(re.GetSecurityPolicy(), "/securityPolicies/"+c.n("rnet")) {
		t.Errorf("the passthrough backend service's network edge policy: %v %v", re, err)
	}
	c.ok("regionBackendServices.update")(rbss.Update(c.ctx, &computepb.UpdateRegionBackendServiceRequest{Project: c.p, Region: region, BackendService: rweb,
		BackendServiceResource: &computepb.BackendService{Name: proto.String(rweb), LoadBalancingScheme: proto.String("EXTERNAL_MANAGED"), Protocol: proto.String("HTTP"),
			HealthChecks: []string{regional("healthChecks", rhc)}, Fingerprint: rw.Fingerprint, Description: proto.String("no backends")}}))
	if rw2, err := rbss.Get(c.ctx, &computepb.GetRegionBackendServiceRequest{Project: c.p, Region: region, BackendService: rweb}); err != nil ||
		len(rw2.GetBackends()) != 0 || rw2.GetSecurityPolicy() != "" || rw2.GetDescription() != "no backends" {
		t.Errorf("after regionBackendServices.update: %v %v", rw2, err)
	}
	if _, err := rbss.Update(c.ctx, &computepb.UpdateRegionBackendServiceRequest{Project: c.p, Region: region, BackendService: rext,
		BackendServiceResource: &computepb.BackendService{Name: proto.String(rext), LoadBalancingScheme: proto.String("EXTERNAL"), Protocol: proto.String("HTTP")}}); c.code(err) != http.StatusBadRequest {
		t.Errorf("a passthrough backend service of protocol HTTP: %v; want 400", err)
	}
	rset, err := rbss.SetIamPolicy(c.ctx, &computepb.SetIamPolicyRegionBackendServiceRequest{Project: c.p, Region: region, Resource: rweb,
		RegionSetPolicyRequestResource: &computepb.RegionSetPolicyRequest{Policy: &computepb.Policy{Bindings: binding}}})
	if err != nil || len(rset.GetBindings()) != 1 {
		t.Fatalf("regionBackendServices.setIamPolicy: %v %v", rset, err)
	}
	if got, err := rbss.GetIamPolicy(c.ctx, &computepb.GetIamPolicyRegionBackendServiceRequest{Project: c.p, Region: region, Resource: rweb}); err != nil ||
		len(got.GetBindings()) != 1 || got.GetBindings()[0].GetRole() != "roles/compute.loadBalancerServiceUser" {
		t.Errorf("regionBackendServices.getIamPolicy: %v %v", got, err)
	}
	tp, err = rbss.TestIamPermissions(c.ctx, &computepb.TestIamPermissionsRegionBackendServiceRequest{Project: c.p, Region: region, Resource: rweb,
		TestPermissionsRequestResource: &computepb.TestPermissionsRequest{Permissions: []string{"compute.regionBackendServices.use"}}})
	testIam(t, "regionBackendServices", tp, err, "compute.regionBackendServices.use")
}

// covers: compute.networks.switchToCustomMode, compute.firewalls.update, compute.addresses.setLabels, compute.globalAddresses.setLabels, compute.globalAddresses.list, compute.globalOperations.list, compute.globalOperations.aggregatedList, compute.globalOperations.delete, compute.regionOperations.list, compute.regionOperations.delete, compute.zoneOperations.list, compute.zoneOperations.delete, compute.zones.get, compute.diskTypes.get, compute.diskTypes.list, compute.routers.updateNamedSet, compute.routers.getNamedSet, compute.routers.listNamedSets, compute.routers.patchNamedSet, compute.routers.deleteNamedSet
//
// TestComputeNetworksOperationsAndNamedSetsSurface2623 (#2623): the VPC
// methods the earlier tests left to unit tests, as the networks,
// firewalls, addresses, globalAddresses, *Operations, zones, diskTypes and
// routers v1 references describe them. An auto mode network switches to
// custom mode (once: a second switch is 400) and keeps its subnets; a
// firewall rule is replaced by update (what is not given returns to its
// default: priority 1000, INGRESS, source 0.0.0.0/0); regional and global
// addresses are relabelled under their labelFingerprint (a stale one is
// 412) and global addresses listed. Global, regional and zonal operations
// are listed (aggregated by scope) and deleted (404 after). zones.get
// names the zone's region and status UP (an unknown zone is 404); the disk
// types carry Google's sizes (pd-standard 10-65536 GB, 500 GB by default,
// pd-extreme 1000). A Cloud Router's named sets are created, read, listed,
// patched under their fingerprint and deleted, and one a route policy
// uses cannot be deleted.
func TestComputeNetworksOperationsAndNamedSetsSurface2623(t *testing.T) {
	h := New(t)
	c := newCS4(t, h, 4*time.Minute)
	const region, zone = "us-central1", "us-central1-a"
	nets, err := computeapi.NewNetworksRESTClient(c.ctx, c.opts...)
	if err != nil {
		t.Fatal(err)
	}
	subs, _ := computeapi.NewSubnetworksRESTClient(c.ctx, c.opts...)
	fws, _ := computeapi.NewFirewallsRESTClient(c.ctx, c.opts...)
	addrs, _ := computeapi.NewAddressesRESTClient(c.ctx, c.opts...)
	gaddrs, _ := computeapi.NewGlobalAddressesRESTClient(c.ctx, c.opts...)
	gops, _ := computeapi.NewGlobalOperationsRESTClient(c.ctx, c.opts...)
	rops, _ := computeapi.NewRegionOperationsRESTClient(c.ctx, c.opts...)
	zops, _ := computeapi.NewZoneOperationsRESTClient(c.ctx, c.opts...)
	zones, _ := computeapi.NewZonesRESTClient(c.ctx, c.opts...)
	dts, _ := computeapi.NewDiskTypesRESTClient(c.ctx, c.opts...)
	routers, _ := computeapi.NewRoutersRESTClient(c.ctx, c.opts...)
	negs, _ := computeapi.NewNetworkEndpointGroupsRESTClient(c.ctx, c.opts...)
	for _, cl := range []interface{ Close() error }{nets, subs, fws, addrs, gaddrs, gops, rops, zops, zones, dts, routers, negs} {
		t.Cleanup(func() { _ = cl.Close() })
	}

	// switchToCustomMode.
	auto := c.n("auto")
	c.ok("networks.insert (auto)")(nets.Insert(c.ctx, &computepb.InsertNetworkRequest{Project: c.p, NetworkResource: &computepb.Network{
		Name: proto.String(auto), AutoCreateSubnetworks: proto.Bool(true)}}))
	t.Cleanup(func() {
		ctx := context.Background()
		it := subs.AggregatedList(ctx, &computepb.AggregatedListSubnetworksRequest{Project: c.p})
		for {
			pr, err := it.Next()
			if err != nil {
				break
			}
			for _, s := range pr.Value.GetSubnetworks() {
				if strings.HasSuffix(s.GetNetwork(), "/networks/"+auto) {
					r := s.GetRegion()[strings.LastIndex(s.GetRegion(), "/")+1:]
					if op, err := subs.Delete(ctx, &computepb.DeleteSubnetworkRequest{Project: c.p, Region: r, Subnetwork: s.GetName()}); err == nil {
						_ = op.Wait(ctx)
					}
				}
			}
		}
		if op, err := nets.Delete(ctx, &computepb.DeleteNetworkRequest{Project: c.p, Network: auto}); err == nil {
			_ = op.Wait(ctx)
		}
	})
	before, err := nets.Get(c.ctx, &computepb.GetNetworkRequest{Project: c.p, Network: auto})
	if err != nil || !before.GetAutoCreateSubnetworks() {
		t.Fatalf("the auto mode network: %v %v", before, err)
	}
	c.ok("networks.switchToCustomMode")(nets.SwitchToCustomMode(c.ctx, &computepb.SwitchToCustomModeNetworkRequest{Project: c.p, Network: auto}))
	after, err := nets.Get(c.ctx, &computepb.GetNetworkRequest{Project: c.p, Network: auto})
	if err != nil || after.GetAutoCreateSubnetworks() || len(after.GetSubnetworks()) != len(before.GetSubnetworks()) {
		t.Errorf("after switchToCustomMode: auto %v, %d subnets (was %d), %v", after.GetAutoCreateSubnetworks(), len(after.GetSubnetworks()), len(before.GetSubnetworks()), err)
	}
	if _, err := nets.SwitchToCustomMode(c.ctx, &computepb.SwitchToCustomModeNetworkRequest{Project: c.p, Network: auto}); c.code(err) != http.StatusBadRequest {
		t.Errorf("switching a custom mode network: %v; want 400", err)
	}
	if _, err := nets.SwitchToCustomMode(c.ctx, &computepb.SwitchToCustomModeNetworkRequest{Project: c.p, Network: c.n("none")}); c.code(err) != http.StatusNotFound {
		t.Errorf("switching a missing network: %v; want 404", err)
	}

	// firewalls.update.
	fw := c.n("fw")
	c.ok("firewalls.insert")(fws.Insert(c.ctx, &computepb.InsertFirewallRequest{Project: c.p, FirewallResource: &computepb.Firewall{
		Name: proto.String(fw), Network: proto.String("global/networks/default"), Priority: proto.Int32(10), SourceRanges: []string{"10.0.0.0/8"},
		Description: proto.String("first"), Allowed: []*computepb.Allowed{{IPProtocol: proto.String("tcp"), Ports: []string{"22"}}}}}))
	later(t, func(ctx context.Context) (*computeapi.Operation, error) {
		return fws.Delete(ctx, &computepb.DeleteFirewallRequest{Project: c.p, Firewall: fw})
	})
	c.ok("firewalls.update")(fws.Update(c.ctx, &computepb.UpdateFirewallRequest{Project: c.p, Firewall: fw, FirewallResource: &computepb.Firewall{
		Name: proto.String(fw), Network: proto.String("global/networks/default"), Denied: []*computepb.Denied{{IPProtocol: proto.String("udp"), Ports: []string{"53"}}}}}))
	f, err := fws.Get(c.ctx, &computepb.GetFirewallRequest{Project: c.p, Firewall: fw})
	if err != nil || len(f.GetAllowed()) != 0 || len(f.GetDenied()) != 1 || f.GetPriority() != 1000 || f.GetDirection() != "INGRESS" ||
		strings.Join(f.GetSourceRanges(), ",") != "0.0.0.0/0" || f.GetDescription() != "" {
		t.Errorf("after firewalls.update: %v %v", f, err)
	}
	if _, err := fws.Update(c.ctx, &computepb.UpdateFirewallRequest{Project: c.p, Firewall: fw, FirewallResource: &computepb.Firewall{
		Name: proto.String(fw), Network: proto.String("global/networks/default"), Allowed: []*computepb.Allowed{{IPProtocol: proto.String("tcp"), Ports: []string{"70000"}}}}}); c.code(err) != http.StatusBadRequest {
		t.Errorf("an update to port 70000: %v; want 400", err)
	}
	if _, err := fws.Update(c.ctx, &computepb.UpdateFirewallRequest{Project: c.p, Firewall: c.n("none"), FirewallResource: &computepb.Firewall{
		Name: proto.String(c.n("none")), Network: proto.String("global/networks/default"), Allowed: []*computepb.Allowed{{IPProtocol: proto.String("tcp")}}}}); c.code(err) != http.StatusNotFound {
		t.Errorf("updating a missing rule: %v; want 404", err)
	}

	// Labels on addresses; globalAddresses.list.
	ra, ga := c.n("ra"), c.n("ga")
	c.ok("addresses.insert")(addrs.Insert(c.ctx, &computepb.InsertAddressRequest{Project: c.p, Region: region, AddressResource: &computepb.Address{Name: proto.String(ra)}}))
	later(t, func(ctx context.Context) (*computeapi.Operation, error) {
		return addrs.Delete(ctx, &computepb.DeleteAddressRequest{Project: c.p, Region: region, Address: ra})
	})
	c.ok("globalAddresses.insert")(gaddrs.Insert(c.ctx, &computepb.InsertGlobalAddressRequest{Project: c.p, AddressResource: &computepb.Address{Name: proto.String(ga)}}))
	later(t, func(ctx context.Context) (*computeapi.Operation, error) {
		return gaddrs.Delete(ctx, &computepb.DeleteGlobalAddressRequest{Project: c.p, Address: ga})
	})
	rAddr, err := addrs.Get(c.ctx, &computepb.GetAddressRequest{Project: c.p, Region: region, Address: ra})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := addrs.SetLabels(c.ctx, &computepb.SetLabelsAddressRequest{Project: c.p, Region: region, Resource: ra,
		RegionSetLabelsRequestResource: &computepb.RegionSetLabelsRequest{Labels: map[string]string{"env": "dev"}, LabelFingerprint: proto.String("c3RhbGU=")}}); c.code(err) != http.StatusPreconditionFailed {
		t.Errorf("addresses.setLabels with a stale fingerprint: %v; want 412", err)
	}
	c.ok("addresses.setLabels")(addrs.SetLabels(c.ctx, &computepb.SetLabelsAddressRequest{Project: c.p, Region: region, Resource: ra,
		RegionSetLabelsRequestResource: &computepb.RegionSetLabelsRequest{Labels: map[string]string{"env": "dev"}, LabelFingerprint: rAddr.LabelFingerprint}}))
	if a, err := addrs.Get(c.ctx, &computepb.GetAddressRequest{Project: c.p, Region: region, Address: ra}); err != nil || a.GetLabels()["env"] != "dev" || a.GetLabelFingerprint() == rAddr.GetLabelFingerprint() {
		t.Errorf("after addresses.setLabels: %v %v", a, err)
	}
	gAddr, err := gaddrs.Get(c.ctx, &computepb.GetGlobalAddressRequest{Project: c.p, Address: ga})
	if err != nil {
		t.Fatal(err)
	}
	c.ok("globalAddresses.setLabels")(gaddrs.SetLabels(c.ctx, &computepb.SetLabelsGlobalAddressRequest{Project: c.p, Resource: ga,
		GlobalSetLabelsRequestResource: &computepb.GlobalSetLabelsRequest{Labels: map[string]string{"tier": "web"}, LabelFingerprint: gAddr.LabelFingerprint}}))
	if _, err := gaddrs.SetLabels(c.ctx, &computepb.SetLabelsGlobalAddressRequest{Project: c.p, Resource: ga,
		GlobalSetLabelsRequestResource: &computepb.GlobalSetLabelsRequest{Labels: map[string]string{"tier": "db"}, LabelFingerprint: gAddr.LabelFingerprint}}); c.code(err) != http.StatusPreconditionFailed {
		t.Errorf("globalAddresses.setLabels with the old fingerprint: %v; want 412", err)
	}
	gl := collect[*computepb.Address](t, "globalAddresses.list", gaddrs.List(c.ctx, &computepb.ListGlobalAddressesRequest{Project: c.p, Filter: proto.String("name = " + ga)}))
	if len(gl) != 1 || gl[0].GetLabels()["tier"] != "web" {
		t.Errorf("globalAddresses.list filtered: %v", gl)
	}
	if l := names(collect[*computepb.Address](t, "globalAddresses.list", gaddrs.List(c.ctx, &computepb.ListGlobalAddressesRequest{Project: c.p}))); !l[ga] || l[ra] {
		t.Errorf("globalAddresses.list = %v", l)
	}

	// Operations of each scope; a zonal network endpoint group makes a
	// zonal one.
	neg := c.n("neg")
	c.ok("networkEndpointGroups.insert")(negs.Insert(c.ctx, &computepb.InsertNetworkEndpointGroupRequest{Project: c.p, Zone: zone,
		NetworkEndpointGroupResource: &computepb.NetworkEndpointGroup{Name: proto.String(neg), NetworkEndpointType: proto.String("NON_GCP_PRIVATE_IP_PORT"),
			Network: proto.String("global/networks/default"), DefaultPort: proto.Int32(80)}}))
	later(t, func(ctx context.Context) (*computeapi.Operation, error) {
		return negs.Delete(ctx, &computepb.DeleteNetworkEndpointGroupRequest{Project: c.p, Zone: zone, NetworkEndpointGroup: neg})
	})
	opOn := func(l []*computepb.Operation, target string) *computepb.Operation {
		for _, o := range l {
			if strings.HasSuffix(o.GetTargetLink(), "/"+target) {
				return o
			}
		}
		return nil
	}
	gl2 := collect[*computepb.Operation](t, "globalOperations.list", gops.List(c.ctx, &computepb.ListGlobalOperationsRequest{Project: c.p}))
	gop := opOn(gl2, ga)
	if gop == nil || gop.GetStatus() != computepb.Operation_DONE {
		t.Fatalf("globalOperations.list has no DONE operation on %s", ga)
	}
	rl := collect[*computepb.Operation](t, "regionOperations.list", rops.List(c.ctx, &computepb.ListRegionOperationsRequest{Project: c.p, Region: region}))
	rop := opOn(rl, ra)
	if rop == nil || !strings.HasSuffix(rop.GetRegion(), "/regions/"+region) {
		t.Fatalf("regionOperations.list has no operation on %s", ra)
	}
	zl := collect[*computepb.Operation](t, "zoneOperations.list", zops.List(c.ctx, &computepb.ListZoneOperationsRequest{Project: c.p, Zone: zone}))
	zop := opOn(zl, neg)
	if zop == nil || !strings.HasSuffix(zop.GetZone(), "/zones/"+zone) {
		t.Fatalf("zoneOperations.list has no operation on %s", neg)
	}
	agg := map[string]int{}
	for _, pr := range collect[computeapi.OperationsScopedListPair](t, "globalOperations.aggregatedList",
		gops.AggregatedList(c.ctx, &computepb.AggregatedListGlobalOperationsRequest{Project: c.p})) {
		agg[pr.Key] = len(pr.Value.GetOperations())
	}
	if agg["global"] == 0 || agg["regions/"+region] == 0 || agg["zones/"+zone] == 0 {
		t.Errorf("globalOperations.aggregatedList = %v; want global, regions/%s and zones/%s", agg, region, zone)
	}
	if _, err := gops.Delete(c.ctx, &computepb.DeleteGlobalOperationRequest{Project: c.p, Operation: gop.GetName()}); err != nil {
		t.Errorf("globalOperations.delete: %v", err)
	}
	if _, err := gops.Get(c.ctx, &computepb.GetGlobalOperationRequest{Project: c.p, Operation: gop.GetName()}); c.code(err) != http.StatusNotFound {
		t.Errorf("a deleted global operation: %v; want 404", err)
	}
	if _, err := rops.Delete(c.ctx, &computepb.DeleteRegionOperationRequest{Project: c.p, Region: region, Operation: rop.GetName()}); err != nil {
		t.Errorf("regionOperations.delete: %v", err)
	}
	if _, err := rops.Get(c.ctx, &computepb.GetRegionOperationRequest{Project: c.p, Region: region, Operation: rop.GetName()}); c.code(err) != http.StatusNotFound {
		t.Errorf("a deleted regional operation: %v; want 404", err)
	}
	if _, err := zops.Delete(c.ctx, &computepb.DeleteZoneOperationRequest{Project: c.p, Zone: zone, Operation: zop.GetName()}); err != nil {
		t.Errorf("zoneOperations.delete: %v", err)
	}
	if _, err := zops.Delete(c.ctx, &computepb.DeleteZoneOperationRequest{Project: c.p, Zone: zone, Operation: zop.GetName()}); c.code(err) != http.StatusNotFound {
		t.Errorf("deleting a zonal operation twice: %v; want 404", err)
	}

	// zones.get and the disk types.
	z, err := zones.Get(c.ctx, &computepb.GetZoneRequest{Project: c.p, Zone: zone})
	if err != nil || z.GetName() != zone || !strings.HasSuffix(z.GetRegion(), "/regions/"+region) || z.GetStatus() != "UP" {
		t.Errorf("zones.get: %v %v", z, err)
	}
	if _, err := zones.Get(c.ctx, &computepb.GetZoneRequest{Project: c.p, Zone: "us-central1-z"}); c.code(err) != http.StatusNotFound {
		t.Errorf("an unknown zone: %v; want 404", err)
	}
	dl := collect[*computepb.DiskType](t, "diskTypes.list", dts.List(c.ctx, &computepb.ListDiskTypesRequest{Project: c.p, Zone: zone}))
	if l := names(dl); !l["pd-standard"] || !l["pd-balanced"] || !l["pd-ssd"] {
		t.Errorf("diskTypes.list = %v", l)
	}
	for name, want := range map[string][2]string{"pd-standard": {"10GB-65536GB", "500"}, "pd-balanced": {"10GB-65536GB", "100"}, "pd-extreme": {"500GB-65536GB", "1000"}} {
		d, err := dts.Get(c.ctx, &computepb.GetDiskTypeRequest{Project: c.p, Zone: zone, DiskType: name})
		if err != nil || d.GetValidDiskSize() != want[0] || fmt.Sprint(d.GetDefaultDiskSizeGb()) != want[1] || !strings.HasSuffix(d.GetZone(), "/zones/"+zone) {
			t.Errorf("diskTypes.get %s: %v %v; want %v", name, d, err, want)
		}
	}
	if _, err := dts.Get(c.ctx, &computepb.GetDiskTypeRequest{Project: c.p, Zone: zone, DiskType: "pd-imaginary"}); c.code(err) != http.StatusNotFound {
		t.Errorf("an unknown disk type: %v; want 404", err)
	}

	// A Cloud Router's named sets.
	rt := c.n("rt")
	c.ok("routers.insert")(routers.Insert(c.ctx, &computepb.InsertRouterRequest{Project: c.p, Region: region, RouterResource: &computepb.Router{
		Name: proto.String(rt), Network: proto.String("global/networks/default"), Bgp: &computepb.RouterBgp{Asn: proto.Uint32(64514)}}}))
	later(t, func(ctx context.Context) (*computeapi.Operation, error) {
		return routers.Delete(ctx, &computepb.DeleteRouterRequest{Project: c.p, Region: region, Router: rt})
	})
	set := &computepb.NamedSet{Name: proto.String("pfx"), Type: proto.String("NAMED_SET_TYPE_PREFIX"),
		Elements: []*computepb.Expr{{Expression: proto.String("prefix('10.0.0.0/8').orLonger()")}}}
	c.ok("routers.updateNamedSet")(routers.UpdateNamedSet(c.ctx, &computepb.UpdateNamedSetRouterRequest{Project: c.p, Region: region, Router: rt, NamedSetResource: set}))
	if _, err := routers.UpdateNamedSet(c.ctx, &computepb.UpdateNamedSetRouterRequest{Project: c.p, Region: region, Router: rt,
		NamedSetResource: &computepb.NamedSet{Name: proto.String("bad"), Type: proto.String("NAMED_SET_TYPE_ASPATH")}}); c.code(err) != http.StatusBadRequest {
		t.Errorf("a named set of an unknown type: %v; want 400", err)
	}
	g, err := routers.GetNamedSet(c.ctx, &computepb.GetNamedSetRouterRequest{Project: c.p, Region: region, Router: rt, NamedSet: proto.String("pfx")})
	if err != nil || g.GetResource().GetType() != "NAMED_SET_TYPE_PREFIX" || len(g.GetResource().GetElements()) != 1 {
		t.Fatalf("routers.getNamedSet: %v %v", g, err)
	}
	if _, err := routers.PatchNamedSet(c.ctx, &computepb.PatchNamedSetRouterRequest{Project: c.p, Region: region, Router: rt,
		NamedSetResource: &computepb.NamedSet{Name: proto.String("pfx"), Description: proto.String("x"), Fingerprint: proto.String("c3RhbGU=")}}); c.code(err) != http.StatusPreconditionFailed {
		t.Errorf("patchNamedSet with a stale fingerprint: %v; want 412", err)
	}
	c.ok("routers.patchNamedSet")(routers.PatchNamedSet(c.ctx, &computepb.PatchNamedSetRouterRequest{Project: c.p, Region: region, Router: rt,
		NamedSetResource: &computepb.NamedSet{Name: proto.String("pfx"), Description: proto.String("internal ranges")}}))
	ls := collect[*computepb.NamedSet](t, "routers.listNamedSets", routers.ListNamedSets(c.ctx, &computepb.ListNamedSetsRoutersRequest{Project: c.p, Region: region, Router: rt}))
	if len(ls) != 1 || ls[0].GetDescription() != "internal ranges" || len(ls[0].GetElements()) != 1 {
		t.Errorf("routers.listNamedSets = %v", ls)
	}
	c.ok("routers.updateRoutePolicy")(routers.UpdateRoutePolicy(c.ctx, &computepb.UpdateRoutePolicyRouterRequest{Project: c.p, Region: region, Router: rt,
		RoutePolicyResource: &computepb.RoutePolicy{Name: proto.String("uses-pfx"), Type: proto.String("ROUTE_POLICY_TYPE_IMPORT"),
			Terms: []*computepb.RoutePolicyPolicyTerm{{Priority: proto.Int32(1), Match: &computepb.Expr{Expression: proto.String("destination.inAnyRange(prefixSets('pfx'))")},
				Actions: []*computepb.Expr{{Expression: proto.String("accept()")}}}}}}))
	if _, err := routers.DeleteNamedSet(c.ctx, &computepb.DeleteNamedSetRouterRequest{Project: c.p, Region: region, Router: rt, NamedSet: proto.String("pfx")}); c.code(err) != http.StatusBadRequest {
		t.Errorf("deleting a named set a route policy uses: %v; want 400", err)
	}
	c.ok("routers.deleteRoutePolicy")(routers.DeleteRoutePolicy(c.ctx, &computepb.DeleteRoutePolicyRouterRequest{Project: c.p, Region: region, Router: rt, Policy: proto.String("uses-pfx")}))
	c.ok("routers.deleteNamedSet")(routers.DeleteNamedSet(c.ctx, &computepb.DeleteNamedSetRouterRequest{Project: c.p, Region: region, Router: rt, NamedSet: proto.String("pfx")}))
	if _, err := routers.GetNamedSet(c.ctx, &computepb.GetNamedSetRouterRequest{Project: c.p, Region: region, Router: rt, NamedSet: proto.String("pfx")}); c.code(err) != http.StatusNotFound {
		t.Errorf("a deleted named set: %v; want 404", err)
	}
}
