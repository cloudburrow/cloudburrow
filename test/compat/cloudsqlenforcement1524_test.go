//go:build compat

package compat

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	sqladmin "google.golang.org/api/sqladmin/v1"
	"google.golang.org/protobuf/proto"
)

// TestCloudSQLConnectorEnforcementAndReplica1524 (#1524): through the
// official Go clients (sqladmin/v1, compute/apiv1, cloud.google.com/go/storage)
// and cloud.google.com/go/cloudsqlconn, settings.connectorEnforcement as
// Google documents it ("With connector enforcement, Cloud SQL rejects
// direct connections to the database"; read replicas only with private
// services access; re-read 2026-12-01):
//   - a PostgreSQL 17 instance on the default network (private services
//     access) created with REQUIRED reports it, and the connector signs in
//     and writes; instances.export of it runs (in its server's container);
//   - a read replica of it is created, on the same network, and the
//     primary's rows reach it through the connector;
//   - a VM on the network reaches the replica's private IP (not enforced)
//     and is refused at the primary's (enforced: its pod takes only
//     instance servers' connections); after a patch to NOT_REQUIRED the
//     VM reaches the primary;
//   - an instance with only a public IP and REQUIRED cannot have a read
//     replica (400, "private services access"), and SOMETIMES is 400.
//
// covers: sql.instances.insert, sql.instances.get, sql.instances.patch, sql.instances.export, sql.instances.delete, sql.operations.get, sql.connect.get, sql.connect.generateEphemeral
func TestCloudSQLConnectorEnforcementAndReplica1524(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvCloudSQL) == "" {
		t.Skip("needs --services cloudsql")
	}
	opts := sqlComputeOpts(t, h)
	svc := sqlAdminService(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 13*time.Minute)
	t.Cleanup(cancel)
	p := h.Project()
	const region, zone = "us-central1", "us-central1-a"
	sfx := fmt.Sprint(time.Now().UnixNano() % 1e6)
	gaddrs, _ := computeapi.NewGlobalAddressesRESTClient(ctx, opts...)
	insts, err := computeapi.NewInstancesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	rng := "ce-enf-" + sfx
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
	// Private services access, which read replicas of an instance that
	// requires the connectors need, and a public IP, which the connector
	// on this machine (outside the network) dials: connect.get answers no
	// PRIMARY address without ipv4Enabled, as Google's does (#2348), and
	// the connector then refuses ("instance does not have IP of type
	// PUBLIC", main CI 46831933133).
	private := func() *sqladmin.IpConfiguration {
		return &sqladmin.IpConfiguration{Ipv4Enabled: true,
			PrivateNetwork: "projects/" + p + "/global/networks/default", AllocatedIpRange: rng}
	}
	privateOf := func(in *sqladmin.DatabaseInstance) string {
		for _, a := range in.IpAddresses {
			if a.Type == "PRIVATE" {
				return a.IpAddress
			}
		}
		t.Fatalf("%s has no private IP: %+v", in.Name, in.IpAddresses)
		return ""
	}

	pName, rName := "ce-p-"+sfx, "ce-r-"+sfx
	pri := createSQLInstance(t, svc, p, &sqladmin.DatabaseInstance{Name: pName, DatabaseVersion: "POSTGRES_17", RootPassword: "Root-pass1",
		Region: region, Settings: &sqladmin.Settings{Tier: "db-custom-1-3840", ConnectorEnforcement: "REQUIRED", IpConfiguration: private()}})
	if pri.Settings.ConnectorEnforcement != "REQUIRED" {
		t.Fatalf("connectorEnforcement %q, want REQUIRED", pri.Settings.ConnectorEnforcement)
	}
	e := sqlEngine{}
	pdb := e.root(t, h, pri.ConnectionName)
	for _, q := range []string{"CREATE TABLE gated (id int PRIMARY KEY, note text)", "INSERT INTO gated VALUES (1, 'through the connector')"} {
		q := q
		eventually(t, q, func() error { _, err := pdb.Exec(q); return err })
	}

	bh := sqlTransferBucket(t, h, "sqlenf")
	xop, err := svc.Instances.Export(p, pName, &sqladmin.InstancesExportRequest{ExportContext: &sqladmin.ExportContext{
		Uri: "gs://" + bh.BucketName() + "/gated.sql", FileType: "SQL", Databases: []string{"postgres"}}}).Do()
	if err != nil {
		t.Fatalf("instances.export of an instance that requires the connectors: %v", err)
	}
	if xop = waitSQLOpDone(t, svc, p, xop); xop.Error != nil {
		t.Fatalf("instances.export: %+v", xop.Error.Errors[0])
	}
	if a, err := bh.Object("gated.sql").Attrs(h.Context()); err != nil || a.Size == 0 {
		t.Errorf("the export: %v %+v", err, a)
	}

	rep := createSQLInstance(t, svc, p, &sqladmin.DatabaseInstance{Name: rName, DatabaseVersion: "POSTGRES_17", MasterInstanceName: pName,
		InstanceType: "READ_REPLICA_INSTANCE", Region: region, Settings: &sqladmin.Settings{Tier: "db-custom-1-3840", IpConfiguration: private()}})
	rdb := e.root(t, h, rep.ConnectionName)
	eventually(t, "the primary's row on its replica", func() error {
		var note string
		if err := rdb.QueryRow("SELECT note FROM gated WHERE id = 1").Scan(&note); err != nil {
			return err
		}
		if note != "through the connector" {
			return fmt.Errorf("note %q", note)
		}
		return nil
	})
	primaryIP, replicaIP := privateOf(pri), privateOf(rep)

	// The VM: the replica first (the network works), then the primary.
	vm := "ce-vm-" + sfx
	script := fmt.Sprintf("#!/bin/bash\nreach() { timeout 3 bash -c \"</dev/tcp/$1/5432\" 2>/dev/null; }\n"+
		"for i in $(seq 1 60); do if reach %[1]s; then echo REPLICA-REACHED; break; fi; sleep 2; done\n"+
		"ok=; for i in 1 2 3 4 5; do if reach %[2]s; then ok=1; fi; sleep 1; done\n"+
		"if [ -n \"$ok\" ]; then echo PRIMARY-REACHED-WHILE-REQUIRED; else echo PRIMARY-REFUSED; fi\n"+
		"for i in $(seq 1 150); do if reach %[2]s; then echo PRIMARY-REACHED-AFTER; break; fi; sleep 2; done\necho ENF-DONE\n",
		replicaIP, primaryIP)
	vop, err := insts.Insert(ctx, &computepb.InsertInstanceRequest{Project: p, Zone: zone, InstanceResource: &computepb.Instance{
		Name:        proto.String(vm),
		MachineType: proto.String("zones/" + zone + "/machineTypes/e2-small"),
		Disks: []*computepb.AttachedDisk{{Boot: proto.Bool(true), AutoDelete: proto.Bool(true),
			InitializeParams: &computepb.AttachedDiskInitializeParams{SourceImage: proto.String("projects/debian-cloud/global/images/family/debian-12")}}},
		NetworkInterfaces: []*computepb.NetworkInterface{{Network: proto.String("global/networks/default")}},
		Metadata:          &computepb.Metadata{Items: []*computepb.Items{{Key: proto.String("startup-script"), Value: proto.String(script)}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if op, err := insts.Delete(context.Background(), &computepb.DeleteInstanceRequest{Project: p, Zone: zone, Instance: vm}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	if err := vop.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	var serial string
	var next int64
	waitFor := func(words ...string) string {
		t.Helper()
		deadline := time.Now().Add(7 * time.Minute)
		for time.Now().Before(deadline) {
			out, err := insts.GetSerialPortOutput(ctx, &computepb.GetSerialPortOutputInstanceRequest{Project: p, Zone: zone, Instance: vm,
				Start: proto.Int64(next)})
			if err == nil {
				serial += out.GetContents()
				next = out.GetNext()
			}
			for _, w := range words {
				if strings.Contains(serial, w) {
					return w
				}
			}
			time.Sleep(3 * time.Second)
		}
		tail := serial
		if len(tail) > 2000 {
			tail = tail[len(tail)-2000:]
		}
		t.Fatalf("the VM's serial port has none of %v: ...%s", words, tail)
		return ""
	}
	if w := waitFor("PRIMARY-REFUSED", "PRIMARY-REACHED-WHILE-REQUIRED"); w != "PRIMARY-REFUSED" {
		t.Errorf("the VM reached the private IP of an instance that requires the connectors (%s)", w)
	}
	if !strings.Contains(serial, "REPLICA-REACHED") {
		t.Errorf("the VM did not reach the replica's private IP %s, which does not require the connectors", replicaIP)
	}
	op2, err := svc.Instances.Patch(p, pName, &sqladmin.DatabaseInstance{Settings: &sqladmin.Settings{ConnectorEnforcement: "NOT_REQUIRED"}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	waitSQLOp(t, svc, p, op2)
	if w := waitFor("PRIMARY-REACHED-AFTER", "ENF-DONE"); w != "PRIMARY-REACHED-AFTER" {
		t.Errorf("after NOT_REQUIRED the VM still does not reach the primary's private IP %s", primaryIP)
	}

	// Public IP only: no read replica while it requires the connectors.
	pub := createSQLInstance(t, svc, p, &sqladmin.DatabaseInstance{Name: "ce-pub-" + sfx, DatabaseVersion: "POSTGRES_17", RootPassword: "Root-pass1",
		Region: region, Settings: &sqladmin.Settings{Tier: "db-custom-1-3840", ConnectorEnforcement: "REQUIRED"}})
	_, err = svc.Instances.Insert(p, &sqladmin.DatabaseInstance{Name: "ce-pubr-" + sfx, DatabaseVersion: "POSTGRES_17", MasterInstanceName: pub.Name,
		InstanceType: "READ_REPLICA_INSTANCE", Region: region, Settings: &sqladmin.Settings{Tier: "db-custom-1-3840"}}).Do()
	wantCode(t, "a read replica of a public instance that requires the connectors", err, 400, "private services access")
	_, err = svc.Instances.Patch(p, pub.Name, &sqladmin.DatabaseInstance{Settings: &sqladmin.Settings{ConnectorEnforcement: "SOMETIMES"}}).Do()
	wantCode(t, "connectorEnforcement SOMETIMES", err, 400, "connector_enforcement")
}

// TestGcloudSQLConnectorEnforcement1524 (#1524): `gcloud sql instances
// create --connector-enforcement=REQUIRED` makes an instance that
// describes REQUIRED, and `gcloud sql instances patch
// --connector-enforcement=NOT_REQUIRED` takes it back.
// covers: sql.instances.insert, sql.instances.get, sql.instances.patch, sql.instances.delete, sql.operations.get
func TestGcloudSQLConnectorEnforcement1524(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvCloudSQL) == "" {
		t.Skip("needs --services cloudsql")
	}
	g := newGcloudSession(t, h)
	name := fmt.Sprintf("gcloud-ce-%d", time.Now().UnixNano()%1e6)
	g.must("sql", "instances", "create", name, "--project", g.project, "--database-version=POSTGRES_17",
		"--root-password=Root-pass1", "--tier=db-custom-1-3840", "--region=us-central1", "--connector-enforcement=REQUIRED", "--quiet")
	defer g.run(nil, "sql", "instances", "delete", name, "--project", g.project, "--quiet")
	desc := func() string {
		return strings.TrimSpace(g.must("sql", "instances", "describe", name, "--project", g.project,
			"--format=value(settings.connectorEnforcement)"))
	}
	if got := desc(); got != "REQUIRED" {
		t.Fatalf("describe: connectorEnforcement %q, want REQUIRED", got)
	}
	g.must("sql", "instances", "patch", name, "--project", g.project, "--connector-enforcement=NOT_REQUIRED", "--quiet")
	if got := desc(); got != "NOT_REQUIRED" {
		t.Errorf("after patch: connectorEnforcement %q, want NOT_REQUIRED", got)
	}
	g.must("sql", "instances", "delete", name, "--project", g.project, "--quiet")
}

// TestTerraformSQLConnectorEnforcement1524 (#1524): a
// google_sql_database_instance with settings.connector_enforcement =
// "REQUIRED" applies through `cloudburrow terraform` with the official
// hashicorp/google provider, its plan is then empty; changing it to
// NOT_REQUIRED updates it in place with a clean plan after; destroy
// removes it.
// covers: sql.instances.insert, sql.instances.get, sql.instances.patch, sql.instances.delete, sql.operations.get
func TestTerraformSQLConnectorEnforcement1524(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvCloudSQL) == "" {
		t.Skip("needs --services cloudsql")
	}
	svc := sqlAdminService(t, h)
	m := newTFModule(t)
	name := fmt.Sprintf("tf-ce-%d", time.Now().UnixNano()%1e6)
	module := func(v string) string {
		return fmt.Sprintf(`
resource "google_sql_database_instance" "main" {
  project             = %[1]q
  name                = %[2]q
  region              = "us-central1"
  database_version    = "POSTGRES_17"
  root_password       = "Root-pass1"
  deletion_protection = false
  settings {
    tier                  = "db-custom-1-3840"
    connector_enforcement = %[3]q
  }
}
`, m.project, name, v)
	}
	m.write(module("REQUIRED"))
	m.must("init", "-input=false", "-no-color")
	m.apply()
	in, err := svc.Instances.Get(m.project, name).Do()
	if err != nil || in.Settings.ConnectorEnforcement != "REQUIRED" {
		t.Fatalf("after apply: %+v %v", in, err)
	}
	m.planClean()
	m.write(module("NOT_REQUIRED"))
	m.apply()
	got, err := svc.Instances.Get(m.project, name).Do()
	if err != nil || got.Settings.ConnectorEnforcement != "NOT_REQUIRED" || got.CreateTime != in.CreateTime {
		t.Errorf("after the change to NOT_REQUIRED: %+v %v", got, err)
	}
	m.planClean()
	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	_, err = svc.Instances.Get(m.project, name).Do()
	wantHTTP(t, "instances.get after destroy", err, 404)
}
