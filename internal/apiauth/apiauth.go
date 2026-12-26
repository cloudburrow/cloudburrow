// Package apiauth is the one authentication check every service API port
// makes (#3413): a request must present a credential this instance issued,
// as every Google API requires a credential, or it is answered Google's 401
// UNAUTHENTICATED.
//
// The credential is the one metadata.Credentials.BearerAccount accepts
// (#3385): an access token this instance minted that is still live, or a
// self-signed JWT signed by a key the instance holds. It is taken where
// Google takes it: the Authorization header's Bearer value (gRPC's
// authorization metadata, the same header over h2c), or, without one, the
// access_token or oauth_token system parameter
// (https://docs.cloud.google.com/apis/docs/system-parameters, re-read
// 2026-12-24).
//
// There is no switch that turns it off, as there is none on Google. Each
// listener names the requests Google serves without a credential (Open):
// health, readiness and metrics, the token endpoints, which take their own
// grant, signed URLs, objects granted to allUsers and public website
// buckets, and an unauthenticated Cloud Run invocation where it is allowed.
// A CORS preflight, which a browser sends without credentials and which
// changes nothing, is served too, as Google serves it.
//
// The check is authentication only. Which account may do what is IAM's,
// enforced under --iam-enforcement (ADR-0006).
//
// The process's verifier is set once, by `up` from the instance's
// credentials (metadata.Credentials.BearerAccount) and by a front in the
// cluster from the host's check (Remote). Until one is set every
// credential is refused: the check fails closed.
package apiauth

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcmd "google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/cloudburrow/cloudburrow/internal/apienable"
	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// Verifier reports whether a bearer credential is one this instance issued
// and still accepts.
type Verifier func(ctx context.Context, bearer string) bool

var current atomic.Pointer[Verifier]

// also are tokens accepted beside the verifier's: only apiauthtest adds
// one, for tests, and internal/archtest keeps every other caller out.
var also sync.Map

// AlsoAccept makes the check accept tok as well. It is for apiauthtest
// alone.
func AlsoAccept(tok string) { also.Store(tok, true) }

// Use makes v the process's verifier. A nil v refuses every credential.
func Use(v Verifier) {
	if v == nil {
		current.Store(nil)
		return
	}
	current.Store(&v)
}

// Accepts reports whether the process's verifier accepts bearer.
func Accepts(ctx context.Context, bearer string) bool {
	bearer = strings.TrimSpace(bearer)
	if bearer == "" {
		return false
	}
	if _, ok := also.Load(bearer); ok {
		return true
	}
	v := current.Load()
	return v != nil && (*v)(ctx, bearer)
}

// The messages Google's front end answers with. They are not in Google's
// reference documentation (UNVERIFIED, re-read 2026-12-24:
// https://docs.cloud.google.com/docs/authentication/troubleshoot-adc and
// https://docs.cloud.google.com/apis/design/errors); the ErrorInfo reason
// CREDENTIALS_MISSING, its domain and metadata are documented in
// google/api/error_reason.proto
// (https://github.com/googleapis/googleapis/blob/master/google/api/error_reason.proto,
// re-read 2026-12-24).
const (
	missingMessage = "Request is missing required authentication credential. Expected OAuth 2 access token, " +
		"login cookie or other valid authentication credential. See https://developers.google.com/identity/sign-in/web/devconsole-project."
	invalidMessage = "Request had invalid authentication credentials. Expected OAuth 2 access token, " +
		"login cookie or other valid authentication credential. See https://developers.google.com/identity/sign-in/web/devconsole-project."
)

// Missing is Google's 401 for a call of service's method with no
// credential. method may be "" when the caller cannot name it.
func Missing(service, method string) error {
	st := status.New(codes.Unauthenticated, missingMessage)
	md := map[string]string{}
	if service != "" {
		md["service"] = service
	}
	if method != "" {
		md["method"] = method
	}
	if d, err := st.WithDetails(&errdetails.ErrorInfo{Reason: "CREDENTIALS_MISSING", Domain: "googleapis.com", Metadata: md}); err == nil {
		st = d
	}
	return st.Err()
}

// Invalid is Google's 401 for a credential it did not issue, or one that
// has expired.
func Invalid() error { return status.Error(codes.Unauthenticated, invalidMessage) }

// BearerOf is the bearer credential in Authorization values, and whether
// any value was present at all.
func BearerOf(values []string) (string, bool) {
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

// Authorization is a request's Authorization values, or, without one, its
// access_token or oauth_token system parameter as a bearer credential.
func Authorization(r *http.Request) []string {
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

// Check is nil when authorization presents a credential the process's
// verifier accepts, else Google's 401 for service's method.
func Check(ctx context.Context, service, method string, authorization []string) error {
	tok, present := BearerOf(authorization)
	switch {
	case !present:
		return Missing(service, method)
	case tok == "" || !Accepts(ctx, tok):
		return Invalid()
	}
	return nil
}

// Present reports whether r carries a credential this instance accepts,
// for a handler that serves an anonymous caller differently (Cloud
// Storage's allUsers, Cloud Run's public invoke).
func Present(r *http.Request) bool {
	tok, _ := BearerOf(Authorization(r))
	return tok != "" && Accepts(r.Context(), tok)
}

// Envelope is the JSON error body a listener answers a refusal in.
type Envelope int

const (
	// StatusEnvelope is google.rpc.Status's JSON mapping, as most APIs.
	StatusEnvelope Envelope = iota
	// V1Envelope adds the "errors" array of the older JSON APIs (Compute
	// Engine, BigQuery, Cloud Storage).
	V1Envelope
)

// Options are a listener's.
type Options struct {
	// Service is the API's googleapis.com name, which ErrorInfo names.
	Service string
	// Open reports a request Google serves without a credential. Nil is
	// none.
	Open func(*http.Request) bool
	// Method names a JSON request's method for ErrorInfo; nil or "" leaves
	// it out. A gRPC call's method is its path.
	Method func(*http.Request) string
	// Name, when set, names a JSON request's API and method for ErrorInfo
	// where it knows them (a port serving several APIs, such as Cloud
	// Run's, which serves Cloud Build and Cloud Functions too); "" leaves
	// Service and Method's.
	Name func(*http.Request) (service, method string)
	// Envelope is the JSON error body.
	Envelope Envelope
}

// IsGRPC reports a gRPC (or gRPC-Web) request.
func IsGRPC(r *http.Request) bool {
	return strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc")
}

// GRPCMethod is a gRPC request path's method as ErrorInfo names it:
// /google.pubsub.v1.Publisher/Publish is google.pubsub.v1.Publisher.Publish.
func GRPCMethod(path string) string {
	return strings.ReplaceAll(strings.TrimPrefix(path, "/"), "/", ".")
}

// preflight reports a CORS preflight, which browsers send without
// credentials.
func preflight(r *http.Request) bool {
	return r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != ""
}

// Wrap serves next only to a request presenting a credential the process's
// verifier accepts, or one o.Open allows; any other is Google's 401, as a
// gRPC status for a gRPC call and as JSON otherwise.
func Wrap(next http.Handler, o Options) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if preflight(r) || (o.Open != nil && o.Open(r)) {
			next.ServeHTTP(w, r)
			return
		}
		method, service := "", o.Service
		grpcCall := IsGRPC(r)
		if grpcCall {
			method = GRPCMethod(r.URL.Path)
			if service == "" {
				service = ServiceOf(r.URL.Path)
			}
		} else {
			if o.Method != nil {
				method = o.Method(r)
			}
			if o.Name != nil {
				if sv, m := o.Name(r); m != "" {
					service, method = sv, m
				}
			}
		}
		// The key first, as Google's front end judges it before the
		// caller: a key restricted to another API is refused for that,
		// credential or not.
		r, refused := apienable.CheckKeyFirst(w, r, service)
		if refused {
			return
		}
		err := Check(r.Context(), service, method, Authorization(r))
		if err == nil {
			next.ServeHTTP(w, r)
			return
		}
		if grpcCall {
			WriteGRPC(w, err)
			return
		}
		WriteJSON(w, err, o.Envelope)
	})
}

// WriteGRPC answers a gRPC call with err as a Trailers-Only response.
func WriteGRPC(w http.ResponseWriter, err error) {
	st, _ := status.FromError(err)
	h := w.Header()
	h.Set("Content-Type", "application/grpc")
	h.Set("Grpc-Status", strconv.Itoa(int(st.Code())))
	h.Set("Grpc-Message", encodeGRPCMessage(st.Message()))
	if b, e := proto.Marshal(st.Proto()); e == nil && len(st.Proto().GetDetails()) > 0 {
		h.Set("Grpc-Status-Details-Bin", base64.RawStdEncoding.EncodeToString(b))
	}
	w.WriteHeader(http.StatusOK)
}

// WriteJSON answers a JSON request with err in envelope e, naming the
// scheme Google asks for, as RFC 6750 asks of a 401 (UNVERIFIED,
// re-read 2026-12-24: https://docs.cloud.google.com/apis/design/errors).
func WriteJSON(w http.ResponseWriter, err error, e Envelope) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="https://accounts.google.com/"`)
	if e == V1Envelope {
		apierror.WriteV1JSON(w, err, v1Reason(err))
		return
	}
	apierror.WriteJSON(w, err)
}

// v1Reason is the older APIs' errors[0] for a refusal: "required" with
// "Login Required." for a missing credential, "authError" with "Invalid
// Credentials" for one not accepted (Cloud Storage's and BigQuery's
// documented 401s: https://docs.cloud.google.com/storage/docs/json_api/v1/status-codes#401_Unauthorized,
// re-read 2026-12-24).
func v1Reason(err error) apierror.V1Detail {
	st, _ := status.FromError(err)
	if st.Message() == missingMessage {
		return apierror.V1Detail{Message: "Login Required.", Domain: "global", Reason: "required",
			Location: "Authorization", LocationType: "header"}
	}
	return apierror.V1Detail{Message: "Invalid Credentials", Domain: "global", Reason: "authError",
		Location: "Authorization", LocationType: "header"}
}

// UnaryInterceptor checks every unary call of service's server whose
// method open does not name.
func UnaryInterceptor(service string, open func(fullMethod string) bool) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if open == nil || !open(info.FullMethod) {
			// The key first, as Wrap checks it.
			sv := serviceOr(service, info.FullMethod)
			if err := apienable.KeyUnaryCheck(ctx, sv, info.FullMethod); err != nil {
				return nil, err
			}
			ctx = apienable.KeyChecked(ctx, sv)
			md, _ := grpcmd.FromIncomingContext(ctx)
			if err := Check(ctx, serviceOr(service, info.FullMethod), GRPCMethod(info.FullMethod), md.Get("authorization")); err != nil {
				return nil, err
			}
		}
		return handler(ctx, req)
	}
}

// StreamInterceptor is UnaryInterceptor for streaming calls.
func StreamInterceptor(service string, open func(fullMethod string) bool) grpc.StreamServerInterceptor {
	return func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if open == nil || !open(info.FullMethod) {
			sv := serviceOr(service, info.FullMethod)
			if err := apienable.KeyUnaryCheck(ss.Context(), sv, info.FullMethod); err != nil {
				return err
			}
			ss = keyCheckedStream{ss, apienable.KeyChecked(ss.Context(), sv)}
			md, _ := grpcmd.FromIncomingContext(ss.Context())
			if err := Check(ss.Context(), serviceOr(service, info.FullMethod), GRPCMethod(info.FullMethod), md.Get("authorization")); err != nil {
				return err
			}
		}
		return handler(srv, ss)
	}
}

// keyCheckedStream is a stream whose key is marked checked.
type keyCheckedStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s keyCheckedStream) Context() context.Context { return s.ctx }

func serviceOr(service, fullMethod string) string {
	if service != "" {
		return service
	}
	return ServiceOf(fullMethod)
}

// encodeGRPCMessage percent-encodes a grpc-message value as the gRPC
// HTTP/2 protocol asks: printable ASCII other than '%' as is.
func encodeGRPCMessage(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x20 && c <= 0x7e && c != '%' {
			b.WriteByte(c)
			continue
		}
		fmt.Fprintf(&b, "%%%02X", c)
	}
	return b.String()
}
