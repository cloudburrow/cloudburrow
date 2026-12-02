package managedkafka

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	longrunningpb "cloud.google.com/go/longrunning/autogen/longrunningpb"
	mkpb "cloud.google.com/go/managedkafka/apiv1/managedkafkapb"
	"github.com/twmb/franz-go/pkg/kmsg"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// fakeProvisioner "runs" brokers at addrs.
type fakeProvisioner struct {
	mu      sync.Mutex
	addrs   []string
	fail    error
	removed []string
}

func (p *fakeProvisioner) Provision(_ context.Context, spec Spec) ([]string, string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.fail != nil {
		return nil, "", p.fail
	}
	return p.addrs, "4.1.1", nil
}

func (p *fakeProvisioner) Roll(_ context.Context, spec Spec, n int) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if n < len(p.addrs) {
		return p.addrs[n], nil
	}
	return "127.0.0.1:1", nil
}

func (p *fakeProvisioner) Remove(_ context.Context, spec Spec) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.removed = append(p.removed, spec.Server)
	return nil
}

func newTestServer(t *testing.T, p Provisioner) *Server {
	t.Helper()
	s, err := NewServer(Options{Provisioner: p})
	if err != nil {
		t.Fatal(err)
	}
	s.fakeBrokers = true
	t.Cleanup(s.Close)
	return s
}

func testCluster(project string) *mkpb.Cluster {
	return &mkpb.Cluster{
		CapacityConfig: &mkpb.CapacityConfig{VcpuCount: 3, MemoryBytes: 3 << 30},
		PlatformConfig: &mkpb.Cluster_GcpConfig{GcpConfig: &mkpb.GcpConfig{AccessConfig: &mkpb.AccessConfig{
			NetworkConfigs: []*mkpb.NetworkConfig{{Subnet: "projects/" + project + "/regions/us-central1/subnetworks/default"}}}}}}
}

func createAndWait(t *testing.T, s *Server, id string) *mkpb.Cluster {
	t.Helper()
	op, err := s.CreateCluster(context.Background(), &mkpb.CreateClusterRequest{Parent: "projects/p/locations/us-central1", ClusterId: id, Cluster: testCluster("p")})
	if err != nil {
		t.Fatalf("CreateCluster: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s.WaitDone(ctx, op.GetName())
	c, err := s.GetCluster(context.Background(), &mkpb.GetClusterRequest{Name: "projects/p/locations/us-central1/clusters/" + id})
	if err != nil {
		t.Fatalf("GetCluster: %v", err)
	}
	return c
}

func TestCreateClusterValidation(t *testing.T) {
	t.Parallel()
	s := newTestServer(t, &fakeProvisioner{addrs: []string{"127.0.0.1:1", "127.0.0.1:2", "127.0.0.1:3"}})
	cases := []struct {
		name string
		edit func(*mkpb.CreateClusterRequest)
		want codes.Code
	}{
		{"2 vCPUs", func(r *mkpb.CreateClusterRequest) { r.Cluster.CapacityConfig.VcpuCount = 2 }, codes.InvalidArgument},
		{"2 GiB", func(r *mkpb.CreateClusterRequest) { r.Cluster.CapacityConfig.MemoryBytes = 2 << 30 }, codes.InvalidArgument},
		{"over 8 GiB a vCPU", func(r *mkpb.CreateClusterRequest) { r.Cluster.CapacityConfig.MemoryBytes = 25 << 30 }, codes.InvalidArgument},
		{"under 1 GiB a vCPU", func(r *mkpb.CreateClusterRequest) {
			r.Cluster.CapacityConfig = &mkpb.CapacityConfig{VcpuCount: 6, MemoryBytes: 5 << 30}
		}, codes.InvalidArgument},
		{"no capacity", func(r *mkpb.CreateClusterRequest) { r.Cluster.CapacityConfig = nil }, codes.InvalidArgument},
		{"no subnets", func(r *mkpb.CreateClusterRequest) { r.Cluster.GetGcpConfig().AccessConfig.NetworkConfigs = nil }, codes.InvalidArgument},
		{"eleven subnets", func(r *mkpb.CreateClusterRequest) {
			for i := 0; i < 10; i++ {
				r.Cluster.GetGcpConfig().AccessConfig.NetworkConfigs = append(r.Cluster.GetGcpConfig().AccessConfig.NetworkConfigs, &mkpb.NetworkConfig{Subnet: "projects/p/regions/us-central1/subnetworks/s"})
			}
		}, codes.InvalidArgument},
		{"a subnet's form", func(r *mkpb.CreateClusterRequest) {
			r.Cluster.GetGcpConfig().AccessConfig.NetworkConfigs[0].Subnet = "default"
		}, codes.InvalidArgument},
		{"another region's subnet", func(r *mkpb.CreateClusterRequest) {
			r.Cluster.GetGcpConfig().AccessConfig.NetworkConfigs[0].Subnet = "projects/p/regions/europe-west1/subnetworks/default"
		}, codes.InvalidArgument},
		{"capitals", func(r *mkpb.CreateClusterRequest) { r.ClusterId = "Bad" }, codes.InvalidArgument},
		{"64 characters", func(r *mkpb.CreateClusterRequest) { r.ClusterId = "a" + strings.Repeat("b", 63) }, codes.InvalidArgument},
		{"a trailing hyphen", func(r *mkpb.CreateClusterRequest) { r.ClusterId = "a-" }, codes.InvalidArgument},
		{"a request ID", func(r *mkpb.CreateClusterRequest) { r.RequestId = "x" }, codes.InvalidArgument},
		{"the zero UUID", func(r *mkpb.CreateClusterRequest) { r.RequestId = "00000000-0000-0000-0000-000000000000" }, codes.InvalidArgument},
		{"an unknown region", func(r *mkpb.CreateClusterRequest) { r.Parent = "projects/p/locations/mars-north1" }, codes.InvalidArgument},
		// Without Cloud KMS a key cannot be checked.
		{"CMEK without Cloud KMS", func(r *mkpb.CreateClusterRequest) {
			r.Cluster.GetGcpConfig().KmsKey = "projects/p/locations/us-central1/keyRings/r/cryptoKeys/k"
		}, codes.FailedPrecondition},
		{"a key of another region", func(r *mkpb.CreateClusterRequest) {
			r.Cluster.GetGcpConfig().KmsKey = "projects/p/locations/europe-west1/keyRings/r/cryptoKeys/k"
		}, codes.InvalidArgument},
		{"a key's form", func(r *mkpb.CreateClusterRequest) { r.Cluster.GetGcpConfig().KmsKey = "k" }, codes.InvalidArgument},
		{"a malformed mapping rule", func(r *mkpb.CreateClusterRequest) {
			r.Cluster.TlsConfig = &mkpb.TlsConfig{SslPrincipalMappingRules: "RULE:INVALID-RULE"}
		}, codes.InvalidArgument},
		{"a CA pool's form", func(r *mkpb.CreateClusterRequest) {
			r.Cluster.TlsConfig = &mkpb.TlsConfig{TrustConfig: &mkpb.TrustConfig{CasConfigs: []*mkpb.TrustConfig_CertificateAuthorityServiceConfig{{CaPool: "pool"}}}}
		}, codes.InvalidArgument},
	}
	for _, tc := range cases {
		r := &mkpb.CreateClusterRequest{Parent: "projects/p/locations/us-central1", ClusterId: "c", Cluster: testCluster("p")}
		tc.edit(r)
		if _, err := s.CreateCluster(context.Background(), r); status.Code(err) != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, err, tc.want)
		}
	}
	if len(s.Servers()) != 0 {
		t.Errorf("a refused cluster was kept: %v", s.Servers())
	}
	// 6 vCPUs and 48 GiB, the 1:8 bound itself, is accepted.
	r := &mkpb.CreateClusterRequest{Parent: "projects/p/locations/us-central1", ClusterId: "big", Cluster: testCluster("p"),
		RequestId: "7c2b8f0e-3e2a-4f5d-9b1c-2a3b4c5d6e7f"}
	r.Cluster.CapacityConfig = &mkpb.CapacityConfig{VcpuCount: 6, MemoryBytes: 48 << 30}
	if _, err := s.CreateCluster(context.Background(), r); err != nil {
		t.Errorf("6 vCPUs, 48 GiB: %v", err)
	}
}

func TestClusterLifecycle(t *testing.T) {
	t.Parallel()
	p := &fakeProvisioner{addrs: []string{"127.0.0.1:1", "127.0.0.1:2", "127.0.0.1:3"}}
	s := newTestServer(t, p)
	c := createAndWait(t, s, "c1")
	if c.GetState() != mkpb.Cluster_ACTIVE || c.GetRebalanceConfig().GetMode() != mkpb.RebalanceConfig_NO_REBALANCE ||
		c.GetSatisfiesPzi() || c.GetSatisfiesPzs() || c.GetCreateTime() == nil {
		t.Fatalf("the cluster: %v", c)
	}
	if info, ok := s.Info(c.GetName()); !ok || !info.Serving || info.KafkaVersion != "4.1.1" ||
		strings.Join(info.Racks, ",") != "us-central1-a,us-central1-b,us-central1-c" {
		t.Errorf("Info = %+v, %v", info, ok)
	}
	_, err := s.CreateCluster(context.Background(), &mkpb.CreateClusterRequest{Parent: "projects/p/locations/us-central1", ClusterId: "c1", Cluster: testCluster("p")})
	if status.Code(err) != codes.AlreadyExists {
		t.Errorf("a second create: %v", err)
	}
	op, err := s.UpdateCluster(context.Background(), &mkpb.UpdateClusterRequest{Cluster: &mkpb.Cluster{Name: c.GetName(),
		Labels: map[string]string{"a": "b"}, CapacityConfig: &mkpb.CapacityConfig{VcpuCount: 2, MemoryBytes: 3 << 30}},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"capacity_config"}}})
	if status.Code(err) != codes.InvalidArgument {
		t.Errorf("an update to 2 vCPUs: %v, %v", op, err)
	}
	op, err = s.UpdateCluster(context.Background(), &mkpb.UpdateClusterRequest{Cluster: &mkpb.Cluster{Name: c.GetName(),
		Labels: map[string]string{"a": "b"}}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"labels"}}})
	if err != nil {
		t.Fatalf("UpdateCluster: %v", err)
	}
	s.WaitDone(context.Background(), op.GetName())
	if c, _ = s.GetCluster(context.Background(), &mkpb.GetClusterRequest{Name: c.GetName()}); c.GetLabels()["a"] != "b" || c.GetState() != mkpb.Cluster_ACTIVE {
		t.Errorf("after the update: %v", c)
	}
	if _, err := s.UpdateCluster(context.Background(), &mkpb.UpdateClusterRequest{Cluster: &mkpb.Cluster{Name: c.GetName()},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"name"}}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("an update of name: %v", err)
	}
	resp, err := s.ListClusters(context.Background(), &mkpb.ListClustersRequest{Parent: "projects/p/locations/-"})
	if err != nil || len(resp.GetClusters()) != 1 {
		t.Errorf("ListClusters = %v, %v", resp, err)
	}
	op, err = s.DeleteCluster(context.Background(), &mkpb.DeleteClusterRequest{Name: c.GetName()})
	if err != nil {
		t.Fatal(err)
	}
	s.WaitDone(context.Background(), op.GetName())
	if _, err := s.GetCluster(context.Background(), &mkpb.GetClusterRequest{Name: c.GetName()}); status.Code(err) != codes.NotFound {
		t.Errorf("GetCluster after delete: %v", err)
	}
	if len(p.removed) != 1 || p.removed[0] != ServerName(c.GetName()) {
		t.Errorf("removed %v", p.removed)
	}
}

// A create whose brokers never serve leaves no cluster, and the operation
// says why.
func TestCreateClusterFailureLeavesNothing(t *testing.T) {
	t.Parallel()
	p := &fakeProvisioner{fail: errors.New("no cluster")}
	s := newTestServer(t, p)
	op, err := s.CreateCluster(context.Background(), &mkpb.CreateClusterRequest{Parent: "projects/p/locations/us-central1", ClusterId: "c", Cluster: testCluster("p")})
	if err != nil {
		t.Fatal(err)
	}
	s.WaitDone(context.Background(), op.GetName())
	got, err := (&operationsServer{s: s}).GetOperation(context.Background(), &longrunningpb.GetOperationRequest{Name: op.GetName()})
	if err != nil || !got.GetDone() || got.GetError() == nil {
		t.Errorf("the operation: %v, %v", got, err)
	}
	if _, err := s.GetCluster(context.Background(), &mkpb.GetClusterRequest{Name: "projects/p/locations/us-central1/clusters/c"}); status.Code(err) != codes.NotFound {
		t.Errorf("a failed cluster was kept: %v", err)
	}
}

func TestDomain(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]string{
		"projects/p/locations/us-central1/clusters/c":              "c.us-central1.managedkafka.p.cloud.goog",
		"projects/example.com:p/locations/europe-west1/clusters/k": "k.europe-west1.managedkafka.p.example.com.cloud.goog",
		"projects/p/clusters/c":                                    "",
	} {
		if got := Domain(name); got != want {
			t.Errorf("Domain(%q) = %q, want %q", name, got, want)
		}
	}
	if n := ServerName("projects/p/locations/us-central1/clusters/" + strings.Repeat("a", 63)); len(n)+2 > 63 || !strings.HasPrefix(n, ServerPrefix) {
		t.Errorf("ServerName = %q", n)
	}
}

// The JSON API answers the discovery document's fields the proto lacks:
// bootstrapAddress always, the Kafka version and brokers with the FULL view.
func TestRESTDiscoveryFields(t *testing.T) {
	t.Parallel()
	s := newTestServer(t, &fakeProvisioner{addrs: []string{"127.0.0.1:1", "127.0.0.1:2", "127.0.0.1:3"}})
	c := createAndWait(t, s, "c1")
	srv := httptest.NewServer(NewRESTHandler(s))
	defer srv.Close()
	get := func(q string) map[string]any {
		resp, err := http.Get(srv.URL + "/v1/" + c.GetName() + q)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var m map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	basic := get("")
	if basic["bootstrapAddress"] != "bootstrap.c1.us-central1.managedkafka.p.cloud.goog" || basic["brokerDetails"] != nil || basic["state"] != "ACTIVE" {
		t.Errorf("the basic view: %v", basic)
	}
	full := get("?view=CLUSTER_VIEW_FULL")
	bd, _ := full["brokerDetails"].([]any)
	if full["kafkaVersion"] != "4.1.1" || len(bd) != 3 || bd[2].(map[string]any)["rack"] != "us-central1-c" {
		t.Errorf("the full view: %v", full)
	}
}

// frontFixture is a front over one cluster whose brokers are one fake
// broker, which records what reaches it after authentication.
type frontFixture struct {
	front   *Front
	domain  string
	pool    *x509.CertPool
	got     chan []byte
	apiVers []byte
}

func newFrontFixture(t *testing.T, fxOpts ...func(*FrontOptions)) *frontFixture {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	fx := &frontFixture{got: make(chan []byte, 4), apiVers: []byte{0, 0, 0, 9, 0, 0}}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				r := bufio.NewReader(c)
				for {
					b, err := readFrame(r, 1<<20)
					if err != nil {
						return
					}
					if binary.BigEndian.Uint16(b) == 18 { // ApiVersions: a canned answer
						_ = writeFrame(c, append(append([]byte{}, b[4:8]...), fx.apiVers...))
						continue
					}
					fx.got <- b
				}
			}()
		}
	}()
	addr := ln.Addr().String()
	s := newTestServer(t, &fakeProvisioner{addrs: []string{addr, addr, addr}})
	c := createAndWait(t, s, "c1")
	fx.domain = Domain(c.GetName())
	opts := FrontOptions{Dir: t.TempDir(), Authorize: func(_ context.Context, cluster, token string) (string, time.Time, error) {
		if cluster != c.GetName() {
			return "", time.Time{}, errors.New("the access token is not valid or has expired")
		}
		switch token {
		case "good-token":
			return "dev@p.iam.gserviceaccount.com", time.Now().Add(time.Hour), nil
		case "short-token":
			// Expires in a second: the session ends with it.
			return "dev@p.iam.gserviceaccount.com", time.Now().Add(time.Second), nil
		case "other-token":
			return "x@y.com", time.Now().Add(time.Hour), nil
		}
		return "", time.Time{}, errors.New("the access token is not valid or has expired")
	}, AuthorizeKey: func(_ context.Context, cluster string, key []byte) (string, error) {
		if strings.Contains(string(key), `"private_key_id":"good"`) {
			return "dev@p.iam.gserviceaccount.com", nil
		}
		return "", errors.New("the key is not a live key of this instance")
	}}
	for _, o := range fxOpts {
		o(&opts)
	}
	f, err := NewFront(s, "127.0.0.1:0", opts)
	if err != nil {
		t.Fatal(err)
	}
	f.signIn = func(*session, string, string) error { return nil }
	t.Cleanup(func() { _ = f.Close() })
	fx.front = f
	fx.pool = x509.NewCertPool()
	fx.pool.AppendCertsFromPEM(f.CAPEM())
	// The routes are set as the cluster serves, asynchronously.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		f.mu.Lock()
		_, ok := f.routes["bootstrap."+fx.domain]
		f.mu.Unlock()
		if ok {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	return fx
}

func (fx *frontFixture) dial(t *testing.T, host string) (*tls.Conn, error) {
	t.Helper()
	return tls.Dial("tcp", fx.front.Addr(), &tls.Config{ServerName: host, RootCAs: fx.pool})
}

// request frames a request: key, version, correlation id, client id, and
// the header's tagged fields when flexible.
func request(key, version int16, corr int32, flexible bool, body []byte) []byte {
	b := binary.BigEndian.AppendUint16(nil, uint16(key))
	b = binary.BigEndian.AppendUint16(b, uint16(version))
	b = binary.BigEndian.AppendUint32(b, uint32(corr))
	b = binary.BigEndian.AppendUint16(b, 4)
	b = append(b, "test"...)
	if flexible {
		b = append(b, 0)
	}
	return append(b, body...)
}

// saslExchange authenticates with mechanism and auth, answering the
// SaslAuthenticate error code.
func saslExchange(t *testing.T, c net.Conn, mechanism string, auth []byte) int16 {
	t.Helper()
	hs := kmsg.NewPtrSASLHandshakeRequest()
	hs.Version = 1
	hs.Mechanism = mechanism
	if err := writeFrame(c, request(17, 1, 1, false, hs.AppendTo(nil))); err != nil {
		t.Fatal(err)
	}
	b, err := readFrame(c, 1<<20)
	if err != nil {
		t.Fatalf("SaslHandshake: %v", err)
	}
	hr := kmsg.NewPtrSASLHandshakeResponse()
	hr.Version = 1
	if err := hr.ReadFrom(b[4:]); err != nil || hr.ErrorCode != 0 {
		t.Fatalf("SaslHandshake: %v, %d", err, hr.ErrorCode)
	}
	ar := kmsg.NewPtrSASLAuthenticateRequest()
	ar.Version = 2
	ar.SASLAuthBytes = auth
	if err := writeFrame(c, request(36, 2, 2, true, ar.AppendTo(nil))); err != nil {
		t.Fatal(err)
	}
	b, err = readFrame(c, 1<<20)
	if err != nil {
		t.Fatalf("SaslAuthenticate: %v", err)
	}
	resp := kmsg.NewPtrSASLAuthenticateResponse()
	resp.Version = 2
	if err := resp.ReadFrom(b[5:]); err != nil {
		t.Fatalf("SaslAuthenticate's response: %v", err)
	}
	return resp.ErrorCode
}

func oauthMessage(token string) []byte {
	return []byte("n,,\x01auth=Bearer " + token + "\x01\x01")
}

func googleTokenFor(sub, access string) string {
	enc := base64.RawURLEncoding.EncodeToString
	claims, _ := json.Marshal(map[string]any{"exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(), "iss": "Google", "sub": sub})
	return enc([]byte(`{"typ":"JWT","alg":"GOOG_OAUTH2_TOKEN"}`)) + "." + enc(claims) + "." + enc([]byte(access))
}

func TestFrontAuthenticates(t *testing.T) {
	t.Parallel()
	fx := newFrontFixture(t)
	const email = "dev@p.iam.gserviceaccount.com"
	cases := []struct {
		name      string
		mechanism string
		auth      []byte
		want      int16
	}{
		{"OAUTHBEARER", "OAUTHBEARER", oauthMessage(googleTokenFor(email, "good-token")), 0},
		{"PLAIN", "PLAIN", []byte("\x00" + email + "\x00good-token"), 0},
		{"OAUTHBEARER, a bad token", "OAUTHBEARER", oauthMessage(googleTokenFor(email, "bad-token")), errSASLAuthenticationFailed},
		{"OAUTHBEARER, another's sub", "OAUTHBEARER", oauthMessage(googleTokenFor("x@y.com", "good-token")), errSASLAuthenticationFailed},
		{"OAUTHBEARER, a plain JWT", "OAUTHBEARER", oauthMessage("a.b"), errSASLAuthenticationFailed},
		{"PLAIN, another's name", "PLAIN", []byte("\x00x@y.com\x00good-token"), errSASLAuthenticationFailed},
		{"PLAIN, a key", "PLAIN", []byte("\x00" + email + "\x00" + base64.StdEncoding.EncodeToString([]byte(`{"type":"service_account","private_key_id":"good"}`))), 0},
		{"PLAIN, another's key", "PLAIN", []byte("\x00x@y.com\x00" + base64.StdEncoding.EncodeToString([]byte(`{"type":"service_account","private_key_id":"good"}`))), errSASLAuthenticationFailed},
		{"PLAIN, a revoked key", "PLAIN", []byte("\x00" + email + "\x00" + base64.StdEncoding.EncodeToString([]byte(`{"type":"service_account","private_key_id":"gone"}`))), errSASLAuthenticationFailed},
	}
	for i, tc := range cases {
		host := "bootstrap." + fx.domain
		if i%2 == 1 {
			host = "broker-1." + fx.domain
		}
		c, err := fx.dial(t, host)
		if err != nil {
			t.Fatalf("%s: TLS: %v", tc.name, err)
		}
		// ApiVersions first, as clients send it, answered by the broker.
		if err := writeFrame(c, request(18, 0, 7, false, nil)); err != nil {
			t.Fatal(err)
		}
		if b, err := readFrame(c, 1<<20); err != nil || binary.BigEndian.Uint32(b) != 7 {
			t.Fatalf("%s: ApiVersions: %x, %v", tc.name, b, err)
		}
		if got := saslExchange(t, c, tc.mechanism, tc.auth); got != tc.want {
			t.Errorf("%s: error code %d, want %d", tc.name, got, tc.want)
		}
		if tc.want == 0 {
			// Authenticated: what follows is the broker's.
			if err := writeFrame(c, request(3, 12, 9, true, []byte{1, 0})); err != nil {
				t.Fatal(err)
			}
			select {
			case b := <-fx.got:
				if binary.BigEndian.Uint16(b) != 3 {
					t.Errorf("%s: the broker got %x", tc.name, b)
				}
			case <-time.After(5 * time.Second):
				t.Errorf("%s: nothing reached the broker", tc.name)
			}
		} else {
			// Refused: the connection ends.
			_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
			if _, err := c.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
				t.Errorf("%s: after the refusal, read %v, want EOF", tc.name, err)
			}
		}
		_ = c.Close()
	}
}

func TestFrontRefuses(t *testing.T) {
	t.Parallel()
	fx := newFrontFixture(t)
	// A name the front serves no cluster at.
	if c, err := fx.dial(t, "bootstrap.other.us-central1.managedkafka.p.cloud.goog"); err == nil {
		_ = c.Close()
		t.Error("TLS to an unknown cluster succeeded")
	}
	// Any request but ApiVersions and SASL before authentication.
	c, err := fx.dial(t, "bootstrap."+fx.domain)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := writeFrame(c, request(3, 12, 9, true, []byte{1, 0})); err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Errorf("a Metadata request before SASL: read %v, want EOF", err)
	}
	select {
	case b := <-fx.got:
		t.Errorf("an unauthenticated request reached the broker: %x", b)
	default:
	}
	// An unsupported mechanism.
	c2, err := fx.dial(t, "bootstrap."+fx.domain)
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	hs := kmsg.NewPtrSASLHandshakeRequest()
	hs.Version = 1
	hs.Mechanism = "SCRAM-SHA-512"
	_ = writeFrame(c2, request(17, 1, 1, false, hs.AppendTo(nil)))
	b, err := readFrame(c2, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	hr := kmsg.NewPtrSASLHandshakeResponse()
	hr.Version = 1
	if err := hr.ReadFrom(b[4:]); err != nil || hr.ErrorCode != errUnsupportedSASLMechanism ||
		strings.Join(hr.SupportedMechanisms, ",") != "OAUTHBEARER,PLAIN" {
		t.Errorf("SCRAM: %+v, %v", hr, err)
	}
}

// The CA is kept in the instance directory: a second front signs with it.
func TestFrontKeepsItsCA(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := newTestServer(t, nil)
	f1, err := NewFront(s, "127.0.0.1:0", FrontOptions{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	pem1 := string(f1.CAPEM())
	_ = f1.Close()
	f2, err := NewFront(s, "127.0.0.1:0", FrontOptions{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer f2.Close()
	if string(f2.CAPEM()) != pem1 || !strings.Contains(pem1, "BEGIN CERTIFICATE") {
		t.Error("the CA changed between fronts")
	}
}

func TestBearerAndGoogleToken(t *testing.T) {
	t.Parallel()
	tok, err := bearerOf(oauthMessage("abc.def.ghi"))
	if err != nil || tok != "abc.def.ghi" {
		t.Errorf("bearerOf = %q, %v", tok, err)
	}
	for _, bad := range []string{"", "x", "n,,\x01auth=Basic x\x01\x01", "n,,\x01host=x\x01\x01"} {
		if _, err := bearerOf([]byte(bad)); err == nil {
			t.Errorf("bearerOf(%q) succeeded", bad)
		}
	}
	sub, access, err := googleToken(googleTokenFor("a@b.c", "ya29.x"))
	if err != nil || sub != "a@b.c" || access != "ya29.x" {
		t.Errorf("googleToken = %q, %q, %v", sub, access, err)
	}
	enc := base64.RawURLEncoding.EncodeToString
	if _, _, err := googleToken(enc([]byte(`{"alg":"RS256"}`)) + "." + enc([]byte(`{"sub":"a"}`)) + "." + enc([]byte("t"))); err == nil {
		t.Error("an RS256 JWT was taken for Google's token")
	}
}

func TestSplitMask(t *testing.T) {
	t.Parallel()
	got := strings.Join(splitMask(`partitionCount,configs["retention.ms"],configs["a,b"]`), "|")
	if got != `partitionCount|configs["retention.ms"]|configs["a,b"]` {
		t.Errorf("splitMask = %s", got)
	}
}

// authenticateFull authenticates c and answers SaslAuthenticate's
// response.
func authenticateFull(t *testing.T, c net.Conn, corr int32, mechanism string, auth []byte) *kmsg.SASLAuthenticateResponse {
	t.Helper()
	hs := kmsg.NewPtrSASLHandshakeRequest()
	hs.Version = 1
	hs.Mechanism = mechanism
	if err := writeFrame(c, request(17, 1, corr, false, hs.AppendTo(nil))); err != nil {
		t.Fatal(err)
	}
	if _, err := readFrame(c, 1<<20); err != nil {
		t.Fatalf("SaslHandshake: %v", err)
	}
	ar := kmsg.NewPtrSASLAuthenticateRequest()
	ar.Version = 2
	ar.SASLAuthBytes = auth
	if err := writeFrame(c, request(36, 2, corr+1, true, ar.AppendTo(nil))); err != nil {
		t.Fatal(err)
	}
	b, err := readFrame(c, 1<<20)
	if err != nil {
		t.Fatalf("SaslAuthenticate: %v", err)
	}
	resp := kmsg.NewPtrSASLAuthenticateResponse()
	resp.Version = 2
	if err := resp.ReadFrom(b[5:]); err != nil {
		t.Fatalf("SaslAuthenticate's response: %v", err)
	}
	return resp
}

// A session lasts until its token expires (and at most MaxSession); the
// client re-authenticates on the same connection, as the same principal,
// or the front closes it.
func TestFrontSessionLifetime(t *testing.T) {
	t.Parallel()
	fx := newFrontFixture(t, func(o *FrontOptions) { o.MaxSession = 3 * time.Second })
	const email = "dev@p.iam.gserviceaccount.com"
	dial := func() net.Conn {
		c, err := fx.dial(t, "bootstrap."+fx.domain)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	eof := func(name string, c net.Conn) {
		t.Helper()
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, err := c.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
			t.Errorf("%s: read %v, want EOF", name, err)
		}
	}
	// A token that expires in a second: the lifetime says so, and the
	// session is closed when it is up.
	c := dial()
	resp := authenticateFull(t, c, 1, "PLAIN", []byte("\x00"+email+"\x00short-token"))
	if resp.ErrorCode != 0 || resp.SessionLifetimeMillis <= 0 || resp.SessionLifetimeMillis > 1000 {
		t.Fatalf("short token: %d, lifetime %d", resp.ErrorCode, resp.SessionLifetimeMillis)
	}
	eof("an expired session", c)

	// A good token: the lifetime is MaxSession; re-authentication on the
	// connection keeps it open past it.
	c = dial()
	resp = authenticateFull(t, c, 1, "PLAIN", []byte("\x00"+email+"\x00good-token"))
	if resp.ErrorCode != 0 || resp.SessionLifetimeMillis < 2500 || resp.SessionLifetimeMillis > 3000 {
		t.Fatalf("good token: %d, lifetime %d", resp.ErrorCode, resp.SessionLifetimeMillis)
	}
	time.Sleep(2 * time.Second)
	resp = authenticateFull(t, c, 3, "OAUTHBEARER", oauthMessage(googleTokenFor(email, "good-token")))
	if resp.ErrorCode != 0 {
		t.Fatalf("re-authentication: %d", resp.ErrorCode)
	}
	time.Sleep(2 * time.Second) // past the first lifetime
	if err := writeFrame(c, request(3, 12, 9, true, []byte{1, 0})); err != nil {
		t.Fatal(err)
	}
	select {
	case b := <-fx.got:
		if binary.BigEndian.Uint16(b) != 3 {
			t.Errorf("the broker got %x", b)
		}
	case <-time.After(5 * time.Second):
		t.Error("after re-authentication, nothing reached the broker")
	}

	// Re-authentication as another principal ends the session.
	c = dial()
	if resp := authenticateFull(t, c, 1, "PLAIN", []byte("\x00"+email+"\x00good-token")); resp.ErrorCode != 0 {
		t.Fatal(resp.ErrorCode)
	}
	if resp := authenticateFull(t, c, 3, "PLAIN", []byte("\x00x@y.com\x00other-token")); resp.ErrorCode != errSASLAuthenticationFailed {
		t.Errorf("re-authentication as another: %d", resp.ErrorCode)
	}
	eof("re-authenticated as another", c)
}

func TestExpectsResponse(t *testing.T) {
	t.Parallel()
	produce := func(version int16, acks int16) []byte {
		var body []byte
		if version >= 9 {
			body = append(body, 0) // null compact transactional id
		} else {
			body = binary.BigEndian.AppendUint16(body, 0xffff)
		}
		body = binary.BigEndian.AppendUint16(body, uint16(acks))
		return request(0, version, 1, version >= 9, body)
	}
	for _, v := range []int16{3, 8, 9, 11} {
		if expectsResponse(produce(v, 0)) {
			t.Errorf("Produce v%d acks=0 expects a response", v)
		}
		if !expectsResponse(produce(v, -1)) {
			t.Errorf("Produce v%d acks=all expects none", v)
		}
	}
	if !expectsResponse(request(3, 12, 1, true, []byte{1, 0})) {
		t.Error("Metadata expects none")
	}
}
