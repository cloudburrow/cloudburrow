//go:build compat

package compat

import (
	"context"
	"fmt"
	"testing"
	"time"

	networksecurity "cloud.google.com/go/networksecurity/apiv1"
	"cloud.google.com/go/networksecurity/apiv1/networksecuritypb"
)

// covers: google.cloud.networksecurity.v1.NetworkSecurity/CreateAuthzPolicy, google.cloud.networksecurity.v1.NetworkSecurity/GetAuthzPolicy, google.cloud.networksecurity.v1.NetworkSecurity/UpdateAuthzPolicy, google.cloud.networksecurity.v1.NetworkSecurity/DeleteAuthzPolicy
//
// TestTerraformNetworkSecurityAuthzPolicy (#1578): a
// google_network_security_authz_policy on the forwarding rule of a
// regional internal Application Load Balancer, which the module makes as
// the provider's own sample does (network, backend and proxy-only subnets,
// health check, backend service, URL map, target HTTP proxy, address,
// forwarding rule), through network_security_custom_endpoint. The
// official networksecurity/apiv1 REST client reads the policy with its
// target, action and rules; the plan is clean; its description, labels,
// action and rules change in place; it is imported again and reads back
// what apply wrote; destroy removes it.
func TestTerraformNetworkSecurityAuthzPolicy(t *testing.T) {
	h := New(t)
	opts := computeOpts(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	t.Cleanup(cancel)
	ns, err := networksecurity.NewRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ns.Close() })
	m := newTFModule(t)
	id := tfID("tfaz-", 20)
	region := "us-west1"
	module := func(desc, action, header string) string {
		return fmt.Sprintf(`
resource "google_compute_network" "n" {
  name                    = "%[1]s-net"
  auto_create_subnetworks = false
}

resource "google_compute_subnetwork" "s" {
  name          = "%[1]s-sub"
  region        = %[2]q
  ip_cidr_range = "10.1.2.0/24"
  network       = google_compute_network.n.id
}

resource "google_compute_subnetwork" "proxy" {
  name          = "%[1]s-proxy"
  region        = %[2]q
  ip_cidr_range = "10.129.0.0/23"
  purpose       = "REGIONAL_MANAGED_PROXY"
  role          = "ACTIVE"
  network       = google_compute_network.n.id
}

resource "google_compute_region_health_check" "h" {
  name   = "%[1]s-hc"
  region = %[2]q
  http_health_check {
    port_specification = "USE_SERVING_PORT"
  }
}

resource "google_compute_region_backend_service" "b" {
  name                  = "%[1]s-bs"
  region                = %[2]q
  load_balancing_scheme = "INTERNAL_MANAGED"
  health_checks         = [google_compute_region_health_check.h.id]
}

resource "google_compute_region_url_map" "u" {
  name            = "%[1]s-um"
  region          = %[2]q
  default_service = google_compute_region_backend_service.b.id
}

resource "google_compute_region_target_http_proxy" "p" {
  name    = "%[1]s-tp"
  region  = %[2]q
  url_map = google_compute_region_url_map.u.id
}

resource "google_compute_address" "a" {
  name         = "%[1]s-ip"
  region       = %[2]q
  subnetwork   = google_compute_subnetwork.s.id
  address_type = "INTERNAL"
  purpose      = "GCE_ENDPOINT"
}

resource "google_compute_forwarding_rule" "f" {
  name                  = "%[1]s-fr"
  region                = %[2]q
  load_balancing_scheme = "INTERNAL_MANAGED"
  network               = google_compute_network.n.id
  subnetwork            = google_compute_subnetwork.s.id
  ip_protocol           = "TCP"
  port_range            = "80"
  target                = google_compute_region_target_http_proxy.p.id
  ip_address            = google_compute_address.a.id
  depends_on            = [google_compute_subnetwork.proxy]
}

resource "google_network_security_authz_policy" "z" {
  name        = "%[1]s-policy"
  location    = %[2]q
  description = %[3]q
  labels      = { team = %[5]q }
  target {
    load_balancing_scheme = "INTERNAL_MANAGED"
    resources             = [google_compute_forwarding_rule.f.self_link]
  }
  action = %[4]q
  http_rules {
    from {
      not_sources {
        ip_blocks {
          prefix = "10.1.5.0"
          length = 24
        }
      }
    }
    to {
      operations {
        methods = ["GET", "POST"]
        header_set {
          headers {
            name = %[5]q
            value {
              exact       = "test-value"
              ignore_case = true
            }
          }
        }
      }
    }
  }
}
`, id, region, desc, action, header)
	}
	name := fmt.Sprintf("projects/%s/locations/%s/authzPolicies/%s-policy", m.project, region, id)
	read := func(desc string, action networksecuritypb.AuthzPolicy_AuthzAction, header string) {
		t.Helper()
		p, err := ns.GetAuthzPolicy(ctx, &networksecuritypb.GetAuthzPolicyRequest{Name: name})
		if err != nil {
			t.Fatalf("GetAuthzPolicy: %v", err)
		}
		rules := p.GetHttpRules()
		if p.GetDescription() != desc || p.GetAction() != action || p.GetLabels()["team"] != header ||
			p.GetTarget().GetLoadBalancingScheme() != networksecuritypb.AuthzPolicy_INTERNAL_MANAGED || len(p.GetTarget().GetResources()) != 1 ||
			len(rules) != 1 || len(rules[0].GetTo().GetOperations()) != 1 ||
			rules[0].GetTo().GetOperations()[0].GetHeaderSet().GetHeaders()[0].GetName() != header ||
			rules[0].GetFrom().GetNotSources()[0].GetIpBlocks()[0].GetPrefix() != "10.1.5.0" {
			t.Errorf("GetAuthzPolicy = %v; want %q %v %q", p, desc, action, header)
		}
	}
	m.write(module("made by Terraform", "DENY", "x-burrow"))
	m.must("init", "-input=false", "-no-color")
	m.apply()
	read("made by Terraform", networksecuritypb.AuthzPolicy_DENY, "x-burrow")
	m.planClean()
	m.write(module("changed by Terraform", "ALLOW", "x-warren"))
	if out := m.must("apply", "-auto-approve", "-input=false", "-no-color"); !tfInPlaceOnly(out) {
		t.Errorf("the update was not in place:\n%s", lastLines(out, 40))
	}
	read("changed by Terraform", networksecuritypb.AuthzPolicy_ALLOW, "x-warren")
	m.planClean()
	// The provider's acceptance test's ignored attributes
	// (resource_network_security_authz_policy_generated_test.go, 8.12.0).
	m.importVerify("google_network_security_authz_policy.z", name, "labels", "location", "terraform_labels")
	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	_, err = ns.GetAuthzPolicy(ctx, &networksecuritypb.GetAuthzPolicyRequest{Name: name})
	tfNotFound(t, "GetAuthzPolicy", err)
}
