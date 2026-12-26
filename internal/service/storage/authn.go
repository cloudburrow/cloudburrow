package storage

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"errors"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/apiauth"
	"github.com/cloudburrow/cloudburrow/internal/iamcheck"
	"github.com/cloudburrow/cloudburrow/internal/iampolicy"
)

// Authentication (#3413). Every request presents a credential the instance
// issued, or is Google's anonymous caller; there is no setting that turns
// this off, as there is none on Google.
//
//   - A credential presented (an Authorization header, or the access_token
//     or oauth_token system parameter) is served only if the process's
//     verifier (apiauth.Accepts) accepts it; any other is Google's 401
//     Invalid Credentials, as JSON, as XML, or as gRPC UNAUTHENTICATED.
//   - An XML API request signed with an HMAC key in its Authorization
//     header (GOOG4-HMAC-SHA256, AWS4-HMAC-SHA256) is verified as a V4
//     signed URL is, and served as the key's service account.
//   - A signed URL (V2, V4 RSA, V4 HMAC) and a signed POST policy are
//     served without a bearer, as their signer (signedurl.go, xmlpost.go).
//   - No credential is the anonymous caller, allUsers, whatever IAM
//     enforcement: it is served only what allUsers holds on the bucket or
//     object (its IAM policy, the managed folders', the project's
//     ancestry's, and, without uniform bucket-level access, the ACLs), as
//     the host's evaluator decides (Options.AnonymousCheck), else Google's
//     401 "Anonymous caller does not have ...". With no evaluator to ask,
//     every anonymous request is refused: the check fails closed.
//     Only the paths whose handlers check each request (the JSON API,
//     uploads, downloads, batch, whose calls are each checked, and the
//     XML API) serve an anonymous caller at all; CloudBurrow's own paths,
//     the Storage Control API and the gRPC API refuse one with 401.
//   - A CORS preflight, which a browser sends without credentials, is
//     answered (cors.go), as Google answers it.

// storageService is the API's name in ErrorInfo.
const storageService = "storage.googleapis.com"

// authKind is how a path treats an anonymous caller and words a refusal.
type authKind int

const (
	// authJSON paths check each request (authorizeJSON, authorize):
	// anonymous callers are evaluated as allUsers.
	authJSON authKind = iota
	// authXML is the XML API (authorizeXML), answered in XML.
	authXML
	// authCloudBurrow are CloudBurrow's own paths: no anonymous caller.
	authCloudBurrow
	// authControl is the Storage Control API's REST surface, whose errors
	// are google.rpc.Status: no anonymous caller.
	authControl
)

// authKindOf is r's path's kind, in route's order.
func authKindOf(r *http.Request) authKind {
	path := r.URL.EscapedPath()
	switch {
	case path == CloudBuildLogsPath:
		return authCloudBurrow
	case strings.HasPrefix(path, controlPrefix):
		return authControl
	case strings.HasPrefix(path, jsonPrefix+"v2/") && isIntelligencePath(strings.TrimPrefix(r.URL.Path, jsonPrefix+"v2/")):
		return authControl
	case strings.HasPrefix(path, jsonPrefix), strings.HasPrefix(path, uploadPrefix), strings.HasPrefix(path, resumablePrefix),
		strings.HasPrefix(path, downloadPrefix), path == batchPath, strings.HasPrefix(path, batchPath+"/"):
		return authJSON
	case path == lifecyclePath, path == resetPath, path == ProjectNumbersPath, path == iampolicy.RewriteMemberPath,
		path == statePath, path == ChannelsPath, path == ChannelOutboxPath, path == eventsPath,
		strings.HasPrefix(path, "/_cloudburrow/"):
		return authCloudBurrow
	}
	return authXML
}

// wwwAuthenticate is the scheme a 401 names, as RFC 6750 asks.
func wwwAuthenticate(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="https://accounts.google.com/"`)
}

// authenticate is the credential check of an HTTP request (not a gRPC
// call, which ServeHTTP checks): it answers the refusal and returns false,
// or returns the request to serve, which names its verified HMAC signer.
func (s *Server) authenticate(w http.ResponseWriter, r *http.Request) (*http.Request, bool) {
	kind := authKindOf(r)
	auth := apiauth.Authorization(r)
	if _, present := apiauth.BearerOf(auth); !present {
		switch kind {
		case authJSON, authXML:
			// The anonymous caller: the handlers' checks decide.
			return r, true
		case authControl:
			apiauth.WriteJSON(w, apiauth.Missing(storageService, ""), apiauth.StatusEnvelope)
		default:
			apiauth.WriteJSON(w, apiauth.Missing(storageService, ""), apiauth.V1Envelope)
		}
		return r, false
	}
	if kind == authXML && authAccessID(r.Header.Get("Authorization")) != "" {
		signer, err := s.verifyHMACHeader(r)
		if err != nil {
			var se *signatureError
			if errors.As(err, &se) {
				writeXMLError(w, se.status, se.code, se.msg)
			} else {
				writeXMLDenial(w, r, unauthenticated())
			}
			return r, false
		}
		return withSigner(r, signer), true
	}
	err := apiauth.Check(r.Context(), storageService, "", auth)
	if err == nil {
		return r, true
	}
	switch kind {
	case authXML:
		wwwAuthenticate(w)
		writeXMLDenial(w, r, unauthenticated())
	case authControl:
		apiauth.WriteJSON(w, err, apiauth.StatusEnvelope)
	default:
		wwwAuthenticate(w)
		writeError(w, unauthenticated())
	}
	return r, false
}

// checkGRPC is the credential check of a gRPC call: the gRPC API serves no
// anonymous caller. Google does not say whether its gRPC API serves
// allUsers objects (UNVERIFIED, re-read 2026-12-24:
// https://docs.cloud.google.com/storage/docs/enable-grpc-api, whose client
// setup always authenticates, and
// https://docs.cloud.google.com/storage/docs/reference/rpc); refusing is the
// fail-closed choice.
func checkGRPC(r *http.Request) error {
	return apiauth.Check(r.Context(), storageService, apiauth.GRPCMethod(r.URL.Path), r.Header.Values("Authorization"))
}

// requestBearer is r's bearer credential, "" for none. A credential r
// presents has already been verified (authenticate, checkGRPC).
func requestBearer(r *http.Request) string {
	tok, _ := apiauth.BearerOf(apiauth.Authorization(r))
	return tok
}

// signerKey marks a request whose signature was verified, with its
// signer.
type signerKey struct{}

// withSigner is r served as signer, the account whose signature (a signed
// URL's, an HMAC Authorization header's) was verified; "" is a verified
// signature whose account is unknown, served as the anonymous caller.
func withSigner(r *http.Request, signer string) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), signerKey{}, signer))
}

// verifiedSigner is the account a verified signature names, and whether
// r's signature was verified at all.
func verifiedSigner(r *http.Request) (string, bool) {
	v, ok := r.Context().Value(signerKey{}).(string)
	return v, ok
}

// anonymous reports whether r is the anonymous caller: no bearer
// credential and no verified signer.
func anonymous(r *http.Request) bool {
	if signer, ok := verifiedSigner(r); ok && signer != "" {
		return false
	}
	return requestBearer(r) == ""
}

// anonymousChecker is the evaluator an anonymous caller is checked by:
// the enforcing check under enforcement, else the one that evaluates
// allUsers whatever enforcement.
func (s *Server) anonymousChecker() *iamcheck.Client {
	if s.enforcing() {
		return s.iamCheck
	}
	return s.anonCheck
}

// loginRequired is the 401 for an anonymous caller of a method no
// permission is named for here: Cloud Storage's documented 401 "required",
// "Login Required." (https://docs.cloud.google.com/storage/docs/json_api/v1/status-codes#401_Unauthorized).
func loginRequired() *httpError {
	return errorf(http.StatusUnauthorized, "required", "Login Required.")
}

// authorizeAnonymous checks that allUsers holds every permission in all
// on t.
func (s *Server) authorizeAnonymous(r *http.Request, t target, all ...string) error {
	if len(all) == 0 {
		return loginRequired()
	}
	checker := s.anonymousChecker()
	if !checker.Enabled() {
		return iamDenied("", all[0], t)
	}
	d, b, hasBucket, objACL, err := s.checkAnonymous(r.Context(), checker, t, all)
	if err != nil {
		return err
	}
	for _, p := range all {
		if d.Holds(p) || (hasBucket && !uniformAccess(b) && aclGrants(p, t, b, objACL, anonymousMembers(d, b))) {
			continue
		}
		return iamDenied("", p, t)
	}
	return nil
}

// checkAnonymous asks checker what allUsers holds of perms on t.
func (s *Server) checkAnonymous(ctx context.Context, checker *iamcheck.Client, t target, perms []string) (iamcheck.Decision, bucketRecord, bool, []aclEntry, error) {
	req, b, hasBucket, objACL := s.checkRequest(t)
	req.Anonymous, req.Permissions = true, perms
	d, err := checker.Check(ctx, req)
	if err != nil {
		return d, b, hasBucket, objACL, errorf(http.StatusServiceUnavailable, "backendError", "IAM check unavailable: %v", err)
	}
	return d, b, hasBucket, objACL, nil
}

// anonymousMembers are the anonymous caller's ACL members: allUsers.
func anonymousMembers(d iamcheck.Decision, b bucketRecord) []string {
	out := aclMembers(d, b)
	for _, m := range out {
		if m == "allusers" {
			return out
		}
	}
	return append(out, "allusers")
}

// hmacHeaderSkew is how far an HMAC Authorization header's date may be
// from now: "For requests with signed headers, the signature is usable from
// 15 minutes prior to the active datetime until 15 minutes after the
// active datetime" (https://docs.cloud.google.com/storage/docs/authentication/signatures,
// read 2026-12-24).
const hmacHeaderSkew = 15 * time.Minute

// verifyHMACHeader verifies an XML API request signed in its
// Authorization header with an HMAC key (V4: GOOG4-HMAC-SHA256 or
// AWS4-HMAC-SHA256, with x-goog-date or x-amz-date), as a V4 signed URL
// is, and returns the key's service account. A V2 header (GOOG1, AWS),
// which gsutil and boto send, is verifyHMACHeaderV2's.
func (s *Server) verifyHMACHeader(r *http.Request) (string, error) {
	alg, rest, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	p := "X-Goog-"
	switch alg {
	case "GOOG4-HMAC-SHA256":
	case "AWS4-HMAC-SHA256":
		p = "X-Amz-"
	case "GOOG1", "AWS":
		return s.verifyHMACHeaderV2(r, alg, rest)
	default:
		return "", errors.New("not an HMAC Authorization header")
	}
	fields := map[string]string{}
	for _, part := range strings.Split(rest, ",") {
		k, v, _ := strings.Cut(strings.TrimSpace(part), "=")
		fields[k] = strings.TrimSpace(v)
	}
	cred, signed, sig := fields["Credential"], fields["SignedHeaders"], fields["Signature"]
	parts := strings.Split(cred, "/")
	date := r.Header.Get(p + "Date")
	if len(parts) != 5 || signed == "" || sig == "" || date == "" {
		return "", &signatureError{http.StatusBadRequest, "InvalidArgument", "The Authorization header is missing a required Credential, SignedHeaders or Signature, or the request its " + p + "Date header."}
	}
	t, err := time.Parse("20060102T150405Z", date)
	if err != nil || !strings.HasPrefix(date, parts[1]) {
		return "", &signatureError{http.StatusBadRequest, "InvalidArgument", "The " + p + "Date header is not YYYYMMDD'T'HHMMSS'Z' in the credential's day."}
	}
	if d := s.now().Sub(t); d > hmacHeaderSkew || d < -hmacHeaderSkew {
		return "", denied("The request time %s is too far from the server's.", date)
	}
	names := strings.Split(signed, ";")
	if !contains(names, "host") {
		return "", denied("The signed headers must include host.")
	}
	scope := strings.Join(parts[1:], "/")
	for _, host := range hostForms(r.Host) {
		// The query is signed whole: no parameter is the signature.
		sts := alg + "\n" + date + "\n" + scope + "\n" + hexSHA256(canonicalRequestV4(r, r.URL.Query(), "\x00", names, host))
		ok, err := s.checkV4(alg, parts[0], sts, sig, parts[1], parts[2], parts[3], parts[4])
		if err != nil {
			return "", err
		}
		if ok {
			return s.hmacAccount(parts[0]), nil
		}
	}
	return "", mismatch()
}

// v2SubResources are the query parameters a V2 signature's canonical
// resource keeps, as boto (gsutil's) signs them; any other is left out.
var v2SubResources = map[string]bool{"acl": true, "cors": true, "defaultObjectAcl": true, "location": true, "logging": true,
	"partNumber": true, "policy": true, "requestPayment": true, "torrent": true, "versioning": true, "versionId": true,
	"versions": true, "website": true, "uploads": true, "uploadId": true, "response-content-type": true,
	"response-content-language": true, "response-expires": true, "response-cache-control": true,
	"response-content-disposition": true, "response-content-encoding": true, "delete": true, "lifecycle": true,
	"tagging": true, "restore": true, "storageClass": true, "websiteConfig": true, "compose": true, "billing": true,
	"userProject": true, "encryptionConfig": true}

// verifyHMACHeaderV2 verifies "GOOG1 ACCESS_ID:SIGNATURE" (or "AWS"):
// Base64(HMAC-SHA1(secret, StringToSign)), StringToSign being the verb,
// Content-MD5, Content-Type, Date (empty when x-goog-date or x-amz-date is
// sent), the extension headers and the canonical resource, as the XML API's
// interoperable access takes it
// (https://docs.cloud.google.com/storage/docs/interoperability, re-read
// 2026-12-26) and gsutil 5.38's boto signs it (boto/utils.py
// canonical_string). The request time must be within the same 15 minutes.
func (s *Server) verifyHMACHeaderV2(r *http.Request, alg, rest string) (string, error) {
	id, sig, ok := strings.Cut(strings.TrimSpace(rest), ":")
	if !ok || id == "" || sig == "" {
		return "", &signatureError{http.StatusBadRequest, "InvalidArgument", "The Authorization header is not ACCESS_ID:SIGNATURE."}
	}
	prefix := "x-goog-"
	if alg == "AWS" {
		prefix = "x-amz-"
	}
	dateLine, when := r.Header.Get("Date"), r.Header.Get(prefix+"date")
	if when != "" {
		dateLine = ""
	} else {
		when = r.Header.Get("Date")
	}
	t, err := http.ParseTime(when)
	if err != nil {
		return "", denied("The request has no valid Date or %sdate header.", prefix)
	}
	if d := s.now().Sub(t); d > hmacHeaderSkew || d < -hmacHeaderSkew {
		return "", denied("The request time %s is too far from the server's.", when)
	}
	var ext []string
	for k, v := range r.Header {
		if lk := strings.ToLower(k); strings.HasPrefix(lk, prefix) && len(v) > 0 {
			ext = append(ext, lk+":"+strings.TrimSpace(strings.Join(v, ",")))
		}
	}
	sort.Strings(ext)
	head := r.Method + "\n" + strings.TrimSpace(r.Header.Get("Content-MD5")) + "\n" + strings.TrimSpace(r.Header.Get("Content-Type")) + "\n" + dateLine + "\n"
	for _, e := range ext {
		head += e + "\n"
	}
	var sub []string
	for k, vs := range r.URL.Query() {
		if !v2SubResources[k] {
			continue
		}
		for _, v := range vs {
			if v == "" && !strings.Contains(r.URL.RawQuery, k+"=") {
				sub = append(sub, k)
			} else {
				sub = append(sub, k+"="+v)
			}
		}
	}
	sort.Strings(sub)
	query := ""
	if len(sub) > 0 {
		query = "?" + strings.Join(sub, "&")
	}
	secret, err := s.activeHMACSecret(id)
	if err != nil {
		return "", err
	}
	got, err := base64.StdEncoding.DecodeString(sig)
	if err != nil {
		return "", mismatch()
	}
	// The resource is the path as sent, with the bucket first when the
	// bucket is the host's (virtual-hosted style).
	path := r.URL.EscapedPath()
	resources := []string{path}
	if bucket, _ := s.xmlTarget(r); bucket != "" && !strings.HasPrefix(path, "/"+bucket+"/") && path != "/"+bucket {
		resources = append(resources, "/"+bucket+path)
	}
	for _, res := range resources {
		m := hmac.New(sha1.New, []byte(secret))
		m.Write([]byte(head + res + query))
		if hmac.Equal(m.Sum(nil), got) {
			return s.hmacAccount(id), nil
		}
	}
	return "", mismatch()
}
