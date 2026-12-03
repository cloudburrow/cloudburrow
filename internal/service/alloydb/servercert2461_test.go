package alloydb

import (
	"path/filepath"
	"strings"
	"testing"

	alloydbpb "cloud.google.com/go/alloydb/apiv1/alloydbpb"
)

// The connectors' server certificate (#2461): a client that sends no
// server name gets a certificate for the listener's address that also
// names the private and public IPs of the instances served there, as
// Google's names an instance's PSC, private and public IPs, since the Go
// connector checks the private IP GetConnectionInfo answered.
func TestConnectorCertificateNamesTheInstanceIPs(t *testing.T) {
	dir := t.TempDir()
	s, err := NewServer(filepath.Join(dir, "alloydb.json"), filepath.Join(dir, "ca.json"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.instances["projects/p/locations/us-central1/clusters/c/instances/primary"] = &alloydbpb.Instance{
		IpAddress: "10.0.255.254", PublicIpAddress: "127.0.0.1"}
	s.instances["projects/p/locations/us-central1/clusters/d/instances/primary"] = &alloydbpb.Instance{
		IpAddress: "10.1.255.254", PublicIpAddress: "127.0.0.9"}
	if s.listen == nil {
		s.listen = map[string]string{}
	}
	s.listen["projects/p/locations/us-central1/clusters/c/instances/primary"] = "127.0.0.1"
	s.listen["projects/p/locations/us-central1/clusters/d/instances/primary"] = "127.0.0.9"
	s.mu.Unlock()

	if got := strings.Join(s.servedIPs("127.0.0.1"), ","); got != "10.0.255.254" {
		t.Errorf("servedIPs(127.0.0.1) = %s", got)
	}
	// At the private IP's own listener, its public IP too.
	if got := strings.Join(s.servedIPs("10.1.255.254"), ","); got != "127.0.0.9" {
		t.Errorf("servedIPs(10.1.255.254) = %s", got)
	}
	c, err := s.ca.serverCert("127.0.0.1", s.servedIPs("127.0.0.1")...)
	if err != nil {
		t.Fatal(err)
	}
	for _, ip := range []string{"127.0.0.1", "10.0.255.254"} {
		if err := c.Leaf.VerifyHostname(ip); err != nil {
			t.Errorf("the certificate does not name %s: %v", ip, err)
		}
	}
	if err := c.Leaf.VerifyHostname("10.1.255.254"); err == nil {
		t.Error("the certificate names another listener's instance")
	}
	// A name sent by the client is the certificate's only name.
	d, err := s.ca.serverCert("primary.example.alloydb.goog")
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Leaf.IPAddresses) != 0 || len(d.Leaf.DNSNames) != 1 {
		t.Errorf("a DNS name's certificate names %v %v", d.Leaf.DNSNames, d.Leaf.IPAddresses)
	}
}
