//go:build compat

package compat

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/protobuf/proto"
)

// TestGKEControlPlaneToNodesUnderTheFirewall2563 (#2563): with the
// official Go clients, a private cluster whose control plane is reached
// over VPC Network Peering (a control plane /28) opens its connections to
// its nodes from that range, so the network's firewall decides them as
// Google documents (kubernetes-engine/docs/concepts/firewall-rules and
// how-to/latest/network-isolation, "Adding firewall rules for specific
// use cases", read 2026-12-13):
//   - GKE's -master rule (the /28, tcp 443 and 10250) lets kubectl exec
//     and logs reach the kubelet;
//   - an admission webhook served on the pod's 8443 fails ("failed
//     calling webhook") until a rule allows tcp 8443 from the /28;
//   - a deny of the /28 above them (priority 900) makes kubectl exec,
//     kubectl logs and the webhook (once the API server's open
//     connections, which a stateful firewall keeps, have closed) fail, and
//     deleting it restores all three.
func TestGKEControlPlaneToNodesUnderTheFirewall2563(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvCompute)
	cg, _ := gkeClients(t, h)
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl is required")
	}
	const zone, region, nodeCIDR, master = "us-central1-a", "us-central1", "10.71.0.0/24", "172.16.25.0/28"
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	t.Cleanup(cancel)
	p := h.Project()
	sfx := time.Now().UnixNano() % 1e6
	netName, subName, cname := fmt.Sprintf("cpk-net-%d", sfx), fmt.Sprintf("cpk-nodes-%d", sfx), fmt.Sprintf("cpk-%d", sfx)
	netRel := "projects/" + p + "/global/networks/" + netName
	opts := computeOpts(t, h)
	nets, _ := computeapi.NewNetworksRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = nets.Close() })
	subs, _ := computeapi.NewSubnetworksRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = subs.Close() })
	fws, _ := computeapi.NewFirewallsRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = fws.Close() })
	wait := func(what string) func(*computeapi.Operation, error) {
		return func(op *computeapi.Operation, err error) {
			t.Helper()
			if err == nil {
				err = op.Wait(ctx)
			}
			if err != nil {
				t.Fatalf("%s: %v", what, err)
			}
		}
	}
	wait("the network")(nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: p, NetworkResource: &computepb.Network{
		Name: proto.String(netName), AutoCreateSubnetworks: proto.Bool(false)}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return nets.Delete(c, &computepb.DeleteNetworkRequest{Project: p, Network: netName})
	})
	wait("the subnetwork")(subs.Insert(ctx, &computepb.InsertSubnetworkRequest{Project: p, Region: region, SubnetworkResource: &computepb.Subnetwork{
		Name: proto.String(subName), IpCidrRange: proto.String(nodeCIDR), Network: proto.String(netRel)}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return subs.Delete(c, &computepb.DeleteSubnetworkRequest{Project: p, Region: region, Subnetwork: subName})
	})

	czone := "projects/" + p + "/locations/" + zone
	full := czone + "/clusters/" + cname
	t.Cleanup(func() {
		if op, err := cg.DeleteCluster(context.Background(), &containerpb.DeleteClusterRequest{Name: full}); err == nil {
			gkeWait(t, cg, p, zone, op)
		}
	})
	// Cloud Monitoring is off (monitoringService none): GKE's system
	// metrics are read every 60 s from each kubelet through the API server
	// (/api/v1/nodes/<node>/proxy/stats/summary), over the same pooled
	// connection to the kubelet as kubectl logs, which they would keep from
	// ever being idle for the 90 s that closes it. Under the deny below,
	// logs then kept working on that connection for as long as the test
	// polled (main run 49154379545, gke 9/35), as the stateful firewall
	// lets an established connection be.
	op, err := cg.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: czone, Cluster: &containerpb.Cluster{Name: cname, InitialNodeCount: 1,
		Network: netName, Subnetwork: subName, MonitoringService: "none",
		PrivateClusterConfig: &containerpb.PrivateClusterConfig{EnablePrivateNodes: true, MasterIpv4CidrBlock: master},
		MasterAuth:           &containerpb.MasterAuth{ClientCertificateConfig: &containerpb.ClientCertificateConfig{IssueClientCertificate: true}}}})
	if err != nil {
		t.Fatalf("CreateCluster: %v", err)
	}
	gkeWait(t, cg, p, zone, op)
	cluster, err := cg.GetCluster(ctx, &containerpb.GetClusterRequest{Name: full})
	if err != nil {
		t.Fatal(err)
	}
	if pe := cluster.GetPrivateClusterConfig().GetPrivateEndpoint(); !strings.HasPrefix(pe, "172.16.25.") {
		t.Fatalf("privateClusterConfig %v", cluster.GetPrivateClusterConfig())
	}
	kc := gkeKubeconfig(t, cluster)
	prefix := "gke-" + cname + "-" + cluster.GetId()[:8]
	nodeTag := prefix + "-node"

	// GKE's -master rule: the /28 to the nodes, tcp 443 and 10250.
	mr, err := fws.Get(ctx, &computepb.GetFirewallRequest{Project: p, Firewall: prefix + "-master"})
	if err != nil {
		t.Fatalf("GKE's -master rule: %v", err)
	}
	if fmt.Sprint(mr.GetSourceRanges()) != "["+master+"]" || len(mr.GetAllowed()) != 1 || fmt.Sprint(mr.GetAllowed()[0].GetPorts()) != "[443 10250]" ||
		fmt.Sprint(mr.GetTargetTags()) != "["+nodeTag+"]" {
		t.Fatalf("GKE's -master rule: %v", mr)
	}
	addRule := func(f *computepb.Firewall) {
		t.Helper()
		f.Network = proto.String(netRel)
		f.TargetTags = []string{nodeTag}
		f.SourceRanges = []string{master}
		wait("the rule " + f.GetName())(fws.Insert(ctx, &computepb.InsertFirewallRequest{Project: p, FirewallResource: f}))
		name := f.GetName()
		later(t, func(c context.Context) (*computeapi.Operation, error) {
			return fws.Delete(c, &computepb.DeleteFirewallRequest{Project: p, Firewall: name})
		})
	}

	// The webhook's pod, Service and serving certificate.
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(sfx + 1), Subject: pkix.Name{CommonName: "wh2563.default.svc"},
		DNSNames: []string{"wh2563.default.svc"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kder, _ := x509.MarshalECPrivateKey(key)
	crt := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	kpem := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kder})
	b64 := base64.StdEncoding.EncodeToString
	if out, err := kubectlRun(kc, fmt.Sprintf(`apiVersion: v1
kind: Secret
metadata: {name: wh2563-tls}
type: kubernetes.io/tls
data: {tls.crt: %s, tls.key: %s}
---
apiVersion: v1
kind: Service
metadata: {name: wh2563}
spec:
  selector: {app: wh2563}
  ports: [{port: 443, targetPort: 8443}]
---
apiVersion: v1
kind: Pod
metadata: {name: wh2563, labels: {app: wh2563}}
spec:
  terminationGracePeriodSeconds: 1
  volumes: [{name: tls, secret: {secretName: wh2563-tls}}]
  containers:
  - name: c
    image: "busybox:1.36"
    command: ["sh", "-c", "echo waiting for the webhook; while [ ! -x /tmp/wh ]; do sleep 1; done; exec /tmp/wh"]
    volumeMounts: [{name: tls, mountPath: /tls}]
`, b64(crt), b64(kpem)), time.Minute, "apply", "-f", "-"); err != nil {
		t.Fatalf("kubectl apply: %v\n%s", err, out)
	}
	waitPodRunning(t, kc, "wh2563")

	// The webhook's server, for the node's architecture, sent in by
	// kubectl exec: GKE's -master rule lets the control plane reach the
	// kubelet.
	arch, err := exec.Command("docker", "version", "--format", "{{.Server.Arch}}").Output()
	if err != nil {
		t.Fatalf("docker version: %v", err)
	}
	bin := filepath.Join(t.TempDir(), "wh")
	build := exec.CommandContext(ctx, "go", "build", "-trimpath", "-o", bin, "./testdata/cpwebhook")
	build.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+strings.TrimSpace(string(arch)), "CGO_ENABLED=0", "GOFLAGS=")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the webhook: %v\n%s", err, out)
	}
	data, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	if out, err := kubectlRun(kc, string(data), 3*time.Minute, "exec", "-i", "wh2563", "--", "sh", "-c",
		"cat > /tmp/wh.part && chmod +x /tmp/wh.part && mv /tmp/wh.part /tmp/wh"); err != nil {
		t.Fatalf("kubectl exec (allowed by %s-master): %v\n%s", prefix, err, out)
	}

	// The checks: exec, logs and the webhook, each within 20 s.
	execOK := func() (bool, string) {
		out, err := kubectlRun(kc, "", 30*time.Second, "--request-timeout=20s", "exec", "wh2563", "--", "echo", "exec-2563")
		return err == nil && strings.Contains(out, "exec-2563"), out
	}
	var lastLogs time.Time
	logsOK := func() (bool, string) {
		defer func() { lastLogs = time.Now() }()
		out, err := kubectlRun(kc, "", 30*time.Second, "--request-timeout=20s", "logs", "wh2563")
		return err == nil && strings.Contains(out, "cpwebhook listening"), out
	}
	n := 0
	var lastWebhook time.Time
	webhookOK := func() (bool, string) {
		defer func() { lastWebhook = time.Now() }()
		n++
		name := fmt.Sprintf("cm2563-%d", n)
		out, err := kubectlRun(kc, fmt.Sprintf("apiVersion: v1\nkind: ConfigMap\nmetadata: {name: %s, labels: {cp2563: \"on\"}}\n", name),
			30*time.Second, "--request-timeout=20s", "create", "-f", "-")
		if err == nil {
			_, _ = kubectlRun(kc, "", 30*time.Second, "delete", "configmap", name, "--wait=false")
		}
		return err == nil, out
	}
	eventually := func(what string, check func() (bool, string), want bool, also string) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Minute)
		for {
			got, out := check()
			if got == want && (want || also == "" || strings.Contains(out, also)) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: got %v, want %v: %s", what, got, want, out)
			}
			time.Sleep(3 * time.Second)
		}
	}
	eventually("kubectl logs (the -master rule)", logsOK, true, "")
	eventually("kubectl exec (the -master rule)", execOK, true, "")

	if out, err := kubectlRun(kc, fmt.Sprintf(`apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingWebhookConfiguration
metadata: {name: cp2563}
webhooks:
- name: cp2563.cloudburrow.test
  admissionReviewVersions: ["v1"]
  sideEffects: None
  failurePolicy: Fail
  timeoutSeconds: 5
  objectSelector: {matchLabels: {cp2563: "on"}}
  rules: [{apiGroups: [""], apiVersions: ["v1"], operations: ["CREATE"], resources: ["configmaps"]}]
  clientConfig:
    caBundle: %s
    service: {namespace: default, name: wh2563, port: 443, path: /validate}
`, b64(crt)), time.Minute, "apply", "-f", "-"); err != nil {
		t.Fatalf("the webhook configuration: %v\n%s", err, out)
	}
	t.Cleanup(func() { _, _ = kubectlRun(kc, "", time.Minute, "delete", "validatingwebhookconfiguration", "cp2563") })

	// The webhook's 8443 is not -master's: it fails, as Google documents,
	// until a rule allows it from the control plane's range.
	if ok, out := webhookOK(); ok || !strings.Contains(out, "failed calling webhook") {
		t.Fatalf("the webhook on 8443 with only GKE's rules: ok %v: %s", ok, out)
	}
	addRule(&computepb.Firewall{Name: proto.String(netName + "-allow-wh"), Priority: proto.Int32(1000),
		Allowed: []*computepb.Allowed{{IPProtocol: proto.String("tcp"), Ports: []string{"8443"}}}})
	eventually("the webhook with a rule allowing 8443 from the control plane", webhookOK, true, "")

	// A deny of the control plane's range above them: exec, logs and the
	// webhook fail.
	deny := netName + "-deny-cp"
	addRule(&computepb.Firewall{Name: proto.String(deny), Priority: proto.Int32(900),
		Denied: []*computepb.Denied{{IPProtocol: proto.String("tcp")}}})
	eventually("kubectl exec under the deny", execOK, false, "")
	// The firewall is stateful: a rule applies to new connections only
	// (firewall/docs/firewalls, read 2026-12-13), and the API server
	// keeps its connections to the kubelet (logs) and to the webhook open
	// while they are used (idle 90 s, Kubernetes' transport default), so
	// both are checked once those have closed: only this test uses them,
	// with the cluster's system metrics off (above).
	last := lastLogs
	if lastWebhook.After(last) {
		last = lastWebhook
	}
	if idle := 100*time.Second - time.Since(last); idle > 0 {
		t.Logf("waiting %s for the API server's idle connections to close", idle.Round(time.Second))
		time.Sleep(idle)
	}
	eventually("kubectl logs under the deny", logsOK, false, "")
	eventually("the webhook under the deny", webhookOK, false, "failed calling webhook")

	// The deny deleted: all three again.
	wait("deleting " + deny)(fws.Delete(ctx, &computepb.DeleteFirewallRequest{Project: p, Firewall: deny}))
	eventually("kubectl exec after the deny", execOK, true, "")
	eventually("kubectl logs after the deny", logsOK, true, "")
	eventually("the webhook after the deny", webhookOK, true, "")
}
