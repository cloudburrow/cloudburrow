//go:build compat

package compat

import (
	"bytes"
	"crypto/tls"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	memorystorepb "cloud.google.com/go/memorystore/apiv1/memorystorepb"
	"github.com/redis/go-redis/v9"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/cloudburrow/cloudburrow/internal/components"
)

// covers: google.cloud.memorystore.v1.Memorystore/CreateInstance, google.cloud.memorystore.v1.Memorystore/GetCertificateAuthority, google.cloud.memorystore.v1.Memorystore/UpdateInstance, google.cloud.memorystore.v1.Memorystore/DeleteInstance
//
// TestValkeyDrainedNodeTLSVerifies3138 (#3138), with cloud.google.com/go/
// memorystore/apiv1 and go-redis on the host and testdata/tlsprobe in a
// pod of the instance's cluster: with in-transit encryption
// (SERVER_AUTHENTICATION), a replaced node's addresses keep presenting a
// certificate of the instance's CA valid for them while they drain, so a
// client that verifies the certificate in full, chain and name, as
// go-redis does, still reaches the shard. A CLUSTER mode instance with one
// shard and a replica has its nodes replaced by a node type change. While
// each old node drains, once its node is gone:
//
//   - in the cluster, tlsprobe dials the old node's cluster IP, the address
//     it announced to in-cluster clients, checking the certificate against
//     that IP, and is answered CLUSTER MYID by a new node; the same dial
//     checked against a name the certificate does not hold is refused, so
//     the check is real;
//   - on the host, go-redis dials the old node's host address, and,
//     through a port-forward to the old node's Service, the Service with
//     the certificate checked against its cluster IP and its DNS name.
//
// When the drains end, each new node's certificate no longer names the
// old nodes' cluster IPs.
func TestValkeyDrainedNodeTLSVerifies3138(t *testing.T) {
	h := New(t)
	c, project := valkeyAdminClient(t, h) // skips without the admin API
	kubeconfig := strings.TrimSpace(os.Getenv(envKubeconfig))
	if kubeconfig == "" {
		t.Skipf("%s is required to run the in-cluster client", envKubeconfig)
	}
	for _, tool := range []string{"kubectl", "go"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is required to run the in-cluster client", tool)
		}
	}
	kubectlIn := func(stdin []byte, args ...string) (string, error) {
		cmd := exec.Command("kubectl", append([]string{"--kubeconfig", kubeconfig, "-n", "cloudburrow"}, args...)...)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if stdin != nil {
			cmd.Stdin = bytes.NewReader(stdin)
		}
		out, err := cmd.Output()
		if err != nil {
			return string(out), fmt.Errorf("kubectl %s: %v %s", args[0], err, stderr.String())
		}
		return string(out), nil
	}
	kubectl := func(args ...string) (string, error) { return kubectlIn(nil, args...) }

	parent := "projects/" + project + "/locations/us-central1"
	id := fmt.Sprintf("vdt-%d", time.Now().UnixNano()%1e8)
	name := parent + "/instances/" + id
	op, err := c.CreateInstance(h.Context(), &memorystorepb.CreateInstanceRequest{Parent: parent, InstanceId: id, Instance: &memorystorepb.Instance{
		ShardCount: 1, ReplicaCount: proto.Int32(1), NodeType: memorystorepb.Instance_SHARED_CORE_NANO,
		TransitEncryptionMode: memorystorepb.Instance_SERVER_AUTHENTICATION,
		PscAutoConnections:    []*memorystorepb.PscAutoConnection{{ProjectId: project, Network: "projects/" + project + "/global/networks/default"}},
	}})
	if err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}
	t.Cleanup(func() {
		if op, err := c.DeleteInstance(h.Context(), &memorystorepb.DeleteInstanceRequest{Name: name}); err == nil {
			_ = waitLRODone(h.Context(), op)
		}
	})
	inst, err := waitLRO(memorystoreWait(t), op)
	if err != nil {
		t.Fatalf("CreateInstance operation: %v", err)
	}
	if inst.GetTransitEncryptionMode() != memorystorepb.Instance_SERVER_AUTHENTICATION {
		t.Fatalf("transit_encryption_mode = %s, want SERVER_AUTHENTICATION", inst.GetTransitEncryptionMode())
	}
	ep := inst.GetDiscoveryEndpoints()[0]
	if ep.GetAddress() != "127.0.0.1" {
		t.Skipf("the instance is bound to %s: its nodes announce that address to in-cluster clients too", ep.GetAddress())
	}
	ca, err := c.GetCertificateAuthority(h.Context(), &memorystorepb.GetCertificateAuthorityRequest{Name: name + "/certificateAuthority"})
	if err != nil {
		t.Fatalf("GetCertificateAuthority: %v", err)
	}
	chains := ca.GetManagedServerCa().GetCaCerts()
	if len(chains) != 1 || len(chains[0].GetCertificates()) == 0 {
		t.Fatalf("GetCertificateAuthority = %v", ca)
	}
	caPEM := chains[0].GetCertificates()[0]
	tc := trustCA(t, []string{caPEM})
	rc := redis.NewClusterClient(&redis.ClusterOptions{Addrs: []string{net.JoinHostPort(ep.GetAddress(), strconv.Itoa(int(ep.GetPort())))}, TLSConfig: tc})
	t.Cleanup(func() { rc.Close() })
	clusterKeys(t, h, rc, "vdt", 10, true)
	before := clusterNodeIDs(h, rc)
	if len(before) != 2 {
		t.Fatalf("CLUSTER NODES before = %v", before)
	}
	oldAddrs := clusterSlotAddrs(t, h, rc)

	// hostMyID is CLUSTER MYID from addr on the host, over TLS verified in
	// full against serverName (addr's host when "").
	hostMyID := func(addr, serverName string) (string, error) {
		cfg := tc.Clone()
		cfg.ServerName = serverName
		cl := redis.NewClient(&redis.Options{Addr: addr, TLSConfig: cfg, MaxRetries: -1, DialTimeout: 5 * time.Second, ReadTimeout: 5 * time.Second, PoolSize: 1})
		defer cl.Close()
		v, err := cl.Do(h.Context(), "CLUSTER", "MYID").Text()
		return v, err
	}

	type service struct{ ip, port string }
	nodeServices := func() map[string]service {
		out, err := kubectl("get", "services", "-o", `jsonpath={range .items[*]}{.metadata.name} {.spec.clusterIP} {.spec.ports[0].port}{"\n"}{end}`)
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]service{}
		for _, l := range strings.Split(out, "\n") {
			if f := strings.Fields(l); len(f) == 3 && strings.HasPrefix(f[0], "redis-c"+id+"-") {
				m[f[0]] = service{f[1], f[2]}
			}
		}
		return m
	}
	old := nodeServices()
	if len(old) != 2 {
		t.Fatalf("the instance's node Services = %v, want 2", old)
	}

	// The in-cluster client: tlsprobe, built for the cluster's nodes, in a
	// pod that waits to be asked, with the instance's CA beside it.
	arch, err := kubectl("get", "nodes", "-o", "jsonpath={.items[0].status.nodeInfo.architecture}")
	if err != nil || strings.TrimSpace(arch) == "" {
		t.Fatalf("the cluster's node architecture: %q, %v", arch, err)
	}
	bin := filepath.Join(t.TempDir(), "tlsprobe")
	build := exec.Command("go", "build", "-trimpath", "-o", bin, "./testdata/tlsprobe")
	build.Dir = moduleRoot(t)
	build.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+strings.TrimSpace(arch), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build tlsprobe: %v\n%s", err, out)
	}
	probeBin, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	pod := "compat-vdt-client-" + strconv.FormatInt(time.Now().UnixNano()%1e8, 10)
	if _, err := kubectl("run", pod, "--image="+components.MemorystoreImage, "--image-pull-policy=IfNotPresent", "--restart=Never",
		"--command", "--", "sleep", "1200"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = kubectl("delete", "pod", pod, "--ignore-not-found", "--wait=false") })
	if _, err := kubectl("wait", "--for=condition=Ready", "pod/"+pod, "--timeout=180s"); err != nil {
		t.Fatal(err)
	}
	// putFile copies data to path in the pod. kubectl exec -i can close the
	// stream before the piped stdin reaches the container and still exit 0,
	// leaving the file empty or short (#3288, main run 50705439865): the
	// copy is checked by its size in the pod and made again when it differs.
	putFile := func(path string, data []byte, mode string) {
		t.Helper()
		got := ""
		for try := 1; try <= 3; try++ {
			if _, err := kubectlIn(data, "exec", "-i", pod, "--", "sh", "-c", "cat > "+path+" && chmod "+mode+" "+path); err != nil {
				t.Fatal(err)
			}
			out, err := kubectl("exec", pod, "--", "sh", "-c", "wc -c < "+path)
			if err != nil {
				t.Fatal(err)
			}
			if got = strings.TrimSpace(out); got == strconv.Itoa(len(data)) {
				return
			}
		}
		t.Fatalf("copying %s into pod %s: %s bytes arrived of %d, 3 times", path, pod, got, len(data))
	}
	putFile("/tmp/tlsprobe", probeBin, "755")
	putFile("/tmp/ca.pem", []byte(caPEM), "644")
	// podMyID is CLUSTER MYID from the pod, through s, verified against
	// serverName (s's cluster IP when "").
	podMyID := func(s service, serverName string) (string, error) {
		args := []string{"exec", pod, "--", "/tmp/tlsprobe", "-ca", "/tmp/ca.pem"}
		if serverName != "" {
			args = append(args, "-name", serverName)
		}
		out, err := kubectl(append(args, net.JoinHostPort(s.ip, s.port))...)
		return strings.TrimSpace(out), err
	}
	for n, s := range old {
		if myID, err := podMyID(s, ""); err != nil || !before[myID] {
			t.Fatalf("through %s's cluster IP %s:%s before the change, verified: MYID %q, %v", n, s.ip, s.port, myID, err)
		}
	}

	// forward runs a port-forward to service n, at a free port of this
	// test's range, and returns its address and a stop.
	forward := func(n string, s service) (string, func(), error) {
		for p := 22900; p < 23000; p++ {
			ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(p)))
			if err != nil {
				continue
			}
			ln.Close()
			cmd := exec.Command("kubectl", "--kubeconfig", kubeconfig, "-n", "cloudburrow", "port-forward", "--address", "127.0.0.1",
				"service/"+n, fmt.Sprintf("%d:%s", p, s.port))
			if err := cmd.Start(); err != nil {
				return "", nil, err
			}
			stop := func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }
			addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(p))
			for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
				if conn, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
					conn.Close()
					return addr, stop, nil
				}
			}
			stop()
			return "", nil, fmt.Errorf("port-forward to %s at %s never listened", n, addr)
		}
		return "", nil, fmt.Errorf("no free port in 22900-22999")
	}

	// The change, and each old Service watched until it is gone.
	uop, err := c.UpdateInstance(h.Context(), &memorystorepb.UpdateInstanceRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"node_type"}},
		Instance: &memorystorepb.Instance{Name: name, NodeType: memorystorepb.Instance_STANDARD_SMALL}})
	if err != nil {
		t.Fatalf("UpdateInstance node_type=STANDARD_SMALL: %v", err)
	}
	drainedAt, goneAt := map[string]time.Time{}, map[string]time.Time{}
	checked := map[string]bool{}
	done := false
	for deadline := time.Now().Add(10 * time.Minute); len(goneAt) < len(old) || !done; time.Sleep(2 * time.Second) {
		if time.Now().After(deadline) {
			t.Fatalf("after 10 minutes: the change done %v; old Services drained %v, gone %v", done, drainedAt, goneAt)
		}
		if !done {
			if _, err := uop.Poll(h.Context()); err != nil {
				t.Fatalf("UpdateInstance operation: %v", err)
			}
			done = uop.Done()
		}
		for n, s := range old {
			if !goneAt[n].IsZero() {
				continue
			}
			sel, err := kubectl("get", "service", n, "-o", "jsonpath={.spec.selector.app}")
			if err != nil {
				if strings.Contains(err.Error(), "NotFound") {
					goneAt[n] = time.Now()
					continue
				}
				t.Fatal(err)
			}
			if sel = strings.TrimSpace(sel); sel == n {
				continue // its node still serves
			}
			if drainedAt[n].IsZero() {
				drainedAt[n] = time.Now()
			}
			if checked[n] {
				continue
			}
			if _, err := kubectl("get", "deployment", n); err == nil || !strings.Contains(err.Error(), "NotFound") {
				continue // the old node is not gone yet
			}
			checked[n] = true

			// In the cluster: the cluster IP, verified.
			myID, err := podMyID(s, "")
			if err != nil {
				t.Errorf("in the cluster, through replaced node %s's cluster IP %s:%s during its drain, verified: %v; want its shard", n, s.ip, s.port, err)
			} else if before[myID] {
				t.Errorf("in the cluster, through replaced node %s's cluster IP during its drain: MYID %s, a node from before; want a new one", n, myID)
			}
			if out, err := podMyID(s, "not-this-node.invalid"); err == nil || !strings.Contains(out+err.Error(), "certificate") {
				t.Errorf("in the cluster, a name the certificate does not hold was not refused: %q, %v", out, err)
			}

			// On the host: the host address, and the Service through a
			// port-forward, verified against its cluster IP and DNS name.
			if v, err := hostMyID(net.JoinHostPort("127.0.0.1", s.port), ""); err != nil || before[v] {
				t.Errorf("on the host, replaced node %s's address 127.0.0.1:%s during its drain, verified: MYID %q, %v; want a new node", n, s.port, v, err)
			}
			addr, stop, err := forward(n, s)
			if err != nil {
				t.Errorf("port-forward to replaced node %s's Service: %v", n, err)
				continue
			}
			for _, sn := range []string{s.ip, n + ".cloudburrow.svc.cluster.local"} {
				if v, err := hostMyID(addr, sn); err != nil || before[v] {
					t.Errorf("on the host, replaced node %s's Service during its drain, verified for %s: MYID %q, %v; want a new node", n, sn, v, err)
				}
			}
			stop()
		}
	}
	for n := range old {
		if drainedAt[n].IsZero() {
			t.Errorf("replaced node %s's Service was deleted with its node, not kept for the drain", n)
		}
		if !checked[n] {
			t.Errorf("replaced node %s's Service was never reached once its node was gone", n)
		}
	}

	// After the drains: the new nodes' certificates name their own
	// addresses, not the old nodes' cluster IPs.
	now := nodeServices()
	if len(now) != 2 {
		t.Fatalf("the instance's node Services after the drains = %v, want its 2 new nodes'", now)
	}
	for n, s := range now {
		var ips []net.IP
		for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(time.Second) {
			conn, err := tls.Dial("tcp", net.JoinHostPort("127.0.0.1", s.port), tc)
			if err != nil {
				t.Fatalf("new node %s at 127.0.0.1:%s: %v", n, s.port, err)
			}
			ips = conn.ConnectionState().PeerCertificates[0].IPAddresses
			conn.Close()
			stale := false
			for _, ip := range ips {
				for _, o := range old {
					stale = stale || ip.String() == o.ip
				}
			}
			if !stale {
				break
			}
			if time.Now().After(deadline) {
				t.Errorf("new node %s's certificate still names an old node's cluster IP after the drains: %v", n, ips)
				break
			}
		}
		named := false
		for _, ip := range ips {
			named = named || ip.String() == s.ip
		}
		if !named {
			t.Errorf("new node %s's certificate does not name its own cluster IP %s: %v", n, s.ip, ips)
		}
	}
	// rc, idle since before the change, refreshes through the discovery
	// endpoint (#3151).
	readBackAfterDrains(t, h, rc, net.JoinHostPort(ep.GetAddress(), strconv.Itoa(int(ep.GetPort()))), tc, "vdt", 10, before, oldAddrs)
}
