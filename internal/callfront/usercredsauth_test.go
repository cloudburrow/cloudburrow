package callfront

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	admin "cloud.google.com/go/firestore/apiv1/admin"
	adminpb "cloud.google.com/go/firestore/apiv1/admin/adminpb"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"
	"google.golang.org/api/option"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/cloudburrow/cloudburrow/internal/iamcheck"
)

const frontBearer = "cbl_front-test-token"

// passwords answers every user credentials call with a password.
type passwords struct {
	adminpb.UnimplementedFirestoreAdminServer
}

func (passwords) CreateUserCreds(_ context.Context, req *adminpb.CreateUserCredsRequest) (*adminpb.UserCreds, error) {
	return &adminpb.UserCreds{Name: req.GetParent() + "/userCreds/" + req.GetUserCredsId(), SecurePassword: "pw"}, nil
}

func (passwords) ResetUserPassword(_ context.Context, req *adminpb.ResetUserPasswordRequest) (*adminpb.UserCreds, error) {
	return &adminpb.UserCreds{Name: req.GetName(), SecurePassword: "pw2"}, nil
}

func (passwords) GetUserCreds(_ context.Context, req *adminpb.GetUserCredsRequest) (*adminpb.UserCreds, error) {
	return &adminpb.UserCreds{Name: req.GetName()}, nil
}

// frontWith serves passwords through UserCredsAuth over gRPC (h2c) and
// REST, asking a host that accepts frontBearer alone.
func frontWith(t *testing.T, creds *iamcheck.Credentials) string {
	t.Helper()
	g := grpc.NewServer()
	adminpb.RegisterFirestoreAdminServer(g, passwords{})
	rest := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"securePassword":"pw"}`))
	})
	mux := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc") {
			g.ServeHTTP(w, r)
			return
		}
		rest.ServeHTTP(w, r)
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: h2c.NewHandler(UserCredsAuth(creds, mux), &http2.Server{})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close(); g.Stop() })
	return ln.Addr().String()
}

func hostAccepting(t *testing.T) *iamcheck.Credentials {
	t.Helper()
	h := httptest.NewServer(iamcheck.CredentialHandler(func(tok string) bool { return tok == frontBearer }))
	t.Cleanup(h.Close)
	return &iamcheck.Credentials{Base: h.URL}
}

type bearer string

func (b bearer) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	return map[string]string{"authorization": "Bearer " + string(b)}, nil
}

func (bearer) RequireTransportSecurity() bool { return false }

func adminClient(t *testing.T, addr, tok string) *admin.FirestoreAdminClient {
	t.Helper()
	opts := []option.ClientOption{option.WithEndpoint(addr), option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials()))}
	if tok != "" {
		opts = append(opts, option.WithGRPCDialOption(grpc.WithPerRPCCredentials(bearer(tok))))
	}
	c, err := admin.NewFirestoreAdminClient(context.Background(), opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// TestUserCredsNeedCredential (#3386): CreateUserCreds and ResetUserPassword
// answer a password, so the official client is refused UNAUTHENTICATED
// without a credential or with one the host did not issue, and served with
// the instance's; other methods are unchanged. Over REST the same, with
// Google's JSON 401. Without a host every caller is refused.
func TestUserCredsNeedCredential(t *testing.T) {
	addr := frontWith(t, hostAccepting(t))
	ctx := context.Background()
	const db = "projects/p/databases/d"
	for _, tc := range []struct{ name, tok string }{{"no credential", ""}, {"foreign", "ya29.foreign"}, {"owner", "owner"}} {
		c := adminClient(t, addr, tc.tok)
		if _, err := c.CreateUserCreds(ctx, &adminpb.CreateUserCredsRequest{Parent: db, UserCredsId: "user-a"}); status.Code(err) != codes.Unauthenticated {
			t.Errorf("%s: CreateUserCreds = %v; want UNAUTHENTICATED", tc.name, err)
		}
		if _, err := c.ResetUserPassword(ctx, &adminpb.ResetUserPasswordRequest{Name: db + "/userCreds/user-a"}); status.Code(err) != codes.Unauthenticated {
			t.Errorf("%s: ResetUserPassword = %v; want UNAUTHENTICATED", tc.name, err)
		}
		if _, err := c.GetUserCreds(ctx, &adminpb.GetUserCredsRequest{Name: db + "/userCreds/user-a"}); err != nil {
			t.Errorf("%s: GetUserCreds = %v; want it served", tc.name, err)
		}
	}
	// Without a credential the status carries Google's ErrorInfo.
	_, err := adminClient(t, addr, "").CreateUserCreds(ctx, &adminpb.CreateUserCredsRequest{Parent: db, UserCredsId: "user-a"})
	var info *errdetails.ErrorInfo
	for _, d := range status.Convert(err).Details() {
		if ei, ok := d.(*errdetails.ErrorInfo); ok {
			info = ei
		}
	}
	if info.GetReason() != "CREDENTIALS_MISSING" || info.GetMetadata()["service"] != "firestore.googleapis.com" ||
		info.GetMetadata()["method"] != "google.firestore.admin.v1.FirestoreAdmin.CreateUserCreds" {
		t.Errorf("CreateUserCreds without a credential: ErrorInfo = %v; want CREDENTIALS_MISSING for its method", info)
	}
	c := adminClient(t, addr, frontBearer)
	if uc, err := c.CreateUserCreds(ctx, &adminpb.CreateUserCredsRequest{Parent: db, UserCredsId: "user-a"}); err != nil || uc.GetSecurePassword() == "" {
		t.Errorf("CreateUserCreds with the instance's token = %v, %v", uc, err)
	}
	if uc, err := c.ResetUserPassword(ctx, &adminpb.ResetUserPasswordRequest{Name: db + "/userCreds/user-a"}); err != nil || uc.GetSecurePassword() == "" {
		t.Errorf("ResetUserPassword with the instance's token = %v, %v", uc, err)
	}

	post := func(path, auth string) (int, string) {
		req, _ := http.NewRequest(http.MethodPost, "http://"+addr+path, strings.NewReader(`{}`))
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b := new(strings.Builder)
		buf := make([]byte, 4096)
		for {
			n, err := resp.Body.Read(buf)
			b.Write(buf[:n])
			if err != nil {
				break
			}
		}
		return resp.StatusCode, b.String()
	}
	for _, p := range []string{"/v1/" + db + "/userCreds?userCredsId=user-b", "/v1/" + db + "/userCreds/user-b:resetPassword"} {
		if code, body := post(p, ""); code != 401 || !strings.Contains(body, "CREDENTIALS_MISSING") || strings.Contains(body, "securePassword") {
			t.Errorf("REST %s without a credential = %d %s", p, code, body)
		}
		if code, body := post(p, "Bearer ya29.foreign"); code != 401 || strings.Contains(body, "securePassword") {
			t.Errorf("REST %s with a foreign token = %d %s", p, code, body)
		}
		if code, body := post(p, "Bearer "+frontBearer); code != 200 || !strings.Contains(body, "securePassword") {
			t.Errorf("REST %s with the instance's token = %d %s", p, code, body)
		}
	}

	closed := adminClient(t, frontWith(t, nil), frontBearer)
	if _, err := closed.CreateUserCreds(ctx, &adminpb.CreateUserCredsRequest{Parent: db, UserCredsId: "user-a"}); status.Code(err) != codes.Unauthenticated {
		t.Errorf("no host: CreateUserCreds = %v; want UNAUTHENTICATED", err)
	}
}
