package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/service/redisadmin"
)

// testTransitCA is a CA as an instance's: certificate and PKCS #8 key, PEM.
func testTransitCA(t *testing.T) (string, string, *x509.CertPool) {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true,
		BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
	if err != nil {
		t.Fatal(err)
	}
	kd, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kd})), pool
}

// certLoads is a redisadmin.CertLoader that issues the node its
// certificate as StageNodeCert does (nodeTLS), and records, for each
// load, the node, the certificate, and how many patches of a Service the
// cluster had seen by then.
type certLoads struct {
	t       *testing.T
	p       *memorystoreProvisioner
	kube    *drainKube
	ca, key string
	ips     map[string]string // each node's own cluster IP

	mu    sync.Mutex
	loads []certLoad
}

type certLoad struct {
	server  string
	cert    *x509.Certificate
	patches int
}

func (l *certLoads) load(ctx context.Context, server string) error {
	files, err := l.p.nodeTLS(ctx, redisadmin.Spec{Server: server, TransitCA: l.ca, TransitCAKey: l.key}, l.ips[server])
	if err != nil {
		return err
	}
	b, _ := pem.Decode([]byte(files.Cert))
	cert, err := x509.ParseCertificate(b.Bytes)
	if err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.loads = append(l.loads, certLoad{server: server, cert: cert, patches: len(l.kube.find(" patch service/"))})
	return nil
}

func (l *certLoads) all() []certLoad {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]certLoad(nil), l.loads...)
}

// waitLoads waits up to d for n loads.
func (l *certLoads) waitLoads(d time.Duration, n int) []certLoad {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) && len(l.all()) < n {
		time.Sleep(10 * time.Millisecond)
	}
	return l.all()
}

// valid is whether cert, of roots, is valid for the address name, as a
// client that dialed name verifies it.
func valid(cert *x509.Certificate, roots *x509.CertPool, name string) bool {
	_, err := cert.Verify(x509.VerifyOptions{Roots: roots, DNSName: name})
	return err == nil
}

func newCertLoads(t *testing.T, p *memorystoreProvisioner, kube *drainKube) (*certLoads, *x509.CertPool) {
	ca, key, roots := testTransitCA(t)
	return &certLoads{t: t, p: p, kube: kube, ca: ca, key: key, ips: map[string]string{
		"old": "10.96.0.7", "mid": "10.96.0.8", "new": "10.96.0.9", "newest": "10.96.0.9"}}, roots
}

// TestDrainTargetCertNamesDrainedAddress3138 (#3138): with in-transit
// encryption, the node a retired node's Service drains to is given, before
// the Service is pointed at it, a server certificate of the instance's CA
// valid for the retired node's cluster IP and Service names as well as
// its own; when the drain ends, and the Service is deleted, it is given
// one valid for its own addresses only.
func TestDrainTargetCertNamesDrainedAddress3138(t *testing.T) {
	kube := &drainKube{}
	p, _ := drainProvisioner(t, kube, "old", "new")
	l, roots := newCertLoads(t, p, kube)
	p.clusterIPs["old"], p.clusterIPs["new"] = l.ips["old"], l.ips["new"]
	const drain = 1500 * time.Millisecond
	if err := p.RetireTLS(context.Background(), "old", "new", drain, l.load); err != nil {
		t.Fatalf("RetireTLS: %v", err)
	}
	loads := l.all()
	if len(loads) != 1 || loads[0].server != "new" {
		t.Fatalf("loads at the retirement = %+v, want one, of new", loads)
	}
	if loads[0].patches != 0 {
		t.Errorf("new's certificate is loaded after old's Service is pointed at it")
	}
	if len(kube.find("patch service/old")) != 1 {
		t.Fatalf("old's Service is not pointed at new; calls:\n%s", kube.all())
	}
	for _, name := range []string{"10.96.0.7", "old.cloudburrow.svc.cluster.local", "old.cloudburrow.svc", "old.cloudburrow",
		"10.96.0.9", "new.cloudburrow.svc.cluster.local", "127.0.0.1", "::1"} {
		if !valid(loads[0].cert, roots, name) {
			t.Errorf("new's certificate during the drain is not valid for %s (IPs %v, DNS %v)", name, loads[0].cert.IPAddresses, loads[0].cert.DNSNames)
		}
	}
	if !kube.waitFor(drain+3*time.Second, "delete service/old --ignore-not-found") {
		t.Fatalf("old's Service is not deleted when the drain ends; calls:\n%s", kube.all())
	}
	loads = l.waitLoads(3*time.Second, 2)
	if len(loads) != 2 || loads[1].server != "new" {
		t.Fatalf("loads after the drain = %+v, want a second, of new", loads)
	}
	after := loads[1].cert
	for _, name := range []string{"10.96.0.7", "old.cloudburrow.svc.cluster.local"} {
		if valid(after, roots, name) {
			t.Errorf("new's certificate after the drain is still valid for old's %s", name)
		}
	}
	if !valid(after, roots, "10.96.0.9") || !valid(after, roots, "127.0.0.1") {
		t.Errorf("new's certificate after the drain is not valid for its own addresses: IPs %v", after.IPAddresses)
	}
}

// TestDrainChainCertNamesEveryDrainedAddress3138 (#3138): when the node a
// Service drains to is itself retired, its replacement's certificate
// names both retired nodes' addresses, before either Service leads to it.
func TestDrainChainCertNamesEveryDrainedAddress3138(t *testing.T) {
	kube := &drainKube{}
	p, _ := drainProvisioner(t, kube, "old", "mid", "newest")
	l, roots := newCertLoads(t, p, kube)
	p.clusterIPs["old"], p.clusterIPs["mid"] = l.ips["old"], l.ips["mid"]
	if err := p.RetireTLS(context.Background(), "old", "mid", time.Minute, l.load); err != nil {
		t.Fatal(err)
	}
	if err := p.RetireTLS(context.Background(), "mid", "newest", time.Minute, l.load); err != nil {
		t.Fatal(err)
	}
	loads := l.all()
	if len(loads) != 2 || loads[0].server != "mid" || loads[1].server != "newest" {
		t.Fatalf("loads = %+v, want mid's, then newest's", loads)
	}
	if loads[1].patches != 1 {
		t.Errorf("newest's certificate is loaded after %d Service patches, want after old's first only", loads[1].patches)
	}
	for _, name := range []string{"10.96.0.7", "old.cloudburrow.svc.cluster.local", "10.96.0.8", "mid.cloudburrow.svc.cluster.local"} {
		if !valid(loads[1].cert, roots, name) {
			t.Errorf("newest's certificate is not valid for %s (IPs %v)", name, loads[1].cert.IPAddresses)
		}
	}
}

// TestDrainCertNotReloadedOnGoneTarget3138 (#3138): a drain ended because
// the node it led to is removed (its instance deleted) reloads no
// certificate; a Service that cannot be pointed at the node gets the
// node's certificate back without its names.
func TestDrainCertNotReloadedOnGoneTarget3138(t *testing.T) {
	kube := &drainKube{}
	p, _ := drainProvisioner(t, kube, "old", "new")
	l, roots := newCertLoads(t, p, kube)
	p.clusterIPs["old"] = l.ips["old"]
	if err := p.RetireTLS(context.Background(), "old", "new", time.Minute, l.load); err != nil {
		t.Fatal(err)
	}
	if err := p.Remove(context.Background(), "new"); err != nil {
		t.Fatal(err)
	}
	if !kube.waitFor(3*time.Second, "delete service/old --ignore-not-found") {
		t.Fatalf("old's Service is kept after new was removed; calls:\n%s", kube.all())
	}
	time.Sleep(200 * time.Millisecond)
	if loads := l.all(); len(loads) != 1 {
		t.Errorf("loads = %d, want 1: none for new, removed", len(loads))
	}

	kube2 := &drainKube{failPatch: true}
	p2, _ := drainProvisioner(t, kube2, "old", "new")
	l2, _ := newCertLoads(t, p2, kube2)
	l2.ca, l2.key = l.ca, l.key
	p2.clusterIPs["old"] = l2.ips["old"]
	if err := p2.RetireTLS(context.Background(), "old", "new", time.Minute, l2.load); err != nil {
		t.Fatal(err)
	}
	loads := l2.all()
	if len(loads) != 2 || loads[1].server != "new" {
		t.Fatalf("loads with the patch refused = %+v, want new's, twice", loads)
	}
	if valid(loads[1].cert, roots, "10.96.0.7") {
		t.Errorf("new's certificate still names old's cluster IP after old's Service was deleted")
	}
	if n := p2.drainedNames("new"); len(n) != 0 {
		t.Errorf("drained names of new = %v, want none", n)
	}
}

// TestDrainedNamesKeptOverRestart3138 (#3138): a drain a new run takes
// over (tidy) keeps its Service's cluster IP among the names the node it
// leads to is issued, until it ends.
func TestDrainedNamesKeptOverRestart3138(t *testing.T) {
	until := fmt.Sprint(time.Now().Add(time.Minute).Unix())
	kube := &drainKube{services: `{"items":[{"metadata":{"name":"old","labels":{"cloudburrow.dev/instance":"inst","cloudburrow.dev/memorystore-drain-until":"` +
		until + `"}},"spec":{"selector":{"app":"live"},"clusterIP":"10.96.0.7"}}]}`}
	p, _ := drainProvisioner(t, kube)
	p.tidy(context.Background(), []string{"live"})
	got := strings.Join(p.drainedNames("live"), " ")
	if want := "10.96.0.7 old.cloudburrow old.cloudburrow.svc old.cloudburrow.svc.cluster.local"; got != want {
		t.Errorf("drained names of live = %q, want %q", got, want)
	}
	p.endDrain("old")
	if !kube.waitFor(3*time.Second, "delete service/old ") {
		t.Fatalf("old's Service is not deleted as its drain ends")
	}
	if n := p.drainedNames("live"); len(n) != 0 {
		t.Errorf("drained names after the drain = %v", n)
	}
}
