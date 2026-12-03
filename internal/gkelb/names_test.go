package gkelb

import "testing"

// The L4 names match ingress-gce's own expectations
// (pkg/utils/namer/l4_namer_test.go, TestL4Namer, read 2026-12-02), for
// the kube-system UID its tests use.
func TestL4NamesMatchIngressGCE(t *testing.T) {
	n := NewL4Namer("kubesystem-uid1")
	long1 := "012345678901234567890123456789012345678901234567890123456789abc"
	long2 := "012345678901234567890123456789012345678901234567890123456789pqr"
	for _, c := range []struct {
		ns, name, proto                             string
		fr, backend, deny, hcFw, hcFwShared, hcShrd string
	}{
		{"namespace", "name", "TCP",
			"k8s2-tcp-7kpbhpki-namespace-name-956p2p7x", "k8s2-7kpbhpki-namespace-name-956p2p7x",
			"k8s2-7kpbhpki-namespace-name-956p2p7x-deny", "k8s2-7kpbhpki-namespace-name-956p2p7x-fw",
			"k8s2-7kpbhpki-l4-shared-hc-fw", "k8s2-7kpbhpki-l4-shared-hc"},
		{long1, long2, "UDP",
			"k8s2-udp-7kpbhpki-012345678901234567-01234567890123456-hwm400mg",
			"k8s2-7kpbhpki-01234567890123456789-0123456789012345678-hwm400mg",
			"k8s2-7kpbhpki-01234567890123456-01234567890123456-hwm400mg-deny",
			"k8s2-7kpbhpki-01234567890123456789-0123456789012345678-hwm40-fw",
			"k8s2-7kpbhpki-l4-shared-hc-fw", "k8s2-7kpbhpki-l4-shared-hc"},
	} {
		if got := n.ForwardingRule(c.ns, c.name, c.proto); got != c.fr {
			t.Errorf("ForwardingRule = %s, want %s", got, c.fr)
		}
		if got := n.Backend(c.ns, c.name); got != c.backend {
			t.Errorf("Backend = %s, want %s", got, c.backend)
		}
		if got := n.HealthCheck(c.ns, c.name, false); got != c.backend {
			t.Errorf("HealthCheck(local) = %s, want %s", got, c.backend)
		}
		if got := n.FirewallDeny(c.ns, c.name); got != c.deny {
			t.Errorf("FirewallDeny = %s, want %s", got, c.deny)
		}
		if got := n.HealthCheckFirewall(c.ns, c.name, false); got != c.hcFw {
			t.Errorf("HealthCheckFirewall = %s, want %s", got, c.hcFw)
		}
		if got := n.HealthCheckFirewall(c.ns, c.name, true); got != c.hcFwShared {
			t.Errorf("HealthCheckFirewall(shared) = %s, want %s", got, c.hcFwShared)
		}
		if got := n.HealthCheck(c.ns, c.name, true); got != c.hcShrd {
			t.Errorf("HealthCheck(shared) = %s, want %s", got, c.hcShrd)
		}
	}
}

// cloud-provider-gcp's names: DefaultLoadBalancerName ("a" and the UID
// without dashes, 32 characters) and its derived names.
func TestLegacyNames(t *testing.T) {
	lb := LegacyName("6c1f0a3e-2b44-4f6e-9d1a-0b2c3d4e5f60")
	if lb != "a6c1f0a3e2b444f6e9d1a0b2c3d4e5f6" {
		t.Fatalf("LegacyName = %s", lb)
	}
	for got, want := range map[string]string{
		LegacyFirewall(lb):                                               "k8s-fw-" + lb,
		LegacyFirewallDeny(lb):                                           "k8s-fw-" + lb + "-deny",
		LegacyNodesHealthCheck("0123abcd4567ef89"):                       "k8s-0123abcd4567ef89-node",
		LegacyExternalHealthCheckFirewall("0123abcd4567ef89", lb, true):  "k8s-0123abcd4567ef89-node-http-hc",
		LegacyExternalHealthCheckFirewall("0123abcd4567ef89", lb, false): "k8s-" + lb + "-http-hc",
		LegacyInternalHealthCheckFirewall("0123abcd4567ef89", lb, true):  "k8s-0123abcd4567ef89-node-hc",
		LegacyInternalHealthCheckFirewall("0123abcd4567ef89", lb, false): lb + "-hc",
		LegacyInstanceGroup("0123abcd4567ef89"):                          "k8s-ig--0123abcd4567ef89",
	} {
		if got != want {
			t.Errorf("got %s, want %s", got, want)
		}
	}
}
