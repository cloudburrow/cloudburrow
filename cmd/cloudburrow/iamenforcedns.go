package main

import (
	"context"
	"net/http"

	"github.com/cloudburrow/cloudburrow/internal/iameval"
	"github.com/cloudburrow/cloudburrow/internal/iampolicy"
	"github.com/cloudburrow/cloudburrow/internal/service/dns"
)

// useDNSEnforcement checks Cloud DNS's methods (#2350, round 3) with
// --iam-enforcement=on: each with its permission on the project or the
// managed zone (iameval.DNSJSON), a change and a record set's write with
// the second permission it needs (iameval.DNSExtra), and
// managedZones.testIamPermissions answered with what the caller holds.
// A managed zone's own allow policy applies beside the project's.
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
		checked := e.HTTPPaths(iameval.DNS, iameval.DNSJSON, e.HTTPPaths(iameval.DNS, iameval.DNSExtra, next))
		var h http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// A v2 managed zone IAM method (gcloud beta's) is checked as
			// its v1 path is.
			if v1, ok := dns.V1Path(r.URL.Path); ok {
				r = r.Clone(r.Context())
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
