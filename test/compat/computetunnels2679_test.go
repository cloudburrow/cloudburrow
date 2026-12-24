//go:build compat

package compat

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/api/iterator"
	"google.golang.org/protobuf/proto"
)

// Compute Engine's per-VM host tunnels across the instance's stop and up,
// and a crash (#2679). A VM's SSH port (cloudburrowSshAddress, which
// gcloud compute ssh and the console's SSH button use in place of its
// unrouted natIP) and a load balancer's way to its ports are tunnels of
// the CLI's process, so none outlives a run; #2572 started the SSH tunnel
// again only for VMs whose encrypted disks it reopened. On Google a
// running VM stays reachable after a host event. As #2572's pair,
// TestComputeTunnelsRestartSetup2679 runs alone just before CI's `stop`
// and TestComputeTunnelsAcrossRestart2679 after each `up`
// (scripts/compat-shards.sh's computevms shard), through the official Go
// compute client:
//
//   - a plain VM (no encrypted disk) with an ephemeral external IP and a
//     startup script serving port 80, and a regional external forwarding
//     rule of a target instance on port 80 (protocol forwarding, an
//     external IP of its own for the VM's port);
//   - after the restart the VM is RUNNING with the same natIP, taken back
//     with no host event, and reached over SSH at its new
//     cloudburrowSshAddress, through the console's SSH action, and on
//     port 80 through the rule.
const (
	envComputeTunnelsProbe  = "CLOUDBURROW_TEST_COMPUTE_TUNNELS_PROBE"
	envComputeTunnelsExpect = "CLOUDBURROW_TEST_COMPUTE_TUNNELS_EXPECT"
	tunnelsZone             = "us-central1-a"
	tunnelsRegion           = "us-central1"
)

// computeTunnelsProbe is what the setup leaves for the probe, in the file
// envComputeTunnelsProbe names. The SSH key is the test's own.
type computeTunnelsProbe struct {
	Project string `json:"project"`
	Suffix  string `json:"suffix"`
	SSHSeed []byte `json:"sshSeed"`
	Marker  string `json:"marker"`
	NatIP   string `json:"natIP"`
	// Init is the guest's PID 1 start time (/proc/1/stat's 22nd field):
	// the same after a crash, whose guest kept running.
	Init string `json:"init"`
}

func (p computeTunnelsProbe) name(what string) string { return "tunnels-" + what + "-" + p.Suffix }

// tunnelsInitCmd prints the guest's PID 1 start time.
const tunnelsInitCmd = "awk '{print $22}' /proc/1/stat"

// tunnelsRuleAddress is a regional forwarding rule's local address
// (cloudburrowAddress, which the Go client's proto does not carry).
func tunnelsRuleAddress(t *testing.T, computeAddr, project, rule string) string {
	t.Helper()
	resp, err := instanceHTTP.Get("http://" + computeAddr + "/compute/v1/projects/" + project + "/regions/" + tunnelsRegion + "/forwardingRules/" + rule)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var raw struct {
		Addr string `json:"cloudburrowAddress"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil || !strings.HasPrefix(raw.Addr, "127.0.0.1:") {
		t.Fatalf("the forwarding rule %s's local address: %q %v (HTTP %d)", rule, raw.Addr, err, resp.StatusCode)
	}
	return raw.Addr
}

// tunnelsWeb waits for the VM's port 80, through the forwarding rule, to
// answer lbWebScript's "VM-<hostname>".
func tunnelsWeb(t *testing.T, computeAddr, project, rule, vm string, d time.Duration) {
	t.Helper()
	addr := tunnelsRuleAddress(t, computeAddr, project, rule)
	c := &http.Client{Timeout: 10 * time.Second}
	var last string
	deadline := time.Now().Add(d)
	for {
		resp, err := c.Get("http://" + addr + "/")
		if err == nil {
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK && string(b) == "VM-"+vm {
				return
			}
			last = fmt.Sprintf("HTTP %d %.200q", resp.StatusCode, b)
		} else {
			last = err.Error()
		}
		if time.Now().After(deadline) {
			t.Fatalf("port 80 of %s through the forwarding rule %s (%s): %s", vm, rule, addr, last)
		}
		time.Sleep(2 * time.Second)
	}
}

// tunnelsNatIP is the instance's first access config's natIP.
func tunnelsNatIP(vm *computepb.Instance) string {
	for _, nic := range vm.GetNetworkInterfaces() {
		for _, ac := range nic.GetAccessConfigs() {
			return ac.GetNatIP()
		}
	}
	return ""
}

// TestComputeTunnelsRestartSetup2679 leaves a plain VM running, its boot
// disk written from the guest, its port 80 served through a forwarding
// rule.
func TestComputeTunnelsRestartSetup2679(t *testing.T) {
	path := os.Getenv(envComputeTunnelsProbe)
	if path == "" {
		t.Skipf("%s is not set: CI runs this alone, just before stop", envComputeTunnelsProbe)
	}
	h := New(t)
	computeAddr := h.Endpoint(EnvCompute)
	opts := computeOpts(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	seed := make([]byte, ed25519.SeedSize)
	if _, err := rand.Read(seed); err != nil {
		t.Fatal(err)
	}
	p := computeTunnelsProbe{Project: h.Project(), Suffix: fmt.Sprint(time.Now().UnixNano() % 1e6), SSHSeed: seed}
	p.Marker = "tunnels-" + p.Suffix
	insts, err := computeapi.NewInstancesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	fws, err := computeapi.NewFirewallsRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	tis, err := computeapi.NewTargetInstancesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	frs, err := computeapi.NewForwardingRulesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	do := func(what string, op *computeapi.Operation, err error) {
		t.Helper()
		if err == nil {
			err = op.Wait(ctx)
		}
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	sh := newVMShellWithKey(t, computeAddr, p.Project, ed25519.NewKeyFromSeed(seed))
	vm := p.name("vm")
	op, err := insts.Insert(ctx, &computepb.InsertInstanceRequest{Project: p.Project, Zone: tunnelsZone, InstanceResource: &computepb.Instance{
		Name: proto.String(vm), MachineType: proto.String("zones/" + tunnelsZone + "/machineTypes/e2-small"),
		Disks: []*computepb.AttachedDisk{{Boot: proto.Bool(true), AutoDelete: proto.Bool(true),
			InitializeParams: &computepb.AttachedDiskInitializeParams{SourceImage: proto.String("projects/debian-cloud/global/images/family/debian-12")}}},
		NetworkInterfaces: []*computepb.NetworkInterface{{Network: proto.String("global/networks/default"),
			AccessConfigs: []*computepb.AccessConfig{{Name: proto.String("External NAT"), Type: proto.String("ONE_TO_ONE_NAT")}}}},
		Metadata: &computepb.Metadata{Items: []*computepb.Items{{Key: proto.String("ssh-keys"), Value: proto.String(sh.keyLine)},
			{Key: proto.String("startup-script"), Value: proto.String(lbWebScript)}}},
	}})
	do("the VM", op, err)
	// The rule and its firewall rule, made while the guest boots: port 80
	// from anywhere, as protocol forwarding's setup allows it.
	op, err = fws.Insert(ctx, &computepb.InsertFirewallRequest{Project: p.Project, FirewallResource: &computepb.Firewall{Name: proto.String(p.name("web")),
		Network: proto.String("global/networks/default"), SourceRanges: []string{"0.0.0.0/0"},
		Allowed: []*computepb.Allowed{{IPProtocol: proto.String("tcp"), Ports: []string{"80"}}}}})
	do("the firewall rule", op, err)
	op, err = tis.Insert(ctx, &computepb.InsertTargetInstanceRequest{Project: p.Project, Zone: tunnelsZone, TargetInstanceResource: &computepb.TargetInstance{
		Name: proto.String(p.name("ti")), Instance: proto.String("zones/" + tunnelsZone + "/instances/" + vm)}})
	do("the target instance", op, err)
	op, err = frs.Insert(ctx, &computepb.InsertForwardingRuleRequest{Project: p.Project, Region: tunnelsRegion, ForwardingRuleResource: &computepb.ForwardingRule{
		Name: proto.String(p.name("rule")), Target: proto.String("zones/" + tunnelsZone + "/targetInstances/" + p.name("ti")),
		LoadBalancingScheme: proto.String("EXTERNAL"), IPProtocol: proto.String("TCP"), PortRange: proto.String("80")}})
	do("the forwarding rule", op, err)

	got, err := insts.Get(ctx, &computepb.GetInstanceRequest{Project: p.Project, Zone: tunnelsZone, Instance: vm})
	if err != nil {
		t.Fatal(err)
	}
	if p.NatIP = tunnelsNatIP(got); !strings.HasPrefix(p.NatIP, "192.0.2.") {
		t.Fatalf("the VM's natIP: %q", p.NatIP)
	}
	out, err := sh.run(tunnelsZone, vm, "echo "+p.Marker+" | sudo tee /var/tmp/tunnels-marker >/dev/null && sync && "+tunnelsInitCmd)
	if err != nil {
		t.Fatalf("write the marker: %v %s", err, out)
	}
	p.Init = strings.TrimSpace(out)
	tunnelsWeb(t, computeAddr, p.Project, p.name("rule"), vm, 3*time.Minute)
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestComputeTunnelsAcrossRestart2679: after stop and up in persistent
// mode the plain VM is RUNNING with its natIP, taken back with no host
// event, and reachable: over SSH at its cloudburrowSshAddress (its guest
// reads what it wrote to its boot disk), through the console's SSH action
// (the SSH button's commands, whose port is the one that answers), and on
// port 80 through the forwarding rule. In ephemeral mode the VM is gone.
// With CLOUDBURROW_TEST_COMPUTE_TUNNELS_EXPECT=crash, a developer's check
// that CI does not run (test/compat/README.md), the run was killed with
// kill -9 while the node kept running: the same, and its guest never
// restarted (PID 1 started when it did at the setup).
//
// covers: compute.instances.get, compute.zoneOperations.list
func TestComputeTunnelsAcrossRestart2679(t *testing.T) {
	expect := os.Getenv(envComputeTunnelsExpect)
	if expect == "" {
		t.Skipf("%s is not set: this runs only after CI restarts the instance", envComputeTunnelsExpect)
	}
	b, err := os.ReadFile(os.Getenv(envComputeTunnelsProbe))
	if err != nil {
		t.Fatalf("the probe TestComputeTunnelsRestartSetup2679 left: %v", err)
	}
	var p computeTunnelsProbe
	if err := json.Unmarshal(b, &p); err != nil {
		t.Fatal(err)
	}
	h := New(t)
	computeAddr := h.Endpoint(EnvCompute)
	opts := computeOpts(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	insts, err := computeapi.NewInstancesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	vm := p.name("vm")
	switch expect {
	case "absent":
		if _, err := insts.Get(ctx, &computepb.GetInstanceRequest{Project: p.Project, Zone: tunnelsZone, Instance: vm}); computeCode(err) != http.StatusNotFound {
			t.Errorf("ephemeral mode after stop/up: %s = %v; want 404", vm, err)
		}
		return
	case "present", "crash":
	default:
		t.Fatalf("%s must be present, absent or crash, not %q", envComputeTunnelsExpect, expect)
	}
	fws, _ := computeapi.NewFirewallsRESTClient(ctx, opts...)
	tis, _ := computeapi.NewTargetInstancesRESTClient(ctx, opts...)
	frs, _ := computeapi.NewForwardingRulesRESTClient(ctx, opts...)
	t.Cleanup(func() {
		c := context.Background()
		wait := func(op *computeapi.Operation, err error) {
			if err == nil {
				_ = op.Wait(c)
			}
		}
		wait(frs.Delete(c, &computepb.DeleteForwardingRuleRequest{Project: p.Project, Region: tunnelsRegion, ForwardingRule: p.name("rule")}))
		wait(tis.Delete(c, &computepb.DeleteTargetInstanceRequest{Project: p.Project, Zone: tunnelsZone, TargetInstance: p.name("ti")}))
		wait(fws.Delete(c, &computepb.DeleteFirewallRequest{Project: p.Project, Firewall: p.name("web")}))
		wait(insts.Delete(c, &computepb.DeleteInstanceRequest{Project: p.Project, Zone: tunnelsZone, Instance: vm}))
	})

	got, err := insts.Get(ctx, &computepb.GetInstanceRequest{Project: p.Project, Zone: tunnelsZone, Instance: vm})
	if err != nil || got.GetStatus() != "RUNNING" {
		t.Fatalf("%s after the restart: %v %v; want RUNNING", vm, got.GetStatus(), err)
	}
	if ip := tunnelsNatIP(got); ip != p.NatIP {
		t.Errorf("the natIP after the restart: %q, want %q", ip, p.NatIP)
	}

	// SSH at the address the instance names now: the tunnel a new run
	// started. Not a restart: up takes the guest back as it is.
	sh := newVMShellWithKey(t, computeAddr, p.Project, ed25519.NewKeyFromSeed(p.SSHSeed))
	out, err := sh.run(tunnelsZone, vm, "cat /var/tmp/tunnels-marker && "+tunnelsInitCmd)
	if err != nil {
		t.Fatalf("ssh to %s after the restart: %v %s", vm, err, out)
	}
	lines := strings.Fields(out)
	if len(lines) != 2 || lines[0] != p.Marker {
		t.Errorf("%s reads %q after the restart, want %s and its PID 1's start", vm, out, p.Marker)
	}
	if expect == "crash" && len(lines) == 2 && lines[1] != p.Init {
		t.Errorf("after the crash %s's guest restarted: PID 1 started at %s, at %s before", vm, lines[1], p.Init)
	}
	zops, err := computeapi.NewZoneOperationsRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	it := zops.List(ctx, &computepb.ListZoneOperationsRequest{Project: p.Project, Zone: tunnelsZone})
	for {
		op, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatalf("zoneOperations.list: %v", err)
		}
		if strings.HasSuffix(op.GetTargetLink(), "/instances/"+vm) && (op.GetOperationType() == "compute.instances.automaticRestart" || op.GetOperationType() == "compute.instances.hostError") {
			t.Errorf("%s, whose guest still ran, had a host event: %s", vm, op.GetOperationType())
		}
	}

	// Port 80 through the forwarding rule: the load balancer's tunnel to
	// the VM's port, which the startup script serves again at each boot.
	tunnelsWeb(t, computeAddr, p.Project, p.name("rule"), vm, 3*time.Minute)

	// The console's SSH button: its commands name the port that answers.
	if os.Getenv(EnvConsole) == "" {
		t.Logf("%s is not set: the console's SSH button is not checked", EnvConsole)
		return
	}
	body, _ := json.Marshal(map[string]any{"Path": []string{tunnelsZone, vm}, "Action": "ssh"})
	code, res := consoleDo(t, consoleAddr(t, h), http.MethodPost, "/api/actions/compute-instances?"+url.Values{"project": {p.Project}}.Encode(), string(body))
	m := regexp.MustCompile(`ssh -p ([0-9]+) `).FindStringSubmatch(res)
	if code != http.StatusOK || m == nil || !strings.Contains(res, "gcloud compute ssh "+vm) {
		t.Fatalf("the console's SSH on %s = %d: %.600s", vm, code, res)
	}
	addr, err := lookupVMSSHAddress(computeAddr, p.Project, tunnelsZone, vm)
	if err != nil {
		t.Fatal(err)
	}
	if _, port, _ := net.SplitHostPort(addr); port != m[1] {
		t.Errorf("the console's SSH names port %s, the instance's SSH address is %s", m[1], addr)
	}
	c, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", m[1]), 10*time.Second)
	if err != nil {
		t.Fatalf("the console's SSH port %s: %v", m[1], err)
	}
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(15 * time.Second))
	banner := make([]byte, 64)
	n, _ := c.Read(banner)
	if !strings.HasPrefix(string(banner[:n]), "SSH-2.0-") {
		t.Errorf("the console's SSH port %s answers %q, not an SSH server", m[1], banner[:n])
	}
}
