package certificatemanager

import (
	"fmt"
	"strings"

	cmpb "cloud.google.com/go/certificatemanager/apiv1/certificatemanagerpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// A Google-managed certificate with DNS authorization is issued once its
// domains' CNAME records are in DNS (#2350, round 4): "add the CNAME
// record to your DNS configuration in the DNS zone of the target domain",
// as the only record of its name (certificate-manager/docs/dns-
// authorizations, read 2026-12-02). No public DNS is reached from here,
// so the record is looked up in this instance's Cloud DNS public zones
// (dns.Server.PublicCNAME). Until it is there the certificate stays
// PROVISIONING, each domain's authorization attempt FAILED with
// failureReason CONFIG ("Your DNS or load balancer has a configuration
// issue for this domain") and the details CNAME_MISMATCH ("the value of
// the expected CNAME record doesn't match the value of the resolved
// CNAME record", certificate-manager/docs/troubleshooting, read
// 2026-12-02), and the certificate's provisioningIssue AUTHORIZATION_ISSUE;
// it is checked again every few seconds (CheckDNSAuthorizations), where
// Google retries for up to an hour before FAILED. UNVERIFIED
// (re-read 2026-12-02: those two pages): the details' text past CNAME_MISMATCH, an
// absent record reported as CNAME_MISMATCH too, and the provisioningIssue.

// DNSLookup is the CNAME of name in DNS (lowercase, with its trailing
// dot), found false when it has none.
type DNSLookup func(name string) (target string, found bool)

// UseDNS sets where DNS authorizations' CNAME records are looked up. With
// none, a certificate with DNS authorization is issued at once.
func (s *Server) UseDNS(f DNSLookup) {
	s.mu.Lock()
	s.dns = f
	s.mu.Unlock()
}

// dnsAuthorizedLocked is whether every domain of mg has its DNS
// authorization's CNAME, recording each domain's attempt; changed is
// whether an attempt's state or details changed.
func (s *Server) dnsAuthorizedLocked(mg *cmpb.Certificate_ManagedCertificate) (ok, changed bool) {
	if s.dns == nil || len(mg.GetDnsAuthorizations()) == 0 {
		return true, false
	}
	byDomain := map[string]*cmpb.DnsAuthorization{}
	for _, a := range mg.GetDnsAuthorizations() {
		if o, found := s.res[a].(*cmpb.DnsAuthorization); found {
			byDomain[strings.ToLower(strings.TrimSuffix(o.GetDomain(), "."))] = o
		}
	}
	now := timestamppb.New(s.opts.Now())
	ok = true
	var problems []string
	for _, d := range mg.GetDomains() {
		a := byDomain[strings.TrimPrefix(strings.ToLower(d), "*.")]
		var why string
		switch rr := a.GetDnsResourceRecord(); {
		case a == nil:
			why = "no DNS authorization covers the domain"
		default:
			want := strings.ToLower(rr.GetData())
			got, found := s.dns(strings.ToLower(rr.GetName()))
			switch {
			case !found:
				why = fmt.Sprintf("CNAME_MISMATCH: %s has no CNAME record; expected %s", rr.GetName(), rr.GetData())
			case strings.TrimSuffix(strings.ToLower(got), ".") != strings.TrimSuffix(want, "."):
				why = fmt.Sprintf("CNAME_MISMATCH: the CNAME record of %s is %s; expected %s", rr.GetName(), got, rr.GetData())
			}
		}
		if why != "" {
			ok = false
			problems = append(problems, d+": "+why)
		}
		for _, at := range mg.GetAuthorizationAttemptInfo() {
			if at.GetDomain() != d {
				continue
			}
			state, reason := cmpb.Certificate_ManagedCertificate_AuthorizationAttemptInfo_AUTHORIZING,
				cmpb.Certificate_ManagedCertificate_AuthorizationAttemptInfo_FAILURE_REASON_UNSPECIFIED
			if why != "" {
				state, reason = cmpb.Certificate_ManagedCertificate_AuthorizationAttemptInfo_FAILED,
					cmpb.Certificate_ManagedCertificate_AuthorizationAttemptInfo_CONFIG
			}
			if at.GetState() != state || at.GetFailureReason() != reason || at.GetDetails() != why {
				at.State, at.FailureReason, at.Details, at.AttemptTime = state, reason, why, now
				changed = true
			}
		}
	}
	var issue *cmpb.Certificate_ManagedCertificate_ProvisioningIssue
	if !ok {
		issue = &cmpb.Certificate_ManagedCertificate_ProvisioningIssue{
			Reason:  cmpb.Certificate_ManagedCertificate_ProvisioningIssue_AUTHORIZATION_ISSUE,
			Details: "DNS authorization of the certificate's domains failed: " + strings.Join(problems, "; ")}
	}
	if issue.GetReason() != mg.GetProvisioningIssue().GetReason() || issue.GetDetails() != mg.GetProvisioningIssue().GetDetails() {
		mg.ProvisioningIssue, changed = issue, true
	}
	return ok, changed
}

// CheckDNSAuthorizations tries again each certificate still PROVISIONING
// with DNS authorization: issued once its CNAME records are in DNS.
func (s *Server) CheckDNSAuthorizations() {
	s.mu.Lock()
	var names []string
	for _, k := range sortedKeys(s.res) {
		c, ok := s.res[k].(*cmpb.Certificate)
		if ok && c.GetManaged() != nil && len(c.GetManaged().GetDnsAuthorizations()) > 0 &&
			c.GetManaged().GetState() == cmpb.Certificate_ManagedCertificate_PROVISIONING && !s.issuing[k] {
			names = append(names, k)
		}
	}
	s.mu.Unlock()
	for _, n := range names {
		s.issue(n)
	}
}
