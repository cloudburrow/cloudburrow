package pubsubfront

import (
	"context"
	"net/http"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/cloudburrow/cloudburrow/internal/iamcheck"
)

// Naming the instance's own account as a push subscription's OIDC token
// account needs the owner's credential (#3386), whatever --iam-enforcement.
// The relay mints that account's ID token for every push and sends it to
// the subscription's endpoint, and the instance's own account's ID token
// is the owner at Cloud Run's invoke check. On Google, setting the account
// needs iam.serviceAccounts.actAs on it, which a caller without
// credentials never holds. The front cannot tell the owner's credential
// itself, so it asks the host (iamcheck.ActAsPath) about every account a
// request attaches; the host allows any account but the owner's, which
// only the owner may name. Without a host to ask, no account is attached.

// UseOwnerCheck makes the front ask c whether a caller may attach an
// account (nil: no account may be attached).
func (f *Front) UseOwnerCheck(c *iamcheck.Credentials) { f.ownerCheck = c }

// authorizeOwnerActAs refuses a request attaching an account the host
// does not let the caller name.
func (f *Front) authorizeOwnerActAs(ctx context.Context, method string, m protoreflect.Message) error {
	path, ok := psActAs[method]
	if !ok || m == nil {
		return nil
	}
	if method == subscriber+"UpdateSubscription" && !pushConfigMasked(m) {
		return nil
	}
	account := stringField(m, path)
	if account == "" {
		return nil
	}
	if !f.ownerCheck.MayActAs(ctx, bearerOf(ctx), account) {
		return denied()
	}
	return nil
}

// ownerActAs checks a gRPC call that may attach an account, on its first
// frame, and returns a stream that replays it.
func (f *Front) ownerActAs(ss grpc.ServerStream, method string) (grpc.ServerStream, error) {
	if _, ok := psActAs[method]; !ok {
		return ss, nil
	}
	var first frame
	if err := ss.RecvMsg(&first); err != nil {
		return nil, err
	}
	if err := f.authorizeOwnerActAs(ss.Context(), method, requestOf(method, first)); err != nil {
		return nil, err
	}
	return &replayStream{ServerStream: ss, first: first}, nil
}

// restOwnerActAs is ownerActAs for a REST request.
func (f *Front) restOwnerActAs(r *http.Request) error {
	full, fields, ok := pubsubMatcher().Match(r)
	if !ok {
		return nil
	}
	if _, attaches := psActAs[full]; !attaches {
		return nil
	}
	msg := inputOf(full)
	if msg == nil {
		return nil
	}
	if r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodPatch {
		body, err := readBody(r)
		if err != nil {
			return err
		}
		if len(body) > 0 {
			_ = restJSON.Unmarshal(body, msg.Interface())
		}
	}
	for path, v := range fields {
		setString(msg, path, v)
	}
	return f.authorizeOwnerActAs(withBearer(r).Context(), full, msg)
}
