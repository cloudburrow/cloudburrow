//go:build compat

package compat

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"golang.org/x/crypto/ssh"
	sn "google.golang.org/api/servicenetworking/v1"
	sqladmin "google.golang.org/api/sqladmin/v1"
	"google.golang.org/protobuf/proto"

	"github.com/cloudburrow/cloudburrow/internal/resource"
)

// snDNSOp waits for a Service Networking operation, failing on its error.
func snDNSOp(t *testing.T, c *sn.APIService, what string, op *sn.Operation, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
	for !op.Done {
		if op, err = c.Operations.Get(op.Name).Do(); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	if op.Error != nil {
		t.Fatalf("%s: %+v", what, op.Error)
	}
}

// TestServiceNetworkingPeeredDNSDomainFromCloudSQL2487 (#2487), through
// the official servicenetworking/v1, dns/v1, sqladmin/v1 and compute
// clients: a Cloud SQL instance with a private IP on a connected network
// does NOT resolve the network's peered DNS domains. Google: "These
// supported services support DNS peering, with the exception of Cloud
// SQL" (vpc/docs/configure-private-services-access, read 2026-12-03), and
// the supported services list "Cloud SQL (doesn't support DNS peering)"
// (vpc/docs/private-services-access, read 2026-12-03); AlloyDB,
// Memorystore for Redis and Filestore do (#2507, #2514). So a lookup inside
// the instance's pod (getent, through kubectl with the instance's own
// kubeconfig) finds no record of the consumer network's private zone under
// the suffix before the peered DNS domain exists, while it exists (the
// domain listed by peeredDnsDomains.list, and the lookup polled for as
// long as the producers that support it take to answer), nor after it is
// deleted. The pod's resolver does answer the cluster's own names
// throughout, so no answer is Cloud SQL's behaviour, not a broken lookup.
func TestServiceNetworkingPeeredDNSDomainFromCloudSQL2487(t *testing.T) {
	h := New(t)
	addr := sqlComputeEndpoint(h)
	if addr == "" {
		t.Skip("Compute Engine is not served")
	}
	h.requireLocal(addr)
	sqlSvc := sqlAdminService(t, h)
	dnsSvc := dnsServiceAt(t, addr)
	kubeconfig := strings.TrimSpace(os.Getenv(envKubeconfig))
	if kubeconfig == "" {
		t.Skipf("%s is required to look up from the instance's pod", envKubeconfig)
	}
	p := h.Project()
	sfx := dnsSuffix()
	network, rng := "ct-pdd-"+sfx, "ct-pdd-r-"+sfx
	computeNetwork(t, addr, p, network, "10.71.0.0/24", rng)
	nw := "projects/" + p + "/global/networks/" + network
	peered := "corp" + sfx + ".example."
	other := "other" + sfx + ".example."
	dnsPrivateZone(t, dnsSvc, p, "ct-pdd-z-"+sfx, peered, "10.71.0.77", []string{nw}, nil)
	dnsPrivateZone(t, dnsSvc, p, "ct-pdd-o-"+sfx, other, "10.71.0.78", []string{nw}, nil)

	name := "ct-pdd-" + sfx
	op, err := sqlSvc.Instances.Insert(p, &sqladmin.DatabaseInstance{Name: name, DatabaseVersion: "POSTGRES_17", RootPassword: "Root-pass1",
		Region: "us-central1", Settings: &sqladmin.Settings{Tier: "db-custom-1-3840",
			IpConfiguration: &sqladmin.IpConfiguration{Ipv4Enabled: false, ForceSendFields: []string{"Ipv4Enabled"}, PrivateNetwork: nw, AllocatedIpRange: rng}}}).Do()
	if err != nil {
		t.Fatalf("create %s: %v", name, err)
	}
	t.Cleanup(func() {
		if d, err := sqlSvc.Instances.Delete(p, name).Do(); err == nil {
			waitSQLOp(t, sqlSvc, p, d)
		}
	})
	waitSQLOp(t, sqlSvc, p, op)

	kubectl := func(args ...string) (string, error) {
		out, err := exec.Command("kubectl", append([]string{"--kubeconfig", kubeconfig, "-n", "cloudburrow"}, args...)...).CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	var pod string
	if !dnsEventually(3*time.Minute, func() bool {
		out, err := kubectl("get", "pods", "-l", "app=sqlinst-"+name, "--field-selector=status.phase=Running", "-o", "name")
		pod = strings.TrimSpace(strings.Split(out, "\n")[0])
		return err == nil && strings.HasPrefix(pod, "pod/")
	}) {
		t.Fatalf("no running pod of Cloud SQL instance %s", name)
	}
	resolve := func(host string) string {
		out, _ := kubectl("exec", pod, "--", "getent", "ahostsv4", strings.TrimSuffix(host, "."))
		return firstIPv4(out)
	}
	// The control: the pod's resolver answers.
	const control = "kubernetes.default.svc.cluster.local"
	if !dnsEventually(60*time.Second, func() bool { return resolve(control) != "" }) {
		t.Fatalf("%s from the Cloud SQL instance's pod: no answer; its resolver does not work", control)
	}
	if got := resolve("db." + peered); got != "" {
		t.Fatalf("db.%s from the Cloud SQL instance's pod before the peered DNS domain: %q; want no answer", peered, got)
	}

	c := snClient(t, addr)
	// Service Networking names the network by its project's number.
	parent := snParent + "/projects/" + strconv.FormatInt(resource.ProjectNumber(p), 10) + "/global/networks/" + network
	op2, err := c.Services.Projects.Global.Networks.PeeredDnsDomains.Create(parent, &sn.PeeredDnsDomain{Name: "ct-pdd-" + sfx, DnsSuffix: peered}).Do()
	snDNSOp(t, c, "peeredDnsDomains.create", op2, err)
	deleted := false
	t.Cleanup(func() {
		if !deleted {
			_, _ = c.Services.Projects.Global.Networks.PeeredDnsDomains.Delete(parent + "/peeredDnsDomains/ct-pdd-" + sfx).Do()
		}
	})
	list, err := c.Services.Projects.Global.Networks.PeeredDnsDomains.List(parent).Do()
	if err != nil {
		t.Fatalf("peeredDnsDomains.list: %v", err)
	}
	found := false
	for _, d := range list.PeeredDnsDomains {
		found = found || (d.Name == "ct-pdd-"+sfx && d.DnsSuffix == peered)
	}
	if !found {
		t.Fatalf("peeredDnsDomains.list: %+v; want ct-pdd-%s for %s", list.PeeredDnsDomains, sfx, peered)
	}
	// As long as AlloyDB's and Memorystore's pods take to answer (#2507).
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		if got := resolve("db." + peered); got != "" {
			t.Fatalf("db.%s from the Cloud SQL instance's pod while the peered DNS domain exists: %q; want no answer "+
				"(Cloud SQL doesn't support DNS peering)", peered, got)
		}
		time.Sleep(3 * time.Second)
	}
	if got := resolve("db." + other); got != "" {
		t.Errorf("db.%s (the consumer's zone outside the peered suffix) from the Cloud SQL instance's pod: %q; want no answer", other, got)
	}
	if resolve(control) == "" {
		t.Errorf("%s from the Cloud SQL instance's pod: no answer while the peered DNS domain exists", control)
	}
	op2, err = c.Services.Projects.Global.Networks.PeeredDnsDomains.Delete(parent + "/peeredDnsDomains/ct-pdd-" + sfx).Do()
	snDNSOp(t, c, "peeredDnsDomains.delete", op2, err)
	deleted = true
	if got := resolve("db." + peered); got != "" {
		t.Errorf("db.%s from the Cloud SQL instance's pod after the peered DNS domain was deleted: %q; want no answer", peered, got)
	}
}

// TestServiceNetworkingProducerDNSZoneFromVM2502 (#2502), through the
// official servicenetworking/v1 and compute clients: services.dnsZones.add
// adds "private DNS zones in the shared producer host project and matching
// peering zones in the consumer project" (services.dnsZones/add, read
// 2026-12-03), so a VM on the consumer network resolves a record set
// added with services.dnsRecordSets.add (getent, the guest's own
// resolver), its update, and no longer its name once removed; a VM on
// another network never does.
func TestServiceNetworkingProducerDNSZoneFromVM2502(t *testing.T) {
	h := New(t)
	// A VM test: the vpcvms shard's (COMPAT_VPC_VM_TESTS).
	opts := computeOpts(t, h)
	addr := h.Endpoint(EnvCompute)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	t.Cleanup(cancel)
	p := h.Project()
	sfx := dnsSuffix()
	network, rng := "ct-pdz-"+sfx, "ct-pdz-r-"+sfx
	computeNetwork(t, addr, p, network, "10.72.0.0/24", rng)
	// Service Networking names the network by its project's number.
	nw := "projects/" + strconv.FormatInt(resource.ProjectNumber(p), 10) + "/global/networks/" + network
	c := snClient(t, addr)
	suffix := "svc" + sfx + ".producer.example."
	zone := "ct-pdz-" + sfx
	op, err := c.Services.DnsZones.Add(snParent, &sn.AddDnsZoneRequest{ConsumerNetwork: nw, Name: zone, DnsSuffix: suffix}).Do()
	snDNSOp(t, c, "dnsZones.add", op, err)
	t.Cleanup(func() {
		_, _ = c.Services.DnsZones.Remove(snParent, &sn.RemoveDnsZoneRequest{ConsumerNetwork: nw, Name: zone}).Do()
	})
	rs := &sn.DnsRecordSet{Domain: "db." + suffix, Type: "A", Ttl: "5s", Data: []string{"10.72.0.91"}}
	op, err = c.Services.DnsRecordSets.Add(snParent, &sn.AddDnsRecordSetRequest{ConsumerNetwork: nw, Zone: zone, DnsRecordSet: rs}).Do()
	snDNSOp(t, c, "dnsRecordSets.add", op, err)

	insts, err := computeapi.NewInstancesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	const vzone = "us-central1-a"
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	sshPub, _ := ssh.NewPublicKey(pub)
	signer, _ := ssh.NewSignerFromKey(priv)
	keyLine := "tester:" + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub))) + " tester"
	vms := map[string]*computepb.NetworkInterface{
		"ct-pdz-c-" + sfx: {Subnetwork: proto.String("regions/us-central1/subnetworks/" + network + "-s")},
		"ct-pdz-d-" + sfx: {Network: proto.String("global/networks/default")},
	}
	for vm, nic := range vms {
		op, err := insts.Insert(ctx, &computepb.InsertInstanceRequest{Project: p, Zone: vzone, InstanceResource: &computepb.Instance{
			Name: proto.String(vm), MachineType: proto.String("zones/" + vzone + "/machineTypes/e2-small"),
			Disks: []*computepb.AttachedDisk{{Boot: proto.Bool(true), AutoDelete: proto.Bool(true),
				InitializeParams: &computepb.AttachedDiskInitializeParams{SourceImage: proto.String("projects/debian-cloud/global/images/family/debian-12")}}},
			NetworkInterfaces: []*computepb.NetworkInterface{nic},
			Metadata:          &computepb.Metadata{Items: []*computepb.Items{{Key: proto.String("ssh-keys"), Value: proto.String(keyLine)}}},
		}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if op, err := insts.Delete(context.Background(), &computepb.DeleteInstanceRequest{Project: p, Zone: vzone, Instance: vm}); err == nil {
				_ = op.Wait(context.Background())
			}
		})
		if err := op.Wait(ctx); err != nil {
			t.Fatal(err)
		}
	}
	run := func(vm, cmd string) string {
		t.Helper()
		sshAddr := vmSSHAddress(t, addr, p, vzone, vm)
		deadline := time.Now().Add(3 * time.Minute)
		for {
			cl, err := ssh.Dial("tcp", sshAddr, &ssh.ClientConfig{User: "tester", Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)},
				HostKeyCallback: ssh.InsecureIgnoreHostKey(), Timeout: 10 * time.Second})
			if err == nil {
				s, err2 := cl.NewSession()
				if err2 == nil {
					b, _ := s.CombinedOutput(cmd)
					cl.Close()
					return string(b)
				}
				cl.Close()
				err = err2
			}
			if time.Now().After(deadline) {
				t.Fatalf("ssh %s: %v", vm, err)
			}
			time.Sleep(2 * time.Second)
		}
	}
	resolve := func(vm, name string) string {
		return strings.TrimSpace(run(vm, "getent ahostsv4 "+strings.TrimSuffix(name, ".")+" | awk 'NR==1{print $1}'"))
	}
	consumer, other := "ct-pdz-c-"+sfx, "ct-pdz-d-"+sfx
	if !dnsEventually(90*time.Second, func() bool { return resolve(consumer, rs.Domain) == "10.72.0.91" }) {
		t.Fatalf("%s from a VM on the consumer network: %q; want 10.72.0.91", rs.Domain, resolve(consumer, rs.Domain))
	}
	if got := resolve(other, rs.Domain); got != "" {
		t.Errorf("%s from a VM on another network: %q; want no answer", rs.Domain, got)
	}
	next := &sn.DnsRecordSet{Domain: rs.Domain, Type: "A", Ttl: "5s", Data: []string{"10.72.0.92"}}
	op, err = c.Services.DnsRecordSets.Update(snParent, &sn.UpdateDnsRecordSetRequest{ConsumerNetwork: nw, Zone: zone,
		ExistingDnsRecordSet: rs, NewDnsRecordSet: next}).Do()
	snDNSOp(t, c, "dnsRecordSets.update", op, err)
	if !dnsEventually(60*time.Second, func() bool { return resolve(consumer, rs.Domain) == "10.72.0.92" }) {
		t.Errorf("%s after dnsRecordSets.update: %q; want 10.72.0.92", rs.Domain, resolve(consumer, rs.Domain))
	}
	op, err = c.Services.DnsRecordSets.Remove(snParent, &sn.RemoveDnsRecordSetRequest{ConsumerNetwork: nw, Zone: zone, DnsRecordSet: next}).Do()
	snDNSOp(t, c, "dnsRecordSets.remove", op, err)
	if !dnsEventually(60*time.Second, func() bool { return resolve(consumer, rs.Domain) == "" }) {
		t.Errorf("%s still resolves after dnsRecordSets.remove", rs.Domain)
	}
}
