//go:build upgrade

package upgrade

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	alloydb "cloud.google.com/go/alloydb/apiv1"
	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"cloud.google.com/go/alloydbconn"
	compute "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	container "cloud.google.com/go/container/apiv1"
	"cloud.google.com/go/container/apiv1/containerpb"
	"github.com/jackc/pgx/v5"
	"golang.org/x/oauth2"
	"google.golang.org/api/iterator"
	"google.golang.org/protobuf/proto"
)

// The resources of AlloyDB, Kubernetes Engine and Compute Engine (#2624):
// a cluster with a primary instance and a table's row, a GKE cluster
// running a Deployment with a ConfigMap, and a VM that wrote a file to its
// boot disk on its first boot.
const (
	alloyCluster  = "upgrade-adb"
	alloyPassword = "upgrade-pw-2624"
	alloyTable    = "upgrade_rows"
	alloyRow      = "written by an older release's AlloyDB"
	gkeZone       = "us-central1-c"
	gkeCluster    = "upgrade-gke"
	gkeConfigMap  = "upgrade-cm"
	gkeDeployment = "upgrade-app"
	gkeValue      = "set by an older release's GKE"
	vmZone        = "us-central1-a"
	vmName        = "upgrade-vm"
	vmSeed        = "upgrade-2624-disk"
)

// endpointOf is the host:port of a CLOUDSDK_API_ENDPOINT_OVERRIDES_*
// value (http://host:port/ or http://host:port/compute/v1/).
func endpointOf(t *testing.T, e env, name string) string {
	t.Helper()
	v := strings.TrimPrefix(e.need(t, name), "http://")
	if i := strings.Index(v, "/"); i >= 0 {
		v = v[:i]
	}
	if v == "" {
		t.Fatalf("%s holds no host", name)
	}
	return v
}

// pollEvery is how often poll calls its function.
var pollEvery = 3 * time.Second

// poll calls f every few seconds until it returns nil, d has passed or ctx
// has ended, and returns its last error. When ctx ends (the test keeps time
// for its diagnostics, #3430) that is the last one f returned before, which
// says what was waited for, not the call ctx itself cut short.
func poll(ctx context.Context, d time.Duration, f func() error) error {
	deadline := time.Now().Add(d)
	var last error
	for {
		err := f()
		if err == nil {
			return nil
		}
		if ctx.Err() == nil || last == nil {
			last = err
		}
		if ctx.Err() == nil && time.Now().After(deadline) {
			return last
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the test's time ran out (%w); last: %w", ctx.Err(), last)
		case <-time.After(pollEvery):
		}
	}
}

// --- AlloyDB ---

func (in instance) alloyDB(ctx context.Context, t *testing.T) (*alloydb.AlloyDBAdminClient, string) {
	t.Helper()
	addr := endpointOf(t, in.env, "CLOUDSDK_API_ENDPOINT_OVERRIDES_ALLOYDB")
	c, err := alloydb.NewAlloyDBAdminRESTClient(ctx, in.env.httpOpts(t, "http://"+addr)...)
	if err != nil {
		t.Fatal(err)
	}
	return c, addr
}

func (in instance) alloyName() string {
	return "projects/" + in.project + "/locations/" + location + "/clusters/" + alloyCluster
}

// alloyConn signs in to the primary through the official Go connector,
// pointed at this instance's Admin API, with its telemetry off and an
// HTTP client, so nothing it opens can reach Google, and its dial of port
// 5433 redirected to the connectors' listener when that is elsewhere.
func (in instance) alloyConn(ctx context.Context, t *testing.T, admin string) (*pgx.Conn, func(), error) {
	t.Helper()
	opts := []alloydbconn.Option{
		alloydbconn.WithAdminAPIEndpoint("http://" + admin),
		alloydbconn.WithTokenSource(oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "cloudburrow", Expiry: time.Now().Add(time.Hour)})),
		alloydbconn.WithOptOutOfBuiltInTelemetry(),
		// The Admin API calls present the instance's token (#3413).
		alloydbconn.WithHTTPClient(&http.Client{Transport: &instanceCreds{e: in.env, base: &http.Transport{}}}),
		alloydbconn.WithDefaultDialOptions(alloydbconn.WithPublicIP()),
	}
	if listener := in.env["CLOUDBURROW_ALLOYDB_CONNECTOR_ENDPOINT"]; listener != "" {
		// The connector dials the instance's public IP at 5433. The
		// instance listens at that IP on the moved listener's port: its
		// own loopback address on Linux (127.0.0.2 onwards, whose server
		// certificate names that address, not the shared listener's
		// 127.0.0.1, #3368), the shared listener's host where it has none
		// (macOS without aliases). So only the port is redirected.
		_, lport, err := net.SplitHostPort(listener)
		if err != nil {
			return nil, nil, fmt.Errorf("CLOUDBURROW_ALLOYDB_CONNECTOR_ENDPOINT %q: %w", listener, err)
		}
		opts = append(opts, alloydbconn.WithDialFunc(func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, _ := net.SplitHostPort(addr)
			if port != "5433" {
				return nil, fmt.Errorf("the connector dialed %s, want port 5433", addr)
			}
			return (&net.Dialer{}).DialContext(ctx, network, net.JoinHostPort(host, lport))
		}))
	}
	d, err := alloydbconn.NewDialer(ctx, opts...)
	if err != nil {
		return nil, nil, err
	}
	cfg, err := pgx.ParseConfig("user=postgres dbname=postgres sslmode=disable")
	if err != nil {
		_ = d.Close()
		return nil, nil, err
	}
	cfg.Password = alloyPassword
	primary := in.alloyName() + "/instances/primary"
	cfg.DialFunc = func(ctx context.Context, _, _ string) (net.Conn, error) { return d.Dial(ctx, primary) }
	var conn *pgx.Conn
	err = poll(ctx, 3*time.Minute, func() error {
		var err error
		conn, err = pgx.ConnectConfig(ctx, cfg)
		return err
	})
	if err != nil {
		_ = d.Close()
		return nil, nil, err
	}
	return conn, func() { _ = conn.Close(context.Background()); _ = d.Close() }, nil
}

func seedAlloyDB(ctx context.Context, t *testing.T, in instance) error {
	c, admin := in.alloyDB(ctx, t)
	defer c.Close()
	loc := "projects/" + in.project + "/locations/" + location
	// PostgreSQL 18, the API's default, named: the workflow's alloydb
	// part loads that version's server images alone (#3368).
	op, err := c.CreateCluster(ctx, &alloydbpb.CreateClusterRequest{Parent: loc, ClusterId: alloyCluster, Cluster: &alloydbpb.Cluster{
		DatabaseVersion: alloydbpb.DatabaseVersion_POSTGRES_18,
		NetworkConfig:   &alloydbpb.Cluster_NetworkConfig{Network: "projects/" + in.project + "/global/networks/default"},
		InitialUser:     &alloydbpb.UserPassword{User: "postgres", Password: alloyPassword}}})
	if err != nil {
		return fmt.Errorf("CreateCluster: %w", err)
	}
	if _, err := op.Wait(ctx); err != nil {
		return fmt.Errorf("CreateCluster: %w", err)
	}
	iop, err := c.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: in.alloyName(), InstanceId: "primary", Instance: &alloydbpb.Instance{
		InstanceType:  alloydbpb.Instance_PRIMARY,
		MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 2},
		NetworkConfig: &alloydbpb.Instance_InstanceNetworkConfig{EnablePublicIp: true,
			AuthorizedExternalNetworks: []*alloydbpb.Instance_InstanceNetworkConfig_AuthorizedNetwork{{CidrRange: "127.0.0.0/8"}}}}})
	if err != nil {
		return fmt.Errorf("CreateInstance: %w", err)
	}
	if _, err := iop.Wait(ctx); err != nil {
		return fmt.Errorf("CreateInstance: %w", err)
	}
	conn, done, err := in.alloyConn(ctx, t, admin)
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	defer done()
	if _, err := conn.Exec(ctx, "CREATE TABLE "+alloyTable+" (v text)"); err != nil {
		return err
	}
	_, err = conn.Exec(ctx, "INSERT INTO "+alloyTable+" VALUES ($1)", alloyRow)
	return err
}

func verifyAlloyDB(ctx context.Context, t *testing.T, in instance) error {
	c, admin := in.alloyDB(ctx, t)
	defer c.Close()
	// The instance is READY again once its server is back.
	err := poll(ctx, 5*time.Minute, func() error {
		i, err := c.GetInstance(ctx, &alloydbpb.GetInstanceRequest{Name: in.alloyName() + "/instances/primary"})
		if err != nil {
			return err
		}
		if i.GetState() != alloydbpb.Instance_READY {
			return fmt.Errorf("primary is %s", i.GetState())
		}
		return nil
	})
	if err != nil {
		return err
	}
	conn, done, err := in.alloyConn(ctx, t, admin)
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	defer done()
	var v string
	if err := conn.QueryRow(ctx, "SELECT v FROM "+alloyTable).Scan(&v); err != nil {
		return err
	}
	if v != alloyRow {
		return fmt.Errorf("row = %q", v)
	}
	return nil
}

// --- Kubernetes Engine ---

func (in instance) gke(ctx context.Context, t *testing.T) *container.ClusterManagerClient {
	t.Helper()
	// grpcOpts presents the instance's token, which the cluster's client
	// key also needs (#3386); an older release ignores it.
	c, err := container.NewClusterManagerClient(ctx, in.env.grpcOpts(t, endpointOf(t, in.env, "CLOUDSDK_API_ENDPOINT_OVERRIDES_CONTAINER"))...)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func (in instance) gkeName() string {
	return "projects/" + in.project + "/locations/" + gkeZone + "/clusters/" + gkeCluster
}

// gkeKubeconfig writes a kubeconfig from the cluster's endpoint and
// certificates, as a client of the API would, into dir.
func gkeKubeconfig(c *containerpb.Cluster, dir string) (string, error) {
	ma := c.GetMasterAuth()
	if c.GetEndpoint() == "" || ma.GetClusterCaCertificate() == "" || ma.GetClientCertificate() == "" || ma.GetClientKey() == "" {
		return "", fmt.Errorf("cluster %s has no endpoint, CA or client certificate", c.GetName())
	}
	for _, v := range []string{ma.GetClusterCaCertificate(), ma.GetClientCertificate(), ma.GetClientKey()} {
		if _, err := base64.StdEncoding.DecodeString(v); err != nil {
			return "", fmt.Errorf("masterAuth holds a value that is not base64: %w", err)
		}
	}
	kc := "apiVersion: v1\nkind: Config\nclusters:\n- name: c\n  cluster:\n    server: https://" + c.GetEndpoint() +
		"\n    certificate-authority-data: " + ma.GetClusterCaCertificate() +
		"\nusers:\n- name: u\n  user:\n    client-certificate-data: " + ma.GetClientCertificate() +
		"\n    client-key-data: " + ma.GetClientKey() +
		"\ncontexts:\n- name: c\n  context: {cluster: c, user: u}\ncurrent-context: c\n"
	path := filepath.Join(dir, fmt.Sprintf("kubeconfig-%d", time.Now().UnixNano()))
	return path, os.WriteFile(path, []byte(kc), 0o600)
}

// kubectl runs kubectl against the GKE cluster's kubeconfig alone, never
// the default one.
func kubectl(ctx context.Context, kubeconfig, stdin string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "kubectl", append([]string{"--kubeconfig", kubeconfig}, args...)...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("kubectl %s: %v: %s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out)), nil
}

// gkeOp waits for a Kubernetes Engine operation.
func gkeOp(ctx context.Context, c *container.ClusterManagerClient, project string, op *containerpb.Operation) error {
	name := "projects/" + project + "/locations/" + gkeZone + "/operations/" + op.GetName()
	return poll(ctx, 8*time.Minute, func() error {
		got, err := c.GetOperation(ctx, &containerpb.GetOperationRequest{Name: name})
		if err != nil {
			return err
		}
		if got.GetStatus() != containerpb.Operation_DONE {
			return fmt.Errorf("operation %s is %s", name, got.GetStatus())
		}
		if got.GetError() != nil {
			return fmt.Errorf("operation %s failed: %v", name, got.GetError())
		}
		return nil
	})
}

const gkeManifest = `apiVersion: v1
kind: ConfigMap
metadata: {name: ` + gkeConfigMap + `, namespace: default}
data: {seeded: "` + gkeValue + `"}
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: ` + gkeDeployment + `, namespace: default}
spec:
  replicas: 1
  selector: {matchLabels: {app: ` + gkeDeployment + `}}
  template:
    metadata: {labels: {app: ` + gkeDeployment + `}}
    spec:
      terminationGracePeriodSeconds: 1
      containers:
      - name: pause
        image: registry.k8s.io/pause:3.10
        env:
        - name: SEEDED
          valueFrom: {configMapKeyRef: {name: ` + gkeConfigMap + `, key: seeded}}
`

func seedGKE(ctx context.Context, t *testing.T, in instance) error {
	c := in.gke(ctx, t)
	defer c.Close()
	op, err := c.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: "projects/" + in.project + "/locations/" + gkeZone, Cluster: &containerpb.Cluster{
		Name:       gkeCluster,
		MasterAuth: &containerpb.MasterAuth{ClientCertificateConfig: &containerpb.ClientCertificateConfig{IssueClientCertificate: true}},
		NodePools:  []*containerpb.NodePool{{Name: "default-pool", InitialNodeCount: 1}}}})
	if err != nil {
		return fmt.Errorf("CreateCluster: %w", err)
	}
	if err := gkeOp(ctx, c, in.project, op); err != nil {
		return err
	}
	cl, err := c.GetCluster(ctx, &containerpb.GetClusterRequest{Name: in.gkeName()})
	if err != nil {
		return err
	}
	kc, err := gkeKubeconfig(cl, t.TempDir())
	if err != nil {
		return err
	}
	if _, err := kubectl(ctx, kc, gkeManifest, "apply", "-f", "-"); err != nil {
		return err
	}
	_, err = kubectl(ctx, kc, "", "rollout", "status", "deployment/"+gkeDeployment, "--timeout=240s")
	return err
}

func verifyGKE(ctx context.Context, t *testing.T, in instance) error {
	c := in.gke(ctx, t)
	defer c.Close()
	var cl *containerpb.Cluster
	err := poll(ctx, 4*time.Minute, func() error {
		var err error
		cl, err = c.GetCluster(ctx, &containerpb.GetClusterRequest{Name: in.gkeName()})
		if err != nil {
			return err
		}
		if cl.GetStatus() != containerpb.Cluster_RUNNING {
			return fmt.Errorf("cluster is %s", cl.GetStatus())
		}
		return nil
	})
	if err != nil {
		return err
	}
	kc, err := gkeKubeconfig(cl, t.TempDir())
	if err != nil {
		return err
	}
	var v string
	err = poll(ctx, 3*time.Minute, func() error {
		var err error
		v, err = kubectl(ctx, kc, "", "get", "configmap", gkeConfigMap, "-o", "jsonpath={.data.seeded}")
		return err
	})
	if err != nil {
		return err
	}
	if v != gkeValue {
		return fmt.Errorf("configmap %s holds %q", gkeConfigMap, v)
	}
	// The workload runs again, from the cluster's own state.
	_, err = kubectl(ctx, kc, "", "rollout", "status", "deployment/"+gkeDeployment, "--timeout=240s")
	return err
}

// --- Compute Engine ---

func (in instance) vms(ctx context.Context, t *testing.T) *compute.InstancesClient {
	t.Helper()
	c, err := compute.NewInstancesRESTClient(ctx, in.env.httpOpts(t, "http://"+endpointOf(t, in.env, "CLOUDSDK_API_ENDPOINT_OVERRIDES_COMPUTE"))...)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// vmScript writes the seed to the boot disk on the VM's first boot, and on
// every later one says the disk still holds it.
const vmScript = "#!/bin/bash\nf=/var/lib/upgrade-2624\n" +
	"if [ -f $f ]; then echo \"UPGRADE-DISK-KEPT $(cat $f)\"; else echo " + vmSeed + " > $f; sync; echo UPGRADE-DISK-WRITTEN; fi\n"

// vmSerial waits for want in the VM's serial port output.
func vmSerial(ctx context.Context, c *compute.InstancesClient, project, want string) error {
	return poll(ctx, 6*time.Minute, func() error {
		out, err := c.GetSerialPortOutput(ctx, &computepb.GetSerialPortOutputInstanceRequest{Project: project, Zone: vmZone, Instance: vmName})
		if err != nil {
			return err
		}
		if !strings.Contains(out.GetContents(), want) {
			return fmt.Errorf("the serial port does not say %q yet", want)
		}
		return nil
	})
}

func seedVM(ctx context.Context, t *testing.T, in instance) error {
	c := in.vms(ctx, t)
	defer c.Close()
	op, err := c.Insert(ctx, &computepb.InsertInstanceRequest{Project: in.project, Zone: vmZone, InstanceResource: &computepb.Instance{
		Name:        proto.String(vmName),
		MachineType: proto.String("zones/" + vmZone + "/machineTypes/e2-small"),
		Disks: []*computepb.AttachedDisk{{Boot: proto.Bool(true), AutoDelete: proto.Bool(true),
			InitializeParams: &computepb.AttachedDiskInitializeParams{SourceImage: proto.String("projects/debian-cloud/global/images/family/debian-12")}}},
		NetworkInterfaces: []*computepb.NetworkInterface{{Network: proto.String("global/networks/default")}},
		Labels:            map[string]string{"from": "upgrade"},
		Metadata: &computepb.Metadata{Items: []*computepb.Items{
			{Key: proto.String("startup-script"), Value: proto.String(vmScript)},
			{Key: proto.String("upgrade-seed"), Value: proto.String(vmSeed)}}},
	}})
	if err != nil {
		return fmt.Errorf("Insert: %w", err)
	}
	if err := op.Wait(ctx); err != nil {
		return fmt.Errorf("Insert: %w", err)
	}
	return vmSerial(ctx, c, in.project, "UPGRADE-DISK-WRITTEN")
}

func verifyVM(ctx context.Context, t *testing.T, in instance) error {
	c := in.vms(ctx, t)
	defer c.Close()
	var vm *computepb.Instance
	err := poll(ctx, 5*time.Minute, func() error {
		var err error
		vm, err = c.Get(ctx, &computepb.GetInstanceRequest{Project: in.project, Zone: vmZone, Instance: vmName})
		if err != nil {
			return err
		}
		if vm.GetStatus() != "RUNNING" {
			return fmt.Errorf("the VM is %s", vm.GetStatus())
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("%w; %s", err, vmHostEvents(t, in))
	}
	if vm.GetLabels()["from"] != "upgrade" {
		return fmt.Errorf("labels = %v", vm.GetLabels())
	}
	var seedOK bool
	for _, it := range vm.GetMetadata().GetItems() {
		seedOK = seedOK || (it.GetKey() == "upgrade-seed" && it.GetValue() == vmSeed)
	}
	if !seedOK {
		return fmt.Errorf("metadata lacks upgrade-seed=%s", vmSeed)
	}
	// Booted again on the same disk, which still holds the first boot's file.
	return vmSerial(ctx, c, in.project, "UPGRADE-DISK-KEPT "+vmSeed)
}

// vmHostEvents describes the zone's system operations: what the new release
// did to the VM on its own, and why that failed (#3430). It has a context of
// its own, since the test's may have ended.
func vmHostEvents(t *testing.T, in instance) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := compute.NewZoneOperationsRESTClient(ctx, in.env.httpOpts(t, "http://"+endpointOf(t, in.env, "CLOUDSDK_API_ENDPOINT_OVERRIDES_COMPUTE"))...)
	if err != nil {
		return "its system operations: " + err.Error()
	}
	defer c.Close()
	var out []string
	it := c.List(ctx, &computepb.ListZoneOperationsRequest{Project: in.project, Zone: vmZone})
	for {
		op, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			out = append(out, err.Error())
			break
		}
		if op.GetUser() == "system" {
			out = append(out, fmt.Sprintf("%s %s %s: %v", op.GetOperationType(), op.GetStatus(), op.GetStatusMessage(), op.GetError()))
		}
	}
	return fmt.Sprintf("its system operations: %q", out)
}
