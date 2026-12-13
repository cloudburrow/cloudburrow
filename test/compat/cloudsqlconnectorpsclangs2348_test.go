//go:build compat

package compat

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	ncpb "cloud.google.com/go/networkconnectivity/apiv1/networkconnectivitypb"
	"golang.org/x/crypto/ssh"
	dnsv1 "google.golang.org/api/dns/v1"
	"google.golang.org/api/option"
	su "google.golang.org/api/serviceusage/v1"
	sqladmin "google.golang.org/api/sqladmin/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// sqlPSCConnectorsRootFS builds testdata/sqlpscconnectors (tagged by its
// files' hash, as .github/scripts/sqlpsc-image.sh tags it), unless it is
// in Docker already, and exports its root filesystem, gzipped, to a file of
// t's: what the VM runs Google's Java, Python and Node.js connectors in,
// with chroot. The image is logged by name and ID, the only image the test
// adds.
func sqlPSCConnectorsRootFS(ctx context.Context, t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker is not installed")
	}
	src, err := filepath.Abs(filepath.Join("testdata", "sqlpscconnectors"))
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	sum := sha256.New()
	for _, n := range names {
		b, err := os.ReadFile(filepath.Join(src, n))
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(sum, "%s\x00%d\x00", n, len(b))
		sum.Write(b)
	}
	image := fmt.Sprintf("cloudburrow-compat-sqlpscconnectors:%x", sum.Sum(nil))[:len("cloudburrow-compat-sqlpscconnectors:")+12]
	if exec.CommandContext(ctx, "docker", "image", "inspect", image).Run() != nil {
		// CI builds it once a run (ci.yml's sqlpsc-image job,
		// .github/scripts/sqlpsc-image.sh, #2806) and the parts that run
		// this test load it: a build here took most of a part's minutes,
		// and main run 49089741994's stalled for 6. So in CI a missing
		// image fails at once, naming the job, and is never built here.
		if os.Getenv("CLOUDBURROW_REQUIRE_PREBUILT_SQLPSC_IMAGE") != "" {
			t.Fatalf("%s is not in Docker: CI loads it from the sqlpsc-image job's compat-sqlpsc-image artifact (.github/scripts/sqlpsc-image.sh load) and never builds it in a test (CLOUDBURROW_REQUIRE_PREBUILT_SQLPSC_IMAGE); re-run that job, or check that compat_part_sqlpsc names this test", image)
		}
		buildTestImage(ctx, t, image, src)
	}
	id, _ := exec.CommandContext(ctx, "docker", "image", "inspect", "--format", "{{.Id}}", image).Output()
	t.Logf("the connectors' image: %s %s", image, strings.TrimSpace(string(id)))
	cid, err := exec.CommandContext(ctx, "docker", "create", image, "true").Output()
	if err != nil {
		t.Fatalf("docker create %s: %v", image, err)
	}
	c := strings.TrimSpace(string(cid))
	defer func() { _ = exec.Command("docker", "rm", "-f", c).Run() }()
	out := filepath.Join(t.TempDir(), "rootfs.tgz")
	f, err := os.Create(out)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	// docker export | gzip -1: the root filesystem, about 250 MB.
	exp := exec.CommandContext(ctx, "docker", "export", c)
	gz := exec.CommandContext(ctx, "gzip", "-1")
	pipe, err := exp.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	gz.Stdin, gz.Stdout = pipe, f
	var stderr bytes.Buffer
	exp.Stderr, gz.Stderr = &stderr, &stderr
	if err := gz.Start(); err != nil {
		t.Fatal(err)
	}
	if err := exp.Run(); err != nil {
		t.Fatalf("docker export: %v: %s", err, stderr.String())
	}
	if err := gz.Wait(); err != nil {
		t.Fatalf("gzip: %v: %s", err, stderr.String())
	}
	return out
}

// pscVM is a VM on a network, reached over SSH.
type pscVM struct {
	t      *testing.T
	addr   string
	signer ssh.Signer
}

// run runs cmd on the VM with stdin, retrying while SSH is not up yet.
func (v pscVM) run(cmd string, stdin io.Reader) (string, error) {
	var out string
	var err error
	for deadline := time.Now().Add(3 * time.Minute); ; time.Sleep(2 * time.Second) {
		var cl *ssh.Client
		cl, err = ssh.Dial("tcp", v.addr, &ssh.ClientConfig{User: "tester", Auth: []ssh.AuthMethod{ssh.PublicKeys(v.signer)},
			HostKeyCallback: ssh.InsecureIgnoreHostKey(), Timeout: 10 * time.Second})
		if err == nil {
			var s *ssh.Session
			if s, err = cl.NewSession(); err == nil {
				s.Stdin = stdin
				var b []byte
				b, err = s.CombinedOutput(cmd)
				out = string(b)
			}
			cl.Close()
			if err == nil {
				return out, nil
			}
			if _, exit := err.(*ssh.ExitError); exit || stdin != nil {
				return out, err
			}
		}
		if time.Now().After(deadline) {
			return out, err
		}
	}
}

// TestCloudSQLConnectorsPSCJavaPythonNodePostgres2348 and ...MySQL2348
// (#2348): Google's Cloud SQL Java connector (the JDBC socket factory,
// ipTypes=PSC), Python connector (ip_type="psc") and Node.js connector
// (ipType PSC), each the pinned release, on a Compute Engine VM of the
// instance's VPC network, as
// docs.cloud.google.com/sql/docs/postgres/configure-private-service-connect
// documents their PSC option ("use the PSC IP type"). Through the official
// clients (sqladmin/v1, compute/apiv1, networkconnectivity/apiv1, dns/v1):
// a network with a google-cloud-sql service connection policy; a primary
// with Private Service Connect, DNS automation (pscAutoDnsEnabled) and an
// automatic endpoint in the network. Each connector reads connect.get's
// pscEnabled and PSC DNS names from the Admin API (CloudBurrow's, in the
// cluster, with a static token), resolves the automated name on the VM
// (Cloud DNS's record of the automatic endpoint) and dials it at 3307, and
// reads the row written on the primary through its driver (PostgreSQL
// JDBC, pg8000, pg; MySQL Connector/J, PyMySQL, mysql2). Then the
// connectors' DNS-name mode (configure-dns, connect-connectors#dns): each
// is given a domain whose TXT record, in a Cloud DNS private zone bound to
// the network, names the instance, and reads the row again.
//
// The connectors run on the VM in a chroot of testdata/sqlpscconnectors's
// root filesystem (the VM reaches nothing outside the machine, so nothing
// is installed there): no Google client runs on the host.
// covers: sql.instances.insert, sql.instances.get, sql.instances.delete, sql.connect.get, sql.connect.generateEphemeral, compute.instances.insert, compute.instances.delete
func TestCloudSQLConnectorsPSCJavaPythonNodePostgres2348(t *testing.T) {
	if os.Getenv(EnvCloudSQL) == "" {
		t.Skip("needs --services cloudsql")
	}
	connectorPSCLanguages(t, connectorPSCEngine{version: "POSTGRES_17", short: "pg", user: "postgres", db: "postgres", port: 5432,
		setup: "CREATE TABLE t (v text); INSERT INTO t VALUES ('before')", query: "SELECT v FROM t"}, "10.165.0.0/28")
}

// TestCloudSQLConnectorsPSCJavaPythonNodeMySQL2348 is the MySQL half (#2348).
// covers: sql.instances.insert, sql.instances.get, sql.instances.delete, sql.connect.get, sql.connect.generateEphemeral, compute.instances.insert, compute.instances.delete
func TestCloudSQLConnectorsPSCJavaPythonNodeMySQL2348(t *testing.T) {
	if os.Getenv(EnvMySQL) == "" {
		t.Skip("needs --services cloudsql-mysql")
	}
	connectorPSCLanguages(t, connectorPSCEngine{version: "MYSQL_8_4", short: "my", user: "root", db: "app", mysql: true, port: 3306,
		setup: "CREATE DATABASE app; CREATE TABLE app.t (v varchar(20)); INSERT INTO app.t VALUES ('before')", query: "SELECT v FROM t"},
		"10.166.0.0/28")
}

func connectorPSCLanguages(t *testing.T, e connectorPSCEngine, cidr string) {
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
	rootfs := sqlPSCConnectorsRootFS(ctx, t)

	suffix := fmt.Sprintf("%d", time.Now().UnixNano()%1e6)
	name := "ct-cpscl-" + e.short + "-" + suffix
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

	// The primary keeps its public IP, for the row written from here.
	primary := name + "-p"
	pin := createSQLInstance(t, svc, p, &sqladmin.DatabaseInstance{Name: primary, DatabaseVersion: e.version, RootPassword: "Root-pass1",
		Region: region, Settings: &sqladmin.Settings{Tier: "db-custom-1-3840", IpConfiguration: &sqladmin.IpConfiguration{Ipv4Enabled: true,
			PscConfig: &sqladmin.PscConfig{PscEnabled: true, AllowedConsumerProjects: []string{p}, PscAutoDnsEnabled: true,
				PscAutoConnections: []*sqladmin.PscAutoConnectionConfig{{ConsumerNetwork: network, ConsumerProject: p}}}}}})
	pdb := sqlEngine{mysql: e.mysql}.root(t, h, pin.ConnectionName)
	for _, q := range strings.Split(e.setup, "; ") {
		q := q
		eventually(t, q, func() error { _, err := pdb.Exec(q); return err })
	}
	cs, err := svc.Connect.Get(p, primary).Do()
	if err != nil {
		t.Fatal(err)
	}
	if !cs.PscEnabled || len(cs.DnsNames) == 0 || cs.DnsNames[0].RecordManager != "CLOUD_SQL_AUTOMATION" {
		t.Fatalf("connect settings: pscEnabled %v, dnsNames %+v", cs.PscEnabled, cs.DnsNames)
	}
	pscName := strings.TrimSuffix(cs.DnsNames[0].Name, ".")
	var ip string
	if ic := pin.Settings.IpConfiguration; ic != nil && ic.PscConfig != nil && len(ic.PscConfig.PscAutoConnections) == 1 {
		ip = ic.PscConfig.PscAutoConnections[0].IpAddress
	}
	if ip == "" {
		in, err := svc.Instances.Get(p, primary).Do()
		if err == nil && len(in.Settings.IpConfiguration.PscConfig.PscAutoConnections) == 1 {
			ip = in.Settings.IpConfiguration.PscConfig.PscAutoConnections[0].IpAddress
		}
	}
	if ip == "" {
		t.Fatal("the primary has no automatic endpoint")
	}

	// The VM on the network.
	insts, err := computeapi.NewInstancesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	sshPub, _ := ssh.NewPublicKey(pub)
	signer, _ := ssh.NewSignerFromKey(priv)
	vmName := name + "-vm"
	op2, err := insts.Insert(ctx, &computepb.InsertInstanceRequest{Project: p, Zone: zone, InstanceResource: &computepb.Instance{
		Name:        proto.String(vmName),
		MachineType: proto.String("zones/" + zone + "/machineTypes/e2-medium"),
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
		if op, err := insts.Delete(context.Background(), &computepb.DeleteInstanceRequest{Project: p, Zone: zone, Instance: vmName}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	if err := op2.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	vm := pscVM{t: t, addr: vmSSHAddress(t, sqlComputeEndpoint(h), p, zone, vmName), signer: signer}
	if out, err := vm.run("true", nil); err != nil {
		t.Fatalf("ssh to the VM: %v: %s", err, out)
	}

	// The connectors' root filesystem, unpacked on the VM; the chroot gets
	// the VM's resolver configuration, /dev and /proc.
	f, err := os.Open(rootfs)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	out, err := vm.run("sudo mkdir -p /opt/c && sudo tar -xzf - -C /opt/c && echo UNPACKED", f)
	f.Close()
	if err != nil || !strings.Contains(out, "UNPACKED") {
		t.Fatalf("unpack the connectors on the VM: %v: %s", err, out)
	}
	t.Logf("the connectors' root filesystem unpacked on the VM in %s", time.Since(start).Round(time.Second))
	if out, err := vm.run("sudo cp /etc/resolv.conf /etc/hosts /etc/nsswitch.conf /opt/c/etc/ && sudo mount --bind /dev /opt/c/dev && "+
		"sudo mount -t proc proc /opt/c/proc && sudo mkdir -p /opt/c/tmp && sudo chmod 1777 /opt/c/tmp", nil); err != nil {
		t.Fatalf("prepare the chroot: %v: %s", err, out)
	}
	t.Cleanup(func() { _, _ = vm.run("sudo umount /opt/c/proc /opt/c/dev", nil) })

	// The automated name resolves on the VM to the automatic endpoint.
	var hosts string
	for deadline := time.Now().Add(2 * time.Minute); ; time.Sleep(3 * time.Second) {
		if hosts, _ = vm.run("getent hosts "+pscName, nil); strings.Contains(hosts, ip) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s does not resolve to the automatic endpoint %s on the VM: %q", pscName, ip, hosts)
		}
	}

	engine := map[bool]string{false: "postgres", true: "mysql"}[e.mysql]
	// connectors are the three, each a command line taking the instance
	// (a connection name, or with -dns a domain).
	args := func(instance string, dns bool) string {
		s := fmt.Sprintf("--admin http://%s/ --instance %s --engine %s --user %s --password Root-pass1 --db %s --query %s",
			admin, instance, engine, e.user, e.db, shellQuote(e.query))
		if dns {
			s += " --dns"
		}
		return s
	}
	chroot := "sudo chroot /opt/c /usr/bin/env -i PATH=/usr/local/bin:/usr/bin:/bin HOME=/tmp "
	connectors := []struct{ name, cmd string }{
		{"Java", chroot + "/jre/bin/java -cp '/java/classes:/java/lib/*' Probe "},
		{"Python", chroot + "/py/bin/python /probe/probe.py "},
		{"Node.js", chroot + "sh -c 'cd /node && exec node probe.mjs \"$@\"' probe "},
	}
	reads := func(t *testing.T, what, cmd string) {
		t.Helper()
		start := time.Now()
		out, err := vm.run(cmd, nil)
		t.Logf("%s, on the VM (%s):\n%s", what, time.Since(start).Round(time.Millisecond), out)
		if err != nil || !strings.Contains(out, "ROW=before\n") || !strings.HasSuffix(strings.TrimSpace(out), "OK") {
			t.Errorf("%s: %v\n%s", what, err, out)
		}
	}
	for _, cn := range connectors {
		cn := cn
		t.Run(strings.ReplaceAll(cn.name, ".", ""), func(t *testing.T) {
			reads(t, "the "+cn.name+" connector with the PSC IP type to "+pin.ConnectionName, cn.cmd+args(pin.ConnectionName, false))
		})
	}

	if !e.mysql {
		autoDNSStatusFollowsTheDNSAPI(t, h, svc, vm, primary, pscName, ip)
	}

	// The DNS-name mode: a TXT record naming the instance, in a private
	// zone of Cloud DNS bound to the network (#2350, round 4).
	t.Run("DNSName", func(t *testing.T) {
		h := h.For(t)
		dsvc := dnsServiceAt(t, sqlComputeEndpoint(h))
		domain := "db" + suffix + ".example.com."
		zoneName := name + "-dns"
		if _, err := dsvc.ManagedZones.Create(p, &dnsv1.ManagedZone{Name: zoneName, DnsName: domain, Description: "", Visibility: "private",
			PrivateVisibilityConfig: &dnsv1.ManagedZonePrivateVisibilityConfig{Networks: []*dnsv1.ManagedZonePrivateVisibilityConfigNetwork{{NetworkUrl: network}}}}).Do(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { dnsDeleteZone(dsvc, p, zoneName) })
		if _, err := dsvc.Changes.Create(p, zoneName, &dnsv1.Change{Additions: []*dnsv1.ResourceRecordSet{
			{Name: "primary." + domain, Type: "TXT", Ttl: 600, Rrdatas: []string{`"` + pin.ConnectionName + `"`}}}}).Do(); err != nil {
			t.Fatal(err)
		}
		d := "primary." + strings.TrimSuffix(domain, ".")
		var txt string
		for deadline := time.Now().Add(time.Minute); ; time.Sleep(2 * time.Second) {
			// getent has no TXT lookup; the chroot's Python asks the VM's resolver.
			txt, _ = vm.run(chroot+"/py/bin/python -c "+shellQuote("import dns.resolver,sys; print([r.to_text() for r in dns.resolver.resolve(sys.argv[1], 'TXT')])")+" "+d, nil)
			if strings.Contains(txt, pin.ConnectionName) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("the TXT record of %s on the VM: %q", d, txt)
			}
		}
		for _, cn := range connectors {
			reads(t, "the "+cn.name+" connector's DNS-name mode with "+d, cn.cmd+args(d, true))
		}
	})
}

// autoDNSStatusFollowsTheDNSAPI (#2348): DNS automation's status in
// pscAutoConnections, as configure-dns documents it ("If the Cloud DNS API
// isn't enabled ... DNS automation can fail to create a per-instance DNS
// record"; instanceAutoDnsStatus AUTO_DNS_OK or AUTO_DNS_FAILED): OK while
// the record is served; with the Cloud DNS API disabled in the project
// (the official Service Usage client) FAILED, and the automated name no
// longer resolves on the VM; enabled again and the networking reconciled
// (instances.patch with reconcilePscNetworking), OK and resolving again.
func autoDNSStatusFollowsTheDNSAPI(t *testing.T, h *Harness, svc *sqladmin.Service, vm pscVM, instance, pscName, ip string) {
	t.Run("AutoDNSStatus", func(t *testing.T) {
		h := h.For(t)
		suAddr := h.Endpoint(envSQLServiceUsage)
		p := h.Project()
		status := func(want string) {
			t.Helper()
			var got []*sqladmin.PscAutoConnectionConfig
			for deadline := time.Now().Add(time.Minute); ; time.Sleep(time.Second) {
				in, err := svc.Instances.Get(p, instance).Do()
				if err != nil {
					t.Fatal(err)
				}
				got = in.Settings.IpConfiguration.PscConfig.PscAutoConnections
				if len(got) == 1 && got[0].InstanceAutoDnsStatus == want {
					return
				}
				if time.Now().After(deadline) {
					t.Fatalf("pscAutoConnections: %+v; want instanceAutoDnsStatus %s", got, want)
				}
			}
		}
		resolves := func(want bool) {
			t.Helper()
			var hosts string
			for deadline := time.Now().Add(time.Minute); ; time.Sleep(2 * time.Second) {
				hosts, _ = vm.run("getent hosts "+pscName+" || true", nil)
				if strings.Contains(hosts, ip) == want {
					return
				}
				if time.Now().After(deadline) {
					t.Fatalf("%s on the VM: %q; want resolving %v", pscName, hosts, want)
				}
			}
		}
		status("AUTO_DNS_OK")
		c, err := su.NewService(h.Context(), option.WithEndpoint("http://"+suAddr+"/"),
			option.WithoutAuthentication(), option.WithHTTPClient(http.DefaultClient))
		if err != nil {
			t.Fatal(err)
		}
		api := "projects/" + p + "/services/dns.googleapis.com"
		t.Cleanup(func() {
			_, _ = c.Services.Enable(api, &su.EnableServiceRequest{}).Context(context.Background()).Do()
		})
		if _, err := c.Services.Disable(api, &su.DisableServiceRequest{}).Context(h.Context()).Do(); err != nil {
			t.Fatalf("disable the Cloud DNS API: %v", err)
		}
		status("AUTO_DNS_FAILED")
		resolves(false)
		if _, err := c.Services.Enable(api, &su.EnableServiceRequest{}).Context(h.Context()).Do(); err != nil {
			t.Fatalf("enable the Cloud DNS API: %v", err)
		}
		in, err := svc.Instances.Get(p, instance).Do()
		if err != nil {
			t.Fatal(err)
		}
		op, err := svc.Instances.Patch(p, instance, &sqladmin.DatabaseInstance{Settings: &sqladmin.Settings{
			IpConfiguration: &sqladmin.IpConfiguration{PscConfig: in.Settings.IpConfiguration.PscConfig}}}).ReconcilePscNetworking(true).Do()
		if err != nil {
			t.Fatalf("reconcile the networking: %v", err)
		}
		waitSQLOp(t, svc, p, op)
		status("AUTO_DNS_OK")
		resolves(true)
	})
}

// shellQuote quotes s for a POSIX shell.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// TestCloudSQLPSCAutoConnectionStatuses2348 (#2348): the consumer network
// statuses configure-private-service-connect documents for an automatic
// endpoint that is not made ("Invalid consumer network status for PSC
// auto connection": CONNECTION_POLICY_MISSING, POLICY_LIMIT_REACHED,
// CONSUMER_INSTANCE_PROJECT_NOT_ALLOWLISTED), each answered in the
// instance's pscAutoConnections, through the official clients (sqladmin/v1,
// networkconnectivity/apiv1). A policy whose connection limit is 1 makes
// the first instance's endpoint and answers the second's
// POLICY_LIMIT_REACHED until the limit is raised; a policy whose service
// instance scope (custom resource hierarchy levels) leaves out the
// instance's project answers CONSUMER_INSTANCE_PROJECT_NOT_ALLOWLISTED
// until the project is added. With pscAutoConnectionPolicyEnabled a
// network without a policy is given one ($NETWORK-$RANDOM).
// covers: sql.instances.insert, sql.instances.get, sql.instances.delete
func TestCloudSQLPSCAutoConnectionStatuses2348(t *testing.T) {
	if os.Getenv(EnvCloudSQL) == "" {
		t.Skip("needs --services cloudsql")
	}
	h := New(t)
	c := ncClient(t, h)
	svc := sqlAdminService(t, h)
	ctx := h.Context()
	p := h.Project()
	parent := "projects/" + p + "/locations/us-central1"
	suffix := fmt.Sprintf("%d", time.Now().UnixNano()%1e6)
	netL, subL := ncNetwork(t, h, "ct-psclim-"+suffix, "10.167.0.0/28")
	netS, subS := ncNetwork(t, h, "ct-pscscope-"+suffix, "10.168.0.0/28")
	one := int64(1)
	mkPolicy := func(id, network, subnet string, cfg *ncpb.ServiceConnectionPolicy_PscConfig) *ncpb.ServiceConnectionPolicy {
		t.Helper()
		cfg.Subnetworks = []string{subnet}
		op, err := c.CreateServiceConnectionPolicy(ctx, &ncpb.CreateServiceConnectionPolicyRequest{Parent: parent, ServiceConnectionPolicyId: id,
			ServiceConnectionPolicy: &ncpb.ServiceConnectionPolicy{Network: network, ServiceClass: "google-cloud-sql", PscConfig: cfg}})
		if err != nil {
			t.Fatal(err)
		}
		pol, err := op.Wait(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if op, err := c.DeleteServiceConnectionPolicy(context.Background(), &ncpb.DeleteServiceConnectionPolicyRequest{Name: pol.GetName()}); err == nil {
				_ = op.Wait(context.Background())
			}
		})
		return pol
	}
	polL := mkPolicy("ct-psclim-"+suffix, netL, subL, &ncpb.ServiceConnectionPolicy_PscConfig{Limit: &one})
	polS := mkPolicy("ct-pscscope-"+suffix, netS, subS, &ncpb.ServiceConnectionPolicy_PscConfig{
		ProducerInstanceLocation:                     ncpb.ServiceConnectionPolicy_PscConfig_CUSTOM_RESOURCE_HIERARCHY_LEVELS,
		AllowedGoogleProducersResourceHierarchyLevel: []string{"projects/ct-elsewhere-" + suffix}})

	mk := func(name string, networks ...string) {
		t.Helper()
		var auto []*sqladmin.PscAutoConnectionConfig
		for _, n := range networks {
			auto = append(auto, &sqladmin.PscAutoConnectionConfig{ConsumerNetwork: n, ConsumerProject: p})
		}
		createSQLInstance(t, svc, p, &sqladmin.DatabaseInstance{Name: name, DatabaseVersion: "POSTGRES_17", RootPassword: "Root-pass1", Region: "us-central1",
			Settings: &sqladmin.Settings{Tier: "db-custom-1-3840", IpConfiguration: &sqladmin.IpConfiguration{Ipv4Enabled: false, ForceSendFields: []string{"Ipv4Enabled"},
				PscConfig: &sqladmin.PscConfig{PscEnabled: true, AllowedConsumerProjects: []string{p}, PscAutoConnections: auto}}}})
	}
	auto := func(name string) []*sqladmin.PscAutoConnectionConfig {
		t.Helper()
		in, err := svc.Instances.Get(p, name).Do()
		if err != nil {
			t.Fatal(err)
		}
		return in.Settings.IpConfiguration.PscConfig.PscAutoConnections
	}
	waitFor := func(name string, i int, status string) *sqladmin.PscAutoConnectionConfig {
		t.Helper()
		var got []*sqladmin.PscAutoConnectionConfig
		for deadline := time.Now().Add(time.Minute); ; time.Sleep(time.Second) {
			got = auto(name)
			if len(got) > i && got[i].ConsumerNetworkStatus == status {
				return got[i]
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s's pscAutoConnections[%d]: %+v; want consumerNetworkStatus %s", name, i, got, status)
			}
		}
	}
	first, second := "ct-psclim-a-"+suffix, "ct-psclim-b-"+suffix
	mk(first, netL, netS)
	if a := waitFor(first, 0, "VALID"); a.Status != "ACTIVE" || a.IpAddress == "" {
		t.Errorf("the first endpoint under the limit: %+v; want ACTIVE with an address", a)
	}
	if s := waitFor(first, 1, "CONSUMER_INSTANCE_PROJECT_NOT_ALLOWLISTED"); s.IpAddress != "" {
		t.Errorf("an endpoint outside the policy's service instance scope has an address: %+v", s)
	}
	mk(second, netL)
	if b := waitFor(second, 0, "POLICY_LIMIT_REACHED"); b.IpAddress != "" {
		t.Errorf("an endpoint past the policy's limit has an address: %+v", b)
	}

	// Raising the limit makes the second endpoint; adding the project to
	// the scope makes the first instance's other one.
	fresh := func(pol *ncpb.ServiceConnectionPolicy) *ncpb.ServiceConnectionPolicy {
		t.Helper()
		got, err := c.GetServiceConnectionPolicy(ctx, &ncpb.GetServiceConnectionPolicyRequest{Name: pol.GetName()})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	two := int64(2)
	polL = fresh(polL)
	polL.PscConfig.Limit = &two
	op, err := c.UpdateServiceConnectionPolicy(ctx, &ncpb.UpdateServiceConnectionPolicyRequest{ServiceConnectionPolicy: polL,
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"psc_config.limit"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := op.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	if b := waitFor(second, 0, "VALID"); b.Status != "ACTIVE" || b.IpAddress == "" {
		t.Errorf("the second endpoint after the limit is raised: %+v", b)
	}
	polS = fresh(polS)
	polS.PscConfig.AllowedGoogleProducersResourceHierarchyLevel = append(polS.PscConfig.AllowedGoogleProducersResourceHierarchyLevel, "projects/"+p)
	op, err = c.UpdateServiceConnectionPolicy(ctx, &ncpb.UpdateServiceConnectionPolicyRequest{ServiceConnectionPolicy: polS,
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"psc_config.allowed_google_producers_resource_hierarchy_level"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := op.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	if s := waitFor(first, 1, "VALID"); s.Status != "ACTIVE" || s.IpAddress == "" {
		t.Errorf("the endpoint once the project is in scope: %+v", s)
	}

	// pscAutoConnectionPolicyEnabled: Cloud SQL makes the missing policy,
	// $NETWORK-$RANDOM, and answers it in serviceConnectionPolicy.
	t.Run("AutoConnectionPolicy", func(t *testing.T) {
		h := h.For(t)
		netA, subA := ncNetwork(t, h, "ct-pscauto-"+suffix, "10.169.0.0/28")
		var made string
		t.Cleanup(func() {
			if made == "" {
				return
			}
			if op, err := c.DeleteServiceConnectionPolicy(context.Background(), &ncpb.DeleteServiceConnectionPolicyRequest{Name: made}); err == nil {
				_ = op.Wait(context.Background())
			}
		})
		third := "ct-pscauto-" + suffix
		createSQLInstance(t, svc, p, &sqladmin.DatabaseInstance{Name: third, DatabaseVersion: "POSTGRES_17", RootPassword: "Root-pass1", Region: "us-central1",
			Settings: &sqladmin.Settings{Tier: "db-custom-1-3840", IpConfiguration: &sqladmin.IpConfiguration{Ipv4Enabled: false, ForceSendFields: []string{"Ipv4Enabled"},
				PscConfig: &sqladmin.PscConfig{PscEnabled: true, AllowedConsumerProjects: []string{p}, PscAutoConnectionPolicyEnabled: true,
					PscAutoConnections: []*sqladmin.PscAutoConnectionConfig{{ConsumerNetwork: netA, ConsumerProject: p}}}}}})
		a := waitFor(third, 0, "VALID")
		made = a.ServiceConnectionPolicy
		if a.Status != "ACTIVE" || a.IpAddress == "" || a.ServiceConnectionPolicyCreationResult != "SUCCEEDED" ||
			!regexp.MustCompile(`^projects/`+regexp.QuoteMeta(p)+`/locations/us-central1/serviceConnectionPolicies/ct-pscauto-`+suffix+`-[0-9a-f]{8}$`).MatchString(made) {
			t.Fatalf("the endpoint with the policy made: %+v", a)
		}
		pol, err := c.GetServiceConnectionPolicy(ctx, &ncpb.GetServiceConnectionPolicyRequest{Name: made})
		if err != nil || pol.GetServiceClass() != "google-cloud-sql" || !strings.HasSuffix(pol.GetNetwork(), "/networks/ct-pscauto-"+suffix) ||
			len(pol.GetPscConfig().GetSubnetworks()) != 1 || !strings.HasSuffix(pol.GetPscConfig().GetSubnetworks()[0], lastPathSeg(subA)) {
			t.Fatalf("the policy made: %v, %v", pol, err)
		}
		if in, err := svc.Instances.Get(p, third).Do(); err != nil || !in.Settings.IpConfiguration.PscConfig.PscAutoConnectionPolicyEnabled {
			t.Fatalf("pscAutoConnectionPolicyEnabled not kept: %v", err)
		}
	})
}

func lastPathSeg(s string) string { return s[strings.LastIndex(s, "/")+1:] }
