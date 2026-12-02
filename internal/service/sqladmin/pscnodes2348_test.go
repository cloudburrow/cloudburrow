package sqladmin

import (
	"crypto/x509"
	"encoding/pem"
	"slices"
	"strings"
	"testing"

	sqladmin "google.golang.org/api/sqladmin/v1"
)

// TestPSCNodeNamesWriteEndpointAndCASCertificates (#2348): a read pool's
// nodes with Private Service Connect answer names of their own, in
// instances.get and connect.get (ConnectPoolNodeConfig), each node's
// automatic endpoint carries its automated name, and the listener routes a
// node's name to that node. pscWriteEndpointDnsEnabled is refused without
// DNS automation or Enterprise Plus; with it the instance answers a global
// name (dnsScope CLUSTER) recorded at the current primary's automatic
// endpoint, which follows a switchover. A GOOGLE_MANAGED_CAS_CA instance's
// server certificate carries its Private Service Connect names.
func TestPSCNodeNamesWriteEndpointAndCASCertificates(t *testing.T) {
	srv, _, svc := poolTestServer(t)
	srv.SetAutoConnector(&autoConns{})

	// The write endpoint's refusals.
	w := pscIP(false)
	w.PscConfig.PscWriteEndpointDnsEnabled = true
	_, err := svc.Instances.Insert("proj", &sqladmin.DatabaseInstance{Name: "noauto", DatabaseVersion: "POSTGRES_17",
		Settings: &sqladmin.Settings{Tier: "db-perf-optimized-N-2", Edition: "ENTERPRISE_PLUS", IpConfiguration: w}}).Do()
	wantErr(t, "pscWriteEndpointDnsEnabled without pscAutoDnsEnabled", err, "400", "pscWriteEndpointDnsEnabled", "pscAutoDnsEnabled")
	w = pscIP(true)
	w.PscConfig.PscWriteEndpointDnsEnabled = true
	_, err = svc.Instances.Insert("proj", &sqladmin.DatabaseInstance{Name: "ent", DatabaseVersion: "POSTGRES_15",
		Settings: &sqladmin.Settings{Tier: "db-custom-2-7680", Edition: "ENTERPRISE", IpConfiguration: w}}).Do()
	wantErr(t, "pscWriteEndpointDnsEnabled on Enterprise", err, "400", "pscWriteEndpointDnsEnabled", "Enterprise Plus")

	op, err := svc.Instances.Insert("proj", &sqladmin.DatabaseInstance{Name: "prim", DatabaseVersion: "POSTGRES_17",
		Settings: &sqladmin.Settings{Tier: "db-perf-optimized-N-2", Edition: "ENTERPRISE_PLUS", IpConfiguration: w}}).Do()
	mustOp(t, svc, op, err)
	op, err = svc.Instances.Insert("proj", &sqladmin.DatabaseInstance{Name: "dr", MasterInstanceName: "prim", Region: "us-east1",
		DatabaseVersion: "POSTGRES_17", Settings: &sqladmin.Settings{Tier: "db-perf-optimized-N-2", Edition: "ENTERPRISE_PLUS", IpConfiguration: pscIP(true)}}).Do()
	mustOp(t, svc, op, err)
	rp := pool("rp", "prim", 2)
	rp.Settings.IpConfiguration = pscIP(true)
	op, err = svc.Instances.Insert("proj", rp).Do()
	mustOp(t, svc, op, err)

	// The global name.
	in, err := svc.Instances.Get("proj", "prim").Do()
	if err != nil {
		t.Fatal(err)
	}
	var global string
	for _, n := range in.DnsNames {
		if n.DnsScope == "CLUSTER" {
			if global != "" || n.ConnectionType != "PRIVATE_SERVICE_CONNECT" || n.RecordManager != "CLOUD_SQL_AUTOMATION" {
				t.Errorf("write endpoint entry %+v", n)
			}
			global = strings.TrimSuffix(n.Name, ".")
		}
	}
	if !strings.HasSuffix(global, ".global.sql-psc.goog") || len(strings.Split(global, ".")) != 5 {
		t.Fatalf("the write endpoint's name %q, want UID.LABEL.global.sql-psc.goog in %+v", global, in.DnsNames)
	}
	if cs, err := svc.Connect.Get("proj", "prim").Do(); err != nil || !slices.ContainsFunc(cs.DnsNames, func(n *sqladmin.DnsNameMapping) bool {
		return n.DnsScope == "CLUSTER" && n.Name == global+"."
	}) {
		t.Errorf("connect.get lacks the write endpoint name: %v %+v", err, cs)
	}

	records := func(name string) []string {
		in, err := svc.Instances.Get("proj", name).Do()
		if err != nil {
			t.Fatal(err)
		}
		ep, _, ok := srv.PSCAttachment(in.PscServiceAttachmentLink, "consumer")
		if !ok {
			t.Fatalf("%s's attachment does not resolve", name)
		}
		return ep.AutoDNSNames
	}
	if !slices.Contains(records("prim"), global) || slices.Contains(records("dr"), global) {
		t.Errorf("before the switchover: prim's records %v, dr's %v; want %s at prim's", records("prim"), records("dr"), global)
	}
	if _, i, _, ok := srv.serverNameInstance(global); !ok || i != "prim" {
		t.Errorf("the write endpoint's name resolves to %q, want prim", i)
	}
	// The roles reversed as a switchover leaves them: the name now
	// resolves to dr, the new primary.
	srv.emu.Lock()
	d, p := srv.writes.byName["dr"], srv.writes.byName["prim"]
	d.spec.MasterInstanceName, d.spec.FailoverDR = "", "prim"
	p.spec.MasterInstanceName, p.spec.FailoverDR = "dr", ""
	srv.emu.Unlock()
	if !slices.Contains(records("dr"), global) || slices.Contains(records("prim"), global) {
		t.Errorf("after the switchover: prim's records %v, dr's %v; want %s at dr's", records("prim"), records("dr"), global)
	}
	if _, i, _, ok := srv.serverNameInstance(global); !ok || i != "dr" {
		t.Errorf("after the switchover the write endpoint's name resolves to %q, want dr", i)
	}

	// The pool's nodes.
	pin, err := svc.Instances.Get("proj", "rp").Do()
	if err != nil {
		t.Fatal(err)
	}
	cs, err := svc.Connect.Get("proj", "rp").Do()
	if err != nil {
		t.Fatal(err)
	}
	if len(pin.Nodes) != 2 || len(cs.Nodes) != 2 || cs.NodeCount != 2 {
		t.Fatalf("nodes: instances.get %d, connect.get %d (nodeCount %d); want 2", len(pin.Nodes), len(cs.Nodes), cs.NodeCount)
	}
	seen := map[string]bool{strings.TrimSuffix(pin.DnsName, "."): true}
	for i, n := range pin.Nodes {
		auto, legacy := wantPSCNames(t, n.Name+" instances.get", n.DnsName, n.DnsNames, true)
		c := cs.Nodes[i]
		if c.Name != n.Name {
			t.Errorf("connect.get node %d is %s, want %s", i, c.Name, n.Name)
		}
		cauto, clegacy := wantPSCNames(t, n.Name+" connect.get", c.DnsName, c.DnsNames, true)
		if cauto != auto || clegacy != legacy {
			t.Errorf("%s: connect.get's names %q %q differ from instances.get's %q %q", n.Name, cauto, clegacy, auto, legacy)
		}
		if seen[legacy] {
			t.Errorf("%s's name %s is not its own", n.Name, legacy)
		}
		seen[legacy] = true
		ep, _, ok := srv.PSCAttachment(n.PscServiceAttachmentLink, "consumer")
		if !ok || len(ep.AutoDNSNames) != 1 || ep.AutoDNSNames[0] != auto {
			t.Errorf("%s's endpoint records %v (%v), want %s", n.Name, ep.AutoDNSNames, ok, auto)
		}
		for _, name := range []string{auto, legacy} {
			if pr, inst, node, ok := srv.serverNameInstance(name); !ok || pr != "proj" || inst != "rp" || node != i+1 {
				t.Errorf("%s resolves to %s %s node %d, want proj rp node %d", name, pr, inst, node, i+1)
			}
		}
		if !slices.Contains(srv.instanceDNSNames("proj", "rp"), auto) {
			t.Errorf("the pool's certificate names lack %s's %s", n.Name, auto)
		}
	}

	// A CAS instance's server certificate carries its PSC names.
	cas := pscIP(true)
	cas.ServerCaMode = "GOOGLE_MANAGED_CAS_CA"
	op, err = svc.Instances.Insert("proj", &sqladmin.DatabaseInstance{Name: "cas", DatabaseVersion: "POSTGRES_17",
		Settings: &sqladmin.Settings{Tier: "db-perf-optimized-N-2", Edition: "ENTERPRISE_PLUS", IpConfiguration: cas}}).Do()
	mustOp(t, svc, op, err)
	cin, err := svc.Instances.Get("proj", "cas").Do()
	if err != nil {
		t.Fatal(err)
	}
	list, err := svc.Instances.ListServerCertificates("proj", "cas").Do()
	if err != nil || len(list.ServerCerts) != 1 {
		t.Fatalf("listServerCertificates: %v %+v", err, list)
	}
	b, _ := pem.Decode([]byte(list.ServerCerts[0].Cert))
	if b == nil {
		t.Fatal("unreadable server certificate")
	}
	crt, err := x509.ParseCertificate(b.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	for _, n := range cin.DnsNames {
		want = append(want, strings.TrimSuffix(n.Name, "."))
	}
	if len(want) != 3 {
		t.Errorf("a CAS instance with PSC answers dnsNames %+v; want its two PSC names and its own", cin.DnsNames)
	}
	for _, n := range want {
		if !slices.Contains(crt.DNSNames, n) {
			t.Errorf("the CAS server certificate's SANs %v lack %s", crt.DNSNames, n)
		}
	}
	if err := crt.VerifyHostname(strings.TrimSuffix(cin.DnsNames[0].Name, ".")); err != nil {
		t.Errorf("the CAS certificate does not verify for the automated name: %v", err)
	}
}
