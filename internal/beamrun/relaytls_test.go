package beamrun

import (
	"crypto/tls"
	"crypto/x509"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The relay's certificate is of relayName, signed by the job's CA, which
// the Java workers trust (assets/java/pool.sh): a client trusting only
// ca.pem verifies it for relayName and for no other name; with the
// instance's Spanner and BigQuery Storage API live it is of their Google
// hosts too (googleHosts), which the job's containers resolve to the
// relay, and of no other Google host.
func TestWriteRelayTLS(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "tls")
	if err := writeRelayTLS(dir); err != nil {
		t.Fatal(err)
	}
	pair, err := tls.LoadX509KeyPair(filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem"))
	if err != nil {
		t.Fatal(err)
	}
	caPEM, err := os.ReadFile(filepath.Join(dir, "ca.pem"))
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(caPEM) {
		t.Fatal("ca.pem holds no certificate")
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{DNSName: relayName, Roots: roots}); err != nil {
		t.Errorf("verify for %s: %v", relayName, err)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{DNSName: "bigquerystorage.googleapis.com", Roots: roots}); err == nil {
		t.Error("the relay's certificate verifies for bigquerystorage.googleapis.com; want only " + relayName)
	}
	google := jobGoogleHosts(map[string]string{"spanner": "127.0.0.1:1", "bigquery-storage": "127.0.0.1:2"})
	if want := []string{"batch-spanner.googleapis.com", "bigquerystorage.googleapis.com", "spanner.googleapis.com"}; strings.Join(google, ",") != strings.Join(want, ",") {
		t.Errorf("jobGoogleHosts = %v; want %v", google, want)
	}
	if got := jobGoogleHosts(map[string]string{"spanner": "127.0.0.1:1"}); len(got) != 2 {
		t.Errorf("jobGoogleHosts(spanner only) = %v; want Spanner's two hosts", got)
	}
	launcher := filepath.Join(t.TempDir(), "tls")
	if err := writeRelayTLS(launcher, google...); err != nil {
		t.Fatal(err)
	}
	pair, err = tls.LoadX509KeyPair(filepath.Join(launcher, "cert.pem"), filepath.Join(launcher, "key.pem"))
	if err != nil {
		t.Fatal(err)
	}
	caPEM, _ = os.ReadFile(filepath.Join(launcher, "ca.pem"))
	roots = x509.NewCertPool()
	roots.AppendCertsFromPEM(caPEM)
	leaf, _ = x509.ParseCertificate(pair.Certificate[0])
	for _, name := range append([]string{relayName}, google...) {
		if _, err := leaf.Verify(x509.VerifyOptions{DNSName: name, Roots: roots}); err != nil {
			t.Errorf("the job's certificate for %s: %v", name, err)
		}
	}
	if _, err := leaf.Verify(x509.VerifyOptions{DNSName: "storage.googleapis.com", Roots: roots}); err == nil {
		t.Error("the job's certificate verifies for storage.googleapis.com")
	}
	// With the instance's Cloud Storage live, storage.googleapis.com
	// (a pip requirement's public URL) is the relay's too.
	if got := jobGoogleHosts(map[string]string{"storage": "127.0.0.1:3"}); strings.Join(got, ",") != "storage.googleapis.com" || !googleHTTPHosts[got[0]] {
		t.Errorf("jobGoogleHosts(storage only) = %v; want storage.googleapis.com, its requests' Host rewritten", got)
	}
	// Google's Dataplex templates (#3041) call dataplex.googleapis.com,
	// the instance's Resource Manager port, over REST; the DLP templates'
	// dlp.googleapis.com (#2571, TestJobGoogleHostsDLP) is there too.
	if got := jobGoogleHosts(map[string]string{"resourcemanager": "127.0.0.1:4"}); strings.Join(got, ",") != "dataplex.googleapis.com,dlp.googleapis.com" || !googleHTTPHosts[got[0]] {
		t.Errorf("jobGoogleHosts(resourcemanager only) = %v; want dataplex.googleapis.com, its requests' Host rewritten, and dlp.googleapis.com", got)
	}
	// The relay's address, which a client given BIGTABLE_EMULATOR_HOST
	// dials over TLS (#2281), is the certificate's IP address.
	withIP := filepath.Join(t.TempDir(), "tls")
	if err := writeRelayTLS(withIP, "172.18.0.2"); err != nil {
		t.Fatal(err)
	}
	pair, err = tls.LoadX509KeyPair(filepath.Join(withIP, "cert.pem"), filepath.Join(withIP, "key.pem"))
	if err != nil {
		t.Fatal(err)
	}
	caPEM, _ = os.ReadFile(filepath.Join(withIP, "ca.pem"))
	roots = x509.NewCertPool()
	roots.AppendCertsFromPEM(caPEM)
	leaf, _ = x509.ParseCertificate(pair.Certificate[0])
	if _, err := leaf.Verify(x509.VerifyOptions{DNSName: "172.18.0.2", Roots: roots}); err != nil {
		t.Errorf("the certificate for the relay's address: %v", err)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{DNSName: "172.18.0.3", Roots: roots}); err == nil {
		t.Error("the certificate verifies for another address")
	}
	if len(leaf.DNSNames) != 1 || leaf.DNSNames[0] != relayName {
		t.Errorf("the certificate's names are %v; want only %s", leaf.DNSNames, relayName)
	}
}

// TestJobGoogleHostsDLP (#2571): with the instance's Resource Manager
// port live, the DLP templates' dlp.googleapis.com is the relay's (their
// DlpServiceClient dials it over gRPC), answered by the DLP API there,
// beside Dataplex's dataplex.googleapis.com (#3041).
func TestJobGoogleHostsDLP(t *testing.T) {
	got := jobGoogleHosts(map[string]string{"resourcemanager": "127.0.0.1:4"})
	if strings.Join(got, ",") != "dataplex.googleapis.com,dlp.googleapis.com" {
		t.Fatalf("jobGoogleHosts(resourcemanager only) = %v; want dataplex.googleapis.com and dlp.googleapis.com", got)
	}
	if googleHTTPHosts["dlp.googleapis.com"] {
		t.Error("dlp.googleapis.com is relayed as HTTP; its client speaks gRPC")
	}
}
