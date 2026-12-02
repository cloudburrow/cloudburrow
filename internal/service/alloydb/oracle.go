package alloydb

// oracle_fdw 1.2, opt-in on the user's acceptance of Oracle Instant
// Client's terms (#2316).
//
// Google's extensions page (docs.cloud.google.com/alloydb/docs/reference/
// extensions, re-read 2026-12-01) lists oracle_fdw 1.2, "Provides a
// foreign data wrapper (FDW) for accessing Oracle databases easily and
// efficiently", with no database flag, on every instance; its caution
// says "Clusters running on N2 machine types use an Oracle 21c client" and
// the C4A series "a stable Oracle 19c client". oracle_fdw links Oracle
// Instant Client (libclntsh and the SDK's headers), whose use is governed
// by Oracle's licence terms (OracleTermsURL), which only the end user may
// accept. So CloudBurrow never downloads it by default: CREATE EXTENSION
// oracle_fdw answers that the extension is not available, as before,
// unless the user accepted the terms, either for every cluster `up`
// creates (`cloudburrow up --accept-oracle-instant-client-terms`,
// CLOUDBURROW_ACCEPT_ORACLE_INSTANT_CLIENT_TERMS=Y, or
// alloydb.acceptOracleInstantClientTerms in a configuration file the user
// named) or for one cluster (the console's Create cluster checkbox, which
// sends OracleTermsHeader). Who accepted, when and how is recorded with
// the cluster and shown by `cloudburrow status`; only a server of a
// cluster with that record runs the image that downloads Instant Client,
// pinned by version and hash, and builds oracle_fdw with it
// (components.AlloyDBOracleFDWBuild, cmd/cloudburrow's alloydboracle.go).
//
// Unlike the Omni engine, the acceptance asks for nothing Google's API
// lacks: every AlloyDB instance has oracle_fdw, so a cluster under an
// acceptance simply has it too, and a request without one is never
// refused. A secondary cluster takes its primary's record, as its servers
// replicate the primary's. A server on AlloyDB Omni's image (#2207) is
// left as it is: the record is kept, and Omni's image is not rebuilt.

import (
	"context"
	"net/http"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// OracleTermsURL is Oracle's licence terms for Oracle Instant Client, as
// its download pages link them.
const OracleTermsURL = "https://www.oracle.com/downloads/licenses/instant-client-lic.html"

// OracleTermsHeader: Y accepts Oracle Instant Client's terms, as the
// caller, for the one cluster the request creates or restores, whose
// servers then have oracle_fdw. The console's Create cluster checkbox sends
// it. CloudBurrow's own header (gRPC metadata in lower case), as Google's
// API has no such field.
const OracleTermsHeader = "X-CloudBurrow-Accept-Oracle-Instant-Client-Terms"

// OracleAcceptance is who accepted Oracle Instant Client's terms, when,
// and how: recorded with each cluster created under it.
type OracleAcceptance struct {
	AcceptedBy string `json:"acceptedBy"`
	AcceptedAt string `json:"acceptedAt"`
	Via        string `json:"via"`
}

// Accepted is whether a names who accepted and when.
func (a *OracleAcceptance) Accepted() bool {
	return a != nil && a.AcceptedBy != "" && a.AcceptedAt != ""
}

// The ways the terms are accepted, as recorded.
const (
	OracleViaFlag    = "cloudburrow up --accept-oracle-instant-client-terms"
	OracleViaEnv     = "CLOUDBURROW_ACCEPT_ORACLE_INSTANT_CLIENT_TERMS=Y"
	OracleViaFile    = "alloydb.acceptOracleInstantClientTerms in the configuration file"
	OracleViaConsole = "the console's Create cluster checkbox (request header " + OracleTermsHeader + ": Y)"
)

// AcceptOracleTerms records the acceptance of Oracle Instant Client's
// terms for every cluster this server creates from now on: `up
// --accept-oracle-instant-client-terms`, its environment variable or the
// named configuration file's key. nil (the default) accepts nothing.
func (s *Server) AcceptOracleTerms(a *OracleAcceptance) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if a == nil {
		s.oracleTerms = nil
		return
	}
	cp := *a
	s.oracleTerms = &cp
}

// OracleOf is the acceptance cluster's servers have oracle_fdw under, nil
// when they do not.
func (s *Server) OracleOf(cluster string) *OracleAcceptance {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.oracleSpec(cluster)
}

// WithOracleTermsAccepted is ctx carrying OracleTermsHeader: Y, the
// console's checkbox.
func WithOracleTermsAccepted(ctx context.Context) context.Context {
	return WithRequestHeaders(ctx, http.Header{http.CanonicalHeaderKey(OracleTermsHeader): {"Y"}})
}

// oracleFor is the acceptance a new cluster's servers have oracle_fdw
// under: the request's OracleTermsHeader: Y, or `up`'s; nil for none, as
// before #2316. Any other header value is INVALID_ARGUMENT. The caller
// holds mu.
func (s *Server) oracleFor(ctx context.Context) (*OracleAcceptance, error) {
	switch requestHeader(ctx, OracleTermsHeader) {
	case "":
	case "Y":
		return &OracleAcceptance{AcceptedBy: localUser(), AcceptedAt: s.now().UTC().Format(time.RFC3339), Via: OracleViaConsole}, nil
	default:
		return nil, apierror.InvalidArgument("%s must be Y, which accepts Oracle's licence terms for Oracle Instant Client (%s) for this cluster", OracleTermsHeader, OracleTermsURL)
	}
	if s.oracleTerms == nil {
		return nil, nil
	}
	cp := *s.oracleTerms
	return &cp, nil
}

// recordOracle records that cluster's servers have oracle_fdw under a, or
// do not when a is nil; the caller holds mu.
func (s *Server) recordOracle(cluster string, a *OracleAcceptance) {
	if !a.Accepted() {
		delete(s.oracle, cluster)
		return
	}
	cp := *a
	s.oracle[cluster] = &cp
}

// oracleSpec is the acceptance a server of cluster has oracle_fdw under,
// for its ServerSpec; the caller holds mu.
func (s *Server) oracleSpec(cluster string) *OracleAcceptance {
	if a := s.oracle[cluster]; a.Accepted() {
		cp := *a
		return &cp
	}
	return nil
}
