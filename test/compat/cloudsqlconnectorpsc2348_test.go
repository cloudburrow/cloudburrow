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
// covers: sql.instances.insert, sql.instances.get, sql.instances.delete, sql.connect.get, sql.connect.generateEphemeral, compute.instances.insert, compute.instances.delete
func TestCloudSQLReadPoolConnectorPSCPostgres(t *testing.T) {
	if os.Getenv(EnvCloudSQL) == "" {
		t.Skip("needs --services cloudsql")
	}
	connectorPSC(t, connectorPSCEngine{version: "POSTGRES_17", short: "pg", user: "postgres", db: "postgres",
		setup: "CREATE TABLE t (v text); INSERT INTO t VALUES ('before')", query: "SELECT v FROM t"}, "10.163.0.0/28")
}

// TestCloudSQLReadPoolConnectorPSCMySQL is the MySQL half (#2348).
// covers: sql.instances.insert, sql.instances.get, sql.instances.delete, sql.connect.get, sql.connect.generateEphemeral, compute.instances.insert, compute.instances.delete
func TestCloudSQLReadPoolConnectorPSCMySQL(t *testing.T) {
	if os.Getenv(EnvMySQL) == "" {
		t.Skip("needs --services cloudsql-mysql")
	}
	connectorPSC(t, connectorPSCEngine{version: "MYSQL_8_4", short: "my", user: "root", db: "mysql", mysql: true,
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
	psc := func(ipv4 bool) *sqladmin.IpConfiguration {
		return &sqladmin.IpConfiguration{Ipv4Enabled: ipv4, ForceSendFields: []string{"Ipv4Enabled"},
			PscConfig: &sqladmin.PscConfig{PscEnabled: true, AllowedConsumerProjects: []string{p}, PscAutoDnsEnabled: true,
				PscAutoConnections: []*sqladmin.PscAutoConnectionConfig{{ConsumerNetwork: network, ConsumerProject: p}}}}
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
	for _, n := range []string{primary, pool} {
		in, err := svc.Instances.Get(p, n).Do()
		if err != nil {
			t.Fatal(err)
		}
		cs, err := svc.Connect.Get(p, n).Do()
		if err != nil {
			t.Fatal(err)
		}
		if !cs.PscEnabled || !strings.HasSuffix(cs.DnsName, "."+region+".sql.goog.") || len(cs.DnsNames) != 2 {
			t.Fatalf("%s's connect settings: pscEnabled %v, dnsName %q, dnsNames %d", n, cs.PscEnabled, cs.DnsName, len(cs.DnsNames))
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
	for _, tg := range targets {
		// The record appears with the VM's network configuration.
		var hosts string
		for deadline := time.Now().Add(2 * time.Minute); time.Now().Before(deadline); time.Sleep(3 * time.Second) {
			if hosts, _ = run("getent hosts "+tg.name, nil); strings.Contains(hosts, tg.ip) {
				break
			}
		}
		if !strings.Contains(hosts, tg.ip) {
			t.Errorf("%s does not resolve to the automatic endpoint %s on the VM: %q", tg.name, tg.ip, hosts)
			continue
		}
		cmd := fmt.Sprintf("/tmp/sqlpsc -admin http://%s/ -instance %s -engine %s -user %s -password Root-pass1 -db %s -query %q -resolve %s",
			admin, tg.conn, map[bool]string{false: "postgres", true: "mysql"}[e.mysql], e.user, e.db, e.query, tg.name)
		out, err := run(cmd, nil)
		t.Logf("the connector with WithPSC to %s, on the VM:\n%s", tg.conn, out)
		if err != nil || !strings.Contains(out, "ROW=before\n") || !strings.HasSuffix(strings.TrimSpace(out), "OK") {
			t.Errorf("the connector with WithPSC to %s (%s at %s): %v\n%s", tg.conn, tg.name, tg.ip, err, out)
		}
	}
}
