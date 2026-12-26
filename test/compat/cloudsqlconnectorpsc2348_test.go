//go:build compat

package compat

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	ncpb "cloud.google.com/go/networkconnectivity/apiv1/networkconnectivitypb"
	"golang.org/x/crypto/ssh"
	dnsv1 "google.golang.org/api/dns/v1"
	sqladmin "google.golang.org/api/sqladmin/v1"
	"google.golang.org/protobuf/proto"
)

// sqlAdminInCluster is the Admin API's address in the cluster: what a
// VM's connector reaches. `status --format json` reports the cloudburrow-host
// name (with Compute Engine's in-cluster address), and the Service serves
// each published service at its port on this machine.
func sqlAdminInCluster(t *testing.T, h *Harness) string {
	t.Helper()
	cli := os.Getenv(EnvCLI)
	if cli == "" {
		t.Skipf("%s is not set: the in-cluster addresses are read from `status`", EnvCLI)
	}
	out, err := exec.Command(cli, append([]string{"status", "--format", "json"}, cliArgs()...)...).Output()
	var st struct {
		Services []struct {
			ID        string `json:"id"`
			InCluster string `json:"in_cluster"`
		} `json:"services"`
	}
	if jerr := json.Unmarshal(out, &st); jerr != nil {
		t.Fatalf("status --format json (%v): %v", err, jerr)
	}
	_, port, err := net.SplitHostPort(h.Endpoint(EnvSQLAdmin))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range st.Services {
		if s.ID == "compute" && strings.HasPrefix(s.InCluster, "cloudburrow-host.") {
			host, _, err := net.SplitHostPort(s.InCluster)
			if err != nil {
				t.Fatal(err)
			}
			return net.JoinHostPort(host, port)
		}
	}
	t.Fatalf("status reports no in-cluster address for compute: %+v", st.Services)
	return ""
}

// connectorPSCEngine is one engine TestCloudSQLReadPoolConnectorPSC runs.
type connectorPSCEngine struct {
	version, short, user, db, setup, query string
	mysql                                  bool
	port                                   int
}

// authProxyForGuest is Google's Cloud SQL Auth Proxy for the guest's
// architecture: the release EnvCloudSQLProxy names (linux/amd64, as `make
// cloud-sql-proxy` fetches it), or its linux/arm64 sibling on an arm64
// machine (`make CLOUD_SQL_PROXY_PLATFORM=linux.arm64 cloud-sql-proxy`).
func authProxyForGuest(t *testing.T) []byte {
	t.Helper()
	path := os.Getenv(EnvCloudSQLProxy)
	if path == "" {
		t.Skip("needs " + EnvCloudSQLProxy + ": export " + EnvCloudSQLProxy + "=$(make -s cloud-sql-proxy)")
	}
	if runtime.GOARCH != "amd64" {
		path = strings.Replace(path, "/linux.amd64/", "/linux."+runtime.GOARCH+"/", 1)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Skipf("no Auth Proxy for linux/%s (make CLOUD_SQL_PROXY_PLATFORM=linux.%s cloud-sql-proxy): %v", runtime.GOARCH, runtime.GOARCH, err)
	}
	return b
}

// TestCloudSQLReadPoolConnectorPSCPostgres and ...MySQL (#2348): the
// official Cloud SQL Go connector's Private Service Connect option
// (cloudsqlconn.WithPSC), as
// docs.cloud.google.com/sql/docs/postgres/configure-private-service-connect
// and configure-dns set it up. Through the official clients (sqladmin/v1,
// compute/apiv1, networkconnectivity/apiv1): a network with a
// google-cloud-sql service connection policy; an Enterprise Plus primary
// and a read pool of it with Private Service Connect, DNS automation
// (pscAutoDnsEnabled) and an automatic endpoint in the network. connect.get
// answers each pscEnabled, its customer's DNS name (dnsName, in sql.goog)
// and its automated one (dnsNames, CLOUD_SQL_AUTOMATION, in sql-psc.goog).
// A VM on the network runs the connector with WithPSC (pgx or the MySQL
// driver, in testdata/sqlpsc): the automated name resolves there to the
// automatic endpoint's address, the connector dials it at 3307, and reads
// the row written on the primary, from the primary and from the pool.
//
// The rest of what Google documents of the names: the primary's global
// write endpoint name (pscWriteEndpointDnsEnabled, dnsScope CLUSTER, in
// global.sql-psc.goog) resolves on the VM to the primary's automatic
// endpoint and reaches its server; the pool's node answers names of its
// own, its automated one resolving to the node's automatic endpoint and
// reaching that node's server. Google's Cloud SQL Auth Proxy (the pinned
// release, EnvCloudSQLProxy) on the VM, `cloud-sql-proxy --psc
// CONNECTION_NAME` as configure-private-service-connect runs it, serves a
// local port the driver reads the row through, for the primary and the
// pool. The connector's DNS-name mode (WithDNSResolver) reads the row
// through a TXT record of a Cloud DNS private zone, and through a CNAME
// to the instance's DNS name (#2350, round 4).
// covers: sql.instances.insert, sql.instances.get, sql.instances.delete, sql.connect.get, sql.connect.generateEphemeral, sql.connect.resolve, compute.instances.insert, compute.instances.delete
func TestCloudSQLReadPoolConnectorPSCPostgres(t *testing.T) {
	if os.Getenv(EnvCloudSQL) == "" {
		t.Skip("needs --services cloudsql")
	}
	connectorPSC(t, connectorPSCEngine{version: "POSTGRES_17", short: "pg", user: "postgres", db: "postgres", port: 5432,
		setup: "CREATE TABLE t (v text); INSERT INTO t VALUES ('before')", query: "SELECT v FROM t"}, "10.163.0.0/28")
}

// TestCloudSQLReadPoolConnectorPSCMySQL is the MySQL half (#2348).
// covers: sql.instances.insert, sql.instances.get, sql.instances.delete, sql.connect.get, sql.connect.generateEphemeral, sql.connect.resolve, compute.instances.insert, compute.instances.delete
func TestCloudSQLReadPoolConnectorPSCMySQL(t *testing.T) {
	if os.Getenv(EnvMySQL) == "" {
		t.Skip("needs --services cloudsql-mysql")
	}
	connectorPSC(t, connectorPSCEngine{version: "MYSQL_8_4", short: "my", user: "root", db: "mysql", mysql: true, port: 3306,
		setup: "CREATE DATABASE app; CREATE TABLE app.t (v varchar(20)); INSERT INTO app.t VALUES ('before')", query: "SELECT v FROM app.t"},
		"10.164.0.0/28")
}

func connectorPSC(t *testing.T, e connectorPSCEngine, cidr string) {
	h := New(t)
	admin := sqlAdminInCluster(t, h)
	if admin == "" {
		t.Skip("the Admin API is not published to the cluster")
	}
	opts := sqlComputeOpts(t, h)
	c := ncClient(t, h)
	svc := sqlAdminService(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 13*time.Minute)
	t.Cleanup(cancel)
	p := h.Project()
	const region, zone = "us-central1", "us-central1-a"

	// The connector, built for the guest.
	probe := t.TempDir() + "/sqlpsc"
	build := exec.CommandContext(ctx, "go", "build", "-trimpath", "-o", probe, "./testdata/sqlpsc")
	build.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+runtime.GOARCH, "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the connector probe: %v: %s", err, out)
	}
	bin, err := os.ReadFile(probe)
	if err != nil {
		t.Fatal(err)
	}

	suffix := fmt.Sprintf("%d", time.Now().UnixNano()%1e6)
	name := "ct-cpsc-" + e.short + "-" + suffix
	network, sub := ncNetwork(t, h, name, cidr)
	op0, err := c.CreateServiceConnectionPolicy(ctx, &ncpb.CreateServiceConnectionPolicyRequest{Parent: "projects/" + p + "/locations/" + region,
		ServiceConnectionPolicyId: name, ServiceConnectionPolicy: &ncpb.ServiceConnectionPolicy{Network: network,
			ServiceClass: "google-cloud-sql", PscConfig: &ncpb.ServiceConnectionPolicy_PscConfig{Subnetworks: []string{sub}}}})
	if err != nil {
		t.Fatal(err)
	}
	pol, err := op0.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if op, err := c.DeleteServiceConnectionPolicy(context.Background(), &ncpb.DeleteServiceConnectionPolicyRequest{Name: pol.GetName()}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	// The primary has the write endpoint name too.
	psc := func(primary bool) *sqladmin.IpConfiguration {
		return &sqladmin.IpConfiguration{Ipv4Enabled: primary, ForceSendFields: []string{"Ipv4Enabled"},
			PscConfig: &sqladmin.PscConfig{PscEnabled: true, AllowedConsumerProjects: []string{p}, PscAutoDnsEnabled: true,
				PscWriteEndpointDnsEnabled: primary,
				PscAutoConnections:         []*sqladmin.PscAutoConnectionConfig{{ConsumerNetwork: network, ConsumerProject: p}}}}
	}

	// The primary keeps its public IP, for the row written from here.
	primary, pool := name+"-p", name+"-rp"
	t.Cleanup(func() { deleteReadPoolInstance(t, svc, p, primary) })
	t.Cleanup(func() { deleteReadPoolInstance(t, svc, p, pool) })
	pin := createSQLInstance(t, svc, p, &sqladmin.DatabaseInstance{Name: primary, DatabaseVersion: e.version, RootPassword: "Root-pass1",
		Region: region, Settings: &sqladmin.Settings{Tier: "db-perf-optimized-N-2", Edition: "ENTERPRISE_PLUS", IpConfiguration: psc(true)}})
	pdb := sqlEngine{mysql: e.mysql}.root(t, h, pin.ConnectionName)
	for _, q := range strings.Split(e.setup, "; ") {
		q := q
		eventually(t, q, func() error { _, err := pdb.Exec(q); return err })
	}
	op, err := svc.Instances.Insert(p, &sqladmin.DatabaseInstance{Name: pool, MasterInstanceName: primary, InstanceType: "READ_POOL_INSTANCE",
		NodeCount: 1, Region: region, Settings: &sqladmin.Settings{Tier: "db-perf-optimized-N-2", Edition: "ENTERPRISE_PLUS",
			IpConfiguration: psc(false)}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	waitSQLOp(t, svc, p, op)

	// connect.get: pscEnabled and the names; the automated one is
	// recorded at the automatic endpoint's address.
	type target struct{ conn, name, ip string }
	var targets []target
	var global target     // the write endpoint
	var node target       // the pool's node, by its own name
	var primaryDNS string // the primary's customer DNS name, in sql.goog
	for _, n := range []string{primary, pool} {
		in, err := svc.Instances.Get(p, n).Do()
		if err != nil {
			t.Fatal(err)
		}
		cs, err := svc.Connect.Get(p, n).Do()
		if err != nil {
			t.Fatal(err)
		}
		want := 2 // the automated name and the customer's
		if n == primary {
			want = 3 // and the write endpoint's
		}
		if !cs.PscEnabled || !strings.HasSuffix(cs.DnsName, "."+region+".sql.goog.") || len(cs.DnsNames) != want {
			t.Fatalf("%s's connect settings: pscEnabled %v, dnsName %q, dnsNames %+v", n, cs.PscEnabled, cs.DnsName, cs.DnsNames)
		}
		a := cs.DnsNames[0]
		if a.ConnectionType != "PRIVATE_SERVICE_CONNECT" || a.DnsScope != "INSTANCE" || a.RecordManager != "CLOUD_SQL_AUTOMATION" ||
			!strings.HasSuffix(a.Name, "."+region+".sql-psc.goog.") {
			t.Errorf("%s's automated DNS name: %+v", n, a)
		}
		if in.DnsName != cs.DnsName {
			t.Errorf("%s: instances.get's dnsName %q, connect.get's %q", n, in.DnsName, cs.DnsName)
		}
		var ip string
		if ic := in.Settings.IpConfiguration; ic != nil && ic.PscConfig != nil && len(ic.PscConfig.PscAutoConnections) == 1 {
			ip = ic.PscConfig.PscAutoConnections[0].IpAddress
		}
		if ip == "" {
			t.Fatalf("%s has no automatic endpoint: %+v", n, in.Settings.IpConfiguration)
		}
		targets = append(targets, target{conn: in.ConnectionName, name: strings.TrimSuffix(a.Name, "."), ip: ip})
		if n == primary {
			w := cs.DnsNames[2]
			if w.ConnectionType != "PRIVATE_SERVICE_CONNECT" || w.DnsScope != "CLUSTER" || w.RecordManager != "CLOUD_SQL_AUTOMATION" ||
				!strings.HasSuffix(w.Name, ".global.sql-psc.goog.") {
				t.Errorf("the primary's write endpoint name: %+v", w)
			}
			global = target{conn: in.ConnectionName, name: strings.TrimSuffix(w.Name, "."), ip: ip}
			primaryDNS = cs.DnsName
			continue
		}
		// The pool's node: its own names, in instances.get and connect.get.
		if len(in.Nodes) != 1 || len(cs.Nodes) != 1 {
			t.Fatalf("the pool's nodes: instances.get %d, connect.get %d; want 1", len(in.Nodes), len(cs.Nodes))
		}
		nd, cn := in.Nodes[0], cs.Nodes[0]
		if len(nd.DnsNames) != 2 || nd.DnsNames[0].RecordManager != "CLOUD_SQL_AUTOMATION" || nd.DnsNames[0].DnsScope != "INSTANCE" ||
			!strings.HasSuffix(nd.DnsNames[0].Name, "."+region+".sql-psc.goog.") || nd.DnsName != nd.DnsNames[1].Name ||
			nd.DnsName == in.DnsName || cn.Name != nd.Name || cn.DnsName != nd.DnsName || len(cn.DnsNames) != 2 || cn.DnsNames[0].Name != nd.DnsNames[0].Name {
			t.Fatalf("the node's names: instances.get %q %+v, connect.get %s %q %+v", nd.DnsName, nd.DnsNames, cn.Name, cn.DnsName, cn.DnsNames)
		}
		if len(nd.PscAutoConnections) != 1 || nd.PscAutoConnections[0].IpAddress == "" {
			t.Fatalf("the node has no automatic endpoint: %+v", nd.PscAutoConnections)
		}
		node = target{conn: in.ConnectionName, name: strings.TrimSuffix(nd.DnsNames[0].Name, "."), ip: nd.PscAutoConnections[0].IpAddress}
	}

	// The VM on the network, its connector given the probe.
	insts, err := computeapi.NewInstancesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	sshPub, _ := ssh.NewPublicKey(pub)
	signer, _ := ssh.NewSignerFromKey(priv)
	vm := name + "-vm"
	op2, err := insts.Insert(ctx, &computepb.InsertInstanceRequest{Project: p, Zone: zone, InstanceResource: &computepb.Instance{
		Name:        proto.String(vm),
		MachineType: proto.String("zones/" + zone + "/machineTypes/e2-small"),
		Disks: []*computepb.AttachedDisk{{Boot: proto.Bool(true), AutoDelete: proto.Bool(true),
			InitializeParams: &computepb.AttachedDiskInitializeParams{SourceImage: proto.String("projects/debian-cloud/global/images/family/debian-12")}}},
		NetworkInterfaces: []*computepb.NetworkInterface{{Network: proto.String(network), Subnetwork: proto.String(sub)}},
		Metadata: &computepb.Metadata{Items: []*computepb.Items{{Key: proto.String("ssh-keys"),
			Value: proto.String("tester:" + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub))) + " tester")}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if op, err := insts.Delete(context.Background(), &computepb.DeleteInstanceRequest{Project: p, Zone: zone, Instance: vm}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	if err := op2.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	sshAddr := vmSSHAddress(t, sqlComputeEndpoint(h), p, zone, vm)
	run := func(cmd string, stdin []byte) (string, error) {
		var out string
		var err error
		for deadline := time.Now().Add(3 * time.Minute); ; time.Sleep(2 * time.Second) {
			var cl *ssh.Client
			cl, err = ssh.Dial("tcp", sshAddr, &ssh.ClientConfig{User: "tester", Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)},
				HostKeyCallback: ssh.InsecureIgnoreHostKey(), Timeout: 10 * time.Second})
			if err == nil {
				var s *ssh.Session
				if s, err = cl.NewSession(); err == nil {
					if stdin != nil {
						s.Stdin = bytes.NewReader(stdin)
					}
					var b []byte
					b, err = s.CombinedOutput(cmd)
					out = string(b)
				}
				cl.Close()
				if err == nil {
					return out, nil
				}
				if _, exit := err.(*ssh.ExitError); exit {
					return out, err
				}
			}
			if time.Now().After(deadline) {
				return out, err
			}
		}
	}
	if out, err := run("cat > /tmp/sqlpsc && chmod +x /tmp/sqlpsc", bin); err != nil {
		t.Fatalf("copy the probe: %v: %s", err, out)
	}
	// The Admin API calls' token, one the instance issued (#3413).
	tok, err := theInstanceToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if out, err := run("umask 077 && cat > /tmp/cb-token", []byte(tok)); err != nil {
		t.Fatalf("copy the token: %v: %s", err, out)
	}
	// resolves waits for tg's record with the VM's network configuration.
	resolves := func(tg target) bool {
		var hosts string
		for deadline := time.Now().Add(2 * time.Minute); time.Now().Before(deadline); time.Sleep(3 * time.Second) {
			if hosts, _ = run("getent hosts "+tg.name, nil); strings.Contains(hosts, tg.ip) {
				return true
			}
		}
		t.Errorf("%s does not resolve to the automatic endpoint %s on the VM: %q", tg.name, tg.ip, hosts)
		return false
	}
	engine := map[bool]string{false: "postgres", true: "mysql"}[e.mysql]
	reads := func(t *testing.T, what, cmd string) {
		t.Helper()
		out, err := run(cmd, nil)
		t.Logf("%s, on the VM:\n%s", what, out)
		if err != nil || !strings.Contains(out, "ROW=before\n") || !strings.HasSuffix(strings.TrimSpace(out), "OK") {
			t.Errorf("%s: %v\n%s", what, err, out)
		}
	}
	for _, tg := range targets {
		if !resolves(tg) {
			continue
		}
		reads(t, "the connector with WithPSC to "+tg.conn, fmt.Sprintf("/tmp/sqlpsc -token-file /tmp/cb-token -admin http://%s/ -instance %s -engine %s -user %s -password Root-pass1 -db %s -query %q -resolve %s",
			admin, tg.conn, engine, e.user, e.db, e.query, tg.name))
	}

	// The connector's DNS-name mode (#2350, round 4), as
	// sql/docs/postgres/connect-connectors#dns and configure-dns set it
	// up: a private zone of Cloud DNS bound to the network with a TXT
	// record of the instance's connection name, which the connector
	// (WithDNSResolver) looks up on the VM; a CNAME to the instance's DNS
	// name (sql.goog), which it follows to the Admin API's connect.resolve;
	// and that name's A record at the endpoint in a REGION.sql.goog
	// private zone, as configure-dns has the customer make it.
	t.Run("DNSName", func(t *testing.T) {
		h := h.For(t)
		dsvc := dnsServiceAt(t, sqlComputeEndpoint(h))
		tg := targets[0]
		private := func(zone, dnsName string, rrs ...*dnsv1.ResourceRecordSet) {
			t.Helper()
			if _, err := dsvc.ManagedZones.Create(p, &dnsv1.ManagedZone{Name: zone, DnsName: dnsName, Description: "", Visibility: "private",
				PrivateVisibilityConfig: &dnsv1.ManagedZonePrivateVisibilityConfig{Networks: []*dnsv1.ManagedZonePrivateVisibilityConfigNetwork{{NetworkUrl: network}}}}).Do(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { dnsDeleteZone(dsvc, p, zone) })
			if _, err := dsvc.Changes.Create(p, zone, &dnsv1.Change{Additions: rrs}).Do(); err != nil {
				t.Fatal(err)
			}
		}
		domain := "db" + suffix + ".example.com."
		private(name+"-dns", domain,
			&dnsv1.ResourceRecordSet{Name: "primary." + domain, Type: "TXT", Ttl: 600, Rrdatas: []string{`"` + tg.conn + `"`}},
			&dnsv1.ResourceRecordSet{Name: "alias." + domain, Type: "CNAME", Ttl: 600, Rrdatas: []string{primaryDNS}})
		private(name+"-sqlgoog", region+".sql.goog.",
			&dnsv1.ResourceRecordSet{Name: primaryDNS, Type: "A", Ttl: 600, Rrdatas: []string{tg.ip}},
			&dnsv1.ResourceRecordSet{Name: primaryDNS, Type: "TXT", Ttl: 600, Rrdatas: []string{`"` + tg.conn + `"`}})
		if !resolves(target{name: strings.TrimSuffix(primaryDNS, "."), ip: tg.ip}) {
			return
		}
		for _, d := range []string{"primary." + domain, "alias." + domain} {
			reads(t, "the connector's DNS-name mode with "+d, fmt.Sprintf("/tmp/sqlpsc -token-file /tmp/cb-token -dns -admin http://%s/ -instance %s -engine %s -user %s -password Root-pass1 -db %s -query %q",
				admin, strings.TrimSuffix(d, "."), engine, e.user, e.db, e.query))
		}
	})

	// The write endpoint's name and the node's, at the server's port.
	for _, tg := range []target{global, node} {
		if resolves(tg) {
			reads(t, tg.name+" at the server's port", fmt.Sprintf("/tmp/sqlpsc -direct %s:%d -engine %s -user %s -password Root-pass1 -db %s -query %q",
				tg.name, e.port, engine, e.user, e.db, e.query))
		}
	}

	// Google's Auth Proxy with --psc, on the VM.
	t.Run("AuthProxy", func(t *testing.T) {
		proxy := authProxyForGuest(t)
		if out, err := run("cat > /tmp/cloud-sql-proxy && chmod +x /tmp/cloud-sql-proxy", proxy); err != nil {
			t.Fatalf("copy the Auth Proxy: %v: %s", err, out)
		}
		for i, tg := range targets {
			port := 25432 + i
			// Started in the background, its PID recorded; stopped by it.
			start := fmt.Sprintf("nohup /tmp/cloud-sql-proxy --psc --sqladmin-api-endpoint http://%s/ --token \"$(cat /tmp/cb-token)\" --auto-iam-authn=false "+
				"--address 127.0.0.1 --port %d %s > /tmp/proxy-%d.log 2>&1 & echo $! > /tmp/proxy-%d.pid", admin, port, tg.conn, i, i)
			if out, err := run(start, nil); err != nil {
				t.Fatalf("start the Auth Proxy: %v: %s", err, out)
			}
			reads(t, fmt.Sprintf("the Auth Proxy with --psc to %s", tg.conn), fmt.Sprintf("/tmp/sqlpsc -direct 127.0.0.1:%d -engine %s -user %s -password Root-pass1 -db %s -query %q",
				port, engine, e.user, e.db, e.query))
			log, _ := run(fmt.Sprintf("kill $(cat /tmp/proxy-%d.pid); sleep 1; cat /tmp/proxy-%d.log", i, i), nil)
			t.Logf("the Auth Proxy's log:\n%s", log)
		}
	})
}
