package callfront

import (
	"encoding/base64"
	"net/http"
	"regexp"
	"strings"

	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/cloudburrow/cloudburrow/internal/iamcheck"
	"github.com/cloudburrow/cloudburrow/internal/netfwd"
	"github.com/cloudburrow/cloudburrow/internal/service/secrets"
)

// Firestore's user credentials answer a password (#3386).
//
// CreateUserCreds and ResetUserPassword return the user's generated
// password, so, as Secret Manager's payloads do (#3385), they are served
// only to a caller presenting a bearer credential the instance issued,
// which the front asks the host about (iamcheck.Credentials). There is no
// setting that turns this off; without a host to ask every caller is
// refused. The check runs ahead of IAM enforcement's gate, which passes a
// call on with the owner's token in place of the caller's.

const firestoreAPI = "firestore.googleapis.com"

// userCredsMethods are the gRPC methods, by full name, with the names
// ErrorInfo gives them.
var userCredsMethods = map[string]string{
	"/google.firestore.admin.v1.FirestoreAdmin/CreateUserCreds":   "google.firestore.admin.v1.FirestoreAdmin.CreateUserCreds",
	"/google.firestore.admin.v1.FirestoreAdmin/ResetUserPassword": "google.firestore.admin.v1.FirestoreAdmin.ResetUserPassword",
}

var (
	// POST /v1/{parent=projects/*/databases/*}/userCreds
	userCredsCreatePath = regexp.MustCompile(`^/v1/projects/[^/]+/databases/[^/]+/userCreds$`)
	// POST /v1/{name=projects/*/databases/*/userCreds/*}:resetPassword
	userCredsResetPath = regexp.MustCompile(`^/v1/projects/[^/]+/databases/[^/]+/userCreds/[^/:]+:resetPassword$`)
)

// userCredsMethod is the guarded method r calls, "" for none.
func userCredsMethod(r *http.Request) (string, bool) {
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc") {
		m, ok := userCredsMethods[r.URL.Path]
		return m, ok
	}
	if r.Method != http.MethodPost {
		return "", false
	}
	switch {
	case userCredsCreatePath.MatchString(r.URL.Path):
		return userCredsMethods["/google.firestore.admin.v1.FirestoreAdmin/CreateUserCreds"], true
	case userCredsResetPath.MatchString(r.URL.Path):
		return userCredsMethods["/google.firestore.admin.v1.FirestoreAdmin/ResetUserPassword"], true
	}
	return "", false
}

// UserCredsAuth refuses CreateUserCreds and ResetUserPassword, over gRPC
// and REST, to a caller whose bearer credential creds (the host) does not
// accept.
func UserCredsAuth(creds *iamcheck.Credentials, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, guarded := userCredsMethod(r)
		if !guarded {
			next.ServeHTTP(w, r)
			return
		}
		check := func(tok string) bool { return creds.Accepts(r.Context(), tok) }
		if strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc") {
			if err := secrets.AuthorizeBearer(check, firestoreAPI, method, r.Header.Values("Authorization")); err != nil {
				st := status.Convert(err)
				// The ErrorInfo (CREDENTIALS_MISSING) goes with the
				// status, as Google sends it.
				if b, merr := proto.Marshal(st.Proto()); merr == nil {
					w.Header().Set("Grpc-Status-Details-Bin", base64.RawStdEncoding.EncodeToString(b))
				}
				netfwd.WriteGRPCStatus(w, int(st.Code()), st.Message())
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		secrets.BearerHandler(check, firestoreAPI, method, func(*http.Request) bool { return true }, next).ServeHTTP(w, r)
	})
}
