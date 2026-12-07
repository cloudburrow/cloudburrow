package dns

import (
	"encoding/json"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"

	dnsv1 "google.golang.org/api/dns/v1"
	"google.golang.org/api/googleapi"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// TestMethodStatusesMatchTheRegistry: every method of the official
// client is in MethodStatuses, as tools/coverage/registry.json classifies
// it.
func TestMethodStatusesMatchTheRegistry(t *testing.T) {
	st := MethodStatuses()
	b, err := os.ReadFile("../../../tools/coverage/registry.json")
	if err != nil {
		t.Fatal(err)
	}
	var reg map[string]string
	if err := json.Unmarshal(b, &reg); err != nil {
		t.Fatal(err)
	}
	var client []string
	var walk func(prefix string, t reflect.Type)
	walk = func(prefix string, typ reflect.Type) {
		for i := 0; i < typ.NumField(); i++ {
			f := typ.Field(i)
			if !f.IsExported() || f.Type.Kind() != reflect.Pointer || !strings.HasSuffix(f.Type.Elem().Name(), "Service") {
				continue
			}
			p := prefix + "." + strings.ToLower(f.Name[:1]) + f.Name[1:]
			for j := 0; j < f.Type.NumMethod(); j++ {
				n := f.Type.Method(j).Name
				client = append(client, p+"."+strings.ToLower(n[:1])+n[1:])
			}
			walk(p, f.Type.Elem())
		}
	}
	walk("dns", reflect.TypeOf(dnsv1.Service{}))
	sort.Strings(client)
	if len(client) != len(st) {
		t.Errorf("the client has %d methods, MethodStatuses %d", len(client), len(st))
	}
	for _, id := range client {
		served, ok := st[id]
		if !ok {
			t.Errorf("%s is not in MethodStatuses", id)
			continue
		}
		want := map[bool]string{true: "implemented", false: "unimplemented"}[served]
		if reg[id] != want {
			t.Errorf("%s: registry.json says %q, MethodStatuses %q", id, reg[id], want)
		}
	}
}

// TestEveryUnservedMethodIs501, through the official client.
func TestEveryUnservedMethodIs501(t *testing.T) {
	_, svc := newTestServer(t, "")
	mustZone(t, svc, &dnsv1.ManagedZone{Name: "z", DnsName: "example.com.", Description: ""})
	const loc = "projects/p1/locations/global"
	calls := map[string]func() error{
		"dns.dnsKeys.get":    func() error { _, err := svc.DnsKeys.Get(project, "z", "1").Do(); return err },
		"dns.dnsKeys.list":   func() error { _, err := svc.DnsKeys.List(project, "z").Do(); return err },
		"dns.locations.get":  func() error { _, err := svc.Locations.Get(loc).Do(); return err },
		"dns.locations.list": func() error { _, err := svc.Locations.List("projects/p1").Do(); return err },
		"dns.managedZones.getIamPolicy": func() error {
			_, err := svc.ManagedZones.GetIamPolicy("projects/p1/managedZones/z", &dnsv1.GoogleIamV1GetIamPolicyRequest{}).Do()
			return err
		},
		"dns.managedZones.setIamPolicy": func() error {
			_, err := svc.ManagedZones.SetIamPolicy("projects/p1/managedZones/z", &dnsv1.GoogleIamV1SetIamPolicyRequest{}).Do()
			return err
		},
		"dns.managedZones.testIamPermissions": func() error {
			_, err := svc.ManagedZones.TestIamPermissions("projects/p1/managedZones/z", &dnsv1.GoogleIamV1TestIamPermissionsRequest{}).Do()
			return err
		},
		"dns.operations.cancel": func() error {
			_, err := svc.Operations.Cancel(loc + "/operations/o").Do()
			return err
		},
		"dns.operations.delete": func() error { _, err := svc.Operations.Delete(loc + "/operations/o").Do(); return err },
		"dns.operations.get":    func() error { _, err := svc.Operations.Get(loc + "/operations/o").Do(); return err },
		"dns.operations.list":   func() error { _, err := svc.Operations.List(loc).Do(); return err },
		"dns.outboundEndpoints.create": func() error {
			_, err := svc.OutboundEndpoints.Create(loc, &dnsv1.OutboundEndpoint{}).Do()
			return err
		},
		"dns.outboundEndpoints.delete": func() error { _, err := svc.OutboundEndpoints.Delete(loc + "/outboundEndpoints/e").Do(); return err },
		"dns.outboundEndpoints.get":    func() error { _, err := svc.OutboundEndpoints.Get(loc + "/outboundEndpoints/e").Do(); return err },
		"dns.outboundEndpoints.list":   func() error { _, err := svc.OutboundEndpoints.List(loc).Do(); return err },
		"dns.outboundEndpoints.patch": func() error {
			_, err := svc.OutboundEndpoints.Patch(loc+"/outboundEndpoints/e", &dnsv1.OutboundEndpoint{}).Do()
			return err
		},
		"dns.policies.create": func() error { _, err := svc.Policies.Create(project, &dnsv1.Policy{Name: "x"}).Do(); return err },
		"dns.policies.delete": func() error { return svc.Policies.Delete(project, "x").Do() },
		"dns.policies.get":    func() error { _, err := svc.Policies.Get(project, "x").Do(); return err },
		"dns.policies.list":   func() error { _, err := svc.Policies.List(project).Do(); return err },
		"dns.policies.patch":  func() error { _, err := svc.Policies.Patch(project, "x", &dnsv1.Policy{}).Do(); return err },
		"dns.policies.update": func() error { _, err := svc.Policies.Update(project, "x", &dnsv1.Policy{}).Do(); return err },
		"dns.responsePolicies.create": func() error {
			_, err := svc.ResponsePolicies.Create(project, &dnsv1.ResponsePolicy{ResponsePolicyName: "x"}).Do()
			return err
		},
		"dns.responsePolicies.delete": func() error { return svc.ResponsePolicies.Delete(project, "x").Do() },
		"dns.responsePolicies.get":    func() error { _, err := svc.ResponsePolicies.Get(project, "x").Do(); return err },
		"dns.responsePolicies.list":   func() error { _, err := svc.ResponsePolicies.List(project).Do(); return err },
		"dns.responsePolicies.patch": func() error {
			_, err := svc.ResponsePolicies.Patch(project, "x", &dnsv1.ResponsePolicy{}).Do()
			return err
		},
		"dns.responsePolicies.update": func() error {
			_, err := svc.ResponsePolicies.Update(project, "x", &dnsv1.ResponsePolicy{}).Do()
			return err
		},
		"dns.responsePolicyRules.create": func() error {
			_, err := svc.ResponsePolicyRules.Create(project, "x", &dnsv1.ResponsePolicyRule{RuleName: "r"}).Do()
			return err
		},
		"dns.responsePolicyRules.delete": func() error { return svc.ResponsePolicyRules.Delete(project, "x", "r").Do() },
		"dns.responsePolicyRules.get":    func() error { _, err := svc.ResponsePolicyRules.Get(project, "x", "r").Do(); return err },
		"dns.responsePolicyRules.list":   func() error { _, err := svc.ResponsePolicyRules.List(project, "x").Do(); return err },
		"dns.responsePolicyRules.patch": func() error {
			_, err := svc.ResponsePolicyRules.Patch(project, "x", "r", &dnsv1.ResponsePolicyRule{}).Do()
			return err
		},
		"dns.responsePolicyRules.update": func() error {
			_, err := svc.ResponsePolicyRules.Update(project, "x", "r", &dnsv1.ResponsePolicyRule{}).Do()
			return err
		},
	}
	for id, served := range MethodStatuses() {
		if served {
			continue
		}
		call, ok := calls[id]
		if !ok {
			t.Errorf("%s: no call", id)
			continue
		}
		var ge *googleapi.Error
		err := call()
		if e, ok := err.(*googleapi.Error); ok {
			ge = e
		}
		if ge == nil || ge.Code != 501 {
			t.Errorf("%s: %v; want 501", id, err)
		} else if !apierror.NamesMethod(ge.Message, id) {
			t.Errorf("%s answers 501 with %q, which does not name the method (#2623)", id, ge.Message)
		}
	}
}
