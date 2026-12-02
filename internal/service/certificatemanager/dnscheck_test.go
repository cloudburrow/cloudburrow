package certificatemanager

import (
	"context"
	"strings"
	"sync"
	"testing"

	cmpb "cloud.google.com/go/certificatemanager/apiv1/certificatemanagerpb"
)

// TestDNSAuthorizationWaitsForTheCNAME (#2350, round 4): a certificate
// with DNS authorization stays PROVISIONING, its attempts FAILED with
// CONFIG and CNAME_MISMATCH, until its CNAME is in DNS with the expected
// target; then it is issued.
func TestDNSAuthorizationWaitsForTheCNAME(t *testing.T) {
	ctx := context.Background()
	s, err := New(Options{})
	if err != nil {
		t.Fatal(err)
	}
	s.UseIssuer(&localCA{})
	var mu sync.Mutex
	records := map[string]string{}
	s.UseDNS(func(name string) (string, bool) {
		mu.Lock()
		defer mu.Unlock()
		v, ok := records[name]
		return v, ok
	})
	op, err := s.CreateDnsAuthorization(ctx, &cmpb.CreateDnsAuthorizationRequest{Parent: g, DnsAuthorizationId: "ex",
		DnsAuthorization: &cmpb.DnsAuthorization{Domain: "example.com"}})
	wait(t, op, err)
	a, _ := s.GetDnsAuthorization(ctx, &cmpb.GetDnsAuthorizationRequest{Name: g + "/dnsAuthorizations/ex"})
	rr := a.GetDnsResourceRecord()
	op, err = s.CreateCertificate(ctx, &cmpb.CreateCertificateRequest{Parent: g, CertificateId: "wild",
		Certificate: &cmpb.Certificate{Type: &cmpb.Certificate_Managed{Managed: &cmpb.Certificate_ManagedCertificate{
			Domains: []string{"*.example.com", "example.com"}, DnsAuthorizations: []string{a.GetName()}}}}})
	wait(t, op, err)
	get := func() *cmpb.Certificate {
		c, err := s.GetCertificate(ctx, &cmpb.GetCertificateRequest{Name: g + "/certificates/wild"})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	pending := func(what, details string) {
		t.Helper()
		c := get()
		mg := c.GetManaged()
		if mg.GetState() != cmpb.Certificate_ManagedCertificate_PROVISIONING || c.GetPemCertificate() != "" ||
			mg.GetProvisioningIssue().GetReason() != cmpb.Certificate_ManagedCertificate_ProvisioningIssue_AUTHORIZATION_ISSUE {
			t.Fatalf("%s: %v", what, c)
		}
		for _, at := range mg.GetAuthorizationAttemptInfo() {
			if at.GetState() != cmpb.Certificate_ManagedCertificate_AuthorizationAttemptInfo_FAILED ||
				at.GetFailureReason() != cmpb.Certificate_ManagedCertificate_AuthorizationAttemptInfo_CONFIG ||
				!strings.HasPrefix(at.GetDetails(), "CNAME_MISMATCH") || !strings.Contains(at.GetDetails(), details) {
				t.Errorf("%s: attempt %v", what, at)
			}
		}
	}
	pending("no record", "has no CNAME record")
	mu.Lock()
	records[rr.GetName()] = "other.example.net."
	mu.Unlock()
	s.CheckDNSAuthorizations()
	pending("a wrong target", "other.example.net.")
	mu.Lock()
	records[rr.GetName()] = strings.ToUpper(rr.GetData())
	mu.Unlock()
	s.CheckDNSAuthorizations()
	c := get()
	if c.GetManaged().GetState() != cmpb.Certificate_ManagedCertificate_ACTIVE || c.GetPemCertificate() == "" || c.GetManaged().GetProvisioningIssue() != nil {
		t.Fatalf("with the CNAME: %v", c)
	}
	for _, at := range c.GetManaged().GetAuthorizationAttemptInfo() {
		if at.GetState() != cmpb.Certificate_ManagedCertificate_AuthorizationAttemptInfo_AUTHORIZED || at.GetDetails() != "" {
			t.Errorf("authorized attempt: %v", at)
		}
	}
}
