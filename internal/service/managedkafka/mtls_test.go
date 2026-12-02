package managedkafka

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/pem"
	"errors"
	"math/big"
	"strings"
	"sync"
	"testing"
	"time"

	mkpb "cloud.google.com/go/managedkafka/apiv1/managedkafkapb"
	"github.com/twmb/franz-go/pkg/kmsg"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func certWith(t *testing.T, subject pkix.Name) *x509.Certificate {
	t.Helper()
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: subject, NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
	if err != nil {
		t.Fatal(err)
	}
	c, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// TestRFC2253: the subject as Java's X500Principal.getName() writes it,
// which Kafka's principal mapping reads.
func TestRFC2253(t *testing.T) {
	t.Parallel()
	c := certWith(t, pkix.Name{CommonName: "order-processing-app", OrganizationalUnit: []string{"marketing"},
		Organization: []string{"company"}, Country: []string{"US"}})
	got, err := rfc2253(c)
	if err != nil || got != "CN=order-processing-app,OU=marketing,O=company,C=US" {
		t.Errorf("rfc2253 = %q, %v", got, err)
	}
	c = certWith(t, pkix.Name{CommonName: "a,b", SerialNumber: "42", ExtraNames: []pkix.AttributeTypeAndValue{
		{Type: asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 9, 1}, Value: "x@example.com"}}})
	got, _ = rfc2253(c)
	// SERIALNUMBER and emailAddress have no Java keyword: OID=#hex of the DER value.
	if !strings.Contains(got, `CN=a\,b`) || !strings.Contains(got, "2.5.4.5=#") || !strings.Contains(got, "1.2.840.113549.1.9.1=#0c") {
		t.Errorf("rfc2253 = %q", got)
	}
}

// TestPrincipalMapping: Kafka's ssl.principal.mapping.rules, Google's
// example among them.
func TestPrincipalMapping(t *testing.T) {
	t.Parallel()
	dn := "CN=order-processing-app,OU=marketing,O=company,C=US"
	for rules, want := range map[string]string{
		"":        dn,
		"DEFAULT": dn,
		// Google's guide's rule.
		`RULE:^.*[Cc][Nn]=([a-zA-Z0-9.-]*).*$/$1/L,DEFAULT`: "order-processing-app",
		// TlsConfig's reference's example (no match: DEFAULT).
		`RULE:^CN=(.*?),OU=ServiceUsers.*$/$1@example.com/,DEFAULT`: dn,
		`RULE:^CN=(.*?),OU=(.*?),.*$/$1@$2/U`:                       "ORDER-PROCESSING-APP@MARKETING",
		`RULE:^CN=([^,]*),.*$/$1x/`:                                 "order-processing-appx",
	} {
		pm, err := parseMappingRules(rules)
		if err != nil {
			t.Errorf("%q: %v", rules, err)
			continue
		}
		if got, err := pm.name(dn); err != nil || got != want {
			t.Errorf("%q: %q, %v, want %q", rules, got, err, want)
		}
	}
	pm, _ := parseMappingRules(`RULE:^CN=nobody$/x/`)
	if _, err := pm.name(dn); err == nil {
		t.Error("a name no rule matches was mapped")
	}
	_, err := parseMappingRules("RULE:INVALID-RULE")
	if err == nil || !strings.Contains(err.Error(), `The request was invalid: invalid SSL principal mapping rule: "RULE:INVALID-RULE". The rule must be of the format DEFAULT or RULE:pattern/replacement/[LU]`) {
		t.Errorf("RULE:INVALID-RULE: %v", err)
	}
	_, err = parseMappingRules("RULE:\nRULE:,DEFAULT")
	if err == nil || !strings.Contains(err.Error(), `The request was invalid: invalid SSL principal mapping rules: "RULE:\nRULE:,DEFAULT" contains a newline`) {
		t.Errorf("a newline: %v", err)
	}
}

// TestCheckTLS: Google's CA pool rules and wording.
func TestCheckTLS(t *testing.T) {
	t.Parallel()
	pools := func(ps ...string) *mkpb.TlsConfig {
		tc := &mkpb.TlsConfig{TrustConfig: &mkpb.TrustConfig{}}
		for _, p := range ps {
			tc.TrustConfig.CasConfigs = append(tc.TrustConfig.CasConfigs, &mkpb.TrustConfig_CertificateAuthorityServiceConfig{CaPool: p})
		}
		return tc
	}
	good := "projects/managed-kafka-test/locations/us-central1/caPools/test-ca-pool"
	if err := checkTLS(pools(good)); err != nil {
		t.Errorf("one pool: %v", err)
	}
	cases := map[string]struct {
		tc   *mkpb.TlsConfig
		want string
	}{
		"form": {pools("project/managed-kafka-test/locations/us-central1/test-ca-pool"),
			"The request was invalid: ca_pool: project/managed-kafka-test/locations/us-central1/test-ca-pool doesn't match the expected format: projects/{project}/locations/{location}/caPools/{caPool}"},
		"duplicate": {pools(good, good), "The request was invalid: duplicate CA pool: " + good + ". All CA pools must be unique"},
		"eleven":    {pools(strings.Split(strings.Repeat(good+"x,", 11), ",")[:11]...), "The request was invalid: maximum of 10 CA pools can be specified"},
	}
	for name, c := range cases {
		err := checkTLS(c.tc)
		if status.Code(err) != codes.InvalidArgument || status.Convert(err).Message() != c.want {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
}

// TestBlockedResponses: a Produce and a Fetch answered KAFKA_STORAGE_ERROR
// on every partition, at their versions; acks 0 unanswered.
func TestBlockedResponses(t *testing.T) {
	t.Parallel()
	for _, v := range []int16{7, 9, 11} {
		req := kmsg.NewPtrProduceRequest()
		req.Version, req.Acks = v, -1
		rt := kmsg.NewProduceRequestTopic()
		rt.Topic = "orders"
		rp := kmsg.NewProduceRequestTopicPartition()
		rp.Partition = 2
		rt.Partitions = append(rt.Partitions, rp)
		req.Topics = append(req.Topics, rt)
		body, flexible, answered, ok := blockedResponse(request(0, v, 9, req.IsFlexible(), req.AppendTo(nil)))
		if !ok || !answered || flexible != req.IsFlexible() {
			t.Fatalf("Produce v%d: ok %v, answered %v", v, ok, answered)
		}
		resp := kmsg.NewPtrProduceResponse()
		resp.Version = v
		if err := resp.ReadFrom(body); err != nil || resp.Topics[0].Partitions[0].ErrorCode != errKafkaStorage || resp.Topics[0].Partitions[0].Partition != 2 {
			t.Errorf("Produce v%d: %+v, %v", v, resp, err)
		}
		req.Acks = 0
		if _, _, answered, ok := blockedResponse(request(0, v, 9, req.IsFlexible(), req.AppendTo(nil))); !ok || answered {
			t.Errorf("Produce v%d acks 0 answered", v)
		}
	}
	for _, v := range []int16{11, 12, 13} {
		req := kmsg.NewPtrFetchRequest()
		req.Version = v
		rt := kmsg.NewFetchRequestTopic()
		rt.Topic = "orders"
		rp := kmsg.NewFetchRequestTopicPartition()
		rt.Partitions = append(rt.Partitions, rp)
		req.Topics = append(req.Topics, rt)
		body, _, answered, ok := blockedResponse(request(1, v, 9, req.IsFlexible(), req.AppendTo(nil)))
		if !ok || !answered {
			t.Fatalf("Fetch v%d", v)
		}
		resp := kmsg.NewPtrFetchResponse()
		resp.Version = v
		if err := resp.ReadFrom(body); err != nil || resp.Topics[0].Partitions[0].ErrorCode != errKafkaStorage {
			t.Errorf("Fetch v%d: %+v, %v", v, resp, err)
		}
	}
}

// testCA is a CA and a client certificate it issued for subject.
func testCA(t *testing.T, subject pkix.Name) (caPEM string, client tls.Certificate) {
	t.Helper()
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	caTmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"}, NotBefore: time.Now().Add(-time.Minute),
		NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	ca, _ := x509.ParseCertificate(caDER)
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: subject, NotBefore: time.Now().Add(-time.Minute),
		NotAfter: time.Now().Add(time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &k.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})), tls.Certificate{Certificate: [][]byte{der}, PrivateKey: k}
}

// TestFrontMTLS: the front's mTLS listener takes a client certificate its
// cluster's CA pools issued, maps its subject by the cluster's rules and
// signs in to the broker as that principal; a certificate of another CA,
// none, or a principal that is CloudBurrow's own is refused. The trust
// store's refresh logs Google's messages.
func TestFrontMTLS(t *testing.T) {
	t.Parallel()
	fx := newFrontFixture(t)
	s := fx.front.srv
	caPEM, client := testCA(t, pkix.Name{CommonName: "order-processing-app", OrganizationalUnit: []string{"marketing"}})
	_, stranger := testCA(t, pkix.Name{CommonName: "order-processing-app"})
	_, admin := testCA(t, pkix.Name{CommonName: "cloudburrow-admin"})
	var logMu sync.Mutex
	var logs []string
	s.opts.Log = func(_, severity, msg string) {
		logMu.Lock()
		logs = append(logs, severity+" "+msg)
		logMu.Unlock()
	}
	pool := "projects/p/locations/us-central1/caPools/pool"
	s.opts.CAPools = func(_ context.Context, p string) ([]string, error) {
		if p != pool {
			return nil, errors.New("NOT_FOUND")
		}
		return []string{caPEM}, nil
	}
	name := "projects/p/locations/us-central1/clusters/c1"
	tc := &mkpb.TlsConfig{SslPrincipalMappingRules: `RULE:^.*[Cc][Nn]=([a-zA-Z0-9.-]*).*$/$1/L,DEFAULT`,
		TrustConfig: &mkpb.TrustConfig{CasConfigs: []*mkpb.TrustConfig_CertificateAuthorityServiceConfig{{CaPool: pool}, {CaPool: pool + "-gone"}}}}
	s.refreshTrust(context.Background(), name, tc)
	logMu.Lock()
	joined := strings.Join(logs, "\n")
	logMu.Unlock()
	for _, want := range []string{"INFO Managed Service for Apache Kafka updated the mTLS trust store", "INFO Added root CA certificate to trust store.",
		"ERROR Managed Service for Apache Kafka failed to fetch certificates from CA pool " + pool + "-gone. Error: NOT_FOUND."} {
		if !strings.Contains(joined, want) {
			t.Errorf("the platform logs lack %q:\n%s", want, joined)
		}
	}
	signedIn := make(chan string, 4)
	fx.front.signIn = func(_ *session, _, who string) error { signedIn <- who; return nil }
	if err := fx.front.ListenMTLS("127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	dial := func(certs ...tls.Certificate) (*tls.Conn, error) {
		c, err := tls.Dial("tcp", fx.front.MTLSAddr(), &tls.Config{ServerName: "bootstrap." + fx.domain, RootCAs: fx.pool, Certificates: certs})
		if err != nil {
			return nil, err
		}
		// TLS 1.3 reports a refused client certificate on the first read.
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		return c, nil
	}
	c, err := dial(client)
	if err != nil {
		t.Fatalf("dial with the pool's certificate: %v", err)
	}
	defer c.Close()
	select {
	case who := <-signedIn:
		if who != "order-processing-app" {
			t.Errorf("signed in as %q", who)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("never signed in")
	}
	if err := writeFrame(c, request(3, 12, 9, true, []byte{1, 0})); err != nil {
		t.Fatal(err)
	}
	select {
	case <-fx.got:
	case <-time.After(5 * time.Second):
		t.Error("the broker got nothing")
	}
	for what, certs := range map[string][]tls.Certificate{"another CA's certificate": {stranger}, "no certificate": nil, "CloudBurrow's admin": {admin}} {
		c, err := dial(certs...)
		if err == nil {
			err = writeFrame(c, request(3, 12, 9, true, []byte{1, 0}))
			if err == nil {
				_, err = c.Read(make([]byte, 1))
			}
			c.Close()
		}
		if err == nil {
			t.Errorf("%s: served", what)
		}
	}
	select {
	case who := <-signedIn:
		t.Errorf("signed in as %q with a refused certificate", who)
	default:
	}
}
