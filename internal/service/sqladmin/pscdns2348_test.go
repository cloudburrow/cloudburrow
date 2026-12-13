package sqladmin

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/cloudsqlconn"
	"golang.org/x/oauth2"
	sqladmin "google.golang.org/api/sqladmin/v1"
)

func pscIP(autoDNS bool) *sqladmin.IpConfiguration {
	return &sqladmin.IpConfiguration{Ipv4Enabled: false, ForceSendFields: []string{"Ipv4Enabled"},
		PscConfig: &sqladmin.PscConfig{PscEnabled: true, AllowedConsumerProjects: []string{"consumer"}, PscAutoDnsEnabled: autoDNS,
			PscAutoConnections: []*sqladmin.PscAutoConnectionConfig{{ConsumerNetwork: "projects/proj/global/networks/default"}}}}
}

// wantPSCNames checks a Private Service Connect instance's dnsName and
// dnsNames, as instances.get or connect.get answers them, and returns the
// names (automated first, "" without DNS automation).
func wantPSCNames(t *testing.T, what, dnsName string, names []*sqladmin.DnsNameMapping, autoDNS bool) (auto, legacy string) {
	t.Helper()
	if !strings.HasSuffix(dnsName, ".us-central1.sql.goog.") || len(strings.Split(dnsName, ".")) != 6 {
		t.Errorf("%s: dnsName %q, want INSTANCE_UID.PROJECT_DNS_LABEL.us-central1.sql.goog.", what, dnsName)
	}
	want := 1
	if autoDNS {
		want = 2
	}
	if len(names) != want {
		t.Fatalf("%s: dnsNames %+v, want %d", what, names, want)
	}
	for _, n := range names {
		if n.ConnectionType != "PRIVATE_SERVICE_CONNECT" || n.DnsScope != "INSTANCE" {
			t.Errorf("%s: dnsNames entry %+v", what, n)
		}
	}
	last := names[len(names)-1]
	if last.Name != dnsName || last.RecordManager != "CUSTOMER" {
		t.Errorf("%s: the customer's name %+v, want %s", what, last, dnsName)
	}
	if autoDNS {
		a := names[0]
		if a.RecordManager != "CLOUD_SQL_AUTOMATION" || strings.TrimSuffix(a.Name, "sql-psc.goog.") != strings.TrimSuffix(dnsName, "sql.goog.") {
			t.Errorf("%s: the automated name %+v, want %s's in sql-psc.goog", what, a, dnsName)
		}
		auto = strings.TrimSuffix(a.Name, ".")
	}
	return auto, strings.TrimSuffix(dnsName, ".")
}

// TestPSCConnectSettingsAndDNSNames (#2348): an instance, a read replica
// and a read pool with Private Service Connect answer, in instances.get
// and connect.get, their own per-instance DNS names (dnsName, the
// customer's in sql.goog, and with pscAutoDnsEnabled the automated one in
// sql-psc.goog first) and pscEnabled; no PRIMARY address without
// ipv4Enabled. DNS automation is refused without Private Service Connect
// or an automatic endpoint. Each attachment's endpoint carries the
// automated name for its network's record. The official Go connector with
// WithPSC dials the automated name at 3307 and completes TLS against the
// certificate the listener presents for that server name.
func TestPSCConnectSettingsAndDNSNames(t *testing.T) {
	srv, _, svc := poolTestServer(t)
	srv.SetAutoConnector(&autoConns{})
	ctx := context.Background()

	bad := &sqladmin.DatabaseInstance{Name: "nopsc", DatabaseVersion: "POSTGRES_17", Settings: &sqladmin.Settings{Tier: "db-perf-optimized-N-2",
		Edition: "ENTERPRISE_PLUS", IpConfiguration: &sqladmin.IpConfiguration{PscConfig: &sqladmin.PscConfig{PscAutoDnsEnabled: true}}}}
	_, err := svc.Instances.Insert("proj", bad).Do()
	wantErr(t, "pscAutoDnsEnabled without pscEnabled", err, "400", "pscAutoDnsEnabled", "pscEnabled")
	bad.Settings.IpConfiguration = pscIP(true)
	bad.Settings.IpConfiguration.PscConfig.PscAutoConnections = nil
	_, err = svc.Instances.Insert("proj", bad).Do()
	wantErr(t, "pscAutoDnsEnabled without pscAutoConnections", err, "400", "pscAutoDnsEnabled", "pscAutoConnections")

	op, err := svc.Instances.Insert("proj", &sqladmin.DatabaseInstance{Name: "prim", DatabaseVersion: "POSTGRES_17",
		Settings: &sqladmin.Settings{Tier: "db-perf-optimized-N-2", Edition: "ENTERPRISE_PLUS", IpConfiguration: pscIP(true)}}).Do()
	mustOp(t, svc, op, err)
	op, err = svc.Instances.Insert("proj", &sqladmin.DatabaseInstance{Name: "rep", MasterInstanceName: "prim", DatabaseVersion: "POSTGRES_17",
		Settings: &sqladmin.Settings{Tier: "db-perf-optimized-N-2", Edition: "ENTERPRISE_PLUS", IpConfiguration: pscIP(false)}}).Do()
	mustOp(t, svc, op, err)
	rp := pool("rp", "prim", 2)
	rp.Settings.IpConfiguration = pscIP(true)
	op, err = svc.Instances.Insert("proj", rp).Do()
	mustOp(t, svc, op, err)
	op, err = svc.Instances.Insert("proj", &sqladmin.DatabaseInstance{Name: "plain", DatabaseVersion: "POSTGRES_17",
		Settings: &sqladmin.Settings{Tier: "db-perf-optimized-N-2", Edition: "ENTERPRISE_PLUS"}}).Do()
	mustOp(t, svc, op, err)

	seen := map[string]string{}
	for _, c := range []struct {
		name    string
		autoDNS bool
	}{{"prim", true}, {"rep", false}, {"rp", true}} {
		in, err := svc.Instances.Get("proj", c.name).Do()
		if err != nil {
			t.Fatal(err)
		}
		auto, legacy := wantPSCNames(t, c.name+" instances.get", in.DnsName, in.DnsNames, c.autoDNS)
		cs, err := svc.Connect.Get("proj", c.name).Do()
		if err != nil {
			t.Fatal(err)
		}
		if !cs.PscEnabled {
			t.Errorf("%s: connect.get pscEnabled false", c.name)
		}
		cauto, clegacy := wantPSCNames(t, c.name+" connect.get", cs.DnsName, cs.DnsNames, c.autoDNS)
		if cauto != auto || clegacy != legacy {
			t.Errorf("%s: connect.get's names %q %q differ from instances.get's %q %q", c.name, cauto, clegacy, auto, legacy)
		}
		for _, ip := range cs.IpAddresses {
			if ip.Type == "PRIMARY" {
				t.Errorf("%s: connect.get answers a PRIMARY address without ipv4Enabled: %+v", c.name, cs.IpAddresses)
			}
		}
		if o, dup := seen[legacy]; dup {
			t.Errorf("%s and %s share the DNS name %s", c.name, o, legacy)
		}
		seen[legacy] = c.name
		// The attachment's endpoint carries the automated name alone.
		ep, _, ok := srv.PSCAttachment(in.PscServiceAttachmentLink, "consumer")
		if !ok {
			t.Fatalf("%s: attachment %s does not resolve", c.name, in.PscServiceAttachmentLink)
		}
		if (auto == "" && len(ep.AutoDNSNames) != 0) || (auto != "" && (len(ep.AutoDNSNames) != 1 || ep.AutoDNSNames[0] != auto)) {
			t.Errorf("%s: the endpoint's DNS records %v, want %q", c.name, ep.AutoDNSNames, auto)
		}
		// The attachment's publisher, as Database Migration Service reads
		// it (#2257), has the instance's own dnsName, a profile's host
		// (main CI 46831933133: it had the pre-#2348 name).
		if pub, ok := srv.PSCInstance(in.PscServiceAttachmentLink); !ok || pub.DNSName != in.DnsName || pub.Instance != c.name {
			t.Errorf("%s: the attachment's publisher %+v, %v; want dnsName %s", c.name, pub, ok, in.DnsName)
		}
		// The listener knows the instance by each name.
		for _, n := range []string{auto, legacy, legacy + "."} {
			if n == "" {
				continue
			}
			if p, i, node, ok := srv.serverNameInstance(n); !ok || p != "proj" || i != c.name || node != 0 {
				t.Errorf("server name %s resolves to %s %s %v, want proj %s", n, p, i, ok, c.name)
			}
		}
	}
	if cs, err := svc.Connect.Get("proj", "plain").Do(); err != nil || cs.PscEnabled || len(cs.IpAddresses) != 1 || cs.IpAddresses[0].Type != "PRIMARY" {
		t.Errorf("an instance without Private Service Connect: %+v, %v", cs, err)
	}
	if _, _, _, ok := srv.serverNameInstance("000000000000.aaaaaaaaaaaaa.us-central1.sql-psc.goog"); ok {
		t.Error("an unknown PSC name resolves to an instance")
	}

	// The official connector's PSC option.
	srv.conn.start(srv)
	t.Cleanup(srv.conn.stop)
	listener := srv.conn.ln.Addr().String()
	in, _ := svc.Instances.Get("proj", "prim").Do()
	want := strings.TrimSuffix(in.DnsNames[0].Name, ".") + ":3307"
	var dialed string
	d, err := cloudsqlconn.NewDialer(ctx,
		cloudsqlconn.WithAdminAPIEndpoint(svc.BasePath),
		cloudsqlconn.WithTokenSource(oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "unused", Expiry: time.Now().Add(time.Hour)})),
		// Built-in metrics export to monitoring.googleapis.com by default
		// (cloudsqlconn v1.27): never from a test.
		cloudsqlconn.WithBuiltInMetrics(false),
		cloudsqlconn.WithDialFunc(func(ctx context.Context, network, addr string) (net.Conn, error) {
			dialed = addr
			return (&net.Dialer{}).DialContext(ctx, network, listener)
		}))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.Dial(ctx, "proj:us-central1:plain", cloudsqlconn.WithPSC()); err == nil || !strings.Contains(err.Error(), "PSC") {
		t.Errorf("WithPSC to an instance without Private Service Connect: %v, want no PSC address", err)
	}
	c, err := d.Dial(ctx, "proj:us-central1:prim", cloudsqlconn.WithPSC())
	if err != nil {
		t.Fatalf("WithPSC: %v", err)
	}
	c.Close()
	if dialed != want {
		t.Errorf("the connector dialed %s, want %s", dialed, want)
	}
	// Without PSC, an instance without a public IP has no address to dial.
	if _, err := d.Dial(ctx, "proj:us-central1:prim"); err == nil {
		t.Error("a public dial of an instance without ipv4Enabled succeeded")
	}
}
