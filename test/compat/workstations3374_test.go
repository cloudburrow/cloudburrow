//go:build compat

package compat

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/iam/apiv1/iampb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	workstations "cloud.google.com/go/workstations/apiv1"
	wspb "cloud.google.com/go/workstations/apiv1/workstationspb"
	"github.com/gorilla/websocket"
	"golang.org/x/crypto/ssh"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// EnvWorkstations is Cloud Workstations' endpoint (#3374): the API, gRPC
// and JSON, and the workstations' hosts, on one port.
const EnvWorkstations = "CLOUDBURROW_TEST_WORKSTATIONS"

// EnvWorkstationsCA is the CA certificate the gateway's cluster
// certificates are signed by.
const EnvWorkstationsCA = "CLOUDBURROW_TEST_WORKSTATIONS_CA"

// wsCodeOSS is Google's predefined Code OSS image, what a configuration
// with no container image runs; the tests leave the image to that default.
const wsCodeOSS = "us-central1-docker.pkg.dev/cloud-workstations-images/predefined/code-oss:latest"

// wsClient is the official Go client (cloud.google.com/go/workstations)
// on the instance's port, gRPC, without credentials.
func wsClient(t *testing.T, h *Harness) *workstations.Client {
	t.Helper()
	c, err := workstations.NewClient(h.Context(), option.WithEndpoint(h.Endpoint(EnvWorkstations)), option.WithoutAuthentication(), instanceGRPC(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// wsRESTClient is the official Go client over REST (JSON).
func wsRESTClient(t *testing.T, h *Harness) *workstations.Client {
	t.Helper()
	c, err := workstations.NewRESTClient(h.Context(), option.WithEndpoint("http://"+stripScheme(h.Endpoint(EnvWorkstations))), instanceREST())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// wsPort is the instance's Cloud Workstations port, which a workstation's
// host names (Google's hosts are at 443).
func wsPort(t *testing.T, h *Harness) string {
	t.Helper()
	_, p, err := net.SplitHostPort(stripScheme(h.Endpoint(EnvWorkstations)))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func wsSuffix() string { return strconv.FormatInt(time.Now().UnixNano()%1e8, 36) }

// wsCluster makes a cluster on the default network and deletes it, with
// everything in it, when the test ends.
func wsCluster(t *testing.T, ctx context.Context, c *workstations.Client, project, id string) *wspb.WorkstationCluster {
	t.Helper()
	parent := "projects/" + project + "/locations/us-central1"
	op, err := c.CreateWorkstationCluster(ctx, &wspb.CreateWorkstationClusterRequest{Parent: parent, WorkstationClusterId: id,
		WorkstationCluster: &wspb.WorkstationCluster{Network: "projects/" + project + "/global/networks/default",
			Subnetwork: "projects/" + project + "/regions/us-central1/subnetworks/default", Labels: map[string]string{"team": "compat"}}})
	if err != nil {
		t.Fatalf("CreateWorkstationCluster: %v", err)
	}
	cl, err := op.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateWorkstationCluster operation: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		if op, err := c.DeleteWorkstationCluster(ctx, &wspb.DeleteWorkstationClusterRequest{Name: cl.GetName(), Force: true}); err == nil {
			_, _ = op.Wait(ctx)
		}
	})
	return cl
}

func wsWantCode(t *testing.T, what string, err error, code codes.Code) {
	t.Helper()
	if status.Code(err) != code {
		t.Fatalf("%s: %v, want %v", what, err, code)
	}
}

// TestWorkstationsResources (#3374): the official Go client's clusters,
// configurations and workstations as long-running operations over gRPC,
// read back over REST: a cluster's control-plane fields, a
// configuration's documented defaults (e2-standard-4, a 50 GB boot disk,
// 20-minute idle and 12-hour running
// timeouts, the predefined Code OSS image), its refusals (an unknown
// machine type, a 10 GB pd-standard /home disk, a boot disk under 30 GB),
// an update by mask, a workstation's host under its cluster's domain,
// ListUsable, IAM on configurations and workstations, operations, and
// deletes (a cluster with configurations only with force).
//
// covers: google.cloud.workstations.v1.Workstations/CreateWorkstationCluster, google.cloud.workstations.v1.Workstations/GetWorkstationCluster, google.cloud.workstations.v1.Workstations/ListWorkstationClusters, google.cloud.workstations.v1.Workstations/UpdateWorkstationCluster, google.cloud.workstations.v1.Workstations/DeleteWorkstationCluster, google.cloud.workstations.v1.Workstations/CreateWorkstationConfig, google.cloud.workstations.v1.Workstations/GetWorkstationConfig, google.cloud.workstations.v1.Workstations/ListWorkstationConfigs, google.cloud.workstations.v1.Workstations/ListUsableWorkstationConfigs, google.cloud.workstations.v1.Workstations/UpdateWorkstationConfig, google.cloud.workstations.v1.Workstations/DeleteWorkstationConfig, google.cloud.workstations.v1.Workstations/CreateWorkstation, google.cloud.workstations.v1.Workstations/GetWorkstation, google.cloud.workstations.v1.Workstations/ListWorkstations, google.cloud.workstations.v1.Workstations/ListUsableWorkstations, google.cloud.workstations.v1.Workstations/UpdateWorkstation, google.cloud.workstations.v1.Workstations/DeleteWorkstation, google.iam.v1.IAMPolicy/SetIamPolicy, google.iam.v1.IAMPolicy/GetIamPolicy, google.iam.v1.IAMPolicy/TestIamPermissions
// unverified: google.cloud.workstations.v1.Workstations/CreateWorkstationConfig INVALID_ARGUMENT: the wording of an unknown machine type's and a small disk's refusals
// Docs re-read 2026-12-23, still unanswered (they name the rules but not the messages): https://docs.cloud.google.com/workstations/docs/reference/rest/v1/projects.locations.workstationClusters.workstationConfigs.
func TestWorkstationsResources(t *testing.T) {
	h := New(t)
	c := wsClient(t, h)
	rc := wsRESTClient(t, h)
	ctx := h.Context()
	project := h.Project()
	id := "cb-res-" + wsSuffix()
	cl := wsCluster(t, ctx, c, project, id)
	// clusterHostname is set only with a private endpoint.
	if cl.GetPrivateClusterConfig().GetClusterHostname() != "" || cl.GetEtag() == "" || cl.GetUid() == "" ||
		cl.GetLabels()["team"] != "compat" || cl.GetDegraded() {
		t.Fatalf("cluster = %v", cl)
	}
	got, err := rc.GetWorkstationCluster(ctx, &wspb.GetWorkstationClusterRequest{Name: cl.GetName()})
	if err != nil || got.GetUid() != cl.GetUid() {
		t.Fatalf("REST GetWorkstationCluster = %v, %v", got, err)
	}
	listed := false
	for it := c.ListWorkstationClusters(ctx, &wspb.ListWorkstationClustersRequest{Parent: "projects/" + project + "/locations/us-central1"}); ; {
		x, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		listed = listed || x.GetName() == cl.GetName()
	}
	if !listed {
		t.Fatalf("ListWorkstationClusters has no %s", cl.GetName())
	}
	up, err := c.UpdateWorkstationCluster(ctx, &wspb.UpdateWorkstationClusterRequest{WorkstationCluster: &wspb.WorkstationCluster{Name: cl.GetName(),
		DisplayName: "Compat"}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"display_name"}}})
	if err != nil {
		t.Fatal(err)
	}
	if cl, err = up.Wait(ctx); err != nil || cl.GetDisplayName() != "Compat" {
		t.Fatalf("UpdateWorkstationCluster = %v, %v", cl, err)
	}

	// The configuration's refusals.
	for _, bad := range []*wspb.WorkstationConfig{
		{Host: &wspb.WorkstationConfig_Host{Config: &wspb.WorkstationConfig_Host_GceInstance_{GceInstance: &wspb.WorkstationConfig_Host_GceInstance{MachineType: "e2-standard-3"}}}},
		{Host: &wspb.WorkstationConfig_Host{Config: &wspb.WorkstationConfig_Host_GceInstance_{GceInstance: &wspb.WorkstationConfig_Host_GceInstance{BootDiskSizeGb: 20}}}},
		{PersistentDirectories: []*wspb.WorkstationConfig_PersistentDirectory{{MountPath: "/home",
			DirectoryType: &wspb.WorkstationConfig_PersistentDirectory_GcePd{GcePd: &wspb.WorkstationConfig_PersistentDirectory_GceRegionalPersistentDisk{SizeGb: 10, DiskType: "pd-standard"}}}}},
	} {
		_, err := c.CreateWorkstationConfig(ctx, &wspb.CreateWorkstationConfigRequest{Parent: cl.GetName(), WorkstationConfigId: "bad", WorkstationConfig: bad})
		wsWantCode(t, fmt.Sprintf("CreateWorkstationConfig %v", bad), err, codes.InvalidArgument)
	}

	cop, err := c.CreateWorkstationConfig(ctx, &wspb.CreateWorkstationConfigRequest{Parent: cl.GetName(), WorkstationConfigId: "cfg",
		WorkstationConfig: &wspb.WorkstationConfig{Labels: map[string]string{"env": "a"}}})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := cop.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateWorkstationConfig: %v", err)
	}
	gce := cfg.GetHost().GetGceInstance()
	pd := cfg.GetPersistentDirectories()
	// The API adds no persistent directory of its own (gcloud and the
	// console send /home's); one given without size or type is 200 GB
	// pd-standard, deleted with the workstation (unit TestConfigDefaults).
	if gce.GetMachineType() != "e2-standard-4" || gce.GetBootDiskSizeGb() != 50 || cfg.GetIdleTimeout().AsDuration() != 20*time.Minute ||
		cfg.GetRunningTimeout().AsDuration() != 12*time.Hour || len(pd) != 0 ||
		cfg.GetContainer().GetImage() != wsCodeOSS ||
		len(cfg.GetReplicaZones()) != 2 {
		t.Fatalf("configuration defaults = %v", cfg)
	}
	uop, err := c.UpdateWorkstationConfig(ctx, &wspb.UpdateWorkstationConfigRequest{WorkstationConfig: &wspb.WorkstationConfig{Name: cfg.GetName(),
		IdleTimeout: durationpb.New(30 * time.Minute)}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"idle_timeout"}}})
	if err != nil {
		t.Fatal(err)
	}
	if cfg, err = uop.Wait(ctx); err != nil || cfg.GetIdleTimeout().AsDuration() != 30*time.Minute {
		t.Fatalf("UpdateWorkstationConfig = %v, %v", cfg, err)
	}
	if got, err := rc.GetWorkstationConfig(ctx, &wspb.GetWorkstationConfigRequest{Name: cfg.GetName()}); err != nil || got.GetEtag() != cfg.GetEtag() {
		t.Fatalf("REST GetWorkstationConfig = %v, %v", got, err)
	}
	if n := wsCount(t, c.ListWorkstationConfigs(ctx, &wspb.ListWorkstationConfigsRequest{Parent: cl.GetName()})); n != 1 {
		t.Fatalf("ListWorkstationConfigs: %d, want 1", n)
	}
	if n := wsCount(t, c.ListUsableWorkstationConfigs(ctx, &wspb.ListUsableWorkstationConfigsRequest{Parent: cl.GetName()})); n != 1 {
		t.Fatalf("ListUsableWorkstationConfigs: %d, want 1", n)
	}

	wop, err := c.CreateWorkstation(ctx, &wspb.CreateWorkstationRequest{Parent: cfg.GetName(), WorkstationId: "ws",
		Workstation: &wspb.Workstation{Env: map[string]string{"A": "1"}}})
	if err != nil {
		t.Fatal(err)
	}
	ws, err := wop.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateWorkstation: %v", err)
	}
	if ws.GetState() != wspb.Workstation_STATE_STOPPED || !strings.HasPrefix(ws.GetHost(), "ws.cluster-") ||
		!strings.HasSuffix(ws.GetHost(), ".cloudworkstations.localhost:"+wsPort(t, h)) {
		t.Fatalf("workstation = %v", ws)
	}
	if n := wsCount(t, c.ListWorkstations(ctx, &wspb.ListWorkstationsRequest{Parent: cfg.GetName()})); n != 1 {
		t.Fatalf("ListWorkstations: %d, want 1", n)
	}
	if n := wsCount(t, c.ListUsableWorkstations(ctx, &wspb.ListUsableWorkstationsRequest{Parent: cfg.GetName()})); n != 1 {
		t.Fatalf("ListUsableWorkstations: %d, want 1", n)
	}
	wup, err := c.UpdateWorkstation(ctx, &wspb.UpdateWorkstationRequest{Workstation: &wspb.Workstation{Name: ws.GetName(), DisplayName: "Mine"},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"display_name"}}})
	if err != nil {
		t.Fatal(err)
	}
	if ws, err = wup.Wait(ctx); err != nil || ws.GetDisplayName() != "Mine" {
		t.Fatalf("UpdateWorkstation = %v, %v", ws, err)
	}
	if got, err := c.GetWorkstation(ctx, &wspb.GetWorkstationRequest{Name: ws.GetName()}); err != nil || got.GetEnv()["A"] != "1" {
		t.Fatalf("GetWorkstation = %v, %v", got, err)
	}

	// IAM on the configuration and the workstation.
	for _, res := range []string{cfg.GetName(), ws.GetName()} {
		p, err := c.SetIamPolicy(ctx, &iampb.SetIamPolicyRequest{Resource: res, Policy: &iampb.Policy{Bindings: []*iampb.Binding{
			{Role: "roles/workstations.user", Members: []string{"user:dev@example.com"}}}}})
		if err != nil || p.GetEtag() == nil {
			t.Fatalf("SetIamPolicy %s = %v, %v", res, p, err)
		}
		p, err = c.GetIamPolicy(ctx, &iampb.GetIamPolicyRequest{Resource: res})
		if err != nil || len(p.GetBindings()) != 1 || p.GetBindings()[0].GetMembers()[0] != "user:dev@example.com" {
			t.Fatalf("GetIamPolicy %s = %v, %v", res, p, err)
		}
		if _, err := c.TestIamPermissions(ctx, &iampb.TestIamPermissionsRequest{Resource: res, Permissions: []string{"workstations.workstations.use"}}); err != nil {
			t.Fatalf("TestIamPermissions %s: %v", res, err)
		}
	}

	// Operations.
	if got, err := c.GetOperation(ctx, &longrunningpb.GetOperationRequest{Name: wop.Name()}); err != nil || !got.GetDone() {
		t.Fatalf("GetOperation = %v, %v", got, err)
	}
	ops := 0
	for it := c.ListOperations(ctx, &longrunningpb.ListOperationsRequest{Name: "projects/" + project + "/locations/us-central1"}); ; {
		_, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		ops++
	}
	if ops < 5 {
		t.Fatalf("ListOperations: %d, want at least the 5 this test made", ops)
	}

	// A cluster with a configuration is deleted only with force.
	_, err = c.DeleteWorkstationCluster(ctx, &wspb.DeleteWorkstationClusterRequest{Name: cl.GetName()})
	wsWantCode(t, "DeleteWorkstationCluster without force", err, codes.FailedPrecondition)
	dop, err := c.DeleteWorkstation(ctx, &wspb.DeleteWorkstationRequest{Name: ws.GetName()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dop.Wait(ctx); err != nil {
		t.Fatalf("DeleteWorkstation: %v", err)
	}
	_, err = c.GetWorkstation(ctx, &wspb.GetWorkstationRequest{Name: ws.GetName()})
	wsWantCode(t, "GetWorkstation after delete", err, codes.NotFound)
	dcop, err := c.DeleteWorkstationConfig(ctx, &wspb.DeleteWorkstationConfigRequest{Name: cfg.GetName()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dcop.Wait(ctx); err != nil {
		t.Fatalf("DeleteWorkstationConfig: %v", err)
	}
	dclop, err := c.DeleteWorkstationCluster(ctx, &wspb.DeleteWorkstationClusterRequest{Name: cl.GetName()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dclop.Wait(ctx); err != nil {
		t.Fatalf("DeleteWorkstationCluster: %v", err)
	}
}

type wsIter[T any] interface{ Next() (T, error) }

func wsCount[T any](t *testing.T, it wsIter[T]) int {
	t.Helper()
	n := 0
	for {
		_, err := it.Next()
		if errors.Is(err, iterator.Done) {
			return n
		}
		if err != nil {
			t.Fatal(err)
		}
		n++
	}
}

// wsGateway reaches the workstations' hosts as a browser and gcloud do:
// TLS with the cluster's certificate, which the instance's CA signs, every
// name under cloudworkstations.localhost dialled at the instance's port
// (the name resolves to loopback; the dialer does not depend on the
// host's resolver for it).
type wsGateway struct {
	addr string
	tls  *tls.Config
}

func newWSGateway(t *testing.T, h *Harness) *wsGateway {
	t.Helper()
	addr := stripScheme(h.Endpoint(EnvWorkstations))
	caFile := strings.TrimSpace(os.Getenv(EnvWorkstationsCA))
	if caFile == "" {
		t.Skipf("%s is not set: the gateway's CA", EnvWorkstationsCA)
	}
	pem, err := os.ReadFile(caFile)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		t.Fatalf("%s holds no certificate", caFile)
	}
	return &wsGateway{addr: addr, tls: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}
}

func (g *wsGateway) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "tcp", g.addr)
}

// url is https://HOST/path for a workstation's host, which names the
// instance's port.
func (g *wsGateway) url(host, path string) string { return "https://" + host + path }

func (g *wsGateway) client() *http.Client {
	jar, _ := cookiejar.New(nil)
	return &http.Client{Jar: jar, Timeout: time.Minute, Transport: &http.Transport{DialContext: g.dial, TLSClientConfig: g.tls.Clone()},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// tunnel is a TCP connection to port on the workstation through the
// gateway's /_workstation/tcp/PORT WebSocket, as gcloud's start-tcp-tunnel
// opens it.
func (g *wsGateway) tunnel(ctx context.Context, host string, port int, token string) (net.Conn, error) {
	d := websocket.Dialer{NetDialContext: g.dial, TLSClientConfig: g.tls.Clone(), HandshakeTimeout: 30 * time.Second}
	ws, resp, err := d.DialContext(ctx, "wss://"+host+"/_workstation/tcp/"+strconv.Itoa(port),
		http.Header{"Authorization": {"Bearer " + token}})
	if err != nil {
		if resp != nil {
			return nil, fmt.Errorf("%w (HTTP %d)", err, resp.StatusCode)
		}
		return nil, err
	}
	return &wsConn{ws: ws}, nil
}

// wsConn is a net.Conn over the tunnel's WebSocket: writes as binary
// frames; reads whatever frames come (the gateway answers in binary).
type wsConn struct {
	ws  *websocket.Conn
	mu  sync.Mutex
	cur io.Reader
}

func (c *wsConn) Read(p []byte) (int, error) {
	for {
		if c.cur != nil {
			n, err := c.cur.Read(p)
			if errors.Is(err, io.EOF) {
				c.cur = nil
				if n > 0 {
					return n, nil
				}
				continue
			}
			return n, err
		}
		_, r, err := c.ws.NextReader()
		if err != nil {
			return 0, io.EOF
		}
		c.cur = r
	}
}

func (c *wsConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.ws.WriteMessage(websocket.BinaryMessage, p); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (c *wsConn) Close() error                       { return c.ws.Close() }
func (c *wsConn) LocalAddr() net.Addr                { return c.ws.LocalAddr() }
func (c *wsConn) RemoteAddr() net.Addr               { return c.ws.RemoteAddr() }
func (c *wsConn) SetDeadline(t time.Time) error      { return c.ws.NetConn().SetDeadline(t) }
func (c *wsConn) SetReadDeadline(t time.Time) error  { return c.ws.SetReadDeadline(t) }
func (c *wsConn) SetWriteDeadline(t time.Time) error { return c.ws.SetWriteDeadline(t) }

// wsSSH runs cmd on the workstation over SSH through the gateway's tunnel
// to port 22, as user, which Code OSS's image creates with no password
// (gcloud workstations ssh signs in so). It retries while sshd starts.
func wsSSH(t *testing.T, ctx context.Context, g *wsGateway, host, token, cmd string) string {
	t.Helper()
	return wsSSHOver(t, func() (net.Conn, error) { return g.tunnel(ctx, host, 22, token) }, cmd)
}

// wsSSHOver is wsSSH over the connections dial makes.
func wsSSHOver(t *testing.T, dial func() (net.Conn, error), cmd string) string {
	t.Helper()
	var last error
	for deadline := time.Now().Add(3 * time.Minute); time.Now().Before(deadline); time.Sleep(3 * time.Second) {
		conn, err := dial()
		if err != nil {
			last = err
			continue
		}
		// A tunnel that carries nothing must not hang the handshake.
		_ = conn.SetDeadline(time.Now().Add(time.Minute))
		cc, chans, reqs, err := ssh.NewClientConn(conn, "workstation:22", &ssh.ClientConfig{User: "user",
			Auth: []ssh.AuthMethod{ssh.Password(""), ssh.KeyboardInteractive(func(string, string, []string, []bool) ([]string, error) { return nil, nil })},
			// The workstation's host key is made when it first starts.
			HostKeyCallback: ssh.InsecureIgnoreHostKey(), Timeout: 30 * time.Second})
		if err != nil {
			_ = conn.Close()
			last = err
			continue
		}
		_ = conn.SetDeadline(time.Time{})
		cli := ssh.NewClient(cc, chans, reqs)
		sess, err := cli.NewSession()
		if err != nil {
			_ = cli.Close()
			last = err
			continue
		}
		out, err := sess.CombinedOutput(cmd)
		_ = cli.Close()
		if err != nil {
			t.Fatalf("ssh %q: %v\n%s", cmd, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	t.Fatalf("ssh to the workstation: %v", last)
	return ""
}

// wsStart starts a workstation and waits for its operation.
func wsStart(ctx context.Context, c *workstations.Client, name string) (*wspb.Workstation, error) {
	op, err := c.StartWorkstation(ctx, &wspb.StartWorkstationRequest{Name: name})
	if err != nil {
		return nil, err
	}
	return op.Wait(ctx)
}

func wsStop(t *testing.T, ctx context.Context, c *workstations.Client, name string) {
	t.Helper()
	op, err := c.StopWorkstation(ctx, &wspb.StopWorkstationRequest{Name: name})
	if err != nil {
		t.Fatal(err)
	}
	ws, err := op.Wait(ctx)
	if err != nil || ws.GetState() != wspb.Workstation_STATE_STOPPED {
		t.Fatalf("StopWorkstation = %v, %v", ws, err)
	}
}

// wsStockout reports whether err is Compute Engine's resource-pool
// exhaustion, which Cloud Workstations' start reports when the zone cannot
// supply the machine.
func wsStockout(err error) bool {
	st, ok := status.FromError(err)
	if !ok || st.Code() != codes.Unavailable {
		return false
	}
	for _, d := range st.Details() {
		if ei, ok := d.(*errdetails.ErrorInfo); ok && ei.GetReason() == "ZONE_RESOURCE_POOL_EXHAUSTED" {
			return true
		}
	}
	return strings.Contains(st.Message(), "does not have enough resources available")
}

// wsMachine makes a configuration of machine type in cl with the predefined
// Code OSS image (the default) and a 10 GB pd-balanced /home disk that is deleted with
// the workstation, and a workstation of it.
func wsMachine(t *testing.T, ctx context.Context, c *workstations.Client, cl *wspb.WorkstationCluster, cfgID, machine string) *wspb.Workstation {
	t.Helper()
	cop, err := c.CreateWorkstationConfig(ctx, &wspb.CreateWorkstationConfigRequest{Parent: cl.GetName(), WorkstationConfigId: cfgID,
		WorkstationConfig: &wspb.WorkstationConfig{
			Host: &wspb.WorkstationConfig_Host{Config: &wspb.WorkstationConfig_Host_GceInstance_{GceInstance: &wspb.WorkstationConfig_Host_GceInstance{MachineType: machine}}},
			PersistentDirectories: []*wspb.WorkstationConfig_PersistentDirectory{{MountPath: "/home",
				DirectoryType: &wspb.WorkstationConfig_PersistentDirectory_GcePd{GcePd: &wspb.WorkstationConfig_PersistentDirectory_GceRegionalPersistentDisk{
					SizeGb: 10, DiskType: "pd-balanced", ReclaimPolicy: wspb.WorkstationConfig_PersistentDirectory_GceRegionalPersistentDisk_DELETE}}}},
			Container: &wspb.WorkstationConfig_Container{Env: map[string]string{"CB_FROM_CONFIG": "yes"}},
		}})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := cop.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateWorkstationConfig %s: %v", machine, err)
	}
	wop, err := c.CreateWorkstation(ctx, &wspb.CreateWorkstationRequest{Parent: cfg.GetName(), WorkstationId: "ws", Workstation: &wspb.Workstation{}})
	if err != nil {
		t.Fatal(err)
	}
	ws, err := wop.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateWorkstation: %v", err)
	}
	return ws
}

// TestWorkstationsRuntime (#3374): an e2-standard-4 workstation of
// Google's predefined Code OSS image runs as a pod of the instance's
// cluster with its machine type's vCPUs and memory: over SSH through the
// gateway's TCP tunnel (an access token from GenerateAccessToken),
// `nproc` is 4 and the container's memory limit (its cgroup's
// memory.max: a privileged container sees the node's cgroup tree) 16 GB, and the
// configuration's environment is set. Its host serves Code OSS through the
// gateway: with the token (the _workstationAccessToken parameter, which
// sets the cookie), and not without it or with a bad one. A file in /home
// outlives a stop and start (its persistent disk). Stopped, its host
// refuses. Where the host cannot supply 4 vCPUs and 16 GB (a 4-vCPU CI
// runner), the start fails as Google's does when the zone has no capacity,
// and the test checks an e2-standard-2 the same way (nproc 2, 8 GB).
//
// covers: google.cloud.workstations.v1.Workstations/StartWorkstation, google.cloud.workstations.v1.Workstations/StopWorkstation, google.cloud.workstations.v1.Workstations/GenerateAccessToken
// unverified: google.cloud.workstations.v1.Workstations/StartWorkstation UNAVAILABLE: Google documents a zone without capacity for the machine type (ZONE_RESOURCE_POOL_EXHAUSTED) but not the code Cloud Workstations' operation reports it with
// Docs re-read 2026-12-23, still unanswered: https://docs.cloud.google.com/compute/docs/troubleshooting/troubleshooting-resource-availability, https://docs.cloud.google.com/workstations/docs/reference/rest/v1.
func TestWorkstationsRuntime(t *testing.T) {
	h := New(t)
	c := wsClient(t, h)
	g := newWSGateway(t, h)
	// The 9 GB image's first pull and import take minutes.
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	defer cancel()
	cl := wsCluster(t, ctx, c, h.Project(), "cb-run-"+wsSuffix())

	machine, cpus, mem := "e2-standard-4", 4, int64(16)<<30
	ws := wsMachine(t, ctx, c, cl, "std4", machine)
	running, err := wsStart(ctx, c, ws.GetName())
	if err != nil && wsStockout(err) {
		t.Logf("e2-standard-4 does not fit this host (%v): checking e2-standard-2 instead", err)
		machine, cpus, mem = "e2-standard-2", 2, int64(8)<<30
		ws = wsMachine(t, ctx, c, cl, "std2", machine)
		running, err = wsStart(ctx, c, ws.GetName())
	}
	if err != nil {
		t.Fatalf("StartWorkstation %s: %v", machine, err)
	}
	if running.GetState() != wspb.Workstation_STATE_RUNNING || running.GetStartTime() == nil {
		t.Fatalf("after start, %v", running)
	}
	tok, err := c.GenerateAccessToken(authed(t, h, ctx), &wspb.GenerateAccessTokenRequest{Workstation: ws.GetName(),
		Expiration: &wspb.GenerateAccessTokenRequest_Ttl{Ttl: durationpb.New(time.Hour)}})
	if err != nil || tok.GetAccessToken() == "" || tok.GetExpireTime().AsTime().Before(time.Now().Add(50*time.Minute)) {
		t.Fatalf("GenerateAccessToken = %v, %v", tok, err)
	}
	host := ws.GetHost()

	if got := wsSSH(t, ctx, g, host, tok.GetAccessToken(), "nproc"); got != strconv.Itoa(cpus) {
		t.Errorf("%s: nproc = %q, want %d", machine, got, cpus)
	}
	if got := wsSSH(t, ctx, g, host, tok.GetAccessToken(), "cat /sys/fs/cgroup$(cut -d: -f3 /proc/self/cgroup)/memory.max"); got != strconv.FormatInt(mem, 10) {
		t.Errorf("%s: memory.max = %q, want %d", machine, got, mem)
	}
	if got := wsSSH(t, ctx, g, host, tok.GetAccessToken(), "sudo cat /proc/1/environ | tr '\\0' '\\n' | grep -c '^CB_FROM_CONFIG=yes$'"); got != "1" {
		t.Errorf("the configuration's env: %q", got)
	}
	wsSSH(t, ctx, g, host, tok.GetAccessToken(), "echo kept > /home/user/cb-marker && sync")

	// Code OSS through the gateway.
	hc := g.client()
	resp, err := hc.Get(g.url(host, "/"))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusFound {
		t.Errorf("no token: HTTP %d, want a refusal", resp.StatusCode)
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, g.url(host, "/"), nil)
	req.Header.Set("Authorization", "Bearer not-a-token")
	if resp, err = hc.Do(req); err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("a bad token: HTTP %d, want 401", resp.StatusCode)
	}
	var body string
	for deadline := time.Now().Add(3 * time.Minute); ; time.Sleep(3 * time.Second) {
		resp, err = hc.Get(g.url(host, "/?_workstationAccessToken="+tok.GetAccessToken()))
		if err == nil {
			b, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			// The parameter sets the cookie; the redirect drops it.
			if resp.StatusCode == http.StatusFound || resp.StatusCode == http.StatusSeeOther || resp.StatusCode == http.StatusTemporaryRedirect {
				if resp, err = hc.Get(g.url(host, "/")); err == nil {
					b, _ = io.ReadAll(resp.Body)
					_ = resp.Body.Close()
				}
			}
			if err == nil && resp.StatusCode == http.StatusOK && strings.Contains(string(b), "workbench") {
				body = string(b)
				break
			}
			if err == nil {
				err = fmt.Errorf("HTTP %d: %.200s", resp.StatusCode, b)
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("Code OSS through the gateway: %v", err)
		}
	}
	_ = body

	// Stop: the host refuses; start again: /home is the same disk.
	wsStop(t, ctx, c, ws.GetName())
	req, _ = http.NewRequestWithContext(ctx, http.MethodGet, g.url(host, "/"), nil)
	req.Header.Set("Authorization", "Bearer "+tok.GetAccessToken())
	if resp, err = hc.Do(req); err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode < 400 {
		t.Errorf("a stopped workstation's host: HTTP %d, want a refusal", resp.StatusCode)
	}
	if _, err := wsStart(ctx, c, ws.GetName()); err != nil {
		t.Fatalf("StartWorkstation again: %v", err)
	}
	if got := wsSSH(t, ctx, g, host, tok.GetAccessToken(), "cat /home/user/cb-marker"); got != "kept" {
		t.Errorf("/home after a stop and start: %q, want kept", got)
	}
	wsStop(t, ctx, c, ws.GetName())
	dop, err := c.DeleteWorkstation(ctx, &wspb.DeleteWorkstationRequest{Name: ws.GetName()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dop.Wait(ctx); err != nil {
		t.Fatalf("DeleteWorkstation: %v", err)
	}
}

// TestWorkstationsStartWithoutCapacity (#3374): a machine type the host
// cannot supply (n2-standard-32: 32 vCPUs and 128 GB) is never started
// with fewer: its start fails as Google's does when the zone has no
// capacity for it, and the workstation is STOPPED again.
//
// covers: google.cloud.workstations.v1.Workstations/StartWorkstation
func TestWorkstationsStartWithoutCapacity(t *testing.T) {
	h := New(t)
	c := wsClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	cl := wsCluster(t, ctx, c, h.Project(), "cb-big-"+wsSuffix())
	ws := wsMachine(t, ctx, c, cl, "big", "n2-standard-32")
	_, err := wsStart(ctx, c, ws.GetName())
	if !wsStockout(err) {
		t.Fatalf("StartWorkstation n2-standard-32: %v, want the zone's resource exhaustion", err)
	}
	if got, err := c.GetWorkstation(ctx, &wspb.GetWorkstationRequest{Name: ws.GetName()}); err != nil || got.GetState() != wspb.Workstation_STATE_STOPPED {
		t.Fatalf("after the failed start, %v, %v", got, err)
	}
}

// gcloudWorkstations is an isolated gcloud configured by `cloudburrow
// gcloud-setup`, whose workstations override is the harness's endpoint,
// trusting the gateway's CA (core/custom_ca_certs_file), as a user who
// reaches the workstations' hosts sets it.
func gcloudWorkstations(t *testing.T, h *Harness) (func(args ...string) (string, error), []string, string) {
	t.Helper()
	gcloud := gcloudBinary(t)
	cli := os.Getenv(EnvCLI)
	if cli == "" {
		t.Skipf("%s is not set", EnvCLI)
	}
	h.Endpoint(EnvWorkstations)
	caFile := strings.TrimSpace(os.Getenv(EnvWorkstationsCA))
	if caFile == "" {
		t.Skipf("%s is not set: the gateway's CA", EnvWorkstationsCA)
	}
	out, _ := exec.Command(cli, append([]string{"status", "--format", "json"}, cliArgs()...)...).Output()
	var st struct{ Project string }
	if err := json.Unmarshal(out, &st); err != nil || st.Project == "" {
		t.Fatalf("status gave no project: %s", out)
	}
	gdir := t.TempDir()
	name := gcloudSetup(t, cli, gdir)
	if conf, _ := os.ReadFile(filepath.Join(gdir, "configurations", "config_"+name)); !strings.Contains(string(conf), "workstations = http://") {
		t.Fatalf("the configuration has no workstations override:\n%s", conf)
	}
	// The CA, where the tools container sees it (the test's temporary
	// directory is mounted at its own path).
	pem, err := os.ReadFile(caFile)
	if err != nil {
		t.Fatal(err)
	}
	ca := filepath.Join(gdir, "workstations-ca.pem")
	if err := os.WriteFile(ca, pem, 0o644); err != nil {
		t.Fatal(err)
	}
	env := append(gcloudTargetEnv(os.Environ()), "CLOUDSDK_CONFIG="+gdir, "CLOUDSDK_ACTIVE_CONFIG_NAME="+name)
	run := func(args ...string) (string, error) {
		cmd := exec.Command(gcloud, append(args, "--quiet", "--project", st.Project)...)
		cmd.Env = env
		b, err := cmd.CombinedOutput()
		return string(b), err
	}
	if out, err := run("config", "set", "core/custom_ca_certs_file", ca); err != nil {
		t.Fatalf("gcloud config set core/custom_ca_certs_file: %v\n%s", err, out)
	}
	return run, env, st.Project
}

// TestGcloudWorkstations (#3374): gcloud workstations, configured by
// `cloudburrow gcloud-setup`: clusters create, describe and list; configs
// create with an e2-standard-2 machine and the predefined Code OSS image;
// create, start (waiting for the operation), start-tcp-tunnel to port 22,
// which gcloud carries through the gateway's WebSocket to the workstation's
// sshd, where `nproc` over SSH through its local port is 2; stop; and the
// deletes. The official client checks each step.
//
// covers: google.cloud.workstations.v1.Workstations/CreateWorkstationCluster, google.cloud.workstations.v1.Workstations/GetWorkstationCluster, google.cloud.workstations.v1.Workstations/ListWorkstationClusters, google.cloud.workstations.v1.Workstations/DeleteWorkstationCluster, google.cloud.workstations.v1.Workstations/CreateWorkstationConfig, google.cloud.workstations.v1.Workstations/DeleteWorkstationConfig, google.cloud.workstations.v1.Workstations/CreateWorkstation, google.cloud.workstations.v1.Workstations/StartWorkstation, google.cloud.workstations.v1.Workstations/StopWorkstation, google.cloud.workstations.v1.Workstations/GenerateAccessToken, google.cloud.workstations.v1.Workstations/DeleteWorkstation
func TestGcloudWorkstations(t *testing.T) {
	h := New(t)
	run, gcloudEnv, project := gcloudWorkstations(t, h)
	c := wsClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	defer cancel()
	gc := func(args ...string) string {
		t.Helper()
		out, err := run(args...)
		if err != nil {
			t.Fatalf("gcloud %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return out
	}
	id := "gc-ws-" + wsSuffix()
	region := "--region=us-central1"
	where := []string{"--cluster=" + id, "--config=cfg", region}
	cluster := "projects/" + project + "/locations/us-central1/workstationClusters/" + id
	t.Cleanup(func() { _, _ = run("workstations", "clusters", "delete", id, region, "--force") })
	gc("workstations", "clusters", "create", id, region, "--network=projects/"+project+"/global/networks/default",
		"--subnetwork=projects/"+project+"/regions/us-central1/subnetworks/default", "--labels=env=a")
	cl, err := c.GetWorkstationCluster(ctx, &wspb.GetWorkstationClusterRequest{Name: cluster})
	if err != nil || cl.GetLabels()["env"] != "a" || cl.GetReconciling() {
		t.Fatalf("after create, GetWorkstationCluster = %v, %v", cl, err)
	}
	// The command's table names a cluster by its ID (name.basename()).
	if out := gc("workstations", "clusters", "list", region, "--format=value(name)"); !strings.Contains(out, id) {
		t.Errorf("clusters list has no %s:\n%s", id, out)
	}
	if out := gc("workstations", "clusters", "describe", id, region, "--format=value(network)"); !strings.Contains(out, "networks/default") {
		t.Errorf("clusters describe: %s", out)
	}
	gc("workstations", "configs", "create", "cfg", "--cluster="+id, region, "--machine-type=e2-standard-2",
		"--container-predefined-image=codeoss", "--pd-disk-type=pd-balanced", "--pd-disk-size=10", "--idle-timeout=1800")
	cfg, err := c.GetWorkstationConfig(ctx, &wspb.GetWorkstationConfigRequest{Name: cluster + "/workstationConfigs/cfg"})
	if err != nil || cfg.GetHost().GetGceInstance().GetMachineType() != "e2-standard-2" || cfg.GetIdleTimeout().AsDuration() != 30*time.Minute ||
		cfg.GetPersistentDirectories()[0].GetGcePd().GetSizeGb() != 10 {
		t.Fatalf("after configs create, GetWorkstationConfig = %v, %v", cfg, err)
	}
	gc(append([]string{"workstations", "create", "ws"}, where...)...)
	name := cluster + "/workstationConfigs/cfg/workstations/ws"
	gc(append([]string{"workstations", "start", "ws"}, where...)...)
	if ws, err := c.GetWorkstation(ctx, &wspb.GetWorkstationRequest{Name: name}); err != nil || ws.GetState() != wspb.Workstation_STATE_RUNNING {
		t.Fatalf("after start, GetWorkstation = %v, %v", ws, err)
	}
	// start-tcp-tunnel to port 22: gcloud listens in the tools container
	// and carries each connection through the gateway's WebSocket; an SSH
	// client there runs nproc on the workstation.
	port := freePort(t)
	tun := exec.Command(gcloudBinary(t), append([]string{"workstations", "start-tcp-tunnel", "ws", "22",
		fmt.Sprintf("--local-host-port=localhost:%d", port), "--project", project}, where...)...)
	tun.Env = append(gcloudEnv, "PYTHONUNBUFFERED=1")
	tout := &syncBuf{}
	pr, pw := io.Pipe()
	tun.Stdout, tun.Stderr = pw, pw
	listening := make(chan struct{})
	go func() {
		sc := bufio.NewScanner(pr)
		once := sync.Once{}
		for sc.Scan() {
			tout.add(sc.Text() + "\n")
			if strings.Contains(sc.Text(), "Listening on port") {
				once.Do(func() { close(listening) })
			}
		}
	}()
	if err := tun.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = tun.Wait(); _ = pw.Close() }()
	t.Cleanup(func() { _ = tun.Process.Kill() })
	select {
	case <-listening:
	case <-time.After(2 * time.Minute):
		t.Fatalf("start-tcp-tunnel never listened:\n%s", tout.String())
	}
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	if got := wsSSHOver(t, func() (net.Conn, error) { return toolDial(addr, 30*time.Second) }, "nproc"); got != "2" {
		t.Errorf("nproc through gcloud's start-tcp-tunnel = %q, want 2", got)
	}
	_ = tun.Process.Kill()
	gc(append([]string{"workstations", "stop", "ws"}, where...)...)
	if ws, err := c.GetWorkstation(ctx, &wspb.GetWorkstationRequest{Name: name}); err != nil || ws.GetState() != wspb.Workstation_STATE_STOPPED {
		t.Fatalf("after stop, GetWorkstation = %v, %v", ws, err)
	}
	gc(append([]string{"workstations", "delete", "ws"}, where...)...)
	gc("workstations", "configs", "delete", "cfg", "--cluster="+id, region)
	gc("workstations", "clusters", "delete", id, region)
	_, err = c.GetWorkstationCluster(ctx, &wspb.GetWorkstationClusterRequest{Name: cluster})
	wsWantCode(t, "GetWorkstationCluster after delete", err, codes.NotFound)
}

// TestTerraformWorkstations (#3374): a google_workstations_workstation_cluster,
// a google_workstations_workstation_config (an e2-standard-8 host with a
// 35 GB boot disk, a 100 GB pd-balanced /home disk kept on delete, 30
// minutes' idle timeout) and a google_workstations_workstation apply with
// the official hashicorp/google provider through `cloudburrow terraform`
// (workstations_custom_endpoint), the second plan is empty, labels and the
// idle timeout change in place, the plan after it is empty, and destroy
// removes them. The official client checks each step.
//
// covers: google.cloud.workstations.v1.Workstations/CreateWorkstationCluster, google.cloud.workstations.v1.Workstations/GetWorkstationCluster, google.cloud.workstations.v1.Workstations/UpdateWorkstationCluster, google.cloud.workstations.v1.Workstations/DeleteWorkstationCluster, google.cloud.workstations.v1.Workstations/CreateWorkstationConfig, google.cloud.workstations.v1.Workstations/GetWorkstationConfig, google.cloud.workstations.v1.Workstations/UpdateWorkstationConfig, google.cloud.workstations.v1.Workstations/DeleteWorkstationConfig, google.cloud.workstations.v1.Workstations/CreateWorkstation, google.cloud.workstations.v1.Workstations/GetWorkstation, google.cloud.workstations.v1.Workstations/UpdateWorkstation, google.cloud.workstations.v1.Workstations/DeleteWorkstation
func TestTerraformWorkstations(t *testing.T) {
	h := New(t)
	c := wsClient(t, h)
	m := newTFModule(t)
	id := "tf-ws-" + wsSuffix()
	cluster := "projects/" + m.project + "/locations/us-central1/workstationClusters/" + id
	module := func(env string, idle int) string {
		return fmt.Sprintf(`
resource "google_workstations_workstation_cluster" "c" {
  project                = %[1]q
  workstation_cluster_id = %[2]q
  location               = "us-central1"
  network                = "projects/%[1]s/global/networks/default"
  subnetwork             = "projects/%[1]s/regions/us-central1/subnetworks/default"
  labels                 = { env = %[3]q }
}
resource "google_workstations_workstation_config" "cfg" {
  project                = %[1]q
  workstation_config_id  = "cfg"
  workstation_cluster_id = google_workstations_workstation_cluster.c.workstation_cluster_id
  location               = "us-central1"
  idle_timeout           = "%[4]ds"
  labels                 = { env = %[3]q }
  host {
    gce_instance {
      machine_type      = "e2-standard-8"
      boot_disk_size_gb = 35
    }
  }
  persistent_directories {
    mount_path = "/home"
    gce_pd {
      size_gb        = 100
      disk_type      = "pd-balanced"
      reclaim_policy = "RETAIN"
    }
  }
}
resource "google_workstations_workstation" "w" {
  project                = %[1]q
  workstation_id         = "ws"
  workstation_config_id  = google_workstations_workstation_config.cfg.workstation_config_id
  workstation_cluster_id = google_workstations_workstation_cluster.c.workstation_cluster_id
  location               = "us-central1"
  labels                 = { env = %[3]q }
  env                    = { A = "1" }
}
output "host" {
  value = google_workstations_workstation.w.host
}
`, m.project, id, env, idle)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		if op, err := c.DeleteWorkstationCluster(ctx, &wspb.DeleteWorkstationClusterRequest{Name: cluster, Force: true}); err == nil {
			_, _ = op.Wait(ctx)
		}
	})
	m.write(module("a", 1800))
	m.must("init", "-input=false", "-no-color")
	m.apply()
	cfg, err := c.GetWorkstationConfig(h.Context(), &wspb.GetWorkstationConfigRequest{Name: cluster + "/workstationConfigs/cfg"})
	if err != nil || cfg.GetHost().GetGceInstance().GetMachineType() != "e2-standard-8" || cfg.GetHost().GetGceInstance().GetBootDiskSizeGb() != 35 ||
		cfg.GetPersistentDirectories()[0].GetGcePd().GetReclaimPolicy() != wspb.WorkstationConfig_PersistentDirectory_GceRegionalPersistentDisk_RETAIN ||
		cfg.GetIdleTimeout().AsDuration() != 30*time.Minute || cfg.GetLabels()["env"] != "a" {
		t.Fatalf("after apply, GetWorkstationConfig = %v, %v", cfg, err)
	}
	ws, err := c.GetWorkstation(h.Context(), &wspb.GetWorkstationRequest{Name: cluster + "/workstationConfigs/cfg/workstations/ws"})
	if err != nil || ws.GetEnv()["A"] != "1" || ws.GetState() != wspb.Workstation_STATE_STOPPED {
		t.Fatalf("after apply, GetWorkstation = %v, %v", ws, err)
	}
	if host := strings.TrimSpace(m.stdout("output", "-raw", "host")); host != ws.GetHost() || host == "" {
		t.Errorf("host output = %q, want %q", host, ws.GetHost())
	}
	m.planClean()
	m.write(module("b", 3600))
	m.apply()
	if cfg, err = c.GetWorkstationConfig(h.Context(), &wspb.GetWorkstationConfigRequest{Name: cluster + "/workstationConfigs/cfg"}); err != nil ||
		cfg.GetIdleTimeout().AsDuration() != time.Hour || cfg.GetLabels()["env"] != "b" {
		t.Errorf("after the update, GetWorkstationConfig = %v, %v", cfg, err)
	}
	if cl, err := c.GetWorkstationCluster(h.Context(), &wspb.GetWorkstationClusterRequest{Name: cluster}); err != nil || cl.GetLabels()["env"] != "b" {
		t.Errorf("after the update, GetWorkstationCluster = %v, %v", cl, err)
	}
	m.planClean()
	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	_, err = c.GetWorkstationCluster(h.Context(), &wspb.GetWorkstationClusterRequest{Name: cluster})
	wsWantCode(t, "GetWorkstationCluster after destroy", err, codes.NotFound)
}
