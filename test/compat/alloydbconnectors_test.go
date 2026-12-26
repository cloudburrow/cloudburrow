//go:build compat

package compat

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
)

// EnvAlloyDBTLS points at the AlloyDB Admin API over TLS, which the Java
// and Python connectors need (they open only TLS channels); EnvAlloyDBCA
// names the file holding its certificate authority's certificate.
const (
	EnvAlloyDBTLS = "CLOUDBURROW_TEST_ALLOYDB_TLS"
	EnvAlloyDBCA  = "CLOUDBURROW_TEST_ALLOYDB_CA"
)

// TestAlloyDBConnectorsSendRealSQL (#2191): Google's own AlloyDB clients,
// each at a pinned release, write and read rows on an instance's primary,
// with no connection attempt off the machine:
//
//   - the Python connector (google-cloud-alloydb-connector 1.15.0, pg8000)
//     and the Java connector (alloydb-jdbc-connector 1.4.1, PostgreSQL
//     JDBC), through the admin API over TLS, and the connectors' listener
//     at port 5433 of the public IP GetConnectionInfo reports;
//   - the AlloyDB Auth Proxy (a pinned commit of its main branch after
//     v1.18.0, with alloydbconn v1.21.0, so --disable-built-in-telemetry
//     leaves no Cloud Monitoring client; testdata/alloydbconnectors/
//     Dockerfile, --public-ip), through the plaintext admin API, with
//     pg8000 at its local port.
//
// Any attempt at Google's telemetry (monitoring.googleapis.com, or
// cloudtrace) fails the client that made it, as every other attempt does:
// each client is run with its built-in telemetry off.
//
// Each asks for the public IP, as an application outside the cluster's
// VPC network must on Google (#2462): the network has private services
// access, so the primary's ip_address is a private IP of its range.
//
// They run in a container on an internal Docker network, with no route
// out, as TestServedClientsSendNothingOffTheMachine's clients do: the sink
// counts every attempt to leave, and a control attempt proves the count.
// The Go connector then reads the three clients' rows back.
// covers: google.cloud.alloydb.v1.AlloyDBAdmin/GetConnectionInfo, google.cloud.alloydb.v1.AlloyDBAdmin/GenerateClientCertificate
func TestAlloyDBConnectorsSendRealSQL(t *testing.T) {
	h := New(t)
	if runtime.GOOS == "windows" {
		t.Skip("the no-egress container needs Linux containers")
	}
	tlsAddr := h.Endpoint(EnvAlloyDBTLS)
	ca := strings.TrimSpace(os.Getenv(EnvAlloyDBCA))
	if ca == "" {
		t.Skipf("%s is not set", EnvAlloyDBCA)
	}
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker is not installed")
	}
	api := h.Endpoint(EnvAlloyDB)
	c := alloyDBClients(t, h)["grpc"]
	ctx := alloyDBWait(t)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()

	cluster, primary := alloyDBCluster(ctx, t, h, c, "us-central1", "conn", nil)
	info, err := c.GetConnectionInfo(ctx, &alloydbpb.GetConnectionInfoRequest{Parent: primary.GetName()})
	if err != nil {
		t.Fatal(err)
	}
	// The clients outside the VPC network dial the primary's public IP
	// (#2462), which alloyDBCluster enables: on a network with private
	// services access (alloyDBPeered), its ip_address is a private IP of
	// that range, reached only from the network, as on Google.
	if psa := alloyDBPeered(t, h, h.Project()); psa != nil && !psa.Contains(net.ParseIP(info.GetIpAddress())) {
		t.Errorf("the primary's ip_address %q is not in the private services access range %s", info.GetIpAddress(), psa)
	}
	ip := net.ParseIP(info.GetPublicIpAddress())
	if ip == nil || ip.To4() == nil || !ip.IsLoopback() {
		t.Fatalf("the primary's public IP is %q: the container reaches only IPv4 loopback addresses "+
			"(start the instance without CLOUDBURROW_ALLOYDB_INSTANCE_ADDRESSES=::1)", info.GetPublicIpAddress())
	}
	// The instance's own address, on the moved listener's port when it
	// has moved (#3379): its server certificate names that address.
	connector := alloyDBConnectorAddress(t, ip.String())

	image, dir := alloyDBConnectorsImage(ctx, t)
	pem, err := os.ReadFile(ca)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ca.pem"), pem, 0o644); err != nil {
		t.Fatal(err)
	}

	suffix := fmt.Sprint(time.Now().UnixNano() % 1e9)
	network, relay := "cb-adbconn-"+suffix, "cb-adbconn-relay-"+suffix
	if b, err := exec.CommandContext(ctx, "docker", "network", "create", "--internal", network).CombinedOutput(); err != nil {
		t.Fatalf("create the internal network: %v\n%s", err, b)
	}
	t.Cleanup(func() { _ = exec.Command("docker", "network", "rm", network).Run() })
	args := []string{"run", "--pull=never", "-d", "--name", relay, "-v", dir + ":/egress:ro", "--entrypoint", "/egress/sink"}
	hostIP := "127.0.0.1"
	if runtime.GOOS == "linux" {
		hostIP = bridgeGateway(ctx, t)
		args = append(args, "--add-host", "host.docker.internal:"+hostIP)
	}
	// Each container address is served at the relay on the port of the
	// host forwarder to the instance's address.
	targets := map[string]string{api: api, tlsAddr: tlsAddr, connector: net.JoinHostPort(ip.String(), "5433")}
	var forwards []string
	args = append(args, image)
	for host, inContainer := range targets {
		_, apiPort, _ := net.SplitHostPort(inContainer)
		if inContainer == api || inContainer == tlsAddr {
			inContainer = "127.0.0.1:" + apiPort
		}
		p := hostForwarder(t, hostIP, host)
		args = append(args, "-forward", "0.0.0.0:"+p+"=host.docker.internal:"+p)
		forwards = append(forwards, inContainer+"="+p)
	}
	if b, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput(); err != nil {
		t.Fatalf("start the relay: %v\n%s", err, b)
	}
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", "-v", relay).Run() })
	if b, err := exec.CommandContext(ctx, "docker", "network", "connect", "--alias", "relay", network, relay).CombinedOutput(); err != nil {
		t.Fatalf("connect the relay: %v\n%s", err, b)
	}

	_, apiPort, _ := net.SplitHostPort(api)
	_, tlsPort, _ := net.SplitHostPort(tlsAddr)
	for _, client := range []string{"go", "python", "java", "proxy"} {
		t.Run(client, func(t *testing.T) {
			// The Admin API's token, one the instance issued (#3413), from
			// docker's own environment: not on the command line.
			tok, err := theInstanceToken(ctx)
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(ctx, "docker", "run", "--pull=never", "--rm", "--network", network, "--cap-add", "NET_ADMIN",
				"-v", dir+":/egress:ro",
				"-e", "EGRESS_FORWARDS="+strings.Join(forwards, " "),
				"-e", "ADB_INSTANCE="+primary.GetName(),
				"-e", "ADB_API=127.0.0.1:"+apiPort,
				"-e", "ADB_TLS=127.0.0.1:"+tlsPort,
				"-e", "ADB_TOKEN",
				"-e", "ADB_PASSWORD=burrow-pw",
				"--entrypoint", "bash", image, "/egress/run.sh", "self", client)
			cmd.Env = append(os.Environ(), "ADB_TOKEN="+tok)
			out, err := cmd.CombinedOutput()
			if err != nil || !strings.Contains(string(out), "DONE") {
				t.Fatalf("the %s probe: %v\n%s", client, err, out)
			}
			control, ok := false, false
			var attempts []string
			for _, l := range strings.Split(string(out), "\n") {
				switch {
				case l == "EGRESS tcp 192.0.2.1:443":
					control = true
				case strings.HasPrefix(l, "EGRESS "):
					attempts = append(attempts, strings.TrimPrefix(l, "EGRESS "))
				case l == "OK "+client+" 1":
					ok = true
				}
			}
			if !control {
				t.Fatalf("the control connection to 192.0.2.1 was not counted, so the count proves nothing:\n%s", out)
			}
			if !ok {
				t.Errorf("the %s client did not write and read its row", client)
			}
			for _, a := range attempts {
				if telemetryAttempt(a) {
					t.Errorf("the %s client tried Google's telemetry (stopped in the container): %s; "+
						"its built-in telemetry must be off (docs/alloydb.md)", client, a)
					continue
				}
				t.Errorf("the %s client tried to leave the machine (stopped in the container): %s", client, a)
			}
			if t.Failed() {
				t.Logf("the container's output:\n%s", out)
			}
		})
	}

	conn := alloyDBConn(ctx, t, alloyDBDialer(t, h), primary.GetName(), "postgres", "burrow-pw")
	var clients string
	if err := conn.QueryRow(ctx, "SELECT string_agg(client, ',' ORDER BY client) FROM connector_probe").Scan(&clients); err != nil {
		t.Fatal(err)
	}
	if clients != "go,java,proxy,python" {
		t.Errorf("rows on %s: %q, want go,java,proxy,python", cluster, clients)
	}
}

// alloyDBConnectorsImage builds the connectors' image
// (testdata/alloydbconnectors, tagged by its files' hash, prebuiltTestImage)
// and a directory holding the sink, built for the daemon's architecture,
// and the probes, to mount at /egress.
func alloyDBConnectorsImage(ctx context.Context, t *testing.T) (string, string) {
	t.Helper()
	// Built once a CI run, by the test-images job (#2806).
	image, src := prebuiltTestImage(ctx, t, "alloydbconnectors")
	arch, err := exec.CommandContext(ctx, "docker", "version", "--format", "{{.Server.Arch}}").Output()
	if err != nil {
		t.Fatalf("docker version: %v", err)
	}
	dir := t.TempDir()
	for out, pkg := range map[string]string{"sink": "./testdata/egress/sink", "goprobe": "./testdata/alloydbconnectors/goprobe"} {
		build := exec.CommandContext(ctx, "go", "build", "-o", filepath.Join(dir, out), pkg)
		build.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+strings.TrimSpace(string(arch)), "CGO_ENABLED=0")
		if b, err := build.CombinedOutput(); err != nil {
			t.Fatalf("build %s: %v\n%s", pkg, err, b)
		}
	}
	for _, f := range []string{"run.sh", "probe_connector.py", "probe_proxy.py", "Probe.java"} {
		b, err := os.ReadFile(filepath.Join(src, f))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, f), b, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return image, dir
}

// telemetryAttempt reports whether a sink EGRESS line is a lookup of
// Google's telemetry APIs (Cloud Monitoring, Cloud Trace). The connection
// that follows such a lookup fails the client too, as an attempt to leave.
func telemetryAttempt(a string) bool {
	for _, host := range []string{"monitoring.googleapis.com", "cloudtrace.googleapis.com"} {
		if strings.HasPrefix(a, "dns "+host+" ") {
			return true
		}
	}
	return false
}
