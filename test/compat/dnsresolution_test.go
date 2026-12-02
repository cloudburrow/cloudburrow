//go:build compat

package compat

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"cloud.google.com/go/container/apiv1/containerpb"
	sdpb "cloud.google.com/go/servicedirectory/apiv1/servicedirectorypb"
	"golang.org/x/crypto/ssh"
	dnsv1 "google.golang.org/api/dns/v1"
	"google.golang.org/protobuf/proto"
)

// dnsPrivateZone makes a private zone of dnsName bound to networks (relative
// names) and clusters with one A record, db.DNSNAME, of ip.
func dnsPrivateZone(t *testing.T, svc *dnsv1.Service, project, zone, dnsName, ip string, networks, clusters []string) {
	t.Helper()
	pvc := &dnsv1.ManagedZonePrivateVisibilityConfig{}
	for _, n := range networks {
		pvc.Networks = append(pvc.Networks, &dnsv1.ManagedZonePrivateVisibilityConfigNetwork{NetworkUrl: n})
	}
	for _, c := range clusters {
		pvc.GkeClusters = append(pvc.GkeClusters, &dnsv1.ManagedZonePrivateVisibilityConfigGKECluster{GkeClusterName: c})
	}
	if _, err := svc.ManagedZones.Create(project, &dnsv1.ManagedZone{Name: zone, DnsName: dnsName, Description: "", Visibility: "private",
		PrivateVisibilityConfig: pvc}).Do(); err != nil {
		t.Fatalf("zone %s: %v", zone, err)
	}
	t.Cleanup(func() { dnsDeleteZone(svc, project, zone) })
	if _, err := svc.ResourceRecordSets.Create(project, zone, &dnsv1.ResourceRecordSet{Name: "db." + dnsName, Type: "A", Ttl: 5,
		Rrdatas: []string{ip}}).Do(); err != nil {
		t.Fatal(err)
	}
}

// dnsEventually polls f every 2 seconds until it is true or d passes.
func dnsEventually(d time.Duration, f func() bool) bool {
	for deadline := time.Now().Add(d); ; time.Sleep(2 * time.Second) {
		if f() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
	}
}

// TestCloudDNSPrivateZonesFromVMs2350 (#2350): a VM on a network a private
// zone is bound to resolves the zone's record (getent, the guest's own
// resolver), a VM on the default network, which it is not bound to, does
// not; rebinding the zone to the default network turns that around; a
// record changed through the API is resolved within its TTL.
func TestCloudDNSPrivateZonesFromVMs2350(t *testing.T) {
	h := New(t)
	opts := computeOpts(t, h)
	addr := h.Endpoint(EnvCompute)
	svc := dnsClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	t.Cleanup(cancel)
	nets, err := computeapi.NewNetworksRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	subs, _ := computeapi.NewSubnetworksRESTClient(ctx, opts...)
	insts, _ := computeapi.NewInstancesRESTClient(ctx, opts...)
	p := h.Project()
	const zone, region = "us-central1-a", "us-central1"
	sfx := dnsSuffix()
	netA, bound, unbound := "ct-dnsvm-"+sfx, "ct-dnsa-"+sfx, "ct-dnsd-"+sfx
	wait := func(op *computeapi.Operation, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		if err := op.Wait(ctx); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		c := context.Background()
		var wg sync.WaitGroup
		for _, n := range []string{bound, unbound} {
			wg.Add(1)
			go func(n string) {
				defer wg.Done()
				if op, err := insts.Delete(c, &computepb.DeleteInstanceRequest{Project: p, Zone: zone, Instance: n}); err == nil {
					_ = op.Wait(c)
				}
			}(n)
		}
		wg.Wait()
		if op, err := subs.Delete(c, &computepb.DeleteSubnetworkRequest{Project: p, Region: region, Subnetwork: netA}); err == nil {
			_ = op.Wait(c)
		}
		if op, err := nets.Delete(c, &computepb.DeleteNetworkRequest{Project: p, Network: netA}); err == nil {
			_ = op.Wait(c)
		}
	})
	wait(nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: p, NetworkResource: &computepb.Network{
		Name: proto.String(netA), AutoCreateSubnetworks: proto.Bool(false)}}))
	wait(subs.Insert(ctx, &computepb.InsertSubnetworkRequest{Project: p, Region: region, SubnetworkResource: &computepb.Subnetwork{
		Name: proto.String(netA), Network: proto.String("global/networks/" + netA), IpCidrRange: proto.String("10.67.0.0/24")}}))
	domain := "corp" + sfx + ".internal."
	dnsPrivateZone(t, svc, p, "ct-vmzone-"+sfx, domain, "10.67.0.99", []string{"projects/" + p + "/global/networks/" + netA}, nil)

	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	sshPub, _ := ssh.NewPublicKey(pub)
	signer, _ := ssh.NewSignerFromKey(priv)
	keyLine := "tester:" + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub))) + " tester"
	var wg sync.WaitGroup
	for _, v := range []struct {
		name string
		nic  *computepb.NetworkInterface
	}{
		{bound, &computepb.NetworkInterface{Subnetwork: proto.String("regions/" + region + "/subnetworks/" + netA)}},
		{unbound, &computepb.NetworkInterface{Network: proto.String("global/networks/default")}},
	} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			wait(insts.Insert(ctx, &computepb.InsertInstanceRequest{Project: p, Zone: zone, InstanceResource: &computepb.Instance{
				Name:        proto.String(v.name),
				MachineType: proto.String("zones/" + zone + "/machineTypes/e2-small"),
				Disks: []*computepb.AttachedDisk{{Boot: proto.Bool(true), AutoDelete: proto.Bool(true),
					InitializeParams: &computepb.AttachedDiskInitializeParams{SourceImage: proto.String("projects/debian-cloud/global/images/family/debian-12")}}},
				NetworkInterfaces: []*computepb.NetworkInterface{v.nic},
				Metadata:          &computepb.Metadata{Items: []*computepb.Items{{Key: proto.String("ssh-keys"), Value: proto.String(keyLine)}}},
			}}))
		}()
	}
	wg.Wait()
	if t.Failed() {
		t.FailNow()
	}
	run := func(vm, cmd string) string {
		t.Helper()
		sshAddr := vmSSHAddress(t, addr, p, zone, vm)
		var out string
		deadline := time.Now().Add(3 * time.Minute)
		for {
			c, err := ssh.Dial("tcp", sshAddr, &ssh.ClientConfig{User: "tester", Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)},
				HostKeyCallback: ssh.InsecureIgnoreHostKey(), Timeout: 10 * time.Second})
			if err == nil {
				s, err2 := c.NewSession()
				if err2 == nil {
					b, _ := s.CombinedOutput(cmd)
					out = string(b)
				} else {
					err = err2
				}
				c.Close()
				if err == nil {
					return out
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("ssh %s %q: %v: %s", vm, cmd, err, out)
			}
			time.Sleep(2 * time.Second)
		}
	}
	resolve := func(vm, name string) string {
		return strings.TrimSpace(run(vm, "getent ahostsv4 "+strings.TrimSuffix(name, ".")+" | awk 'NR==1{print $1}'"))
	}
	db := "db." + domain
	if !dnsEventually(90*time.Second, func() bool { return resolve(bound, db) == "10.67.0.99" }) {
		t.Fatalf("the VM on the bound network resolves %s to %q; resolv.conf:\n%s", db, resolve(bound, db), run(bound, "cat /etc/resolv.conf"))
	}
	if got := resolve(unbound, db); got == "10.67.0.99" {
		t.Fatalf("the VM on the unbound default network resolves %s to %s", db, got)
	}
	// A changed record, within its 5 s TTL.
	if _, err := svc.ResourceRecordSets.Patch(p, "ct-vmzone-"+sfx, db, "A", &dnsv1.ResourceRecordSet{Rrdatas: []string{"10.67.0.98"}}).Do(); err != nil {
		t.Fatal(err)
	}
	if !dnsEventually(30*time.Second, func() bool { return resolve(bound, db) == "10.67.0.98" }) {
		t.Errorf("the changed record: %q", resolve(bound, db))
	}
	// Rebound to the default network: now the other VM's.
	if _, err := svc.ManagedZones.Patch(p, "ct-vmzone-"+sfx, &dnsv1.ManagedZone{PrivateVisibilityConfig: &dnsv1.ManagedZonePrivateVisibilityConfig{
		Networks: []*dnsv1.ManagedZonePrivateVisibilityConfigNetwork{{NetworkUrl: "projects/" + p + "/global/networks/default"}}}}).Do(); err != nil {
		t.Fatal(err)
	}
	if !dnsEventually(60*time.Second, func() bool { return resolve(unbound, db) == "10.67.0.98" }) {
		t.Errorf("the VM on the newly bound default network: %q", resolve(unbound, db))
	}
	if got := resolve(bound, db); got == "10.67.0.98" {
		t.Errorf("the VM on the network the zone left still resolves it: %s", got)
	}
}

// TestGKEPodsResolveCloudDNSPrivateZones2350 (#2350): a Kubernetes Engine
// cluster's pod resolves (through its cluster's CoreDNS) a private zone
// bound to the cluster's network and one bound to the cluster itself, but
// not one bound to another network; once the network's zone is rebound
// elsewhere the pod no longer resolves it. A Service Directory zone
// (#2357) on the network answers the namespace's service and endpoints,
// and an endpoint added through the API.
func TestGKEPodsResolveCloudDNSPrivateZones2350(t *testing.T) {
	h := New(t)
	g, _ := gkeClients(t, h)
	svc := dnsClient(t, h)
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl is required")
	}
	instance := strings.TrimSpace(os.Getenv("CLOUDBURROW_TEST_CLUSTER"))
	if instance == "" {
		t.Skip("CLOUDBURROW_TEST_CLUSTER is not set: the probe is loaded into the cluster by kind")
	}
	nets, err := computeapi.NewNetworksRESTClient(context.Background(), computeOpts(t, h)...)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	p := h.Project()
	sfx := dnsSuffix()
	const zone, cluster = "us-central1-c", "dns-2350"
	parent := "projects/" + p + "/locations/" + zone
	name := parent + "/clusters/" + cluster
	other := "ct-dnsother-" + sfx
	t.Cleanup(func() {
		if op, err := g.DeleteCluster(context.Background(), &containerpb.DeleteClusterRequest{Name: name}); err == nil {
			gkeWait(t, g, p, zone, op)
		}
		if op, err := nets.Delete(context.Background(), &computepb.DeleteNetworkRequest{Project: p, Network: other}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	nop, err := nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: p, NetworkResource: &computepb.Network{
		Name: proto.String(other), AutoCreateSubnetworks: proto.Bool(false)}})
	if err != nil {
		t.Fatal(err)
	}
	if err := nop.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	op, err := g.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: parent, Cluster: &containerpb.Cluster{
		Name: cluster, MaintenancePolicy: gkeNoAutoUpgrade(),
		MasterAuth: &containerpb.MasterAuth{ClientCertificateConfig: &containerpb.ClientCertificateConfig{IssueClientCertificate: true}},
		NodePools:  []*containerpb.NodePool{{Name: "default-pool", InitialNodeCount: 1}}}})
	if err != nil {
		t.Fatal(err)
	}
	gkeWait(t, g, p, zone, op)
	c, err := g.GetCluster(ctx, &containerpb.GetClusterRequest{Name: name})
	if err != nil {
		t.Fatal(err)
	}
	network := c.GetNetworkConfig().GetNetwork()
	if network == "" {
		t.Fatalf("the cluster has no network: %v", c.GetNetworkConfig())
	}
	kc := gkeKubeconfig(t, c)
	gkeDeployProbe(ctx, t, instance, name, kc)

	netDomain, cluDomain, otherDomain := "net"+sfx+".internal.", "clu"+sfx+".internal.", "oth"+sfx+".internal."
	dnsPrivateZone(t, svc, p, "ct-gkenet-"+sfx, netDomain, "10.70.0.1", []string{network}, nil)
	dnsPrivateZone(t, svc, p, "ct-gkeclu-"+sfx, cluDomain, "10.70.0.2", nil, []string{name})
	dnsPrivateZone(t, svc, p, "ct-gkeoth-"+sfx, otherDomain, "10.70.0.3", []string{"projects/" + p + "/global/networks/" + other}, nil)

	lookup := func(host string) string {
		out, err := exec.Command("kubectl", "--kubeconfig", kc, "get", "--raw",
			"/api/v1/namespaces/upgrade/services/probe:80/proxy/lookup?name="+url.QueryEscape(host)).CombinedOutput()
		if err != nil {
			return "kubectl: " + err.Error() + ": " + string(out)
		}
		var v struct {
			Addrs []string `json:"addrs"`
			Error string   `json:"error"`
		}
		if err := json.Unmarshal(out, &v); err != nil {
			return string(out)
		}
		if v.Error != "" {
			return "error: " + v.Error
		}
		return strings.Join(v.Addrs, ",")
	}
	for _, c := range []struct{ host, want string }{{"db." + netDomain, "10.70.0.1"}, {"db." + cluDomain, "10.70.0.2"}} {
		if !dnsEventually(90*time.Second, func() bool { return lookup(c.host) == c.want }) {
			t.Fatalf("the pod resolves %s to %q; want %s", c.host, lookup(c.host), c.want)
		}
	}
	if got := lookup("db." + otherDomain); strings.Contains(got, "10.70.0.3") {
		t.Errorf("the pod resolves a zone of another network: %s", got)
	}
	// A Service Directory zone (#2357) on the cluster's network: the pod
	// resolves the namespace's service and endpoint, and a new endpoint
	// through the API.
	sdReg := sdClients(t, h)["grpc"].reg
	sdNS := "projects/" + p + "/locations/us-central1/namespaces/ct-gkesd-" + sfx
	sdDomain := "sd" + sfx + ".internal."
	t.Cleanup(func() {
		dnsDeleteZone(svc, p, "ct-gkesd-"+sfx)
		_ = sdReg.DeleteNamespace(context.Background(), &sdpb.DeleteNamespaceRequest{Name: sdNS})
	})
	if _, err := sdReg.CreateNamespace(ctx, &sdpb.CreateNamespaceRequest{Parent: "projects/" + p + "/locations/us-central1", NamespaceId: "ct-gkesd-" + sfx,
		Namespace: &sdpb.Namespace{}}); err != nil {
		t.Fatal(err)
	}
	if _, err := sdReg.CreateService(ctx, &sdpb.CreateServiceRequest{Parent: sdNS, ServiceId: "web", Service: &sdpb.Service{}}); err != nil {
		t.Fatal(err)
	}
	if _, err := sdReg.CreateEndpoint(ctx, &sdpb.CreateEndpointRequest{Parent: sdNS + "/services/web", EndpointId: "a",
		Endpoint: &sdpb.Endpoint{Address: "10.70.0.9", Port: 8080}}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ManagedZones.Create(p, &dnsv1.ManagedZone{Name: "ct-gkesd-" + sfx, DnsName: sdDomain, Description: "", Visibility: "private",
		PrivateVisibilityConfig: &dnsv1.ManagedZonePrivateVisibilityConfig{Networks: []*dnsv1.ManagedZonePrivateVisibilityConfigNetwork{{NetworkUrl: network}}},
		ServiceDirectoryConfig: &dnsv1.ManagedZoneServiceDirectoryConfig{Namespace: &dnsv1.ManagedZoneServiceDirectoryConfigNamespace{
			NamespaceUrl: "https://servicedirectory.googleapis.com/v1/" + sdNS}}}).Do(); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ host, want string }{{"web." + sdDomain, "10.70.0.9"}, {"a.web." + sdDomain, "10.70.0.9"}} {
		if !dnsEventually(90*time.Second, func() bool { return lookup(c.host) == c.want }) {
			t.Errorf("the pod resolves the Service Directory name %s to %q; want %s", c.host, lookup(c.host), c.want)
		}
	}
	if _, err := sdReg.CreateEndpoint(ctx, &sdpb.CreateEndpointRequest{Parent: sdNS + "/services/web", EndpointId: "b",
		Endpoint: &sdpb.Endpoint{Address: "10.70.0.10", Port: 8080}}); err != nil {
		t.Fatal(err)
	}
	if !dnsEventually(60*time.Second, func() bool { return lookup("b.web."+sdDomain) == "10.70.0.10" }) {
		t.Errorf("the pod resolves a new endpoint to %q", lookup("b.web."+sdDomain))
	}
	// The network's zone rebound to the other network: no longer the pod's.
	if _, err := svc.ManagedZones.Patch(p, "ct-gkenet-"+sfx, &dnsv1.ManagedZone{PrivateVisibilityConfig: &dnsv1.ManagedZonePrivateVisibilityConfig{
		Networks: []*dnsv1.ManagedZonePrivateVisibilityConfigNetwork{{NetworkUrl: "projects/" + p + "/global/networks/" + other}}}}).Do(); err != nil {
		t.Fatal(err)
	}
	if !dnsEventually(60*time.Second, func() bool { return !strings.Contains(lookup("db."+netDomain), "10.70.0.1") }) {
		t.Errorf("the pod still resolves the zone its network lost: %s", lookup("db."+netDomain))
	}
	if got := lookup("db." + cluDomain); got != "10.70.0.2" {
		t.Errorf("the cluster's own zone after the rebinding: %s", got)
	}

	// Round 2: a public zone answered inside the pod, and a response
	// policy bound to the cluster, which comes before the cluster's
	// private zones (dns/docs/zones/manage-response-policies).
	pubDomain := "pub" + sfx + ".example.com."
	pub := "ct-gkepub-" + sfx
	if _, err := svc.ManagedZones.Create(p, &dnsv1.ManagedZone{Name: pub, DnsName: pubDomain, Description: ""}).Do(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dnsDeleteZone(svc, p, pub) })
	if _, err := svc.ResourceRecordSets.Create(p, pub, &dnsv1.ResourceRecordSet{Name: "www." + pubDomain, Type: "A", Ttl: 5,
		Rrdatas: []string{"192.0.2.20"}}).Do(); err != nil {
		t.Fatal(err)
	}
	if !dnsEventually(90*time.Second, func() bool { return lookup("www."+pubDomain) == "192.0.2.20" }) {
		t.Errorf("the pod resolves the public zone's www to %q", lookup("www."+pubDomain))
	}
	rp := "ct-gkerp-" + sfx
	if _, err := svc.ResponsePolicies.Create(p, &dnsv1.ResponsePolicy{ResponsePolicyName: rp, Description: "",
		GkeClusters: []*dnsv1.ResponsePolicyGKECluster{{GkeClusterName: name}}}).Do(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = svc.ResponsePolicyRules.Delete(p, rp, "db").Do()
		_, _ = svc.ResponsePolicies.Patch(p, rp, &dnsv1.ResponsePolicy{GkeClusters: []*dnsv1.ResponsePolicyGKECluster{}, ForceSendFields: []string{"GkeClusters"}}).Do()
		_ = svc.ResponsePolicies.Delete(p, rp).Do()
	})
	if _, err := svc.ResponsePolicyRules.Create(p, rp, &dnsv1.ResponsePolicyRule{RuleName: "db", DnsName: "db." + cluDomain,
		LocalData: &dnsv1.ResponsePolicyRuleLocalData{LocalDatas: []*dnsv1.ResourceRecordSet{{Name: "db." + cluDomain, Type: "A", Ttl: 5,
			Rrdatas: []string{"10.70.0.9"}}}}}).Do(); err != nil {
		t.Fatal(err)
	}
	if !dnsEventually(90*time.Second, func() bool { return lookup("db."+cluDomain) == "10.70.0.9" }) {
		t.Errorf("the cluster's response policy: db resolves to %q; want its local data 10.70.0.9", lookup("db."+cluDomain))
	}
}
