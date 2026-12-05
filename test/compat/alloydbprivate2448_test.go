//go:build compat

package compat

import (
	"context"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"cloud.google.com/go/alloydbconn"
	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/api/option"
	"google.golang.org/protobuf/proto"
)

// AlloyDB's private IP on its cluster's VPC network (#2448): with a
// private services access range on the network (a global INTERNAL address
// of purpose VPC_PEERING), an instance's ip_address is an address of the
// range, and the network's Compute Engine VMs and Dataflow workers
// connect to it on 5432, as Google's do (alloydb/docs/
// about-private-services-access, read 2026-12-03).

// alloyDBPSA makes a /24 private services access range on the default
// network through the official client, deleted when the test ends, and
// returns it as a CIDR.
func alloyDBPSA(ctx context.Context, t *testing.T, p, name string, opts []option.ClientOption) *net.IPNet {
	t.Helper()
	gaddrs, err := computeapi.NewGlobalAddressesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	op, err := gaddrs.Insert(ctx, &computepb.InsertGlobalAddressRequest{Project: p, AddressResource: &computepb.Address{
		Name: proto.String(name), AddressType: proto.String("INTERNAL"), Purpose: proto.String("VPC_PEERING"),
		PrefixLength: proto.Int32(24), Network: proto.String("global/networks/default")}})
	if err != nil {
		t.Fatal(err)
	}
	if err := op.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = gaddrs.Delete(context.Background(), &computepb.DeleteGlobalAddressRequest{Project: p, Address: name})
	})
	r, err := gaddrs.Get(ctx, &computepb.GetGlobalAddressRequest{Project: p, Address: name})
	if err != nil {
		t.Fatal(err)
	}
	_, n, err := net.ParseCIDR(fmt.Sprintf("%s/%d", r.GetAddress(), r.GetPrefixLength()))
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// alloyDBPrivateCluster makes a PSA range and a cluster on the default
// network with a primary that also has a public IP (the host's, which the
// test's connector dials), and checks its ip_address is in the range.
func alloyDBPrivateCluster(ctx context.Context, t *testing.T, h *Harness, prefix string, opts []option.ClientOption) (string, *alloydbpb.Instance) {
	t.Helper()
	rng := alloyDBPSA(ctx, t, h.Project(), fmt.Sprintf("%s-psa-%d", prefix, time.Now().UnixNano()%1e6), opts)
	c := alloyDBClients(t, h)["grpc"]
	name, primary := alloyDBCluster(ctx, t, h, c, "us-central1", prefix, &alloydbpb.Instance{
		NetworkConfig: &alloydbpb.Instance_InstanceNetworkConfig{EnablePublicIp: true}})
	if ip := net.ParseIP(primary.GetIpAddress()); ip == nil || !rng.Contains(ip) {
		t.Fatalf("the primary's ip_address %q is not in the private services access range %s", primary.GetIpAddress(), rng)
	}
	return name, primary
}

// covers: google.cloud.alloydb.v1.AlloyDBAdmin/CreateInstance, google.cloud.alloydb.v1.AlloyDBAdmin/GetConnectionInfo
//
// TestAlloyDBPrivateIPReachableFromAVM (#2448): a VM on the cluster's
// network negotiates PostgreSQL's SSL with the primary at its private IP
// on 5432: the server answers the SSLRequest with S, and OpenSSL's
// s_client (-starttls postgres) completes the TLS handshake and is shown
// a certificate for the private IP. Google's debian-12 image has no psql
// (and the VM no route to a package mirror), so the VM goes no further
// than the handshake; the official Go connector then signs in at the
// public IP. And a VM on another network (#2455), which has no private
// services access to the cluster's (PSA is a peering of the cluster's
// network only), gets no answer at the private IP's 5432.
func TestAlloyDBPrivateIPReachableFromAVM(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvAlloyDB)
	opts := sqlComputeOpts(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	t.Cleanup(cancel)
	p := h.Project()
	const zone = "us-central1-a"
	name, primary := alloyDBPrivateCluster(ctx, t, h, "adpv", opts)
	ip := primary.GetIpAddress()
	info, err := alloyDBClients(t, h)["grpc"].GetConnectionInfo(ctx, &alloydbpb.GetConnectionInfoRequest{Parent: name + "/instances/primary"})
	if err != nil || info.GetIpAddress() != ip {
		t.Fatalf("connection info %v, %v; want ip_address %s", info, err, ip)
	}

	insts, err := computeapi.NewInstancesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	suffix := time.Now().UnixNano() % 1e6
	vm := fmt.Sprintf("adpv-vm-%d", suffix)
	const sslFn = "ssl() { timeout 5 bash -c \"exec 3<>/dev/tcp/$1/5432; printf '\\\\x00\\\\x00\\\\x00\\\\x08\\\\x04\\\\xd2\\\\x16\\\\x2f' >&3; head -c1 <&3\" 2>/dev/null; }\n"
	script := fmt.Sprintf("#!/bin/bash\n"+sslFn+
		"for i in $(seq 1 40); do\n"+
		"  if [ \"$(ssl %[1]s)\" = S ]; then echo ALLOYDB-SSLREQUEST-S; break; fi; sleep 2\ndone\n"+
		"for i in $(seq 1 10); do\n"+
		"  if timeout 10 openssl s_client -starttls postgres -connect %[1]s:5432 </dev/null 2>/dev/null | openssl x509 -noout -text 2>/dev/null | grep -q 'IP Address:%[1]s'; then echo ALLOYDB-TLS-CERT-FOR-PRIVATE-IP; break; fi; sleep 2\ndone\n"+
		"echo REACH-DONE\n", ip)
	// The other network, its subnet and its VM: deleted after the VM
	// (cleanups run last first).
	nets, err := computeapi.NewNetworksRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	subs, err := computeapi.NewSubnetworksRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	other := fmt.Sprintf("adpv-other-%d", suffix)
	const region = "us-central1"
	t.Cleanup(func() {
		c := context.Background()
		if op, err := subs.Delete(c, &computepb.DeleteSubnetworkRequest{Project: p, Region: region, Subnetwork: other}); err == nil {
			_ = op.Wait(c)
		}
		if op, err := nets.Delete(c, &computepb.DeleteNetworkRequest{Project: p, Network: other}); err == nil {
			_ = op.Wait(c)
		}
	})
	waitOp := func(op *computeapi.Operation, err error) {
		t.Helper()
		if err == nil {
			err = op.Wait(ctx)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	waitOp(nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: p, NetworkResource: &computepb.Network{
		Name: proto.String(other), AutoCreateSubnetworks: proto.Bool(false)}}))
	waitOp(subs.Insert(ctx, &computepb.InsertSubnetworkRequest{Project: p, Region: region, SubnetworkResource: &computepb.Subnetwork{
		Name: proto.String(other), Network: proto.String("global/networks/" + other), IpCidrRange: proto.String("10.67.0.0/24")}}))
	// The other network's VM sends the SSLRequest for as long as the
	// first VM may take to be answered, and says whether it ever was.
	otherScript := fmt.Sprintf("#!/bin/bash\n"+sslFn+
		"got=no\nfor i in $(seq 1 30); do\n"+
		"  if [ \"$(ssl %[1]s)\" = S ]; then got=yes; break; fi; sleep 2\ndone\n"+
		"if [ $got = yes ]; then echo ALLOYDB-OTHER-NETWORK-ANSWERED; else echo ALLOYDB-OTHER-NETWORK-NO-ANSWER; fi\n"+
		"echo REACH-DONE\n", ip)
	otherVM := fmt.Sprintf("adpv-ovm-%d", suffix)

	insert := func(name string, nic *computepb.NetworkInterface, script string) {
		t.Helper()
		op, err := insts.Insert(ctx, &computepb.InsertInstanceRequest{Project: p, Zone: zone, InstanceResource: &computepb.Instance{
			Name:        proto.String(name),
			MachineType: proto.String("zones/" + zone + "/machineTypes/e2-small"),
			Disks: []*computepb.AttachedDisk{{Boot: proto.Bool(true), AutoDelete: proto.Bool(true),
				InitializeParams: &computepb.AttachedDiskInitializeParams{SourceImage: proto.String("projects/debian-cloud/global/images/family/debian-12")}}},
			NetworkInterfaces: []*computepb.NetworkInterface{nic},
			Metadata:          &computepb.Metadata{Items: []*computepb.Items{{Key: proto.String("startup-script"), Value: proto.String(script)}}},
		}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if op, err := insts.Delete(context.Background(), &computepb.DeleteInstanceRequest{Project: p, Zone: zone, Instance: name}); err == nil {
				_ = op.Wait(context.Background())
			}
		})
		if err := op.Wait(ctx); err != nil {
			t.Fatal(err)
		}
	}
	serialOf := func(name string) string {
		var serial string
		var next int64
		for deadline := time.Now().Add(8 * time.Minute); time.Now().Before(deadline); time.Sleep(3 * time.Second) {
			out, err := insts.GetSerialPortOutput(ctx, &computepb.GetSerialPortOutputInstanceRequest{Project: p, Zone: zone, Instance: name, Start: proto.Int64(next)})
			if err == nil {
				serial += out.GetContents()
				next = out.GetNext()
				if strings.Contains(serial, "REACH-DONE") {
					break
				}
			}
		}
		return serial
	}
	lacks := func(serial, w, who string) {
		t.Helper()
		if !strings.Contains(serial, w) {
			tail := serial
			if len(tail) > 3000 {
				tail = tail[len(tail)-3000:]
			}
			t.Errorf("%s's serial port lacks %s (private IP %s): ...%s", who, w, ip, tail)
		}
	}
	insert(vm, &computepb.NetworkInterface{Network: proto.String("global/networks/default")}, script)
	insert(otherVM, &computepb.NetworkInterface{Network: proto.String("global/networks/" + other),
		Subnetwork: proto.String("regions/" + region + "/subnetworks/" + other)}, otherScript)
	serial := serialOf(vm)
	for _, w := range []string{"ALLOYDB-SSLREQUEST-S", "ALLOYDB-TLS-CERT-FOR-PRIVATE-IP"} {
		lacks(serial, w, "the VM on the cluster's network")
	}
	lacks(serialOf(otherVM), "ALLOYDB-OTHER-NETWORK-NO-ANSWER", "the VM on another network")
	conn := alloyDBConn(ctx, t, alloyDBDialer(t, h), name+"/instances/primary", "postgres", "burrow-pw", alloydbconn.WithPublicIP())
	var one int
	if err := conn.QueryRow(ctx, "SELECT 1").Scan(&one); err != nil || one != 1 {
		t.Errorf("SELECT 1 through the connector at the public IP: %d, %v", one, err)
	}
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestDataflowProvidedIcebergToAlloyDBYaml (#2448): Google's
// PostgreSQL_To_Iceberg_Yaml reads an AlloyDB table at the primary's
// private IP on the job's network (jdbcUrl jdbc:postgresql://IP:5432/
// postgres) into an Iceberg table; Google's Iceberg_To_AlloyDB_Yaml
// (templates/provided-yaml/iceberg-to-alloydb) writes the table's rows to
// another AlloyDB table (alloydbTable) at the same address, read back
// with the official Go connector.
func TestDataflowProvidedIcebergToAlloyDBYaml(t *testing.T) {
	e, _ := yamlEnv(t, "adicey", EnvAlloyDB, EnvCompute)
	opts := sqlComputeOpts(t, e.h)
	// The cluster, its range and the job in one project: the job's
	// (BigQuery's, the instance's own), not the harness's, so the job's
	// network is the cluster's.
	jh := &Harness{t: t, project: e.project}
	name, primary := alloyDBPrivateCluster(e.ctx, t, jh, "adicey", opts)
	conn := alloyDBConn(e.ctx, t, alloyDBDialer(t, jh), name+"/instances/primary", "postgres", "burrow-pw", alloydbconn.WithPublicIP())
	alloyDBExec(e.ctx, t, conn,
		"CREATE TABLE people (name TEXT, age BIGINT)",
		"INSERT INTO people VALUES ('Ada', 36), ('Grace', 45)",
		"CREATE TABLE arrivals (name TEXT, age BIGINT)")
	jdbc := "jdbc:postgresql://" + primary.GetIpAddress() + ":5432/postgres"
	catalog := icebergCatalog(e.bucket)
	id := launchProvidedFlex(t, e.ctx, e.c, e.project, "PostgreSQL_To_Iceberg_Yaml", "provided-ad-icey-"+e.suffix, "gs://"+e.bucket+"/tmp", map[string]string{
		"jdbcUrl": jdbc, "username": "postgres", "password": "burrow-pw", "postgresTable": "people",
		"table": "grove.people", "catalogName": "lake", "catalogProperties": catalog})
	e.done(t, "PostgreSQL_To_Iceberg_Yaml", id)
	icebergSnapshot(t, e, "grove.people")

	id = launchProvidedFlex(t, e.ctx, e.c, e.project, "Iceberg_To_AlloyDB_Yaml", "provided-ice-ady-"+e.suffix, "gs://"+e.bucket+"/tmp", map[string]string{
		"table": "grove.people", "catalogName": "lake", "catalogProperties": catalog,
		"jdbcUrl": jdbc, "username": "postgres", "password": "burrow-pw", "alloydbTable": "arrivals"})
	e.done(t, "Iceberg_To_AlloyDB_Yaml", id)
	rows, err := conn.Query(e.ctx, "SELECT name, age FROM arrivals ORDER BY name")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var n string
		var a int64
		if err := rows.Scan(&n, &a); err != nil {
			t.Fatal(err)
		}
		got = append(got, fmt.Sprintf("%s=%d", n, a))
	}
	if s := strings.Join(got, ","); s != "Ada=36,Grace=45" {
		t.Errorf("after Iceberg_To_AlloyDB_Yaml arrivals holds %q; want Ada=36,Grace=45", s)
	}
}
