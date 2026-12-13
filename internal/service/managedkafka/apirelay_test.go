package managedkafka

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"golang.org/x/net/http2"
	"google.golang.org/grpc/codes"
)

func TestAPIRelay(t *testing.T) {
	t.Parallel()
	s := newTestServer(t, nil)
	f, err := NewFront(s, "127.0.0.1:0", FrontOptions{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/upload/storage/v1/b/x/o" {
			// A resumable upload's session, at the server's own address.
			w.Header().Set("Location", "http://"+r.Host+"/upload/storage/v1/b/x/o?upload_id=1")
		}
		_, _ = io.WriteString(w, "storage "+r.Host+" "+r.URL.Path)
	}))
	t.Cleanup(storage.Close)
	echo, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = echo.Close() })
	go func() {
		for {
			c, err := echo.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); _, _ = io.Copy(c, c) }()
		}
	}()
	backends := map[string]string{"storage": storage.Listener.Addr().String(), "pubsub": echo.Addr().String()}
	r, err := NewAPIRelay(f, "127.0.0.1:0", func(s string) string { return backends[s] })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(f.CAPEM())
	dial := func(network, _ string) (net.Conn, error) { return net.Dial(network, r.Addr()) }
	cl := &http.Client{Transport: &http.Transport{Dial: dial, TLSClientConfig: &tls.Config{RootCAs: pool}}}
	for url, want := range map[string]string{
		"https://storage.googleapis.com/storage/v1/b": "storage " + backends["storage"] + " /storage/v1/b",
		"https://www.googleapis.com/storage/v1/b/x/o": "storage " + backends["storage"] + " /storage/v1/b/x/o",
	} {
		resp, err := cl.Get(url)
		if err != nil {
			t.Fatalf("%s: %v", url, err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if string(b) != want {
			t.Errorf("%s: %q, want %q", url, b, want)
		}
	}
	// A Location naming the service's address comes back as Google's.
	resp, err := cl.Post("https://storage.googleapis.com/upload/storage/v1/b/x/o", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if got := resp.Header.Get("Location"); got != "https://storage.googleapis.com/upload/storage/v1/b/x/o?upload_id=1" {
		t.Errorf("Location = %q", got)
	}
	// BigQuery is not served here: 404, not Google.
	if resp, err := cl.Get("https://bigquery.googleapis.com/bigquery/v2/projects"); err != nil || resp.StatusCode != http.StatusNotFound {
		t.Errorf("an unserved service: %v, %v", resp, err)
	}
	// Any other name is refused at TLS.
	if c, err := tls.Dial("tcp", r.Addr(), &tls.Config{ServerName: "aiplatform.googleapis.com", RootCAs: pool}); err == nil {
		_ = c.Close()
		t.Error("TLS for aiplatform.googleapis.com succeeded")
	}
	// HTTP/2 to Pub/Sub is carried as it is.
	c, err := tls.Dial("tcp", r.Addr(), &tls.Config{ServerName: "pubsub.googleapis.com", RootCAs: pool, NextProtos: []string{"h2"}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if c.ConnectionState().NegotiatedProtocol != "h2" {
		t.Fatalf("ALPN %q", c.ConnectionState().NegotiatedProtocol)
	}
	_, _ = c.Write([]byte("PRI * HTTP/2.0"))
	buf := make([]byte, 14)
	if _, err := io.ReadFull(c, buf); err != nil || string(buf) != "PRI * HTTP/2.0" {
		t.Errorf("h2 pipe: %q, %v", buf, err)
	}
}

// TestAPIRelayConnectPath: the socket factory's Admin API path names its
// Connect cluster; the relay takes it off and sends the cluster's
// networks (#2358 round 5), and drops a header a worker sent itself.
func TestAPIRelayConnectPath(t *testing.T) {
	t.Parallel()
	s := newTestServer(t, nil)
	f, err := NewFront(s, "127.0.0.1:0", FrontOptions{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	sql := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, r.URL.Path+" ["+r.Header.Get(connectNetworksHeader)+"]")
	}))
	t.Cleanup(sql.Close)
	r, err := NewAPIRelay(f, "127.0.0.1:0", func(string) string { return sql.Listener.Addr().String() })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(f.CAPEM())
	dial := func(network, _ string) (net.Conn, error) { return net.Dial(network, r.Addr()) }
	cl := &http.Client{Transport: &http.Transport{Dial: dial, TLSClientConfig: &tls.Config{RootCAs: pool}}}
	get := func(url string, spoof bool) string {
		req, _ := http.NewRequest(http.MethodGet, url, nil)
		if spoof {
			req.Header.Set(connectNetworksHeader, "projects/x/global/networks/y")
		}
		resp, err := cl.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}
	// A Connect cluster that does not exist has no networks.
	if got := get("https://sqladmin.googleapis.com/cloudburrow/connect/p/us-central1/cc/sql/v1beta4/projects/p/instances/i/connectSettings", true); got != "/sql/v1beta4/projects/p/instances/i/connectSettings []" {
		t.Errorf("the connect path: %q", got)
	}
	if got := get("https://sqladmin.googleapis.com/cloudburrow/connect/p/us-central1/cc/projects/p/instances/i/connectSettings", false); got != "/sql/v1beta4/projects/p/instances/i/connectSettings []" {
		t.Errorf("the connect path without the version: %q", got)
	}
	if got := get("https://sqladmin.googleapis.com/sql/v1beta4/projects/p/instances/i/connectSettings", true); got != "/sql/v1beta4/projects/p/instances/i/connectSettings []" {
		t.Errorf("Google's path: %q", got)
	}
}

// TestAPIRelayGoogleHosts2680: the hosts a connector can be configured to
// dial reach the instance (the BigQuery Storage API, every region's
// Pub/Sub endpoints, Managed Kafka's schema registries), and the other
// Google hosts the connectors' libraries name are answered only to be
// refused: PERMISSION_DENIED, over HTTP/1.1 and gRPC alike.
func TestAPIRelayGoogleHosts2680(t *testing.T) {
	t.Parallel()
	s := newTestServer(t, nil)
	f, err := NewFront(s, "127.0.0.1:0", FrontOptions{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	mk := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "managedkafka "+r.URL.Path)
	}))
	t.Cleanup(mk.Close)
	var dialled []string
	echo, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = echo.Close() })
	go func() {
		for {
			c, err := echo.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); _, _ = io.Copy(c, c) }()
		}
	}()
	backend := func(svc string) string {
		dialled = append(dialled, svc)
		switch svc {
		case "managedkafka":
			return mk.Listener.Addr().String()
		case "pubsub", "bigquery-storage":
			return echo.Addr().String()
		}
		return ""
	}
	r, err := NewAPIRelay(f, "127.0.0.1:0", backend)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(f.CAPEM())
	for _, name := range []string{"bigquerystorage.googleapis.com", "us-central1-pubsub.googleapis.com", "pubsub.europe-west1.rep.googleapis.com"} {
		c, err := tls.Dial("tcp", r.Addr(), &tls.Config{ServerName: name, RootCAs: pool, NextProtos: []string{"h2"}})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if c.ConnectionState().NegotiatedProtocol != "h2" {
			t.Fatalf("%s: ALPN %q", name, c.ConnectionState().NegotiatedProtocol)
		}
		_, _ = c.Write([]byte("PRI * HTTP/2.0"))
		buf := make([]byte, 14)
		if _, err := io.ReadFull(c, buf); err != nil || string(buf) != "PRI * HTTP/2.0" {
			t.Errorf("%s: h2 pipe: %q, %v", name, buf, err)
		}
		_ = c.Close()
	}
	dial := func(network, _ string) (net.Conn, error) { return net.Dial(network, r.Addr()) }
	cl := &http.Client{Transport: &http.Transport{Dial: dial, TLSClientConfig: &tls.Config{RootCAs: pool}}}
	resp, err := cl.Get("https://managedkafka.googleapis.com/v1/projects/p/locations/l/schemaRegistries/r/subjects")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(b) != "managedkafka /v1/projects/p/locations/l/schemaRegistries/r/subjects" {
		t.Errorf("the schema registry: %q", b)
	}
	// Refused over HTTP/1.1: a key file's token exchange.
	dialled = nil
	for _, u := range []string{"https://oauth2.googleapis.com/token", "https://accounts.google.com/o/oauth2/token", "https://iamcredentials.googleapis.com/v1/x:generateAccessToken"} {
		resp, err := cl.Post(u, "application/x-www-form-urlencoded", strings.NewReader("grant_type=x"))
		if err != nil {
			t.Fatalf("%s: %v", u, err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(b), "PERMISSION_DENIED") || !strings.Contains(string(b), "never sends it to Google") {
			t.Errorf("%s: %d %s", u, resp.StatusCode, b)
		}
	}
	// And over gRPC: Cloud Storage's metrics exporter.
	h2 := &http.Client{Transport: &http2.Transport{DialTLS: func(network, _ string, cfg *tls.Config) (net.Conn, error) {
		return tls.Dial(network, r.Addr(), cfg)
	}, TLSClientConfig: &tls.Config{RootCAs: pool}}}
	req, _ := http.NewRequest(http.MethodPost, "https://monitoring.googleapis.com/google.monitoring.v3.MetricService/CreateTimeSeries", strings.NewReader("\x00\x00\x00\x00\x00"))
	req.Header.Set("Content-Type", "application/grpc")
	resp, err = h2.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if got := resp.Trailer.Get("Grpc-Status"); got != "7" || codes.Code(7) != codes.PermissionDenied {
		t.Errorf("gRPC refusal: status %q, trailers %v", got, resp.Trailer)
	}
	if len(dialled) != 0 {
		t.Errorf("a refused name reached a backend: %v", dialled)
	}
	for _, n := range []string{"bigquerystorage.googleapis.com", "us-east4-pubsub.googleapis.com", "pubsub.us-central1.rep.googleapis.com", "managedkafka.googleapis.com", "oauth2.googleapis.com"} {
		found := false
		for _, g := range GoogleAPINames {
			found = found || g == n
		}
		if !found {
			t.Errorf("GoogleAPINames lacks %s", n)
		}
	}
}

func TestCheckGoogleHosts2680(t *testing.T) {
	t.Parallel()
	key := `{"type":"service_account","token_uri":"https://oauth2.googleapis.com/token","auth_provider_x509_cert_url":"https://www.googleapis.com/oauth2/v1/certs","client_email":"a@p.iam.gserviceaccount.com","universe_domain":"googleapis.com"}`
	for _, tc := range []struct {
		c    map[string]string
		want string // "" allowed, else the refused host
	}{
		{map[string]string{"cps.endpoint": "pubsub.googleapis.com:443"}, ""},
		{map[string]string{"cps.endpoint": "us-central1-pubsub.googleapis.com:443"}, ""},
		{map[string]string{"cps.endpoint": "pubsub.us-central1.rep.googleapis.com:443"}, ""},
		{map[string]string{"gcs.endpoint": "https://storage.googleapis.com"}, ""},
		{map[string]string{"value.converter.schema.registry.url": "https://managedkafka.googleapis.com/v1/projects/p/locations/us-central1/schemaRegistries/r"}, ""},
		{map[string]string{"source.cluster.bootstrap.servers": "bootstrap.c.us-central1.managedkafka.p.cloud.goog:9092"}, ""},
		{map[string]string{"gcp.credentials.json": key}, ""},
		{map[string]string{"x.url": "http://metadata.google.internal/computeMetadata/v1/"}, ""},
		{map[string]string{"connector.class": "com.google.pubsub.kafka.sink.CloudPubSubSinkConnector", "sasl.login.callback.handler.class": "com.google.cloud.hosted.kafka.auth.GcpLoginCallbackHandler"}, ""},
		{map[string]string{"cps.endpoint": "pubsub.googleapis.com:443,aiplatform.googleapis.com:443"}, "aiplatform.googleapis.com"},
		{map[string]string{"gcs.endpoint": "https://storage.us-central1.rep.googleapis.com"}, "storage.us-central1.rep.googleapis.com"},
		{map[string]string{"cps.endpoint": "xx-nowhere9-pubsub.googleapis.com:443"}, "xx-nowhere9-pubsub.googleapis.com"},
		{map[string]string{"sasl.oauthbearer.token.endpoint.url": "https://securetoken.googleapis.com/v1/token"}, "securetoken.googleapis.com"},
		{map[string]string{"source.cluster.bootstrap.servers": "my-kafka.example.run.app:443"}, "my-kafka.example.run.app"},
	} {
		err := checkGoogleHosts("connector.configs", tc.c)
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%v: %v", tc.c, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%v: %v, want a refusal of %s", tc.c, err, tc.want)
		}
	}
	for _, n := range GoogleAPINames {
		if n == metadataHost {
			t.Error("the workers resolve the metadata server's name to the relay")
		}
	}
	// Through the API: CreateConnector refuses it before any worker runs.
	err := checkConnectorConfigs(map[string]string{"connector.class": classPubSubSink, "topics": "t", "cps.topic": "x", "cps.project": "p", "cps.endpoint": "aiplatform.googleapis.com:443"})
	if err == nil || !strings.Contains(err.Error(), "InvalidArgument") && !strings.Contains(err.Error(), "aiplatform") {
		t.Errorf("checkConnectorConfigs: %v", err)
	}
}

// TestReadSecretsGoogleHosts2680: a secret version a Connect cluster
// mounts that names an unserved Google host is refused; a service account
// key file (its token_uri the relay refuses) is not.
func TestReadSecretsGoogleHosts2680(t *testing.T) {
	t.Parallel()
	vals := map[string]string{
		"projects/p/secrets/key/versions/1":   `{"type":"service_account","token_uri":"https://oauth2.googleapis.com/token","universe_domain":"googleapis.com"}`,
		"projects/p/secrets/props/versions/1": "sasl.oauthbearer.token.endpoint.url=https://securetoken.googleapis.com/v1/token\n",
	}
	s := &Server{opts: Options{Secrets: func(_ context.Context, v string) ([]byte, error) { return []byte(vals[v]), nil }}}
	if _, err := s.readSecrets(context.Background(), []string{"projects/p/secrets/key/versions/1"}); err != nil {
		t.Errorf("a key file: %v", err)
	}
	if _, err := s.readSecrets(context.Background(), []string{"projects/p/secrets/props/versions/1"}); err == nil || !strings.Contains(err.Error(), "securetoken.googleapis.com") {
		t.Errorf("a file naming securetoken.googleapis.com: %v", err)
	}
}

// TestHostAliasGroups2680: every name the relay answers is in exactly one
// group, and each group's /etc/hosts line fits musl's 512-byte buffer.
func TestHostAliasGroups2680(t *testing.T) {
	t.Parallel()
	seen := map[string]int{}
	for _, g := range HostAliasGroups() {
		line := "255.255.255.255\t" + strings.Join(g, " ")
		if len(line) > 511 {
			t.Errorf("a line of %d bytes: %s", len(line), line)
		}
		for _, n := range g {
			seen[n]++
		}
	}
	for _, n := range GoogleAPINames {
		if seen[n] != 1 {
			t.Errorf("%s is in %d groups", n, seen[n])
		}
	}
	if len(seen) != len(GoogleAPINames) {
		t.Errorf("%d names grouped, %d answered", len(seen), len(GoogleAPINames))
	}
}
