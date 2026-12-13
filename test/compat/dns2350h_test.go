//go:build compat

package compat

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"cloud.google.com/go/container/apiv1/containerpb"
	dnsv1 "google.golang.org/api/dns/v1"
	dnsv2 "google.golang.org/api/dns/v2"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
	"google.golang.org/protobuf/proto"
)

// Cloud DNS round 7 (#2350): zonal Cloud DNS (the v2 API's
// projects/P/locations/ZONE resources), Cloud DNS for GKE's cluster
// scope (its zonal zones, the pods' metadata server nameserver and search
// path, stub domains) and a LoadBalancer Service's load balancer and
// records.

// dnsV2Client is the official google.golang.org/api/dns/v2 client at the
// Compute Engine port, without credentials.
func dnsV2Client(t *testing.T, h *Harness) *dnsv2.Service {
	t.Helper()
	addr := h.Endpoint(EnvCompute)
	if addr == "" {
		t.Fatal("no Compute Engine endpoint for Cloud DNS")
	}
	svc, err := dnsv2.NewService(context.Background(), option.WithEndpoint("http://"+addr+"/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

// gkeZonalZone is cluster scope's zone of cluster in location loc
// (gke-CLUSTER-HASH-dns), "" until there is one.
func gkeZonalZone(svc *dnsv2.Service, p, loc, cluster string) *dnsv2.ManagedZone {
	list, err := svc.ManagedZones.List(p, loc).Do()
	if err != nil {
		return nil
	}
	for _, z := range list.ManagedZones {
		if strings.HasPrefix(z.Name, "gke-"+cluster+"-") && strings.HasSuffix(z.Name, "-dns") && len(z.Name) == len("gke-"+cluster+"-")+8+len("-dns") {
			return z
		}
	}
	return nil
}

// TestZonalCloudDNS2350 is zonal Cloud DNS through the official dns/v2
// client without a cluster: a zone's service lists its own zones (none
// here, and global's zone not among them), and refuses what zonal Cloud
// DNS does not support: a public zone, a network-scoped private zone, a
// zone scoped to no cluster, a server policy and a network-scoped
// response policy (zones-overview#zonal_zones); a location that is no
// zone is refused. The zones of a cluster are in
// TestGKECloudDNSClusterScope2350.
// covers: dns.managedZones.list, dns.managedZones.get
func TestZonalCloudDNS2350(t *testing.T) {
	h := New(t)
	svc := dnsV2Client(t, h)
	v1 := dnsClient(t, h)
	p := h.Project()
	sfx := dnsSuffix()
	const loc = "us-east1-b"
	name := "ct-zonal-" + sfx
	g := "ct-zglobal-" + sfx
	if _, err := v1.ManagedZones.Create(p, &dnsv1.ManagedZone{Name: g, DnsName: "g" + sfx + ".example.", Description: ""}).Do(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dnsDeleteZone(v1, p, g) })
	list, err := svc.ManagedZones.List(p, loc).Do()
	if err != nil {
		t.Fatal(err)
	}
	for _, z := range list.ManagedZones {
		if z.Name == g {
			t.Errorf("global zone %s is listed in %s", g, loc)
		}
	}
	if gl, err := svc.ManagedZones.Get(p, "global", g).Do(); err != nil || gl.Name != g {
		t.Errorf("v2's global location is v1's zones: %v %v", gl, err)
	}
	refused := func(what string, err error) {
		t.Helper()
		var ge *googleapi.Error
		if !errors.As(err, &ge) || ge.Code != http.StatusBadRequest {
			t.Errorf("%s in a zonal service: %v; want 400", what, err)
		}
	}
	_, err = svc.ManagedZones.Create(p, loc, &dnsv2.ManagedZone{Name: name + "-p", DnsName: "p" + sfx + ".example.", Description: ""}).Do()
	refused("a public zone", err)
	_, err = svc.ManagedZones.Create(p, loc, &dnsv2.ManagedZone{Name: name + "-n", DnsName: "n" + sfx + ".example.", Description: "", Visibility: "private",
		PrivateVisibilityConfig: &dnsv2.ManagedZonePrivateVisibilityConfig{Networks: []*dnsv2.ManagedZonePrivateVisibilityConfigNetwork{{NetworkUrl: "projects/" + p + "/global/networks/default"}}}}).Do()
	refused("a network-scoped zone", err)
	_, err = svc.ManagedZones.Create(p, loc, &dnsv2.ManagedZone{Name: name + "-e", DnsName: "e" + sfx + ".example.", Description: "", Visibility: "private"}).Do()
	refused("a private zone scoped to nothing", err)
	_, err = svc.Policies.Create(p, loc, &dnsv2.Policy{Name: name + "-pol", Description: ""}).Do()
	refused("a server policy", err)
	_, err = svc.ResponsePolicies.Create(p, loc, &dnsv2.ResponsePolicy{ResponsePolicyName: name + "-rp",
		Networks: []*dnsv2.ResponsePolicyNetwork{{NetworkUrl: "projects/" + p + "/global/networks/default"}}}).Do()
	refused("a network-scoped response policy", err)
	_, err = svc.ManagedZones.List(p, "us-east1").Do()
	refused("a region as a location", err)
}

// TestGKECloudDNSClusterScope2350 is Cloud DNS for GKE's cluster scope
// through the official Go clients, kubectl (the cluster's own kubeconfig)
// and real DNS queries from the cluster's pods and a VM:
//   - a Standard cluster made with CLOUD_DNS and CLUSTER_SCOPE has a
//     zonal zone gke-CLUSTER-HASH-dns of cluster.local bound to it in each
//     zone of its region, with its Services' records (dns/v2);
//   - its pods' resolv.conf names the metadata server, 169.254.169.254,
//     with the Compute Engine search domains after Kubernetes' own, and
//     they resolve its Services through Cloud DNS;
//   - a stub domain of the kube-dns ConfigMap becomes a forwarding zone of
//     the cluster to its server (a DNS server on a VM), which the pods'
//     queries reach;
//   - a LoadBalancer Service at a reserved external address gets its
//     forwarding rule, target pool of the cluster's nodes and k8s-fw
//     firewall rule, its status names the address, traffic to the rule
//     reaches the Service's pods, and the pods resolve the address back to
//     the Service; deleting the Service deletes them;
//   - a zonal zone of the user's, scoped to the cluster in its zone, is
//     resolved by the pods, and listed in that zone alone;
//   - a VM of the network does not resolve the cluster's names;
//   - deleting the cluster deletes its zonal zones.
//
// covers: dns.managedZones.list, dns.managedZones.create, dns.resourceRecordSets.create, dns.resourceRecordSets.list, compute.forwardingRules.get, compute.firewalls.get
func TestGKECloudDNSClusterScope2350(t *testing.T) {
	h := New(t)
	g, _ := gkeClients(t, h) // skips without CLOUDBURROW_TEST_GKE
	svc := dnsV2Client(t, h)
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
	const zone, region, cluster = "us-central1-c", "us-central1", "dns-2350r7"
	parent := "projects/" + p + "/locations/" + zone
	name := parent + "/clusters/" + cluster
	dnsd := buildDNSD(ctx, t)

	t.Cleanup(func() {
		if op, err := g.DeleteCluster(context.Background(), &containerpb.DeleteClusterRequest{Name: name}); err == nil {
			gkeWait(t, g, p, zone, op)
		}
	})
	op, err := g.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: parent, Cluster: &containerpb.Cluster{
		Name: cluster, MaintenancePolicy: gkeNoAutoUpgrade(),
		MasterAuth: &containerpb.MasterAuth{ClientCertificateConfig: &containerpb.ClientCertificateConfig{IssueClientCertificate: true}},
		// Without NodeLocal DNSCache, on by default from
		// 1.34.1-gke.3720000 (#2880): this test is the cache-less path.
		AddonsConfig: &containerpb.AddonsConfig{DnsCacheConfig: &containerpb.DnsCacheConfig{Enabled: false}},
		NodePools:    []*containerpb.NodePool{{Name: "default-pool", InitialNodeCount: 1}},
		NetworkConfig: &containerpb.NetworkConfig{DnsConfig: &containerpb.DNSConfig{ClusterDns: containerpb.DNSConfig_CLOUD_DNS,
			ClusterDnsScope: containerpb.DNSConfig_CLUSTER_SCOPE}}}})
	if err != nil {
		t.Fatal(err)
	}
	gkeWait(t, g, p, zone, op)
	c, err := g.GetCluster(ctx, &containerpb.GetClusterRequest{Name: name})
	if err != nil {
		t.Fatal(err)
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
	proxy := func(path string) string {
		out, err := exec.Command("kubectl", "--kubeconfig", kc, "get", "--raw", "/api/v1/namespaces/upgrade/services/probe:80/proxy"+path).CombinedOutput()
		if err != nil {
			return "kubectl: " + err.Error() + ": " + string(out)
		}
		return string(out)
	}
	lookup := func(q url.Values) string {
		var v struct {
			Addrs []string `json:"addrs"`
			Error string   `json:"error"`
		}
		out := proxy("/lookup?" + q.Encode())
		if err := json.Unmarshal([]byte(out), &v); err != nil {
			return out
		}
		if v.Error != "" {
			return "error: " + v.Error
		}
		return strings.Join(sortedCopy(v.Addrs), " ")
	}

	// The zonal zones and their records.
	var mz *dnsv2.ManagedZone
	if !dnsEventually(90*time.Second, func() bool { mz = gkeZonalZone(svc, p, zone, cluster); return mz != nil }) {
		t.Fatalf("no gke-%s-HASH-dns zone in %s", cluster, zone)
	}
	if mz.DnsName != "cluster.local." || mz.Visibility != "private" || mz.PrivateVisibilityConfig == nil ||
		len(mz.PrivateVisibilityConfig.GkeClusters) != 1 || !strings.HasSuffix(mz.PrivateVisibilityConfig.GkeClusters[0].GkeClusterName, name) {
		t.Fatalf("the zonal zone: %+v", mz)
	}
	if gkeZonalZone(svc, p, "us-central1-a", cluster) == nil {
		t.Errorf("no zone of the cluster in us-central1-a, another zone of its region")
	}
	if l, err := svc.ManagedZones.List(p, "global").Do(); err == nil {
		for _, z := range l.ManagedZones {
			if strings.HasPrefix(z.Name, "gke-"+cluster+"-") && strings.HasSuffix(z.Name, "-dns") {
				t.Errorf("cluster scope's zone %s is global", z.Name)
			}
		}
	}
	svcName, hName := "probe.upgrade.svc.cluster.local.", "probe-h.upgrade.svc.cluster.local."
	recs := map[string][]string{}
	if !dnsEventually(90*time.Second, func() bool {
		list, err := svc.ResourceRecordSets.List(p, zone, mz.Name).Do()
		if err != nil {
			return false
		}
		recs = map[string][]string{}
		for _, r := range list.Rrsets {
			recs[r.Name+"/"+r.Type] = r.Rrdatas
		}
		return len(recs[hName+"/A"]) == 2 && len(recs[svcName+"/A"]) == 1
	}) {
		t.Fatalf("the zonal zone's records: %v", recs)
	}
	if recs[svcName+"/A"][0] != clusterIP {
		t.Errorf("%s A = %v; want %s", svcName, recs[svcName+"/A"], clusterIP)
	}

	// The pods' resolver: the metadata server and GKE's search path, the
	// cluster's domains then c.PROJECT.internal google.internal (#2851,
	// kubernetes-engine/docs/concepts/kube-dns; no zonal domain).
	rc := proxy("/resolvconf")
	if !strings.Contains(rc, "nameserver 169.254.169.254") ||
		!strings.Contains(rc, "search upgrade.svc.cluster.local svc.cluster.local cluster.local c."+p+".internal google.internal\n") {
		t.Errorf("a pod's resolv.conf:\n%s", rc)
	}
	if !dnsEventually(90*time.Second, func() bool { return lookup(url.Values{"name": {hName}}) == strings.Join(sortedCopy(podIPs), " ") }) {
		t.Errorf("a pod resolves %s to %q; want %v", hName, lookup(url.Values{"name": {hName}}), podIPs)
	}
	if got := lookup(url.Values{"name": {"probe"}}); got != clusterIP {
		t.Errorf("a pod resolves probe (its search path) to %q; want %s", got, clusterIP)
	}
	if got := lookup(url.Values{"name": {"metadata.google.internal"}}); got != "169.254.169.254" {
		t.Errorf("a pod resolves metadata.google.internal to %q", got)
	}

	// A zonal zone of the user's, scoped to the cluster in its zone, and
	// a record of it the pods resolve.
	uz, udomain := "ct-r7zonal-"+sfx, "zonal"+sfx+".example."
	if _, err := svc.ManagedZones.Create(p, zone, &dnsv2.ManagedZone{Name: uz, DnsName: udomain, Description: "", Visibility: "private",
		PrivateVisibilityConfig: &dnsv2.ManagedZonePrivateVisibilityConfig{GkeClusters: []*dnsv2.ManagedZonePrivateVisibilityConfigGKECluster{{GkeClusterName: name}}}}).Do(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = svc.ResourceRecordSets.Delete(p, zone, uz, "db."+udomain, "A").Do()
		_ = svc.ManagedZones.Delete(p, zone, uz).Do()
	})
	if _, err := svc.ResourceRecordSets.Create(p, zone, uz, &dnsv2.ResourceRecordSet{Name: "db." + udomain, Type: "A", Ttl: 5, Rrdatas: []string{"10.77.0.9"}}).Do(); err != nil {
		t.Fatal(err)
	}
	if !dnsEventually(60*time.Second, func() bool { return lookup(url.Values{"name": {"db." + udomain}}) == "10.77.0.9" }) {
		t.Errorf("a pod resolves db.%s to %q; want 10.77.0.9", udomain, lookup(url.Values{"name": {"db." + udomain}}))
	}
	if l, err := svc.ManagedZones.List(p, "us-central1-a").Do(); err == nil {
		for _, z := range l.ManagedZones {
			if z.Name == uz {
				t.Errorf("the zonal zone %s is listed in us-central1-a", uz)
			}
		}
	}

	// A VM of the network: a DNS server for the stub domain, and the
	// cluster's names are not its.
	vms := newVPCVMs(ctx, t, h, zone)
	vm := "dns-r7vm-" + sfx
	ips := vms.make(map[string]*computepb.NetworkInterface{vm: {Network: proto.String("global/networks/default")}})
	vms.push(vm, dnsd, "/tmp/dnsd", "sudo systemd-run --unit=dnsd /tmp/dnsd -ip 10.99.0.7")
	fws, err := computeapi.NewFirewallsRESTClient(ctx, computeOpts(t, h)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { fws.Close() })
	fw := "ct-r7dnsfw-" + sfx
	if op, err := fws.Insert(ctx, &computepb.InsertFirewallRequest{Project: p, FirewallResource: &computepb.Firewall{Name: proto.String(fw),
		Network: proto.String("global/networks/default"), SourceRanges: []string{"35.199.192.0/19"},
		Allowed: []*computepb.Allowed{{IPProtocol: proto.String("tcp"), Ports: []string{"53"}}, {IPProtocol: proto.String("udp"), Ports: []string{"53"}}}}}); err != nil {
		t.Fatal(err)
	} else if err := op.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if op, err := fws.Delete(context.Background(), &computepb.DeleteFirewallRequest{Project: p, Firewall: fw}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	if out := strings.TrimSpace(vms.run(vm, "getent hosts "+strings.TrimSuffix(svcName, ".")+" || echo none")); out != "none" {
		t.Errorf("a VM resolves the cluster's %s: %q", svcName, out)
	}

	// A stub domain of the kube-dns ConfigMap.
	stub := "corp" + sfx + ".example"
	stubs, _ := json.Marshal(map[string][]string{stub: {ips[vm]}})
	gkeKubectl(t, kc, `apiVersion: v1
kind: ConfigMap
metadata: {name: kube-dns, namespace: kube-system}
data:
  stubDomains: '`+string(stubs)+`'
`, "apply", "-f", "-")
	if !dnsEventually(90*time.Second, func() bool { return lookup(url.Values{"name": {"host." + stub}}) == "10.99.0.7" }) {
		t.Errorf("a pod resolves host.%s to %q; want the stub domain's server's 10.99.0.7", stub, lookup(url.Values{"name": {"host." + stub}}))
	}
	v1 := dnsClient(t, h)
	fz := ""
	if l, err := v1.ManagedZones.List(p).Do(); err == nil {
		for _, z := range l.ManagedZones {
			if z.DnsName == stub+"." && strings.HasPrefix(z.Name, "gke-"+cluster+"-") && z.ForwardingConfig != nil &&
				len(z.ForwardingConfig.TargetNameServers) == 1 && z.ForwardingConfig.TargetNameServers[0].Ipv4Address == ips[vm] {
				fz = z.Name
			}
		}
	}
	if fz == "" {
		t.Errorf("no forwarding zone of stub domain %s", stub)
	}

	// A LoadBalancer Service at a reserved external address.
	addrs, err := computeapi.NewAddressesRESTClient(ctx, computeOpts(t, h)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { addrs.Close() })
	an := "ct-r7lb-" + sfx
	if op, err := addrs.Insert(ctx, &computepb.InsertAddressRequest{Project: p, Region: region, AddressResource: &computepb.Address{Name: proto.String(an)}}); err != nil {
		t.Fatal(err)
	} else if err := op.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if op, err := addrs.Delete(context.Background(), &computepb.DeleteAddressRequest{Project: p, Region: region, Address: an}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	ad, err := addrs.Get(ctx, &computepb.GetAddressRequest{Project: p, Region: region, Address: an})
	if err != nil {
		t.Fatal(err)
	}
	lbIP := ad.GetAddress()
	gkeKubectl(t, kc, `apiVersion: v1
kind: Service
metadata: {name: probe-lb, namespace: upgrade}
spec:
  type: LoadBalancer
  loadBalancerIP: `+lbIP+`
  selector: {app: probe}
  ports: [{port: 80, targetPort: 8080}]
`, "apply", "-f", "-")
	ingress := ""
	if !dnsEventually(120*time.Second, func() bool {
		ingress = gkeKubectl(t, kc, "", "-n", "upgrade", "get", "service", "probe-lb", "-o", "jsonpath={.status.loadBalancer.ingress[0].ip}")
		return ingress == lbIP
	}) {
		t.Fatalf("the LoadBalancer Service's ingress = %q; want %s", ingress, lbIP)
	}
	uid := gkeKubectl(t, kc, "", "-n", "upgrade", "get", "service", "probe-lb", "-o", "jsonpath={.metadata.uid}")
	lb := "a" + strings.ReplaceAll(uid, "-", "")
	if len(lb) > 32 {
		lb = lb[:32]
	}
	rules, err := computeapi.NewForwardingRulesRESTClient(ctx, computeOpts(t, h)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rules.Close() })
	rule, err := rules.Get(ctx, &computepb.GetForwardingRuleRequest{Project: p, Region: region, ForwardingRule: lb})
	if err != nil || rule.GetIPAddress() != lbIP || !strings.HasSuffix(rule.GetTarget(), "/targetPools/"+lb) || rule.GetLoadBalancingScheme() != "EXTERNAL" {
		t.Fatalf("the Service's forwarding rule: %v %v", rule, err)
	}
	pools, err := computeapi.NewTargetPoolsRESTClient(ctx, computeOpts(t, h)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pools.Close() })
	pool, err := pools.Get(ctx, &computepb.GetTargetPoolRequest{Project: p, Region: region, TargetPool: lb})
	if err != nil || len(pool.GetInstances()) != 1 || !strings.Contains(pool.GetInstances()[0], "/zones/"+zone+"/instances/") {
		t.Fatalf("the Service's target pool: %v %v", pool, err)
	}
	// Its instance is the cluster's node (#2365: a node is an instance of
	// its network, tagged with the cluster's node tag).
	insts, err := computeapi.NewInstancesRESTClient(ctx, computeOpts(t, h)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { insts.Close() })
	parts := strings.Split(pool.GetInstances()[0], "/")
	ni, err := insts.Get(ctx, &computepb.GetInstanceRequest{Project: p, Zone: zone, Instance: parts[len(parts)-1]})
	if err != nil || !strings.Contains(strings.Join(ni.GetTags().GetItems(), ","), "gke-"+cluster+"-") {
		t.Fatalf("the target pool's instance: %v %v", ni.GetTags(), err)
	}
	if f, err := fws.Get(ctx, &computepb.GetFirewallRequest{Project: p, Firewall: "k8s-fw-" + lb}); err != nil ||
		len(f.GetAllowed()) != 1 || strings.Join(f.GetAllowed()[0].GetPorts(), ",") != "80" {
		t.Fatalf("the Service's firewall rule: %v %v", f, err)
	}
	// Traffic to the rule's listener (cloudburrowAddress, which the
	// client's proto does not carry) reaches the Service's pods.
	resp, err := http.Get("http://" + h.Endpoint(EnvCompute) + "/compute/v1/projects/" + p + "/regions/" + region + "/forwardingRules/" + lb)
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&raw)
	resp.Body.Close()
	listener, _ := raw["cloudburrowAddress"].(string)
	if listener == "" {
		t.Fatalf("the rule's listener: %v", raw)
	}
	served := 0
	if !dnsEventually(120*time.Second, func() bool {
		r, err := http.Get("http://" + listener + "/events")
		if err != nil {
			return false
		}
		r.Body.Close()
		if r.StatusCode == http.StatusOK {
			served++
		}
		return served >= 3
	}) {
		t.Errorf("the load balancer did not reach the Service's pods (%d answers)", served)
	}
	// The address's PTR, from the pods.
	want := "probe-lb.upgrade.svc.cluster.local."
	if !dnsEventually(90*time.Second, func() bool { return lookup(url.Values{"addr": {lbIP}}) == want }) {
		t.Errorf("a pod resolves %s to %q; want %s", lbIP, lookup(url.Values{"addr": {lbIP}}), want)
	}
	gkeKubectl(t, kc, "", "-n", "upgrade", "delete", "service", "probe-lb")
	if !dnsEventually(90*time.Second, func() bool {
		_, rerr := rules.Get(ctx, &computepb.GetForwardingRuleRequest{Project: p, Region: region, ForwardingRule: lb})
		_, perr := pools.Get(ctx, &computepb.GetTargetPoolRequest{Project: p, Region: region, TargetPool: lb})
		_, ferr := fws.Get(ctx, &computepb.GetFirewallRequest{Project: p, Firewall: "k8s-fw-" + lb})
		return rerr != nil && perr != nil && ferr != nil
	}) {
		t.Errorf("the deleted Service's load balancer %s is still there", lb)
	}

	// Deleting the cluster deletes its zonal zones.
	op, err = g.DeleteCluster(ctx, &containerpb.DeleteClusterRequest{Name: name})
	if err != nil {
		t.Fatal(err)
	}
	gkeWait(t, g, p, zone, op)
	if !dnsEventually(60*time.Second, func() bool {
		return gkeZonalZone(svc, p, zone, cluster) == nil && gkeZonalZone(svc, p, "us-central1-a", cluster) == nil
	}) {
		t.Errorf("the deleted cluster's zonal zones are still there")
	}
	if fz != "" {
		if !dnsEventually(60*time.Second, func() bool { _, err := v1.ManagedZones.Get(p, fz).Do(); return err != nil }) {
			t.Errorf("the deleted cluster's stub domain zone %s is still there", fz)
		}
	}
}

// TestTerraformContainerCloudDNSClusterScope2350 is google_container_cluster's
// dns_config with cluster_dns_scope CLUSTER_SCOPE through `cloudburrow
// terraform`: the plan is clean after apply, the zonal service of the
// cluster's zone has its zone (dns/v2), and destroy removes both.
func TestTerraformContainerCloudDNSClusterScope2350(t *testing.T) {
	h := New(t)
	c, _ := gkeClients(t, h) // skips without CLOUDBURROW_TEST_GKE
	svc := dnsV2Client(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	t.Cleanup(cancel)
	m := newTFModule(t)
	sfx := dnsSuffix()
	name := "tfcs-" + sfx
	const zone = "us-central1-f"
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
  dns_config {
    cluster_dns       = "CLOUD_DNS"
    cluster_dns_scope = "CLUSTER_SCOPE"
  }
}
`)
	m.must("init", "-input=false", "-no-color")
	m.apply()
	var mz *dnsv2.ManagedZone
	if !dnsEventually(90*time.Second, func() bool { mz = gkeZonalZone(svc, m.project, zone, name); return mz != nil }) {
		t.Fatal("no cluster scope zone in " + zone)
	}
	if !dnsEventually(60*time.Second, func() bool {
		l, err := svc.ResourceRecordSets.List(m.project, zone, mz.Name).Name("kubernetes.default.svc.cluster.local.").Do()
		return err == nil && len(l.Rrsets) == 1
	}) {
		t.Errorf("no kubernetes.default.svc.cluster.local. record in %s", mz.Name)
	}
	gkePlanClean(t, m)
	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	if !dnsEventually(60*time.Second, func() bool { return gkeZonalZone(svc, m.project, zone, name) == nil }) {
		t.Errorf("zone %s survived destroy", mz.Name)
	}
}
