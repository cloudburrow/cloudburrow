//go:build compat

package compat

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"cloud.google.com/go/container/apiv1/containerpb"
	dnsv1 "google.golang.org/api/dns/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// Cloud DNS round 6 (#2350): Cloud DNS for GKE's VPC scopes, and
// resourceRecordSets.list's filter.

// gkeDNSZone is the Cloud DNS for GKE zone of cluster (its name starts
// gke-CLUSTER- and ends suffix), "" until there is one.
func gkeDNSZone(svc *dnsv1.Service, p, cluster, suffix string) string {
	list, err := svc.ManagedZones.List(p).Do()
	if err != nil {
		return ""
	}
	for _, z := range list.ManagedZones {
		if strings.HasPrefix(z.Name, "gke-"+cluster+"-") && strings.HasSuffix(z.Name, suffix) && len(z.Name) == len("gke-"+cluster+"-")+8+len(suffix) {
			return z.Name
		}
	}
	return ""
}

// gkeDNSRecords is a zone's record sets, NAME/TYPE to their data.
func gkeDNSRecords(svc *dnsv1.Service, p, zone string) map[string][]string {
	out := map[string][]string{}
	list, err := svc.ResourceRecordSets.List(p, zone).Do()
	if err != nil {
		return out
	}
	for _, r := range list.Rrsets {
		out[r.Name+"/"+r.Type] = r.Rrdatas
	}
	return out
}

// TestGKECloudDNSVPCScope2350 is Cloud DNS for GKE's VPC
// scope through the official Go clients: a Standard cluster made with
// dnsConfig CLOUD_DNS, VPC_SCOPE and a domain gets the private zone
// gke-CLUSTER-HASH-dns of that domain, bound to its network, with its
// Services' records (a ClusterIP Service's address and SRV, a headless
// one's pod addresses and per-pod names), and the network's response
// policy gke-NETWORK_HASH-rp with their PTRs; a VM of the network
// resolves the headless Service to its pods and their addresses back to
// their names; the cluster's pods resolve it too; a manual change of the
// zone is put back; leaving VPC scope is refused; a cluster on a network
// bound to another response policy is refused; deleting the cluster
// deletes its zone and policy.
// covers: google.container.v1.ClusterManager/UpdateCluster, dns.managedZones.list, dns.resourceRecordSets.list, dns.resourceRecordSets.patch, dns.responsePolicies.get, dns.responsePolicyRules.list
func TestGKECloudDNSVPCScope2350(t *testing.T) {
	h := New(t)
	g, _ := gkeClients(t, h) // skips without CLOUDBURROW_TEST_GKE
	svc := dnsClient(t, h)
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl is required")
	}
	instance := strings.TrimSpace(os.Getenv("CLOUDBURROW_TEST_CLUSTER"))
	if instance == "" {
		t.Skip("CLOUDBURROW_TEST_CLUSTER is not set: the probe is loaded into the cluster by kind")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Minute)
	t.Cleanup(cancel)
	p := h.Project()
	sfx := dnsSuffix()
	const zone, cluster = "us-central1-c", "dns-2350r6"
	domain := "r6" + sfx + ".gke.example"
	parent := "projects/" + p + "/locations/" + zone
	name := parent + "/clusters/" + cluster

	// A network bound to a response policy of the user's: VPC scope on it
	// is refused at once.
	nets, err := computeapi.NewNetworksRESTClient(ctx, computeOpts(t, h)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { nets.Close() })
	other := "dns-r6rp-" + sfx
	if op, err := nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: p, NetworkResource: &computepb.Network{
		Name: proto.String(other), AutoCreateSubnetworks: proto.Bool(true)}}); err != nil {
		t.Fatal(err)
	} else if err := op.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if op, err := nets.Delete(context.Background(), &computepb.DeleteNetworkRequest{Project: p, Network: other}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	rp := "mine-r6-" + sfx
	if _, err := svc.ResponsePolicies.Create(p, &dnsv1.ResponsePolicy{ResponsePolicyName: rp, Description: "",
		Networks: []*dnsv1.ResponsePolicyNetwork{{NetworkUrl: "https://www.googleapis.com/compute/v1/projects/" + p + "/global/networks/" + other}}}).Do(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.ResponsePolicies.Delete(p, rp).Do() })
	_, err = g.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: parent, Cluster: &containerpb.Cluster{
		Name: "dns-2350r6-rp", Network: other, NodePools: []*containerpb.NodePool{{Name: "default-pool", InitialNodeCount: 1}},
		NetworkConfig: &containerpb.NetworkConfig{DnsConfig: &containerpb.DNSConfig{ClusterDns: containerpb.DNSConfig_CLOUD_DNS,
			ClusterDnsScope: containerpb.DNSConfig_VPC_SCOPE, ClusterDnsDomain: "rp" + sfx + ".gke.example"}}}})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), rp) {
		t.Fatalf("VPC scope on a network bound to response policy %s: %v; want FAILED_PRECONDITION naming it", rp, err)
	}

	t.Cleanup(func() {
		if op, err := g.DeleteCluster(context.Background(), &containerpb.DeleteClusterRequest{Name: name}); err == nil {
			gkeWait(t, g, p, zone, op)
		}
	})
	op, err := g.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: parent, Cluster: &containerpb.Cluster{
		Name: cluster, MaintenancePolicy: gkeNoAutoUpgrade(),
		MasterAuth: &containerpb.MasterAuth{ClientCertificateConfig: &containerpb.ClientCertificateConfig{IssueClientCertificate: true}},
		NodePools:  []*containerpb.NodePool{{Name: "default-pool", InitialNodeCount: 1}},
		NetworkConfig: &containerpb.NetworkConfig{DnsConfig: &containerpb.DNSConfig{ClusterDns: containerpb.DNSConfig_CLOUD_DNS,
			ClusterDnsScope: containerpb.DNSConfig_VPC_SCOPE, ClusterDnsDomain: domain}}}})
	if err != nil {
		t.Fatal(err)
	}
	gkeWait(t, g, p, zone, op)
	c, err := g.GetCluster(ctx, &containerpb.GetClusterRequest{Name: name})
	if err != nil {
		t.Fatal(err)
	}
	if dc := c.GetNetworkConfig().GetDnsConfig(); dc.GetClusterDns() != containerpb.DNSConfig_CLOUD_DNS ||
		dc.GetClusterDnsScope() != containerpb.DNSConfig_VPC_SCOPE || dc.GetClusterDnsDomain() != domain {
		t.Fatalf("the cluster's dnsConfig: %v", dc)
	}
	kc := gkeKubeconfig(t, c)
	gkeDeployProbe(ctx, t, instance, name, kc)
	gkeKubectl(t, kc, `apiVersion: v1
kind: Service
metadata: {name: probe-h, namespace: upgrade}
spec:
  clusterIP: None
  selector: {app: probe}
  ports: [{name: http, port: 8080, targetPort: 8080}]
`, "apply", "-f", "-")
	clusterIP := gkeKubectl(t, kc, "", "-n", "upgrade", "get", "service", "probe", "-o", "jsonpath={.spec.clusterIP}")
	podIPs := strings.Fields(gkeKubectl(t, kc, "", "-n", "upgrade", "get", "pods", "-l", "app=probe", "-o", "jsonpath={.items[*].status.podIP}"))
	if len(podIPs) != 2 {
		t.Fatalf("probe pods' addresses: %v", podIPs)
	}

	// The zone, its binding and its records.
	var zn string
	if !dnsEventually(90*time.Second, func() bool { zn = gkeDNSZone(svc, p, cluster, "-dns"); return zn != "" }) {
		t.Fatal("no gke-" + cluster + "-HASH-dns zone")
	}
	mz, err := svc.ManagedZones.Get(p, zn).Do()
	if err != nil || mz.DnsName != domain+"." || mz.Visibility != "private" || mz.PrivateVisibilityConfig == nil ||
		len(mz.PrivateVisibilityConfig.Networks) != 1 || !strings.HasSuffix(mz.PrivateVisibilityConfig.Networks[0].NetworkUrl, "/networks/default") {
		t.Fatalf("the zone: %+v %v", mz, err)
	}
	svcName, hName := "probe.upgrade.svc."+domain+".", "probe-h.upgrade.svc."+domain+"."
	var recs map[string][]string
	if !dnsEventually(90*time.Second, func() bool {
		recs = gkeDNSRecords(svc, p, zn)
		return len(recs[hName+"/A"]) == 2 && len(recs[svcName+"/A"]) == 1
	}) {
		t.Fatalf("the zone's records: %v", recs)
	}
	if recs[svcName+"/A"][0] != clusterIP {
		t.Errorf("%s A = %v; want the ClusterIP %s", svcName, recs[svcName+"/A"], clusterIP)
	}
	for _, ip := range podIPs {
		if !strings.Contains(strings.Join(recs[hName+"/A"], ","), ip) {
			t.Errorf("%s A = %v; want pod %s", hName, recs[hName+"/A"], ip)
		}
		if host := strings.ReplaceAll(ip, ".", "-") + "." + hName; len(recs[host+"/A"]) != 1 {
			t.Errorf("no per-pod record %s: %v", host, recs)
		}
	}
	if srv := recs["_http._tcp."+hName+"/SRV"]; len(srv) != 2 {
		t.Errorf("SRV of the headless Service's named port: %v", srv)
	}
	// Filtered with resourceRecordSets.list's filter.
	fl, err := svc.ResourceRecordSets.List(p, zn).Filter("`name`=`has_suffix`(\"upgrade.svc." + domain + ".\") AND type=\"SRV\"").Do()
	if err != nil || len(fl.Rrsets) != 1 || fl.Rrsets[0].Name != "_http._tcp."+hName {
		t.Errorf("filtered list: %+v %v", fl, err)
	}

	// The network's response policy and the PTRs.
	pols, err := svc.ResponsePolicies.List(p).Do()
	if err != nil {
		t.Fatal(err)
	}
	pol := ""
	for _, rp := range pols.ResponsePolicies {
		if strings.HasPrefix(rp.ResponsePolicyName, "gke-") && strings.HasSuffix(rp.ResponsePolicyName, "-rp") {
			pol = rp.ResponsePolicyName
		}
	}
	if pol == "" {
		t.Fatal("no gke-NETWORK_HASH-rp response policy")
	}
	rules, err := svc.ResponsePolicyRules.List(p, pol).Do()
	if err != nil {
		t.Fatal(err)
	}
	ptr := map[string]string{}
	for _, r := range rules.ResponsePolicyRules {
		if r.LocalData != nil && len(r.LocalData.LocalDatas) == 1 && r.LocalData.LocalDatas[0].Type == "PTR" {
			ptr[r.DnsName] = r.LocalData.LocalDatas[0].Rrdatas[0]
		}
	}
	rev := func(ip string) string {
		o := strings.Split(ip, ".")
		return o[3] + "." + o[2] + "." + o[1] + "." + o[0] + ".in-addr.arpa."
	}
	if ptr[rev(podIPs[0])] != strings.ReplaceAll(podIPs[0], ".", "-")+"."+hName || ptr[rev(clusterIP)] != svcName {
		t.Errorf("PTR rules: %v", ptr)
	}

	// From a VM of the network.
	vms := newVPCVMs(ctx, t, h, zone)
	vm := "dns-r6vm-" + sfx
	vms.make(map[string]*computepb.NetworkInterface{vm: {Network: proto.String("global/networks/default")}})
	vms.eventually("the headless Service from a VM", vm, "getent ahostsv4 "+hName+" | awk '{print $1}' | sort -u | tr '\\n' ' '",
		strings.Join(sortedCopy(podIPs), " ")+" ")
	vms.eventually("a pod address's PTR from a VM", vm, "getent hosts "+podIPs[0]+" | awk '{print $2}'",
		strings.ReplaceAll(podIPs[0], ".", "-")+"."+strings.TrimSuffix(hName, "."))

	// From the cluster's own pods (its CoreDNS forwards the zone).
	lookup := func(n string) string {
		out, err := exec.Command("kubectl", "--kubeconfig", kc, "get", "--raw",
			"/api/v1/namespaces/upgrade/services/probe:80/proxy/lookup?"+url.Values{"name": {n}}.Encode()).CombinedOutput()
		if err != nil {
			return "kubectl: " + err.Error() + ": " + string(out)
		}
		var v struct {
			Addrs []string `json:"addrs"`
		}
		_ = json.Unmarshal(out, &v)
		return strings.Join(sortedCopy(v.Addrs), " ")
	}
	if !dnsEventually(90*time.Second, func() bool { return lookup(hName) == strings.Join(sortedCopy(podIPs), " ") }) {
		t.Errorf("a pod resolves %s to %q; want %v", hName, lookup(hName), podIPs)
	}

	// A manual change is put back by the controller.
	if _, err := svc.ResourceRecordSets.Patch(p, zn, svcName, "A", &dnsv1.ResourceRecordSet{Name: svcName, Type: "A", Ttl: 60,
		Rrdatas: []string{"192.0.2.1"}}).Do(); err != nil {
		t.Fatal(err)
	}
	if !dnsEventually(60*time.Second, func() bool {
		r := gkeDNSRecords(svc, p, zn)[svcName+"/A"]
		return len(r) == 1 && r[0] == clusterIP
	}) {
		t.Errorf("the manual change of %s was not put back: %v", svcName, gkeDNSRecords(svc, p, zn)[svcName+"/A"])
	}

	// The scope cannot be left.
	_, err = g.UpdateCluster(ctx, &containerpb.UpdateClusterRequest{Name: name, Update: &containerpb.ClusterUpdate{
		DesiredDnsConfig: &containerpb.DNSConfig{ClusterDns: containerpb.DNSConfig_KUBE_DNS}}})
	if status.Code(err) != codes.FailedPrecondition {
		t.Errorf("VPC scope to kube-dns: %v; want FAILED_PRECONDITION", err)
	}

	// Deleting the cluster deletes its zone and policy.
	op, err = g.DeleteCluster(ctx, &containerpb.DeleteClusterRequest{Name: name})
	if err != nil {
		t.Fatal(err)
	}
	gkeWait(t, g, p, zone, op)
	if !dnsEventually(60*time.Second, func() bool {
		_, zerr := svc.ManagedZones.Get(p, zn).Do()
		_, perr := svc.ResponsePolicies.Get(p, pol).Do()
		return zerr != nil && perr != nil
	}) {
		t.Errorf("the deleted cluster's zone %s or policy %s is still there", zn, pol)
	}
}

// TestGcloudContainerCloudDNS2350 is Cloud DNS for GKE through gcloud
// (since round 7 cluster scope's zonal zone, by managed-zones list
// --location):
// `clusters create --cluster-dns=clouddns --cluster-dns-scope=cluster`,
// `clusters update --additive-vpc-scope-dns-domain`, which makes the
// gke-CLUSTER-HASH-dns-vpc zone `gcloud dns managed-zones list` shows,
// then `--disable-additive-vpc-scope`, which deletes it, and the
// DNS scope's refusal.
func TestGcloudContainerCloudDNS2350(t *testing.T) {
	h := New(t)
	g, _ := gkeClients(t, h) // skips without CLOUDBURROW_TEST_GKE
	shardEndpoint(h, "CLOUDBURROW_TEST_GKE_SERVICEUSAGE", EnvServiceUsage)
	gcloud := gcloudBinary(t)
	cli := os.Getenv(EnvCLI)
	if cli == "" {
		t.Skipf("%s is not set", EnvCLI)
	}
	gdir := t.TempDir()
	cfg := gcloudSetup(t, cli, gdir)
	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	run := func(args ...string) (string, error) {
		cmd := exec.Command(gcloud, append(args, "--project", h.Project(), "--quiet")...)
		cmd.Env = append(gcloudTargetEnv(toolEnv()), "CLOUDSDK_CONFIG="+gdir, "CLOUDSDK_ACTIVE_CONFIG_NAME="+cfg,
			"CLOUDSDK_CONTAINER_USE_CLIENT_CERTIFICATE=true", "KUBECONFIG="+kubeconfig)
		b, err := cmd.CombinedOutput()
		return string(b), err
	}
	gc := func(args ...string) string {
		t.Helper()
		out, err := run(args...)
		if err != nil {
			t.Fatalf("gcloud %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return out
	}
	sfx := dnsSuffix()
	const zone, cluster = "us-central1-b", "gc-dns-r6"
	full := "projects/" + h.Project() + "/locations/" + zone + "/clusters/" + cluster
	t.Cleanup(func() {
		if op, err := g.DeleteCluster(context.Background(), &containerpb.DeleteClusterRequest{Name: full}); err == nil {
			gkeWait(t, g, h.Project(), zone, op)
		}
	})
	gc("container", "clusters", "create", cluster, "--zone", zone, "--num-nodes", "1", "--issue-client-certificate",
		"--cluster-dns=clouddns", "--cluster-dns-scope=cluster")
	got := gc("container", "clusters", "describe", cluster, "--zone", zone, "--format=value(networkConfig.dnsConfig.clusterDns,networkConfig.dnsConfig.clusterDnsScope)")
	if f := strings.Fields(got); len(f) != 2 || f[0] != "CLOUD_DNS" || f[1] != "CLUSTER_SCOPE" {
		t.Fatalf("describe dnsConfig = %q", got)
	}
	list := func() string {
		return gc("dns", "managed-zones", "list", "--format=value(name,dnsName,visibility)")
	}
	if strings.Contains(list(), "gke-"+cluster+"-") {
		t.Fatalf("cluster scope alone has a VPC-scoped zone:\n%s", list())
	}
	// Cluster scope's zones are zonal (#2350, round 7): listed with
	// --location, the v2 API's.
	if !dnsEventually(90*time.Second, func() bool {
		out, err := run("dns", "managed-zones", "list", "--location="+zone, "--format=value(name,dnsName,visibility)")
		return err == nil && strings.Contains(out, "gke-"+cluster+"-") && strings.Contains(out, "cluster.local.")
	}) {
		out, _ := run("dns", "managed-zones", "list", "--location="+zone, "--format=value(name,dnsName,visibility)")
		t.Fatalf("gcloud dns managed-zones list --location=%s:\n%s", zone, out)
	}
	domain := "add" + sfx + ".gke.example"
	gc("container", "clusters", "update", cluster, "--zone", zone, "--additive-vpc-scope-dns-domain="+domain)
	if !dnsEventually(90*time.Second, func() bool {
		l := list()
		return strings.Contains(l, "-dns-vpc") && strings.Contains(l, domain+".")
	}) {
		t.Fatalf("no gke-%s-HASH-dns-vpc zone of %s after the update:\n%s", cluster, domain, list())
	}
	if out, err := run("container", "clusters", "update", cluster, "--zone", zone, "--cluster-dns=clouddns", "--cluster-dns-scope=vpc",
		"--cluster-dns-domain=v"+sfx+".gke.example"); err == nil {
		t.Errorf("changing the DNS scope succeeded:\n%s", out)
	}
	gc("container", "clusters", "update", cluster, "--zone", zone, "--disable-additive-vpc-scope")
	if !dnsEventually(60*time.Second, func() bool { return !strings.Contains(list(), "gke-"+cluster+"-") }) {
		t.Errorf("the zone is still there after --disable-additive-vpc-scope:\n%s", list())
	}
	got = gc("container", "clusters", "describe", cluster, "--zone", zone, "--format=value(networkConfig.dnsConfig.additiveVpcScopeDnsDomain)")
	if strings.TrimSpace(got) != "" {
		t.Errorf("additiveVpcScopeDnsDomain after disabling = %q", got)
	}
	gc("container", "clusters", "delete", cluster, "--zone", zone)
}

// TestTerraformContainerCloudDNS2350 is google_container_cluster's dns_config
// (cluster_dns CLOUD_DNS, cluster_dns_scope VPC_SCOPE, cluster_dns_domain)
// through `cloudburrow terraform`: the plan is clean after apply, Cloud
// DNS has the cluster's zone of the domain, and destroy removes both.
func TestTerraformContainerCloudDNS2350(t *testing.T) {
	h := New(t)
	c, _ := gkeClients(t, h) // skips without CLOUDBURROW_TEST_GKE
	svc := dnsClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	t.Cleanup(cancel)
	m := newTFModule(t)
	sfx := dnsSuffix()
	name := "tfdns-" + sfx
	domain := "tf" + sfx + ".gke.example"
	const zone = "us-central1-a"
	clusterName := "projects/" + m.project + "/locations/" + zone + "/clusters/" + name
	t.Cleanup(func() {
		if _, err := c.GetCluster(ctx, &containerpb.GetClusterRequest{Name: clusterName}); err == nil {
			if op, err := c.DeleteCluster(ctx, &containerpb.DeleteClusterRequest{Name: clusterName}); err == nil {
				gkeWait(t, c, m.project, zone, op)
			}
		}
	})
	m.write(`
resource "google_container_cluster" "c" {
  project             = "` + m.project + `"
  name                = "` + name + `"
  location            = "` + zone + `"
  initial_node_count  = 1
  deletion_protection = false
  master_auth {
    client_certificate_config {
      issue_client_certificate = true
    }
  }
  dns_config {
    cluster_dns        = "CLOUD_DNS"
    cluster_dns_scope  = "VPC_SCOPE"
    cluster_dns_domain = "` + domain + `"
  }
}
`)
	m.must("init", "-input=false", "-no-color")
	m.apply()
	got, err := c.GetCluster(ctx, &containerpb.GetClusterRequest{Name: clusterName})
	if err != nil {
		t.Fatal(err)
	}
	if dc := got.GetNetworkConfig().GetDnsConfig(); dc.GetClusterDnsScope() != containerpb.DNSConfig_VPC_SCOPE || dc.GetClusterDnsDomain() != domain {
		t.Fatalf("dnsConfig Terraform made: %v", dc)
	}
	var zn string
	if !dnsEventually(90*time.Second, func() bool { zn = gkeDNSZone(svc, m.project, name, "-dns"); return zn != "" }) {
		t.Fatal("no Cloud DNS for GKE zone")
	}
	// The cluster's own default Service, kubernetes.default.
	if !dnsEventually(60*time.Second, func() bool {
		return len(gkeDNSRecords(svc, m.project, zn)["kubernetes.default.svc."+domain+"./A"]) == 1
	}) {
		t.Errorf("no kubernetes.default.svc.%s. A record: %v", domain, gkeDNSRecords(svc, m.project, zn))
	}
	gkePlanClean(t, m)
	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	if !dnsEventually(60*time.Second, func() bool { return gkeDNSZone(svc, m.project, name, "-dns") == "" }) {
		t.Errorf("zone %s survived destroy", zn)
	}
}

// TestCloudDNSRecordSetsFilter2350 is resourceRecordSets.list's filter
// through the official Go client: a name exact or by has_suffix, with or
// without a type; with name, or without a name, 400.
// covers: dns.resourceRecordSets.list
func TestCloudDNSRecordSetsFilter2350(t *testing.T) {
	h := New(t)
	svc := dnsClient(t, h)
	p := h.Project()
	sfx := dnsSuffix()
	zn, dn := "ct-filter-"+sfx, "filter"+sfx+".example.com."
	if _, err := svc.ManagedZones.Create(p, &dnsv1.ManagedZone{Name: zn, DnsName: dn, Description: ""}).Do(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dnsDeleteZone(svc, p, zn) })
	if _, err := svc.Changes.Create(p, zn, &dnsv1.Change{Additions: []*dnsv1.ResourceRecordSet{
		{Name: "www." + dn, Type: "A", Ttl: 300, Rrdatas: []string{"192.0.2.1"}},
		{Name: "www." + dn, Type: "TXT", Ttl: 300, Rrdatas: []string{`"w"`}},
		{Name: "a.sub." + dn, Type: "A", Ttl: 300, Rrdatas: []string{"192.0.2.2"}},
	}}).Do(); err != nil {
		t.Fatal(err)
	}
	names := func(f string) string {
		t.Helper()
		out, err := svc.ResourceRecordSets.List(p, zn).Filter(f).Do()
		if err != nil {
			t.Fatalf("filter %s: %v", f, err)
		}
		var got []string
		for _, r := range out.Rrsets {
			got = append(got, r.Name+"/"+r.Type)
		}
		return strings.Join(got, " ")
	}
	for f, want := range map[string]string{
		"`name`=\"www." + dn + "\"":                              "www." + dn + "/A www." + dn + "/TXT",
		"`name`=\"www." + dn + "\" AND type=\"A\"":               "www." + dn + "/A",
		"`name`=`has_suffix`(\"sub." + dn + "\")":                "a.sub." + dn + "/A",
		"`name`=`has_suffix`(\"" + dn + "\") AND type=\"A\"":     "a.sub." + dn + "/A www." + dn + "/A",
		"`name`=`has_suffix`(\"" + dn + "\") AND type=\"CNAME\"": "",
	} {
		if got := names(f); got != want {
			t.Errorf("filter %s: %q; want %q", f, got, want)
		}
	}
	if _, err := svc.ResourceRecordSets.List(p, zn).Filter(`type="A"`).Do(); err == nil || !strings.Contains(err.Error(), "400") {
		t.Errorf("a filter without a name: %v; want 400", err)
	}
	if _, err := svc.ResourceRecordSets.List(p, zn).Name("www." + dn).Filter(`name="www.` + dn + `"`).Do(); err == nil || !strings.Contains(err.Error(), "400") {
		t.Errorf("filter with name: %v; want 400", err)
	}
}
