package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/cloudburrow/cloudburrow/internal/iameval"
	"github.com/cloudburrow/cloudburrow/internal/iampolicy"
	"github.com/cloudburrow/cloudburrow/internal/service/dns"
)

// useDNSEnforcement checks Cloud DNS's methods (#2350, round 3) with
// --iam-enforcement=on: each with its permission on the project or the
// managed zone (iameval.DNSJSON), a change and a record set's write with
// the second permission it needs (iameval.DNSExtra), and
// managedZones.testIamPermissions answered with what the caller holds.
// A managed zone's own allow policy applies beside the project's. Round 5
// adds the bind permissions a zone's, server policy's or response
// policy's networks, clusters, peering target and Service Directory
// namespace ask of the caller, each on its own project (dns.BindChecks).
func useDNSEnforcement(e *iameval.Enforcer, c *computeService) {
	api := func() *dns.Server {
		if c.cloudDNS == nil {
			return nil
		}
		return c.cloudDNS.api
	}
	e.Policies[iameval.DNS.Name] = func(_ context.Context, resource string) *iampolicy.Stored {
		if a := api(); a != nil {
			return a.Policy(resource)
		}
		return nil
	}
	e.Resources[iameval.DNS.Name] = func(_ context.Context, project string) []iameval.ChildResource {
		a := api()
		if a == nil {
			return nil
		}
		var out []iameval.ChildResource
		for _, n := range a.PolicyResourceNames(project) {
			out = append(out, iameval.ChildResource{Name: n})
		}
		return out
	}
	prev := c.wrapJSON
	c.wrapJSON = func(next http.Handler) http.Handler {
		// The handler itself gets the path as it was sent: a zonal
		// service's (round 7) is served under its location.
		restored := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if orig, ok := r.Context().Value(dnsV2PathKey{}).(*url.URL); ok {
				r = r.Clone(r.Context())
				r.URL.Path, r.URL.RawPath = orig.Path, orig.RawPath
			}
			next.ServeHTTP(w, r)
		})
		checked := e.HTTPPaths(iameval.DNS, iameval.DNSJSON, dnsBindChecks(e, api, e.HTTPPaths(iameval.DNS, iameval.DNSExtra, restored)))
		var h http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// A v2 path below a location (gcloud's --location, gcloud
			// beta's managed zone IAM methods) is checked as its v1 path
			// is.
			if v1, ok := dns.V1Path(r.URL.Path); ok {
				orig := *r.URL
				r = r.Clone(context.WithValue(r.Context(), dnsV2PathKey{}, &orig))
				r.URL.Path, r.URL.RawPath = v1, ""
			}
			if m := iameval.DNSIAMTest.FindStringSubmatch(r.URL.Path); m != nil && r.Method == http.MethodPost && e.On != nil && e.On() {
				e.TestPermissionsJSON(w, r, iameval.DNS, m[1], next)
				return
			}
			checked.ServeHTTP(w, r)
		})
		if prev != nil {
			h = prev(h)
		}
		return h
	}
}

// dnsBindChecks checks a call's bind permissions (dns.BindChecks) after
// its method's own: a Service Directory permission with the namespace's
// own policy, a Cloud DNS one on the network's or cluster's project. A
// denial is Cloud DNS's.
func dnsBindChecks(e *iameval.Enforcer, api func() *dns.Server, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a := api()
		if e.On == nil || !e.On() || a == nil || r.Body == nil ||
			(r.Method != http.MethodPost && r.Method != http.MethodPatch && r.Method != http.MethodPut) {
			next.ServeHTTP(w, r)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		bearer := iameval.Bearer(r.Header.Get("Authorization"))
		for _, c := range a.BindChecks(r.Method, r.URL.Path, body) {
			svc := iameval.DNS
			if strings.HasPrefix(c.Permission, "servicedirectory.") {
				svc = iameval.ServiceDirectory
			}
			if err := e.Authorize(r.Context(), svc, bearer, c.Permission, c.Resource); err != nil {
				if status.Code(err) == codes.PermissionDenied {
					err = iameval.DNS.Deny(c.Permission, c.Resource)
				}
				iameval.WriteJSONStatus(w, err)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// dnsV2PathKey holds a v2 request's own URL while its v1 path is checked.
type dnsV2PathKey struct{}
