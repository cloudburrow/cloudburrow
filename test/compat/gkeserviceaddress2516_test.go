//go:build compat

package compat

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	pb "cloud.google.com/go/cloudquotas/apiv1/cloudquotaspb"
	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// TestGKEServiceStaticIPAndTier2516 (#2516, #2517): on a cluster made with
// the Go container client, Services made with kubectl, their rules and
// addresses read with the Go compute client and their Events with
// kubectl:
//   - the static IP name annotation networking.gke.io/load-balancer-ip-addresses
//     (kubernetes-engine/docs/concepts/service-load-balancer-parameters,
//     read 2026-12-03) of a backend service based external Service names
//     the user's address, which is its rule's and stays reserved; with
//     spec.loadBalancerIP as well, the L4 controller records MixedStaticIP
//     (ingress-gce's IPv4ToUse);
//   - a name that is no address name is the warning of
//     ErrInvalidStaticIPName;
//   - a target pool Service with cloud.google.com/network-tier: Standard
//     gets a STANDARD rule, and the static IP cloud-provider's
//     ensureStaticIP reserves under the load balancer's name is released
//     once the rule holds it;
//   - a target pool Service's loadBalancerIP that is no static address
//     is the service controller's "neither static nor assigned" warning,
//     retried with its backoff; an update during the backoff (the
//     loadBalancerIP removed) is synced at once (#2511's enqueue, #2517);
//   - the internal forwarding rules quota is per network: its QuotaInfo
//     has the network_id dimension, and a preference for the cluster's
//     network below its internal rules is QUOTA_DECREASE_BELOW_USAGE.
//
// covers: compute.addresses.insert, compute.addresses.get, google.api.cloudquotas.v1.CloudQuotas/GetQuotaInfo, google.api.cloudquotas.v1.CloudQuotas/CreateQuotaPreference
func TestGKEServiceStaticIPAndTier2516(t *testing.T) {
	h := New(t)
	opts := computeOpts(t, h) // skips without Compute Engine
	cg, _ := gkeClients(t, h)
	// Cloud Quotas, on Resource Manager's port, as the gke shard's
	// LOGGING_RESOURCEMANAGER (main CI 47605371460: under RESOURCEMANAGER
	// alone, which the gke shard does not export, it ran in no shard).
	shardEndpoint(h, envLoggingResourceManager, EnvResourceManager)
	quotas, _ := cloudQuotasClients(t, h) // skips without Cloud Quotas
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl is required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	t.Cleanup(cancel)
	const zone, region = "us-central1-c", "us-central1"
	p := h.Project()
	czone := "projects/" + p + "/locations/" + zone
	n := time.Now().UnixNano() % 1e6
	cname := fmt.Sprintf("gsi-%d", n)

	t.Cleanup(func() { gkeDeleteCluster(t, cg, p, zone, cname) })
	cop, err := cg.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: czone, Cluster: &containerpb.Cluster{Name: cname, InitialNodeCount: 1,
		MasterAuth: &containerpb.MasterAuth{ClientCertificateConfig: &containerpb.ClientCertificateConfig{IssueClientCertificate: true}}}})
	if err != nil {
		t.Fatalf("CreateCluster: %v", err)
	}
	gkeWait(t, cg, p, zone, cop)
	cluster, err := cg.GetCluster(ctx, &containerpb.GetClusterRequest{Name: czone + "/clusters/" + cname})
	if err != nil {
		t.Fatal(err)
	}
	kc := gkeKubeconfig(t, cluster)
	t.Cleanup(func() {
		_, _ = kubectlRun(kc, "", 3*time.Minute, "delete", "service", "named", "badname", "std", "stray", "ilb", "--ignore-not-found", "--wait=true")
	})
	addrs, err := computeapi.NewAddressesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { addrs.Close() })
	rules, err := computeapi.NewForwardingRulesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rules.Close() })
	networks, err := computeapi.NewNetworksRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { networks.Close() })

	// The user's address.
	addrName := fmt.Sprintf("gsi-ip-%d", n)
	op, err := addrs.Insert(ctx, &computepb.InsertAddressRequest{Project: p, Region: region, AddressResource: &computepb.Address{Name: proto.String(addrName)}})
	if err != nil {
		t.Fatalf("addresses.insert: %v", err)
	}
	if err := op.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if op, err := addrs.Delete(context.Background(), &computepb.DeleteAddressRequest{Project: p, Region: region, Address: addrName}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	ua, err := addrs.Get(ctx, &computepb.GetAddressRequest{Project: p, Region: region, Address: addrName})
	if err != nil {
		t.Fatal(err)
	}
	userIP := ua.GetAddress()

	svc := func(name string, annotations map[string]string, class, lbip string, port int) string {
		y := "apiVersion: v1\nkind: Service\nmetadata:\n  name: " + name + "\n"
		if len(annotations) > 0 {
			y += "  annotations:\n"
			for k, v := range annotations {
				y += "    " + k + ": " + strconv.Quote(v) + "\n"
			}
		}
		y += "spec:\n  type: LoadBalancer\n"
		if class != "" {
			y += "  loadBalancerClass: " + class + "\n"
		}
		if lbip != "" {
			y += "  loadBalancerIP: " + lbip + "\n"
		}
		return y + "  selector: {app: none}\n  ports:\n  - {name: t, protocol: TCP, port: " + strconv.Itoa(port) + ", targetPort: 8080}\n"
	}
	create := func(y string) {
		t.Helper()
		if out, err := kubectlRun(kc, y, time.Minute, "create", "-f", "-"); err != nil {
			t.Fatalf("kubectl create: %v\n%s", err, out)
		}
	}
	events := func(name string) string {
		out, _ := kubectlRun(kc, "", time.Minute, "get", "events", "--field-selector", "involvedObject.kind=Service,involvedObject.name="+name,
			"-o", `go-template={{range .items}}{{.type}} {{.reason}} {{.source.component}}: {{.message}} (x{{.count}}){{"\n"}}{{end}}`)
		return out
	}
	const ext = "networking.gke.io/l4-regional-external"

	// The static IP name annotation, with loadBalancerIP as well.
	create(svc("named", map[string]string{"networking.gke.io/load-balancer-ip-addresses": addrName}, ext, userIP, 80))
	create(svc("badname", map[string]string{"networking.gke.io/load-balancer-ip-addresses": "Bad_Name"}, ext, "", 81))
	const mixed = `Normal MixedStaticIP loadbalancer-controller: Found both .Spec.LoadBalancerIP and "networking.gke.io/load-balancer-ip-addresses" annotation. Consider using annotation only.`
	lb5Eventually(t, "named's MixedStaticIP and success", func() string { return events("named") }, func(s string) bool {
		return strings.Contains(s, mixed) && strings.Contains(s, "Normal SyncLoadBalancerSuccessful loadbalancer-controller")
	})
	frName, _ := kubectlRun(kc, "", time.Minute, "get", "service", "named", "-o", `jsonpath={.metadata.annotations.service\.kubernetes\.io/tcp-forwarding-rule}`)
	fr, err := rules.Get(ctx, &computepb.GetForwardingRuleRequest{Project: p, Region: region, ForwardingRule: strings.TrimSpace(frName)})
	if err != nil {
		t.Fatalf("named's rule %q: %v", frName, err)
	}
	if fr.GetIPAddress() != userIP {
		t.Errorf("named's rule address %s, want the annotation's %s", fr.GetIPAddress(), userIP)
	}
	if a, err := addrs.Get(ctx, &computepb.GetAddressRequest{Project: p, Region: region, Address: addrName}); err != nil || a.GetAddress() != userIP {
		t.Errorf("the user's address after the sync: %v, %v; want it kept", a, err)
	}
	badWarning := `Warning SyncExternalLoadBalancerFailed loadbalancer-controller: Error ensuring Resource for L4 External LoadBalancer, err: ` +
		`invalid static IP address name: "Bad_Name" in annotation networking.gke.io/load-balancer-ip-addresses: must be the name of a static address reserved in GCP.`
	lb5Eventually(t, "badname's warning", func() string { return events("badname") }, func(s string) bool { return strings.Contains(s, badWarning) })

	// The target pool load balancer in Standard tier.
	create(svc("std", map[string]string{"cloud.google.com/network-tier": "Standard"}, "", "", 82))
	gkeServiceAddress(t, kc, "std")
	uid, _ := kubectlRun(kc, "", time.Minute, "get", "service", "std", "-o", "jsonpath={.metadata.uid}")
	lb := ("a" + strings.ReplaceAll(strings.TrimSpace(uid), "-", ""))[:32]
	tfr, err := rules.Get(ctx, &computepb.GetForwardingRuleRequest{Project: p, Region: region, ForwardingRule: lb})
	if err != nil {
		t.Fatalf("std's rule %s: %v", lb, err)
	}
	if tfr.GetNetworkTier() != "STANDARD" || tfr.GetTarget() == "" {
		t.Errorf("std's rule: tier %s target %s, want a STANDARD target pool rule", tfr.GetNetworkTier(), tfr.GetTarget())
	}
	if err := lbAddressReleased(ctx, addrs, p, region, lb); computeCode(err) != 404 {
		t.Errorf("std's static IP %s after the sync: %v, want 404 (released)", lb, err)
	}

	// A loadBalancerIP that is no static address, then removed during the
	// service controller's backoff.
	const strayIP = "203.0.113.77"
	create(svc("stray", nil, "", strayIP, 83))
	strayWarning := `Warning SyncLoadBalancerFailed service-controller: Error syncing load balancer: failed to ensure load balancer: requested ip "` + strayIP + `" is neither static nor assigned to the LB (x`
	got := lb5Eventually(t, "stray's third warning", func() string { return events("stray") }, func(s string) bool {
		i := strings.Index(s, strayWarning)
		if i < 0 {
			return false
		}
		c, _ := strconv.Atoi(strings.TrimSuffix(strings.SplitN(s[i+len(strayWarning):], "\n", 2)[0], ")"))
		return c >= 3
	})
	t.Logf("stray: %s", got)
	// The backoff after the third failure is 20 s (5 s doubled): the
	// update is synced within it.
	start := time.Now()
	if out, err := kubectlRun(kc, "", time.Minute, "patch", "service", "stray", "--type=json", "-p", `[{"op":"remove","path":"/spec/loadBalancerIP"}]`); err != nil {
		t.Fatalf("kubectl patch: %v\n%s", err, out)
	}
	lb5Eventually(t, "stray ensured", func() string { return events("stray") }, func(s string) bool {
		return strings.Contains(s, "Normal EnsuredLoadBalancer service-controller")
	})
	if d := time.Since(start); d > 15*time.Second {
		t.Errorf("the update was synced %v after it, want within the 20 s backoff", d)
	}

	// The quota's network dimension and its usage.
	create(svc("ilb", map[string]string{"networking.gke.io/load-balancer-type": "Internal"}, "", "", 84))
	gkeServiceAddress(t, kc, "ilb")
	nw, err := networks.Get(ctx, &computepb.GetNetworkRequest{Project: p, Network: lastSeg2510(cluster.GetNetwork())})
	if err != nil {
		t.Fatalf("the cluster's network: %v", err)
	}
	q := quotas["grpc"]
	const quotaID = "INTERNAL-FORWARDING-RULES-PER-NETWORK-per-project"
	info, err := q.GetQuotaInfo(ctx, &pb.GetQuotaInfoRequest{Name: "projects/" + p + "/locations/global/services/compute.googleapis.com/quotaInfos/" + quotaID})
	if err != nil {
		t.Fatalf("GetQuotaInfo: %v", err)
	}
	if fmt.Sprint(info.GetDimensions()) != "[network_id]" {
		t.Errorf("the quota's dimensions %v, want [network_id]", info.GetDimensions())
	}
	_, err = q.CreateQuotaPreference(ctx, &pb.CreateQuotaPreferenceRequest{Parent: "projects/" + p + "/locations/global",
		QuotaPreferenceId: fmt.Sprintf("ifn%d", n),
		QuotaPreference: &pb.QuotaPreference{Service: "compute.googleapis.com", QuotaId: quotaID,
			Dimensions:    map[string]string{"network_id": strconv.FormatUint(nw.GetId(), 10)},
			Justification: "compat test", QuotaConfig: &pb.QuotaConfig{PreferredValue: 0}},
		IgnoreSafetyChecks: []pb.QuotaSafetyCheck{pb.QuotaSafetyCheck_QUOTA_DECREASE_PERCENTAGE_TOO_HIGH}})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "QUOTA_DECREASE_BELOW_USAGE") {
		t.Errorf("a preference of 0 for the cluster's network: %v, want FailedPrecondition QUOTA_DECREASE_BELOW_USAGE", err)
	}
}

// lbAddressReleased waits up to 30 s for a load balancer's own static
// address to be released and returns the last Get's error (404 once it is
// gone). Every later sync of the Service reserves the rule's address again
// for a moment, as cloud-provider's ensureStaticIP does, so one look can
// find it. A leaked one never goes: a sync that finds the name taken does
// not release it.
func lbAddressReleased(ctx context.Context, addrs *computeapi.AddressesClient, project, region, name string) error {
	deadline := time.Now().Add(30 * time.Second)
	for {
		_, err := addrs.Get(ctx, &computepb.GetAddressRequest{Project: project, Region: region, Address: name})
		if computeCode(err) == 404 || time.Now().After(deadline) {
			return err
		}
		time.Sleep(250 * time.Millisecond)
	}
}
