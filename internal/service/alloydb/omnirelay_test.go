package alloydb

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	aiplatform "cloud.google.com/go/aiplatform/apiv1"
	"cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	grpcoauth "google.golang.org/grpc/credentials/oauth"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

// fakeLocalAI stands in for the local Agent Platform endpoint: the gRPC
// PredictionService and the REST routes on one plaintext port, as
// vertexai's (h2c). It records the Authorization each request carried.
type fakeLocalAI struct {
	aiplatformpb.UnimplementedPredictionServiceServer
	mu    sync.Mutex
	auths []string
	paths []string
}

func (f *fakeLocalAI) seen(auth, path string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.auths = append(f.auths, auth)
	f.paths = append(f.paths, path)
}

func (f *fakeLocalAI) Predict(ctx context.Context, req *aiplatformpb.PredictRequest) (*aiplatformpb.PredictResponse, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	f.seen(strings.Join(md.Get("authorization"), ","), "Predict "+req.GetEndpoint())
	if strings.Contains(req.GetEndpoint(), "missing") {
		return nil, status.Error(codes.NotFound, "Publisher Model `missing` not found.")
	}
	v, _ := structpb.NewValue(map[string]any{"embeddings": map[string]any{"values": []any{0.25, 0.5}}})
	return &aiplatformpb.PredictResponse{Predictions: []*structpb.Value{v}}, nil
}

func (f *fakeLocalAI) GenerateContent(ctx context.Context, req *aiplatformpb.GenerateContentRequest) (*aiplatformpb.GenerateContentResponse, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	f.seen(strings.Join(md.Get("authorization"), ","), "GenerateContent "+req.GetModel())
	if strings.Contains(req.GetModel(), "busy") {
		return nil, status.Error(codes.ResourceExhausted, "Quota exceeded.")
	}
	return &aiplatformpb.GenerateContentResponse{Candidates: []*aiplatformpb.Candidate{{Content: &aiplatformpb.Content{Role: "model",
		Parts: []*aiplatformpb.Part{{Data: &aiplatformpb.Part_Text{Text: "a burrow"}}}}}}}, nil
}

func startFakeLocalAI(t *testing.T) (*fakeLocalAI, string) {
	t.Helper()
	f := &fakeLocalAI{}
	g := grpc.NewServer()
	aiplatformpb.RegisterPredictionServiceServer(g, f)
	rest := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.seen(r.Header.Get("Authorization"), r.URL.Path)
		if strings.Contains(r.URL.Path, "missing") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":{"code":404,"message":"not found","status":"NOT_FOUND"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"predictions":[{"embeddings":{"values":[0.25,0.5]}}]}`)
	})
	h := h2c.NewHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 2 && strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc") {
			g.ServeHTTP(w, r)
			return
		}
		rest.ServeHTTP(w, r)
	}), &http2.Server{})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return f, strings.TrimPrefix(srv.URL, "http://")
}

// relayClients are the transports of a client that resolves every Google
// name to the relay: its HTTP client (for the token endpoint and REST)
// and its gRPC dialer. They never dial anything else.
func relayClients(t *testing.T, s *Server, relay string) (*http.Client, *x509.CertPool) {
	t.Helper()
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM([]byte(s.CACertPEM())) {
		t.Fatal("the AlloyDB CA does not parse")
	}
	dial := func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, relay)
	}
	return &http.Client{Transport: &http.Transport{Proxy: nil, DialContext: dial, ForceAttemptHTTP2: true,
		TLSClientConfig: &tls.Config{RootCAs: pool}}}, pool
}

// TestOmniRelayServesTheOfficialClients2290 (#2290): the relay an Omni
// server's ML agent signs in to. Its key file is a service account key
// the official oauth2/google library reads; the library's JWT-bearer
// grant at oauth2.googleapis.com/token gets an access token, and its
// self-signed JWT is taken too. The official Vertex AI client, over gRPC
// and REST, reaches the local endpoint through it (as the server's
// service agent, #3413, never with the relay's token), and each call is the server's model_call_count, an error its
// model_error_count; a call without a token is UNAUTHENTICATED and not
// counted, and the relay answers no other name.
func TestOmniRelayServesTheOfficialClients2290(t *testing.T) {
	s, server := mlTestServer(t)
	f, local := startFakeLocalAI(t)
	keys := t.TempDir()
	r, err := s.ServeOmniRelay("127.0.0.1:0", keys)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	key, err := r.Key(server, "p")
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := r.Key(server, "p"); string(again) != string(key) {
		t.Error("a second Key made a new key")
	}
	if fi, err := os.Stat(filepath.Join(keys, server+".json")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("the key file: %v %v", fi, err)
	}
	var kf map[string]string
	_ = json.Unmarshal(key, &kf)
	if kf["type"] != "service_account" || kf["token_uri"] != "https://oauth2.googleapis.com/token" ||
		kf["client_email"] != server+"@p.iam.gserviceaccount.com" {
		t.Errorf("the key file: %v", kf)
	}

	hc, pool := relayClients(t, s, r.Addr())
	ctx := context.WithValue(context.Background(), oauth2.HTTPClient, hc)
	creds, err := google.CredentialsFromJSONWithType(ctx, key, google.ServiceAccount, "https://www.googleapis.com/auth/cloud-platform")
	if err != nil {
		t.Fatal(err)
	}
	tok, err := creds.TokenSource.Token()
	if err != nil {
		t.Fatalf("the JWT-bearer grant: %v", err)
	}
	if !strings.HasPrefix(tok.AccessToken, "ya29.") || tok.Expiry.IsZero() {
		t.Errorf("the token: %+v", tok)
	}

	// No local endpoint: refused, nothing counted.
	conn, err := grpc.NewClient("passthrough:///us-central1-aiplatform.googleapis.com:443",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "tcp", r.Addr())
		}),
		grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{RootCAs: pool, ServerName: "us-central1-aiplatform.googleapis.com"})),
		grpc.WithPerRPCCredentials(grpcoauth.TokenSource{TokenSource: creds.TokenSource}))
	if err != nil {
		t.Fatal(err)
	}
	pc, err := aiplatform.NewPredictionClient(ctx, option.WithGRPCConn(conn))
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	const loc = "projects/p/locations/us-central1"
	embed := loc + "/publishers/google/models/text-embedding-005"
	if _, err := pc.Predict(ctx, &aiplatformpb.PredictRequest{Endpoint: embed}); status.Code(err) != codes.Unavailable ||
		!strings.Contains(err.Error(), "local Agent Platform endpoint") {
		t.Errorf("Predict with no local endpoint: %v", err)
	}
	if st := s.MLTelemetry(server); len(st.Calls) != 0 {
		t.Errorf("a call not sent was counted: %+v", st.Calls)
	}
	s.SetMLBackends(MLBackends{LocalAI: func() string { return local },
		AgentToken: func(server string) string { return "agent-of-" + server }})

	in, _ := structpb.NewValue(map[string]any{"content": "burrow"})
	resp, err := pc.Predict(ctx, &aiplatformpb.PredictRequest{Endpoint: embed, Instances: []*structpb.Value{in}})
	if err != nil || len(resp.GetPredictions()) != 1 {
		t.Fatalf("Predict: %v %v", resp, err)
	}
	if _, err := pc.Predict(ctx, &aiplatformpb.PredictRequest{Endpoint: loc + "/publishers/google/models/missing-embedding"}); status.Code(err) != codes.NotFound {
		t.Errorf("Predict of a model the endpoint does not serve: %v", err)
	}
	gc, err := pc.GenerateContent(ctx, &aiplatformpb.GenerateContentRequest{Model: "projects/p/locations/global/publishers/google/models/gemma-local",
		Contents: []*aiplatformpb.Content{{Role: "user", Parts: []*aiplatformpb.Part{{Data: &aiplatformpb.Part_Text{Text: "hi"}}}}}})
	if err != nil || gc.GetCandidates()[0].GetContent().GetParts()[0].GetText() != "a burrow" {
		t.Errorf("GenerateContent: %v %v", gc, err)
	}
	if _, err := pc.GenerateContent(ctx, &aiplatformpb.GenerateContentRequest{Model: "projects/p/locations/global/publishers/google/models/gemini-busy"}); status.Code(err) != codes.ResourceExhausted {
		t.Errorf("GenerateContent of a busy model: %v", err)
	}

	// REST, with Google's self-signed JWT in place of an access token.
	jwt, err := google.JWTAccessTokenSourceWithScope(key, "https://www.googleapis.com/auth/cloud-platform")
	if err != nil {
		t.Fatal(err)
	}
	// The Vertex AI Go client has no REST transport for
	// PredictionService: its REST surface, through the official oauth2
	// transport.
	rest := &http.Client{Transport: &oauth2.Transport{Source: jwt, Base: hc.Transport}}
	post := func(path string) int {
		res, err := rest.Post("https://us-central1-aiplatform.googleapis.com/v1/"+path, "application/json",
			strings.NewReader(`{"instances":[{"content":"burrow"}]}`))
		if err != nil {
			t.Fatalf("REST %s: %v", path, err)
		}
		_, _ = io.Copy(io.Discard, res.Body)
		_ = res.Body.Close()
		return res.StatusCode
	}
	if code := post(embed + ":predict"); code != http.StatusOK {
		t.Errorf("REST predict with a self-signed JWT: %d", code)
	}
	if code := post(loc + "/publishers/google/models/missing-embedding:predict"); code != http.StatusNotFound {
		t.Errorf("REST predict of a model the endpoint does not serve: %d", code)
	}

	// No token, a token of no key, another key's JWT: UNAUTHENTICATED.
	bare, err := grpc.NewClient("passthrough:///us-central1-aiplatform.googleapis.com:443",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "tcp", r.Addr())
		}),
		grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{RootCAs: pool, ServerName: "us-central1-aiplatform.googleapis.com"})))
	if err != nil {
		t.Fatal(err)
	}
	defer bare.Close()
	anon, _ := aiplatform.NewPredictionClient(ctx, option.WithGRPCConn(bare))
	if _, err := anon.Predict(ctx, &aiplatformpb.PredictRequest{Endpoint: embed}); status.Code(err) != codes.Unauthenticated {
		t.Errorf("Predict without a token: %v", err)
	}
	req, _ := http.NewRequest(http.MethodPost, "https://us-central1-aiplatform.googleapis.com/v1/"+embed+":predict", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer ya29.not-issued")
	if res, err := hc.Do(req); err != nil || res.StatusCode != http.StatusUnauthorized {
		t.Errorf("a token the relay did not issue: %v %v", res, err)
	} else {
		var e struct{ Error struct{ Status string } }
		_ = json.NewDecoder(res.Body).Decode(&e)
		_ = res.Body.Close()
		if e.Error.Status != "UNAUTHENTICATED" {
			t.Errorf("a token the relay did not issue: %+v", e)
		}
	}
	other := otherKey(t, kf)
	if _, err := google.CredentialsFromJSONWithType(ctx, other, google.ServiceAccount, "https://www.googleapis.com/auth/cloud-platform"); err == nil {
		c, _ := google.CredentialsFromJSONWithType(ctx, other, google.ServiceAccount, "https://www.googleapis.com/auth/cloud-platform")
		if _, err := c.TokenSource.Token(); err == nil || !strings.Contains(err.Error(), "invalid_grant") {
			t.Errorf("a key the relay did not make, with its email: %v", err)
		}
	}

	// The ranking API is answered, never served or counted.
	if res, err := hc.Post("https://discoveryengine.googleapis.com/v1/projects/p/locations/global/rankingConfigs/default_ranking_config:rank",
		"application/json", strings.NewReader("{}")); err != nil || res.StatusCode != http.StatusNotImplemented {
		t.Errorf("the ranking API: %v %v", res, err)
	} else {
		_ = res.Body.Close()
	}

	// The relay answers its names only.
	if c, err := tls.DialWithDialer(&net.Dialer{}, "tcp", r.Addr(), &tls.Config{RootCAs: pool, ServerName: "storage.googleapis.com"}); err == nil {
		_ = c.Close()
		t.Error("the relay answered storage.googleapis.com")
	}

	// Everything the relay sent the local endpoint carried the agent's
	// token, and never the relay's.
	f.mu.Lock()
	for i, a := range f.auths {
		if a != "Bearer agent-of-"+server {
			t.Errorf("the local endpoint was sent %q with %s", a, f.paths[i])
		}
	}
	f.mu.Unlock()

	st := s.MLTelemetry(server)
	want := map[MLCallKey]int64{
		{Provider: "google", ModelType: "text_embedding", QualifiedName: "text-embedding-005"}: 2,
		{Provider: "google", ModelType: "text_embedding", QualifiedName: "missing-embedding"}:  2,
		{Provider: "google", ModelType: "llm", QualifiedName: "gemma-local"}:                   1,
		{Provider: "google", ModelType: "llm", QualifiedName: "gemini-busy"}:                   1,
	}
	if len(st.Calls) != len(want) {
		t.Errorf("model_call_count: %+v, want %+v", st.Calls, want)
	}
	for k, n := range want {
		if st.Calls[k] != n {
			t.Errorf("model_call_count %+v = %d, want %d", k, st.Calls[k], n)
		}
	}
	wantErr := map[MLErrorKey]int64{
		{ErrorCode: "ERROR_4XX", MLCallKey: MLCallKey{Provider: "google", ModelType: "text_embedding", QualifiedName: "missing-embedding"}}: 2,
		{ErrorCode: "ERROR_QUOTA", MLCallKey: MLCallKey{Provider: "google", ModelType: "llm", QualifiedName: "gemini-busy"}}:                1,
	}
	if len(st.Errors) != len(wantErr) {
		t.Errorf("model_error_count: %+v, want %+v", st.Errors, wantErr)
	}
	for k, n := range wantErr {
		if st.Errors[k] != n {
			t.Errorf("model_error_count %+v = %d, want %d", k, st.Errors[k], n)
		}
	}

	// A server removed: its key and tokens go with it.
	r.RemoveKey(server)
	if _, err := os.Stat(filepath.Join(keys, server+".json")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the removed server's key file: %v", err)
	}
	if _, err := pc.Predict(ctx, &aiplatformpb.PredictRequest{Endpoint: embed}); status.Code(err) != codes.Unauthenticated {
		t.Errorf("Predict with a removed server's token: %v", err)
	}
}

// otherKey is a key file of kf's account whose key the relay did not make.
func otherKey(t *testing.T, kf map[string]string) []byte {
	t.Helper()
	pk, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, _ := x509.MarshalPKCS8PrivateKey(pk)
	c := map[string]string{}
	for k, v := range kf {
		c[k] = v
	}
	c["private_key"] = string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	b, _ := json.Marshal(c)
	return b
}

// TestOmniRelayKeepsKeysOfLiveServers2290: keys outlive a restart of the
// relay; a removed server's are not loaded.
func TestOmniRelayKeepsKeysOfLiveServers2290(t *testing.T) {
	s, server := mlTestServer(t)
	dir := t.TempDir()
	r, err := s.ServeOmniRelay("127.0.0.1:0", dir)
	if err != nil {
		t.Fatal(err)
	}
	key, _ := r.Key(server, "p")
	_ = os.WriteFile(filepath.Join(dir, "alloydb-gone.json"), key, 0o600)
	_ = r.Close()
	r2, err := s.ServeOmniRelay("127.0.0.1:0", dir)
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Close()
	if again, _ := r2.Key(server, "p"); string(again) != string(key) {
		t.Error("the restarted relay made a new key")
	}
	if _, err := os.Stat(filepath.Join(dir, "alloydb-gone.json")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a gone server's key was kept: %v", err)
	}
}

func TestOmniRelayLabels2290(t *testing.T) {
	for _, c := range []struct{ path, model, verb, typ string }{
		{"/v1/projects/p/locations/us-central1/publishers/google/models/text-embedding-005:predict", "text-embedding-005", "predict", "text_embedding"},
		{"/v1beta1/projects/p/locations/global/publishers/google/models/gemini-3.5-flash:generateContent", "gemini-3.5-flash", "generateContent", "llm"},
		{"/v1/projects/p/locations/global/publishers/google/models/semantic-ranker-default-004:rank", "semantic-ranker-default-004", "rank", "reranking"},
		{"/v1/projects/p/locations/us-central1/endpoints/123:predict", "endpoints/123", "predict", "generic"},
		{"/v1/projects/p/locations/us-central1/publishers/google/models/multimodalembedding@001:predict", "multimodalembedding@001", "predict", "multimodal_embedding"},
	} {
		res, verb := modelInPath(c.path)
		if modelLabel(res) != c.model || verb != c.verb || omniModelType(res, verb) != c.typ {
			t.Errorf("%s: %q %q %q", c.path, modelLabel(res), verb, omniModelType(res, verb))
		}
	}
	if !omniRelayName("EUROPE-WEST1-aiplatform.googleapis.com") || omniRelayName("pubsub.googleapis.com") || omniRelayName("aiplatform.googleapis.com.evil") {
		t.Error("omniRelayName")
	}
	if n := OmniRelayNames(); n[0] != "oauth2.googleapis.com" || n[1] != "discoveryengine.googleapis.com" || len(n) < 30 {
		t.Errorf("OmniRelayNames = %v", n)
	}
}

// TestOmniRelayCountsACallWhoseClientLeavesEarly2290: a client that has
// read its answer and closes the response before the endpoint's body has
// ended (the REST client of TestAlloyDBOmniModelRelay2290 decodes the
// JSON and closes) aborts the relay's copy of the body; the call was
// sent and answered, so it is still the server's model_call_count
// (main's run 47582241549 lost one this way: 2, want 3).
func TestOmniRelayCountsACallWhoseClientLeavesEarly2290(t *testing.T) {
	s, server := mlTestServer(t)
	answered := make(chan struct{})
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"predictions":[{"embeddings":{"values":[0.25,0.5]}}]}`)
		w.(http.Flusher).Flush()
		close(answered)
		// The body's end is late: the client has gone by then.
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
		}
	}))
	defer local.Close()
	s.SetMLBackends(MLBackends{LocalAI: func() string { return strings.TrimPrefix(local.URL, "http://") }})
	r, err := s.ServeOmniRelay("127.0.0.1:0", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	key, err := r.Key(server, "p")
	if err != nil {
		t.Fatal(err)
	}
	hc, _ := relayClients(t, s, r.Addr())
	jwt, err := google.JWTAccessTokenSourceWithScope(key, "https://www.googleapis.com/auth/cloud-platform")
	if err != nil {
		t.Fatal(err)
	}
	rest := &http.Client{Transport: &oauth2.Transport{Source: jwt, Base: hc.Transport}}
	res, err := rest.Post("https://us-central1-aiplatform.googleapis.com/v1/projects/p/locations/us-central1/publishers/google/models/text-embedding-005:predict",
		"application/json", strings.NewReader(`{"instances":[{"content":"burrow"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	var rp struct {
		Predictions []struct{ Embeddings struct{ Values []float64 } }
	}
	err = json.NewDecoder(res.Body).Decode(&rp)
	<-answered
	_ = res.Body.Close()
	if err != nil || res.StatusCode != http.StatusOK || len(rp.Predictions) != 1 {
		t.Fatalf("REST predict: %d %v %+v", res.StatusCode, err, rp)
	}
	k := MLCallKey{Provider: "google", ModelType: "text_embedding", QualifiedName: "text-embedding-005"}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		st := s.MLTelemetry(server)
		if st.Calls[k] == 1 && len(st.Errors) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("model_call_count %+v, model_error_count %+v: want the call counted once, no error", st.Calls, st.Errors)
		}
	}
}

// Every Google host a key file names is one of OmniPinnedNames (#2681),
// so an Omni server given the key resolves none of them to Google; the
// relay serves its own names and refuses, at the TLS handshake, the key
// file's other hosts, which no call is made to.
func TestOmniPinnedNamesCoverTheKeyFile2681(t *testing.T) {
	s, server := mlTestServer(t)
	r, err := s.ServeOmniRelay("127.0.0.1:0", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	b, err := r.Key(server, "p")
	if err != nil {
		t.Fatal(err)
	}
	var f map[string]string
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatal(err)
	}
	pinned := map[string]bool{}
	for _, n := range OmniPinnedNames() {
		pinned[n] = true
	}
	var seen int
	for k, v := range f {
		if !strings.HasPrefix(v, "https://") {
			continue
		}
		host := strings.SplitN(strings.TrimPrefix(v, "https://"), "/", 2)[0]
		if !pinned[host] {
			t.Errorf("the key file's %s names %s, which is not pinned to the relay", k, host)
		}
		seen++
	}
	if seen != 4 {
		t.Errorf("%d URLs in the key file, want auth_uri, token_uri and the two certificate URLs", seen)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM([]byte(s.CACertPEM()))
	for _, host := range OmniPinnedNames() {
		c, err := tls.Dial("tcp", r.Addr(), &tls.Config{ServerName: host, RootCAs: roots, MinVersion: tls.VersionTLS12})
		if served := omniRelayName(host); served != (err == nil) {
			t.Errorf("%s: the handshake's error %v (the relay serves it: %v)", host, err, served)
		}
		if err == nil {
			_ = c.Close()
		}
	}
}
