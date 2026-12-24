package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcmd "google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/metadata"
)

// Naming the instance's own account needs the owner's credential (#3386).
//
// Cloud Tasks, Cloud Scheduler, Workflows, Eventarc, Cloud Functions,
// Cloud Run and Pub/Sub push mint tokens (an OIDC ID token, or an OAuth
// access token) for whatever service account a task, job, workflow,
// trigger, function, service or subscription names, and send them to the
// target it names. The instance's own account is the owner: its access
// token passes every credential check (#3385, #3386) and its ID token is
// the owner at Cloud Run's invoke check (runinvoke.go). On Google, naming
// a service account there needs iam.serviceAccounts.actAs on it, which a
// caller without credentials never holds. Here, whatever
// --iam-enforcement, a request that names the instance's account (its
// email, "projects/-/serviceAccounts/EMAIL" or "-") in a service account
// field is refused PERMISSION_DENIED unless the caller presents a
// credential the instance issued for that account (the owner's): an
// owner-named token is then only ever minted for a configuration the owner
// made. Other accounts are left to IAM enforcement (actAs), as before.

// ownerActAsDenied is the refusal. Google's text for a missing actAs on
// these services is UNVERIFIED (their reference pages name the permission,
// not the message; re-read 2026-12-23:
// https://docs.cloud.google.com/iam/docs/service-accounts-actas); this is
// IAM's own form for a permission denied on a service account.
func ownerActAsDenied(account string) error {
	return status.Errorf(codes.PermissionDenied,
		"Permission 'iam.serviceAccounts.actAs' denied on service account %s (or it may not exist).", account)
}

// ownerBearer accepts the instance's own credential, decided as #3402
// decides it: by how the credential was minted (BearerOwner), never by
// the email it names.
func ownerBearer(creds *metadata.Credentials) func(string) bool {
	if creds == nil {
		return func(string) bool { return false }
	}
	return func(tok string) bool { return creds.BearerOwner(tok, time.Now()) }
}

// mayActAs is the host's verdict for ActAsPath: an account other than the
// owner's is anyone's to name here; the owner's needs the owner's
// credential.
func mayActAs(creds *metadata.Credentials) func(bearer, account string) bool {
	owner := ownerBearer(creds)
	return func(bearer, account string) bool {
		if creds == nil {
			return false
		}
		if !namesOwner(account, creds.Email) {
			return true
		}
		return bearer != "" && owner(bearer)
	}
}

// namesOwner reports whether a service account field's value names the
// instance's own account.
func namesOwner(v, owner string) bool {
	v = strings.TrimSpace(v)
	if v == "-" || strings.EqualFold(v, owner) {
		return true
	}
	if i := strings.LastIndex(v, "/serviceAccounts/"); i >= 0 {
		rest := v[i+len("/serviceAccounts/"):]
		return rest == "-" || strings.EqualFold(rest, owner)
	}
	return false
}

// accountField reports whether a field's name is a service account's
// (service_account, service_account_email, serviceAccountName, ...).
func accountField(name string) bool {
	return strings.Contains(strings.ToLower(strings.ReplaceAll(name, "_", "")), "serviceaccount")
}

// protoOwnerAccount is the first value of a service account field of m, at
// any depth, that names owner; "" for none.
func protoOwnerAccount(m protoreflect.Message, owner string, inAccount bool) string {
	found := ""
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		in := inAccount || accountField(string(fd.Name())) || accountField(fd.JSONName())
		check := func(v protoreflect.Value) {
			switch fd.Kind() {
			case protoreflect.StringKind:
				if in && namesOwner(v.String(), owner) {
					found = v.String()
				}
			case protoreflect.MessageKind, protoreflect.GroupKind:
				if a := protoOwnerAccount(v.Message(), owner, in); a != "" {
					found = a
				}
			}
		}
		switch {
		case fd.IsList():
			l := v.List()
			for i := 0; i < l.Len() && found == ""; i++ {
				check(l.Get(i))
			}
		case fd.IsMap():
			v.Map().Range(func(_ protoreflect.MapKey, mv protoreflect.Value) bool {
				if fd.MapValue().Kind() == protoreflect.MessageKind {
					if a := protoOwnerAccount(mv.Message(), owner, in); a != "" {
						found = a
					}
				} else if fd.MapValue().Kind() == protoreflect.StringKind && in && namesOwner(mv.String(), owner) {
					found = mv.String()
				}
				return found == ""
			})
		default:
			check(v)
		}
		return found == ""
	})
	return found
}

// jsonOwnerAccount is protoOwnerAccount over a decoded JSON body.
func jsonOwnerAccount(v any, owner string, inAccount bool) string {
	switch x := v.(type) {
	case map[string]any:
		for k, e := range x {
			if a := jsonOwnerAccount(e, owner, inAccount || accountField(k)); a != "" {
				return a
			}
		}
	case []any:
		for _, e := range x {
			if a := jsonOwnerAccount(e, owner, inAccount); a != "" {
				return a
			}
		}
	case string:
		if inAccount && namesOwner(x, owner) {
			return x
		}
	}
	return ""
}

// ownerActAsGuard refuses a gRPC call naming the owner's account to a
// caller without the owner's credential.
func ownerActAsGuard(creds *metadata.Credentials) grpc.UnaryServerInterceptor {
	allowed := mayActAs(creds)
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		m, ok := req.(proto.Message)
		if !ok || creds == nil {
			return handler(ctx, req)
		}
		if a := protoOwnerAccount(m.ProtoReflect(), creds.Email, false); a != "" {
			md, _ := grpcmd.FromIncomingContext(ctx)
			if !allowed(bearerIn(md.Get("authorization")), a) {
				return nil, ownerActAsDenied(a)
			}
		}
		return handler(ctx, req)
	}
}

// bearerIn is the bearer token of Authorization values, "" for none.
func bearerIn(values []string) string {
	for _, v := range values {
		if scheme, tok, ok := strings.Cut(strings.TrimSpace(v), " "); ok && strings.EqualFold(scheme, "Bearer") {
			if tok = strings.TrimSpace(tok); tok != "" {
				return tok
			}
		}
	}
	return ""
}

// ownerActAsGuardJSON is ownerActAsGuard over JSON: a request body (or the
// access_token parameter's caller) naming the owner's account.
func ownerActAsGuardJSON(creds *metadata.Credentials, next http.Handler) http.Handler {
	allowed := mayActAs(creds)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if creds == nil || r.Body == nil || (r.Method != http.MethodPost && r.Method != http.MethodPut && r.Method != http.MethodPatch) ||
			!strings.Contains(strings.ToLower(r.Header.Get("Content-Type")), "json") && r.Header.Get("Content-Type") != "" {
			// A body that is not JSON (a function's source, an upload)
			// configures no account.
			next.ServeHTTP(w, r)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, maxGuardedBody+1))
		if err != nil {
			apierror.WriteJSON(w, status.Error(codes.InvalidArgument, "the request body could not be read"))
			return
		}
		if len(body) > maxGuardedBody {
			// Too large to look through: refused rather than passed on
			// unread.
			apierror.WriteJSON(w, status.Error(codes.InvalidArgument, "Request payload size exceeds the limit."))
			return
		}
		_ = r.Body.Close()
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.ContentLength = int64(len(body))
		var v any
		if json.Unmarshal(body, &v) == nil {
			if a := jsonOwnerAccount(v, creds.Email, false); a != "" {
				bearer := bearerIn(r.Header.Values("Authorization"))
				if bearer == "" {
					bearer = r.URL.Query().Get("access_token")
				}
				if !allowed(bearer, a) {
					apierror.WriteJSON(w, ownerActAsDenied(a))
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

// maxGuardedBody is the largest JSON configuration looked through.
const maxGuardedBody = 32 << 20

// ownerActAsGuarded are the services whose configurations name an account
// they mint tokens for.
type ownerActAsGuarded struct {
	tasks     *tasksService
	scheduler *schedulerService
	workflows *workflowsService
	run       *runService
}

// use installs the guard outermost on each.
func (g ownerActAsGuarded) use(creds *metadata.Credentials) {
	wrap := func(prev func(http.Handler) http.Handler) func(http.Handler) http.Handler {
		return outermost(prev, func(next http.Handler) http.Handler { return ownerActAsGuardJSON(creds, next) })
	}
	if s := g.tasks; s != nil {
		s.interpose = prepend(ownerActAsGuard(creds), s.interpose)
		s.wrapJSON = wrap(s.wrapJSON)
	}
	if s := g.scheduler; s != nil {
		s.interpose = prepend(ownerActAsGuard(creds), s.interpose)
		s.wrapJSON = wrap(s.wrapJSON)
	}
	if s := g.workflows; s != nil {
		s.interpose = prepend(ownerActAsGuard(creds), s.interpose)
		s.wrapJSON = wrap(s.wrapJSON)
	}
	if s := g.run; s != nil {
		s.interpose = prepend(ownerActAsGuard(creds), s.interpose)
		s.wrapJSON = wrap(s.wrapJSON)
	}
}
