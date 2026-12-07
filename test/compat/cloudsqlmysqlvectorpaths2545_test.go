//go:build compat

package compat

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"golang.org/x/crypto/ssh"
	sqladmin "google.golang.org/api/sqladmin/v1"
	"google.golang.org/protobuf/proto"
)

// vectorBooks makes dbname.books on db, an instance's root session
// through the connector: 1,000 rows whose embedding is [i,i,i], and the
// vector index books_idx (L2 squared), so the nearest rows to [1,1,1] are
// those of the smallest ids.
func vectorBooks(t *testing.T, exec func(string)) {
	t.Helper()
	exec("CREATE DATABASE dbname")
	exec("CREATE TABLE dbname.books (id INT PRIMARY KEY, title VARCHAR(60), embedding VECTOR(3) USING VARBINARY)")
	var books []string
	for i := 1; i <= 1000; i++ {
		books = append(books, fmt.Sprintf("(%d, 'book %d', string_to_vector('[%d,%d,%d]'))", i, i, i, i, i))
	}
	exec("INSERT INTO dbname.books VALUES " + strings.Join(books, ","))
	exec("CREATE VECTOR INDEX books_idx ON dbname.books(embedding) USING SCANN DISTANCE_MEASURE = L2_SQUARED")
}

// TestCloudSQLMySQLVectorPrivateIPFromAVM2545 (#2545): Cloud SQL for
// MySQL's vector syntax and the DDL a vector index refuses hold on a
// direct connection to the instance's private IP, not only through the
// connectors. Google documents the syntax for the server itself
// (docs.cloud.google.com/sql/docs/mysql/work-with-vectors: "VECTOR(
// VECTOR_DIMENSIONS) USING VARBINARY"; create-manage-vector-indexes:
// "CREATE VECTOR INDEX ... USING SCANN ... DISTANCE_MEASURE"; vector-search:
// "Unsupported DDL operations on tables with vector indexes", read
// 2026-12-07), and names no connection path it is limited to.
//
// A VM on the default network, whose private services access range the
// instance's private IP is in, runs testdata/sqlvectorpaths: the standard
// MySQL driver (go-sql-driver/mysql) with no connector, plain, with the
// compressed protocol (compress=true), over TLS and over TLS with
// compression, each with text statements and prepared ones
// (COM_STMT_PREPARE and COM_STMT_EXECUTE). Each session makes a VECTOR(3)
// table and reads it back, is refused 16,001 dimensions (1074) and a
// vector of the wrong length (the CHECK, 3819), is refused ALTER TABLE
// books FORCE (a rebuild, 1846) alone, prepared and with a RENAME in the
// same statement, which leaves the table's name as it was; runs an
// instant ALTER TABLE that also renames the table, which lands in the
// session's own schema with its index; and searches the index and changes
// a row, which the index's QUERIES and MUTATIONS count, as text and
// prepared.
// covers: sql.instances.insert, sql.instances.get, sql.instances.delete, compute.instances.insert, compute.instances.delete
func TestCloudSQLMySQLVectorPrivateIPFromAVM2545(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvMySQL) == "" {
		t.Skip("needs --services cloudsql-mysql")
	}
	opts := sqlComputeOpts(t, h)
	svc := sqlAdminService(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 7*time.Minute)
	t.Cleanup(cancel)
	p := h.Project()
	const region, zone = "us-central1", "us-central1-a"
	suffix := fmt.Sprint(time.Now().UnixNano() % 1e6)

	// The probe, built for the guest.
	probe := t.TempDir() + "/sqlvectorpaths"
	build := exec.CommandContext(ctx, "go", "build", "-trimpath", "-o", probe, "./testdata/sqlvectorpaths")
	build.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+runtime.GOARCH, "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the probe: %v: %s", err, out)
	}
	bin, err := os.ReadFile(probe)
	if err != nil {
		t.Fatal(err)
	}

	gaddrs, err := computeapi.NewGlobalAddressesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	rng := "ct-vecpath-" + suffix
	op, err := gaddrs.Insert(ctx, &computepb.InsertGlobalAddressRequest{Project: p, AddressResource: &computepb.Address{
		Name: proto.String(rng), AddressType: proto.String("INTERNAL"), Purpose: proto.String("VPC_PEERING"),
		PrefixLength: proto.Int32(24), Network: proto.String("global/networks/default")}})
	if err != nil {
		t.Fatal(err)
	}
	_ = op.Wait(ctx)
	t.Cleanup(func() {
		_, _ = gaddrs.Delete(context.Background(), &computepb.DeleteGlobalAddressRequest{Project: p, Address: rng})
	})
	psaConnect(t, sqlComputeEndpoint(h), p, "default", rng)

	name := "ct-vecpath-" + suffix
	in := createSQLInstance(t, svc, p, &sqladmin.DatabaseInstance{Name: name, DatabaseVersion: "MYSQL_8_0", RootPassword: "Root-pass1",
		Region: region, Settings: &sqladmin.Settings{Tier: "db-custom-2-7680",
			DatabaseFlags: []*sqladmin.DatabaseFlags{{Name: "cloudsql_vector", Value: "on"}},
			IpConfiguration: &sqladmin.IpConfiguration{Ipv4Enabled: true, PrivateNetwork: "projects/" + p + "/global/networks/default",
				AllocatedIpRange: rng}}})
	var privateIP string
	for _, a := range in.IpAddresses {
		if a.Type == "PRIVATE" {
			privateIP = a.IpAddress
		}
	}
	if privateIP == "" {
		t.Fatalf("%s has no private IP: %+v", name, in.IpAddresses)
	}
	root := sqlEngine{mysql: true}.root(t, h, in.ConnectionName)
	root.SetMaxOpenConns(1)
	vectorBooks(t, func(q string) {
		t.Helper()
		if _, err := root.ExecContext(ctx, q); err != nil {
			t.Fatalf("%.120s: %v", q, err)
		}
	})
	// The vector as the server writes it back, through the connector.
	var three, two string
	if err := root.QueryRowContext(ctx, "SELECT vector_to_string(string_to_vector('[1,2,3]')), vector_to_string(string_to_vector('[1,2]'))").Scan(&three, &two); err != nil {
		t.Fatal(err)
	}
	var q0, m0 int
	if err := root.QueryRowContext(ctx, "SELECT QUERIES, MUTATIONS FROM information_schema.innodb_vector_indexes WHERE INDEX_NAME = 'books_idx'").Scan(&q0, &m0); err != nil {
		t.Fatal(err)
	}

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
		NetworkInterfaces: []*computepb.NetworkInterface{{Network: proto.String("global/networks/default")}},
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
	if out, err := run("cat > /tmp/sqlvectorpaths && chmod +x /tmp/sqlvectorpaths", bin); err != nil {
		t.Fatalf("copy the probe: %v: %s", err, out)
	}
	out, err := run(fmt.Sprintf("/tmp/sqlvectorpaths -addr %s:3306 -user root -password Root-pass1 -db dbname", privateIP), nil)
	t.Logf("the probe, on the VM:\n%s", out)
	if err != nil || !strings.HasSuffix(strings.TrimSpace(out), "DONE") {
		t.Fatalf("the probe: %v\n%s", err, out)
	}
	got := map[string]string{}
	for _, l := range strings.Split(out, "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(l), "="); ok && strings.Contains(k, "/") {
			got[k] = v
		}
	}
	for i, mode := range []string{"plain", "compress", "tls", "tlscompress"} {
		ann, preparedANN := "ROW 3,4", "ROW 3,4"
		if i == 0 {
			ann, preparedANN = "ROW 1,2", "ROW 2,3"
		}
		want := map[string]string{
			"create": "OK", "insert": "OK", "read": "ROW " + three, "count": "ROW 100", "check": "ROW 1",
			"too-many-dimensions": "ERR 1074", "wrong-length": "ERR 3819",
			"rebuild": "ERR 1846", "rebuild-and-rename": "ERR 1846", "not-renamed": "ROW 0",
			"instant-and-rename": "OK", "renamed": "ROW books_" + mode, "index-kept": "ROW books_idx", "rename-back": "OK",
			"ann": ann, "update": "OK", "counters": fmt.Sprintf("ROW %d %d", q0+2*i+1, m0+2*i+1),
			"prepared-create": "OK", "prepared-insert": "OK", "prepared-read": "ROW " + two,
			"prepared-too-many-dimensions": "ERR 1074", "prepared-rebuild": "ERR 1846", "prepared-instant": "OK",
			"prepared-ann": preparedANN, "prepared-update": "OK", "prepared-counters": fmt.Sprintf("ROW %d %d", q0+2*i+2, m0+2*i+2),
			"after": "ROW 1",
		}
		for step, w := range want {
			if g, ok := got[mode+"/"+step]; !ok || g != w {
				t.Errorf("%s/%s: %q, want %q", mode, step, g, w)
			}
		}
	}
	// What the sessions made is what the connector's session sees.
	var cols int
	if err := root.QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = 'dbname' AND TABLE_NAME = 'books' AND (COLUMN_NAME LIKE 'c\\_%' OR COLUMN_NAME LIKE 'pc\\_%')").Scan(&cols); err != nil || cols != 8 {
		t.Errorf("books has %d of the sessions' 8 added columns (%v)", cols, err)
	}
}
