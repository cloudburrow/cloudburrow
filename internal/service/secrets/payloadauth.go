package secrets

import (
	"context"
	"net/http"
	"strings"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcmd "google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// Payloads need a credential (#3385).
//
// Google answers every Secret Manager call without credentials with 401
// UNAUTHENTICATED; CloudBurrow serves its APIs unauthenticated (ADR-0004),
// but the methods that return a secret's payload are the exception: they are
// served only to a caller that presents a bearer credential this instance
// issued (metadata.Credentials.BearerAccount). There is no setting that
// turns this off, as there is none on Google. Every other method still
// serves any caller.
//
// The messages are the ones Google's front end answers with. They are not
// in Google's reference documentation (UNVERIFIED, re-read 2026-12-23:
// https://docs.cloud.google.com/docs/authentication/troubleshoot-adc and
// https://docs.cloud.google.com/apis/design/errors); the ErrorInfo reason
// CREDENTIALS_MISSING, its domain and its metadata are documented in
// google/api/error_reason.proto
// (https://github.com/googleapis/googleapis/blob/master/google/api/error_reason.proto,
// read 2026-12-23).

// BearerCheck reports whether a bearer credential is one this instance
// issued and still accepts.
type BearerCheck func(bearer string) bool

// serviceName is Secret Manager's googleapis.com name, as ErrorInfo names it.
const serviceName = "secretmanager.googleapis.com"

// PayloadMethods are the full gRPC names of the methods that return payload
// bytes.
var PayloadMethods = map[string]string{
	"/google.cloud.secretmanager.v1.SecretManagerService/AccessSecretVersion": "google.cloud.secretmanager.v1.SecretManagerService.AccessSecretVersion",
}

// MissingCredentials is Google's 401 for a call of service's method with
// no credential.
func MissingCredentials(service, method string) error {
	st := status.New(codes.Unauthenticated, "Request is missing required authentication credential. Expected OAuth 2 access token, "+
		"login cookie or other valid authentication credential. See https://developers.google.com/identity/sign-in/web/devconsole-project.")
	if d, err := st.WithDetails(&errdetails.ErrorInfo{Reason: "CREDENTIALS_MISSING", Domain: "googleapis.com",
		Metadata: map[string]string{"service": service, "method": method}}); err == nil {
		st = d
	}
	return st.Err()
}

// InvalidCredentials is Google's 401 for a bearer credential it did not
// issue, or one that has expired.
func InvalidCredentials() error {
	return status.Error(codes.Unauthenticated, "Request had invalid authentication credentials. Expected OAuth 2 access token, "+
		"login cookie or other valid authentication credential. See https://developers.google.com/identity/sign-in/web/devconsole-project.")
}

// bearerOf is the bearer credential of an Authorization value, and whether
// the value was present at all.
func bearerOf(values []string) (string, bool) {
	present := false
	for _, v := range values {
		v = strings.TrimSpace(v)
		if v == "" {
			continue
		}
		present = true
		if scheme, tok, ok := strings.Cut(v, " "); ok && strings.EqualFold(scheme, "Bearer") {
			if tok = strings.TrimSpace(tok); tok != "" {
				return tok, true
			}
		}
	}
	return "", present
}

// AuthorizeBearer is nil when a call of service's method, with these
// Authorization values, presents a credential check accepts, else Google's
// 401. A nil check refuses every credential: the guard fails closed.
func AuthorizeBearer(check BearerCheck, service, method string, authorization []string) error {
	tok, present := bearerOf(authorization)
	switch {
	case !present:
		return MissingCredentials(service, method)
	case tok == "" || check == nil || !check(tok):
		return InvalidCredentials()
	}
	return nil
}

// PayloadInterceptor refuses the payload methods to a caller without a
// credential check accepts.
func PayloadInterceptor(check BearerCheck) grpc.UnaryServerInterceptor {
	return BearerInterceptor(check, serviceName, PayloadMethods)
}

// BearerInterceptor refuses service's methods (full gRPC name to the name
// ErrorInfo gives it) to a caller without a credential check accepts.
func BearerInterceptor(check BearerCheck, service string, methods map[string]string) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		method, guarded := methods[info.FullMethod]
		if !guarded {
			return handler(ctx, req)
		}
		md, _ := grpcmd.FromIncomingContext(ctx)
		if err := AuthorizeBearer(check, service, method, md.Get("authorization")); err != nil {
			return nil, err
		}
		return handler(ctx, req)
	}
}

// BearerHandler refuses the JSON requests guarded reports to a caller
// without a credential check accepts, with Google's 401 and JSON body.
func BearerHandler(check BearerCheck, service, method string, guarded func(*http.Request) bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if guarded(r) {
			if err := AuthorizeBearer(check, service, method, authorizationOf(r)); err != nil {
				// Google names the scheme it wants, as RFC 6750 asks of
				// a 401 (UNVERIFIED, re-read 2026-12-23:
				// https://docs.cloud.google.com/apis/design/errors).
				w.Header().Set("WWW-Authenticate", `Bearer realm="https://accounts.google.com/"`)
				apierror.WriteJSON(w, err)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// authorizationOf is a JSON request's Authorization values, or, without
// one, its access_token or oauth_token system parameter as a bearer
// credential, as Google takes it
// (https://docs.cloud.google.com/apis/docs/system-parameters, re-read
// 2026-12-23).
func authorizationOf(r *http.Request) []string {
	if v := r.Header.Values("Authorization"); len(v) > 0 {
		return v
	}
	q := r.URL.Query()
	for _, p := range []string{"access_token", "oauth_token"} {
		if t := strings.TrimSpace(q.Get(p)); t != "" {
			return []string{"Bearer " + t}
		}
	}
	return nil
}

// IsPayloadRequest reports a JSON request for a payload:
// GET .../secrets/{secret}/versions/{version}:access, global or regional.
func IsPayloadRequest(r *http.Request) bool {
	if r.Method != http.MethodGet {
		return false
	}
	p := r.URL.Path
	if !strings.HasPrefix(p, "/v1/projects/") || !strings.Contains(p, "/secrets/") || !strings.Contains(p, "/versions/") {
		return false
	}
	return strings.HasSuffix(p, ":access")
}

// PayloadHandler refuses JSON payload requests without a credential check
// accepts, as Google's 401 with its JSON body.
func PayloadHandler(check BearerCheck, next http.Handler) http.Handler {
	return BearerHandler(check, serviceName,
		PayloadMethods["/google.cloud.secretmanager.v1.SecretManagerService/AccessSecretVersion"], IsPayloadRequest, next)
}
