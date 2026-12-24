package storage

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	grpcmd "google.golang.org/grpc/metadata"
	grpcstatus "google.golang.org/grpc/status"

	"github.com/cloudburrow/cloudburrow/internal/apiauth/apiauthtest"
	"github.com/cloudburrow/cloudburrow/internal/iamcheck"
	"github.com/cloudburrow/cloudburrow/internal/iameval"
	pb "github.com/cloudburrow/cloudburrow/internal/service/storage/storagev2pb"
)

// checkHost is the host's evaluator (iameval.ServeCheck) as `up` serves it
// on the Resource Manager port: apiauthtest's token and testBearer are the
// instance's own account, tok-reader is enforcedSA.
func checkHost(t *testing.T) *iamcheck.Client {
	t.Helper()
	e := &iameval.Enforcer{Eval: &iameval.Evaluator{Source: enforceSource{}}, On: func() bool { return true },
		CallerOf: func(b string) iameval.Caller {
			switch b {
			case "tok-reader":
				return iameval.Caller{Email: enforcedSA}
			case apiauthtest.Token(), testBearer:
				return iameval.Caller{Owner: true}
			}
			return iameval.Caller{Invalid: true}
		}}
	host := httptest.NewServer(http.HandlerFunc(e.ServeCheck))
	t.Cleanup(host.Close)
	hc := &http.Client{}
	t.Cleanup(hc.CloseIdleConnections)
	return &iamcheck.Client{Base: host.URL, Client: hc}
}

// authServer is a server with the host's evaluator for anonymous callers,
// and under enforcement for every caller.
func authServer(t *testing.T, enforce bool, o Options) (*Server, string) {
	t.Helper()
	c := checkHost(t)
	o.AnonymousCheck = c
	if enforce {
		o.IAMCheck = c
	}
	if o.Credentials == nil {
		o.Credentials = testCredentials(t)
	}
	if o.Hosts == nil {
		o.Hosts = []string{"storage.localhost"}
	}
	s, err := NewServer(o)
	if err != nil {
		t.Fatal(err)
	}
	h := httptest.NewServer(s)
	t.Cleanup(h.Close)
	return s, h.URL
}

// anon is a request with no credential at all.
func anon(t *testing.T, method, url, body string, hdr map[string]string) (int, string, http.Header) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := anonClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), resp.Header
}

const anonGetMsg = "Anonymous caller does not have storage.objects.get access to the Google Cloud Storage object. Permission 'storage.objects.get' denied on resource (or it may not exist)."

// TestAnonymousCallerIsAllUsers (#3413): with enforcement off and on, a
// request with no credential is allUsers: a private object is Google's
// 401 Anonymous caller over JSON, download and XML; once allUsers holds
// objectViewer (IAM) or the object's ACL grants allUsers (without uniform
// bucket-level access), it is read anonymously; a write stays refused.
func TestAnonymousCallerIsAllUsers(t *testing.T) {
	for _, enforce := range []bool{false, true} {
		name := "enforcement off"
		if enforce {
			name = "enforcement on"
		}
		t.Run(name, func(t *testing.T) {
			_, base := authServer(t, enforce, Options{})
			if code, b := raw(t, "POST", base+"/storage/v1/b?project=p", `{"name":"pub"}`); code != 200 {
				t.Fatalf("insert bucket with the instance's token: %d %s", code, b)
			}
			if code, b := raw(t, "POST", base+"/upload/storage/v1/b/pub/o?uploadType=media&name=a.txt", "hello"); code != 200 {
				t.Fatalf("upload with the instance's token: %d %s", code, b)
			}
			for _, u := range []string{"/storage/v1/b/pub/o/a.txt", "/storage/v1/b/pub/o/a.txt?alt=media", "/download/storage/v1/b/pub/o/a.txt?alt=media"} {
				code, b, h := anon(t, "GET", base+u, "", nil)
				if code != 401 || !strings.Contains(b, anonGetMsg) || !strings.Contains(b, `"required"`) {
					t.Errorf("anonymous GET %s of a private object = %d %s; want 401 %q", u, code, b, anonGetMsg)
				}
				if strings.Contains(b, "hello") || h.Get("Content-Type") == "text/plain" {
					t.Errorf("anonymous GET %s served the object: %s", u, b)
				}
			}
			if code, b, _ := anon(t, "GET", base+"/pub/a.txt", "", nil); code != 401 || !strings.Contains(b, "<Details>"+xmlEscape(anonGetMsg)+"</Details>") {
				t.Errorf("anonymous XML GET of a private object = %d %s", code, b)
			}
			if code, b, _ := anon(t, "GET", base+"/storage/v1/b?project=p", "", nil); code != 401 || !strings.Contains(b, "Anonymous caller does not have storage.buckets.list access to the Google Cloud project") {
				t.Errorf("anonymous buckets.list = %d %s", code, b)
			}
			// An object ACL granting allUsers, without uniform access.
			if code, b := raw(t, "POST", base+"/storage/v1/b/pub/o/a.txt/acl", `{"entity":"allUsers","role":"READER"}`); code != 200 {
				t.Fatalf("objectAccessControls.insert allUsers: %d %s", code, b)
			}
			if code, b, _ := anon(t, "GET", base+"/pub/a.txt", "", nil); code != 200 || b != "hello" {
				t.Errorf("anonymous XML GET with an allUsers ACL = %d %s", code, b)
			}
			if code, b := raw(t, "PATCH", base+"/storage/v1/b/pub", `{"iamConfiguration":{"uniformBucketLevelAccess":{"enabled":true}}}`); code != 200 {
				t.Fatalf("enable uniform bucket-level access: %d %s", code, b)
			}
			if code, b, _ := anon(t, "GET", base+"/pub/a.txt", "", nil); code != 401 {
				t.Errorf("anonymous XML GET with an allUsers ACL under uniform access = %d %s; want 401", code, b)
			}
			// allUsers in the bucket's IAM policy.
			pol := `{"bindings":[{"role":"roles/storage.objectViewer","members":["allUsers"]}]}`
			if code, b := raw(t, "PUT", base+"/storage/v1/b/pub/iam", pol); code != 200 {
				t.Fatalf("setIamPolicy allUsers: %d %s", code, b)
			}
			for _, u := range []string{"/storage/v1/b/pub/o/a.txt?alt=media", "/download/storage/v1/b/pub/o/a.txt?alt=media", "/pub/a.txt"} {
				if code, b, _ := anon(t, "GET", base+u, "", nil); code != 200 || b != "hello" {
					t.Errorf("anonymous GET %s of an allUsers object = %d %s", u, code, b)
				}
			}
			if code, b, _ := anon(t, "GET", base+"/storage/v1/b/pub/o", "", nil); code != 200 || !strings.Contains(b, "a.txt") {
				t.Errorf("anonymous objects.list with objectViewer = %d %s", code, b)
			}
			if code, b, _ := anon(t, "GET", base+"/storage/v1/b/pub/iam/testPermissions?permissions=storage.objects.get&permissions=storage.objects.delete", "", nil); code != 200 ||
				!strings.Contains(b, "storage.objects.get") || strings.Contains(b, "storage.objects.delete") {
				t.Errorf("anonymous testIamPermissions = %d %s; want storage.objects.get alone", code, b)
			}
			if code, b, _ := anon(t, "DELETE", base+"/storage/v1/b/pub/o/a.txt", "", nil); code != 401 ||
				!strings.Contains(b, "Anonymous caller does not have storage.objects.delete access") {
				t.Errorf("anonymous objects.delete = %d %s", code, b)
			}
			if code, b, _ := anon(t, "POST", base+"/upload/storage/v1/b/pub/o?uploadType=media&name=b.txt", "x", nil); code != 401 {
				t.Errorf("anonymous upload = %d %s; want 401", code, b)
			}
			if code, b := raw(t, "GET", base+"/storage/v1/b/pub/o/a.txt?alt=media", ""); code != 200 || b != "hello" {
				t.Errorf("GET with the instance's token = %d %s", code, b)
			}
		})
	}
}

// TestAnonymousWithoutEvaluatorFailsClosed: with no host to evaluate
// allUsers, every anonymous request is refused, whatever the object.
func TestAnonymousWithoutEvaluatorFailsClosed(t *testing.T) {
	h := newTestServer(t)
	raw(t, "POST", h.URL+"/storage/v1/b?project=p", `{"name":"closed"}`)
	raw(t, "POST", h.URL+"/upload/storage/v1/b/closed/o?uploadType=media&name=a.txt", "hello")
	raw(t, "POST", h.URL+"/storage/v1/b/closed/o/a.txt/acl", `{"entity":"allUsers","role":"READER"}`)
	for _, u := range []string{"/storage/v1/b/closed/o/a.txt?alt=media", "/closed/a.txt", "/storage/v1/b?project=p"} {
		if code, b, _ := anon(t, "GET", h.URL+u, "", nil); code != 401 || strings.Contains(b, "hello") {
			t.Errorf("anonymous GET %s with no evaluator = %d %s; want 401", u, code, b)
		}
	}
}

// TestCredentialMustBeTheInstances (#3413): a credential the process's
// verifier refuses is Google's 401 Invalid Credentials, as JSON, as XML
// and over the access_token parameter; the instance's token is served.
func TestCredentialMustBeTheInstances(t *testing.T) {
	h := newTestServer(t)
	raw(t, "POST", h.URL+"/storage/v1/b?project=p", `{"name":"creds"}`)
	for _, auth := range []string{"Bearer ya29.not-this-instance", "Basic Zm9vOmJhcg==", "Bearer "} {
		code, b, hdr := anon(t, "GET", h.URL+"/storage/v1/b/creds", "", map[string]string{"Authorization": auth})
		if code != 401 || !strings.Contains(b, `"message":"Invalid Credentials"`) || !strings.Contains(b, `"reason":"authError"`) ||
			!strings.HasPrefix(hdr.Get("WWW-Authenticate"), "Bearer") {
			t.Errorf("JSON with %q = %d %s %v; want 401 Invalid Credentials", auth, code, b, hdr)
		}
		code, b, _ = anon(t, "GET", h.URL+"/creds", "", map[string]string{"Authorization": auth})
		if code != 401 || xmlCode(b) != "AuthenticationRequired" || !strings.Contains(b, "Invalid Credentials") {
			t.Errorf("XML with %q = %d %s; want 401 AuthenticationRequired", auth, code, b)
		}
	}
	if code, b, _ := anon(t, "GET", h.URL+"/storage/v1/b/creds?access_token=ya29.forged", "", nil); code != 401 || !strings.Contains(b, "Invalid Credentials") {
		t.Errorf("a forged access_token = %d %s", code, b)
	}
	if code, b, _ := anon(t, "GET", h.URL+"/storage/v1/b/creds?access_token="+url.QueryEscape(apiauthtest.Token()), "", nil); code != 200 {
		t.Errorf("the instance's access_token = %d %s", code, b)
	}
	if code, b := raw(t, "GET", h.URL+"/storage/v1/b/creds", ""); code != 200 {
		t.Errorf("the instance's token = %d %s", code, b)
	}
	if code, b, _ := anon(t, "GET", h.URL+"/creds", "", map[string]string{"Authorization": apiauthtest.Bearer()}); code != 200 {
		t.Errorf("XML with the instance's token = %d %s", code, b)
	}
}

// TestCloudBurrowPathsNeedCredential: CloudBurrow's own paths and the
// Storage Control API serve no anonymous caller; a CORS preflight is
// answered without one.
func TestCloudBurrowPathsNeedCredential(t *testing.T) {
	_, base := authServer(t, false, Options{CORSAllowOrigins: []string{"https://app.example"}})
	for _, p := range []string{statePath, eventsPath, ProjectNumbersPath, ChannelsPath, CloudBuildLogsPath + "?project=p&bucket=1.cloudbuild-logs.googleusercontent.com&name=x",
		"/v2/projects/_/buckets/b/anywhereCaches"} {
		code, b, _ := anon(t, "GET", base+p, "", nil)
		if code != 401 || !strings.Contains(b, "Request is missing required authentication credential") {
			t.Errorf("anonymous GET %s = %d %s; want 401 missing credential", p, code, b)
		}
	}
	if code, b, _ := anon(t, "POST", base+"/storage/v1/channels/stop", `{"id":"x","resourceId":"y"}`, map[string]string{"Content-Type": "application/json"}); code != 401 {
		t.Errorf("anonymous channels.stop = %d %s; want 401", code, b)
	}
	code, _, hdr := anon(t, "OPTIONS", base+"/storage/v1/b/x/o", "", map[string]string{"Origin": "https://app.example", "Access-Control-Request-Method": "GET"})
	if code >= 400 || hdr.Get("Access-Control-Allow-Origin") != "https://app.example" {
		t.Errorf("anonymous CORS preflight = %d %v; want it answered", code, hdr)
	}
}

// TestSignedURLWithoutBearer: a V4 HMAC signed URL is served with no
// bearer, with enforcement off as is, and with enforcement on as its
// signer: refused until the signer holds the permission.
func TestSignedURLWithoutBearer(t *testing.T) {
	for _, enforce := range []bool{false, true} {
		_, base := authServer(t, enforce, Options{})
		raw(t, "POST", base+"/storage/v1/b?project=p", `{"name":"signed"}`)
		raw(t, "POST", base+"/upload/storage/v1/b/signed/o?uploadType=media&name=s.txt", "classified")
		id, secret := hmacKeyFor(t, base)
		u := signHMACV4(t, base, "/signed/s.txt", id, secret, time.Now(), 300)
		code, b, _ := anon(t, "GET", u, "", nil)
		if !enforce {
			if code != 200 || b != "classified" {
				t.Errorf("signed URL without a bearer, enforcement off = %d %s", code, b)
			}
			continue
		}
		if code != 403 || !strings.Contains(b, "signer@p.iam.gserviceaccount.com does not have storage.objects.get access") {
			t.Errorf("signed URL of a signer without a role, enforcement on = %d %s; want 403 naming the signer", code, b)
		}
		pol := `{"bindings":[{"role":"roles/storage.objectViewer","members":["serviceAccount:signer@p.iam.gserviceaccount.com"]}]}`
		if code, b := raw(t, "PUT", base+"/storage/v1/b/signed/iam", pol); code != 200 {
			t.Fatalf("setIamPolicy: %d %s", code, b)
		}
		if code, b, _ := anon(t, "GET", u, "", nil); code != 200 || b != "classified" {
			t.Errorf("signed URL of an objectViewer signer, enforcement on = %d %s", code, b)
		}
	}
}

// TestSignedParametersOnJSONAreNotASigner: a JSON request carrying a
// signed URL's parameters is not verified, so it is the anonymous caller,
// not the account it names.
func TestSignedParametersOnJSONAreNotASigner(t *testing.T) {
	_, base := authServer(t, true, Options{})
	raw(t, "POST", base+"/storage/v1/b?project=p", `{"name":"forge"}`)
	raw(t, "POST", base+"/upload/storage/v1/b/forge/o?uploadType=media&name=a.txt", "x")
	code, b, _ := anon(t, "GET", base+"/storage/v1/b/forge/o/a.txt?GoogleAccessId=owner@p.iam.gserviceaccount.com&Signature=AAAA&Expires=9999999999", "", nil)
	if code != 401 || !strings.Contains(b, "Anonymous caller") {
		t.Errorf("JSON with unverified signed parameters = %d %s; want 401 Anonymous caller", code, b)
	}
}

// TestResumableSessionURIIsItsCredential: a session started with the
// instance's token takes its chunks without one, as Google's session URI
// does; a session ID that does not exist is still not found.
func TestResumableSessionURIIsItsCredential(t *testing.T) {
	_, base := authServer(t, false, Options{})
	raw(t, "POST", base+"/storage/v1/b?project=p", `{"name":"sess"}`)
	req, _ := http.NewRequest("POST", base+"/upload/storage/v1/b/sess/o?uploadType=resumable&name=r.txt", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	loc := resp.Header.Get("Location")
	if resp.StatusCode != 200 || loc == "" {
		t.Fatalf("start = %d %q", resp.StatusCode, loc)
	}
	if code, b, _ := anon(t, "PUT", loc, "chunked", map[string]string{"Content-Range": "bytes 0-6/7"}); code != 200 {
		t.Errorf("anonymous chunk to the session URI = %d %s", code, b)
	}
	if code, b := raw(t, "GET", base+"/storage/v1/b/sess/o/r.txt?alt=media", ""); code != 200 || b != "chunked" {
		t.Errorf("the uploaded object = %d %s", code, b)
	}
	if code, _, _ := anon(t, "PUT", base+"/upload/storage/v1/b/sess/o?uploadType=resumable&upload_id=forged", "x", nil); code != 404 {
		t.Errorf("anonymous chunk to an unknown session = %d; want 404", code)
	}
}

// TestFormPostWithoutBearer: an unsigned form upload is the anonymous
// caller's, refused until allUsers may create objects.
func TestFormPostWithoutBearer(t *testing.T) {
	_, base := authServer(t, false, Options{})
	raw(t, "POST", base+"/storage/v1/b?project=p", `{"name":"forms"}`)
	post := func() (int, string) {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		_ = mw.WriteField("key", "f.txt")
		fw, _ := mw.CreateFormFile("file", "f.txt")
		_, _ = io.WriteString(fw, "form")
		_ = mw.Close()
		code, b, _ := anon(t, "POST", base+"/forms", buf.String(), map[string]string{"Content-Type": mw.FormDataContentType()})
		return code, b
	}
	if code, b := post(); code != 401 || !strings.Contains(b, "Anonymous caller does not have storage.objects.create access") {
		t.Errorf("anonymous unsigned form = %d %s; want 401", code, b)
	}
	pol := `{"bindings":[{"role":"roles/storage.objectCreator","members":["allUsers"]}]}`
	if code, b := raw(t, "PUT", base+"/storage/v1/b/forms/iam", pol); code != 200 {
		t.Fatalf("setIamPolicy: %d %s", code, b)
	}
	if code, b := post(); code >= 300 {
		t.Errorf("anonymous unsigned form with allUsers objectCreator = %d %s", code, b)
	}
}

// TestGRPCNeedsCredential: the gRPC API serves no anonymous caller and no
// credential the instance did not issue (UNAUTHENTICATED); the instance's
// token is served.
func TestGRPCNeedsCredential(t *testing.T) {
	s, err := NewServer(Options{})
	if err != nil {
		t.Fatal(err)
	}
	addr := grpcFixture(t, s)
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	c := pb.NewStorageClient(conn)
	req := &pb.GetBucketRequest{Name: "projects/_/buckets/nope"}
	_, err = c.GetBucket(context.Background(), req)
	if grpcstatus.Code(err) != codes.Unauthenticated || !strings.Contains(grpcstatus.Convert(err).Message(), "missing required authentication credential") {
		t.Errorf("anonymous GetBucket = %v; want UNAUTHENTICATED missing credential", err)
	}
	bad := grpcmd.AppendToOutgoingContext(context.Background(), "authorization", "Bearer forged")
	if _, err := c.GetBucket(bad, req); grpcstatus.Code(err) != codes.Unauthenticated || !strings.Contains(grpcstatus.Convert(err).Message(), "invalid authentication credentials") {
		t.Errorf("GetBucket with a forged token = %v; want UNAUTHENTICATED invalid", err)
	}
	ok := grpcmd.AppendToOutgoingContext(context.Background(), "authorization", apiauthtest.Bearer())
	if _, err := c.GetBucket(ok, req); grpcstatus.Code(err) != codes.NotFound {
		t.Errorf("GetBucket with the instance's token = %v; want NOT_FOUND", err)
	}
}

// TestBatchPartsAreCheckedAnonymously: a batch without a credential is
// served, and each of its calls is the anonymous caller's.
func TestBatchPartsAreCheckedAnonymously(t *testing.T) {
	_, base := authServer(t, false, Options{})
	raw(t, "POST", base+"/storage/v1/b?project=p", `{"name":"batched"}`)
	body := "--b\r\nContent-Type: application/http\r\nContent-ID: <1>\r\n\r\nGET /storage/v1/b/batched HTTP/1.1\r\n\r\n--b--\r\n"
	code, b, _ := anon(t, "POST", base+batchPath, body, map[string]string{"Content-Type": "multipart/mixed; boundary=b"})
	if code != 200 || !strings.Contains(b, "HTTP/1.1 401") || !strings.Contains(b, "Anonymous caller does not have storage.buckets.get access") {
		t.Errorf("anonymous batch = %d %s; want its call 401 Anonymous caller", code, b)
	}
}

// signHMACHeaderV4 is an XML request's headers signed with an HMAC key in
// the Authorization header (GOOG4-HMAC-SHA256), as interoperable clients
// sign: host and x-goog-date, an unsigned payload.
func signHMACHeaderV4(base, method, path, accessID, secret string, at time.Time) map[string]string {
	u, _ := url.Parse(base)
	date := at.UTC().Format("20060102T150405Z")
	scope := at.UTC().Format("20060102") + "/auto/storage/goog4_request"
	canonical := strings.Join([]string{method, path, "", "host:" + u.Host, "x-goog-date:" + date, "", "host;x-goog-date", "UNSIGNED-PAYLOAD"}, "\n")
	sum := sha256.Sum256([]byte(canonical))
	sts := "GOOG4-HMAC-SHA256\n" + date + "\n" + scope + "\n" + hex.EncodeToString(sum[:])
	mac := func(k []byte, d string) []byte { m := hmac.New(sha256.New, k); m.Write([]byte(d)); return m.Sum(nil) }
	k := mac([]byte("GOOG4"+secret), at.UTC().Format("20060102"))
	for _, p := range []string{"auto", "storage", "goog4_request"} {
		k = mac(k, p)
	}
	return map[string]string{
		"X-Goog-Date":   date,
		"Authorization": "GOOG4-HMAC-SHA256 Credential=" + accessID + "/" + scope + ", SignedHeaders=host;x-goog-date, Signature=" + hex.EncodeToString(mac(k, sts)),
	}
}
