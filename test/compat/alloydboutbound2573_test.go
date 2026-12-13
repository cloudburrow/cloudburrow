//go:build compat

package compat

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// covers: google.cloud.alloydb.v1.AlloyDBAdmin/UpdateInstance, google.cloud.alloydb.v1.AlloyDBAdmin/GetInstance
//
// TestAlloyDBOutboundPublicIP2573 (#2573): outbound public IP is the
// instance's way out, as connect-public-ip and connection-overview say
// ("so your database can initiate connections to external sources";
// "query data from an external database within AlloyDB using foreign
// data wrappers", re-read 2026-12-07). The external source is a
// PostgreSQL server this test starts on this machine (a fake, speaking
// the protocol as far as dblink needs), outside the instance's network:
// nothing on the internet is reached. Through the official Go client and
// connector, and pgx:
//   - a primary created without outbound public IP has no outbound
//     addresses, and dblink to the source does not connect while the
//     source sees no connection: the connect hangs until the session's
//     statement_timeout (10 s) cancels it, since PostgreSQL 17+'s dblink
//     connects asynchronously and does not apply libpq's connect_timeout,
//     so a dropped SYN waits out TCP's retries; dblink to the server itself
//     (loopback) still works;
//   - with enable_outbound_public_ip set (UpdateInstance, mask
//     network_config.enable_outbound_public_ip) the instance has two
//     outbound_public_ip_addresses and dblink reaches the source, which
//     answers with the address it saw the connection from; that is this
//     machine's address for the kind node, not one of the two (UNVERIFIED,
//     2026-12-07: they are documentation addresses nothing here sends
//     from), and is logged;
//   - turned off again, dblink fails again, the addresses gone.
func TestAlloyDBOutboundPublicIP2573(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvAlloyDB)
	if exec.Command("docker", "info").Run() != nil {
		t.Skip("docker is not available to find where pods reach this machine")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 7*time.Minute)
	t.Cleanup(cancel)
	src := startOutboundTarget(ctx, t)
	c := alloyDBClients(t, h)["grpc"]
	_, primary := alloyDBCluster(ctx, t, h, c, "us-central1", "adout", nil)
	if primary.GetNetworkConfig().GetEnableOutboundPublicIp() || len(primary.GetOutboundPublicIpAddresses()) != 0 {
		t.Fatalf("a primary created without outbound public IP: %v, addresses %q", primary.GetNetworkConfig(), primary.GetOutboundPublicIpAddresses())
	}
	pg := alloyDBConn(ctx, t, alloyDBDialer(t, h), primary.GetName(), "postgres", "burrow-pw")
	alloyDBExec(ctx, t, pg, "CREATE EXTENSION IF NOT EXISTS dblink")
	probe := func() (string, error) {
		var from string
		qctx, qcancel := context.WithTimeout(ctx, 30*time.Second)
		defer qcancel()
		err := pg.QueryRow(qctx, fmt.Sprintf("SELECT source FROM dblink('host=%s port=%d user=probe password=outbound-pw dbname=probe sslmode=disable connect_timeout=5', 'SELECT source') AS r(source text)",
			src.dial, src.port), pgx.QueryExecModeSimpleProtocol).Scan(&from)
		return from, err
	}
	// blocked waits (at most a minute, as the policy reaches the node) for
	// a dblink that cannot connect: refused ("could not"), or still
	// connecting when the server's statement_timeout cancels it (57014),
	// since dblink's asynchronous connect ignores connect_timeout. The
	// server cancels the statement, so the session stays usable.
	blocked := func(what string) {
		t.Helper()
		alloyDBExec(ctx, t, pg, "SET statement_timeout = '10s'")
		defer alloyDBExec(ctx, t, pg, "RESET statement_timeout")
		for deadline := time.Now().Add(time.Minute); ; {
			n := src.connections()
			from, err := probe()
			var pe *pgconn.PgError
			refused := err != nil && (strings.Contains(err.Error(), "could not") || errors.As(err, &pe) && pe.Code == "57014")
			if refused && src.connections() == n {
				t.Logf("%s: dblink to %s:%d: %v", what, src.dial, src.port, err)
				return
			}
			if time.Now().After(deadline) {
				t.Errorf("%s: dblink to an external host: %q, %v (the host saw %d connections); want it not to connect", what, from, err, src.connections())
				return
			}
			time.Sleep(2 * time.Second)
		}
	}
	update := func(on bool) *alloydbpb.Instance {
		t.Helper()
		op, err := c.UpdateInstance(ctx, &alloydbpb.UpdateInstanceRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"network_config.enable_outbound_public_ip"}},
			Instance: &alloydbpb.Instance{Name: primary.GetName(), NetworkConfig: &alloydbpb.Instance_InstanceNetworkConfig{EnableOutboundPublicIp: on}}})
		if err != nil {
			t.Fatal(err)
		}
		in, err := waitLRO(ctx, op)
		if err != nil {
			t.Fatal(err)
		}
		return in
	}

	blocked("without outbound public IP")
	var self int
	if err := pg.QueryRow(ctx, "SELECT n FROM dblink('host=127.0.0.1 port=5432 dbname=postgres user=postgres password=burrow-pw', 'SELECT 6 * 7') AS r(n int)",
		pgx.QueryExecModeSimpleProtocol).Scan(&self); err != nil || self != 42 {
		t.Errorf("dblink to the instance itself without outbound public IP: %d, %v", self, err)
	}

	in := update(true)
	out := in.GetOutboundPublicIpAddresses()
	if !in.GetNetworkConfig().GetEnableOutboundPublicIp() || len(out) != 2 {
		t.Errorf("outbound public IP on: %v, addresses %q; want two", in.GetNetworkConfig(), out)
	}
	for deadline := time.Now().Add(time.Minute); ; {
		from, err := probe()
		if err == nil {
			if net.ParseIP(from) == nil || !src.saw(from) {
				t.Errorf("the external host answered %q, not an address it saw (%v)", from, src.sources())
			}
			t.Logf("with outbound public IP %q, the external host at %s:%d saw the connection from %s", out, src.dial, src.port, from)
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("with outbound public IP, dblink to the external host: %v", err)
		}
		time.Sleep(2 * time.Second)
	}

	in = update(false)
	if in.GetNetworkConfig().GetEnableOutboundPublicIp() || len(in.GetOutboundPublicIpAddresses()) != 0 {
		t.Errorf("outbound public IP off: %v, addresses %q", in.GetNetworkConfig(), in.GetOutboundPublicIpAddresses())
	}
	blocked("outbound public IP turned off")
}

// outboundTarget is a PostgreSQL server on this machine that answers any
// query with the address the connection came from: an external database
// for an instance's dblink.
type outboundTarget struct {
	dial string // the address pods dial it at
	port int
	mu   sync.Mutex
	from []string
}

func (o *outboundTarget) connections() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.from)
}

func (o *outboundTarget) sources() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string(nil), o.from...)
}

func (o *outboundTarget) saw(ip string) bool {
	for _, f := range o.sources() {
		if f == ip {
			return true
		}
	}
	return false
}

// startOutboundTarget listens where the instance's pods reach this
// machine (cmd/cloudburrow/clusterhost.go's discovery): on Docker Desktop
// at the host's loopback, which host.docker.internal is; on Docker Engine
// at the kind network's gateway. Its port is one of 29700-29799.
func startOutboundTarget(ctx context.Context, t *testing.T) *outboundTarget {
	t.Helper()
	listen, dial := "", ""
	// On Docker Engine the node is not asked (#2871): the gateway is used.
	if cluster := strings.TrimSpace(os.Getenv("CLOUDBURROW_TEST_CLUSTER")); cluster != "" && nodeMayAskHostDockerInternal(ctx) {
		if out, err := exec.CommandContext(ctx, "docker", "exec", cluster+"-control-plane", "getent", "ahostsv4", "host.docker.internal").Output(); err == nil {
			if f := strings.Fields(string(out)); len(f) > 0 && net.ParseIP(f[0]) != nil {
				listen, dial = "127.0.0.1", f[0]
			}
		}
	}
	if dial == "" {
		out, err := exec.CommandContext(ctx, "docker", "network", "inspect", "kind", "--format", "{{range .IPAM.Config}}{{.Gateway}} {{end}}").Output()
		if err != nil {
			t.Fatalf("the kind network's gateway: %v", err)
		}
		for _, f := range strings.Fields(string(out)) {
			if ip := net.ParseIP(f); ip != nil && ip.To4() != nil {
				listen, dial = f, f
				break
			}
		}
	}
	if dial == "" {
		t.Fatal("no address where pods reach this machine")
	}
	var ln net.Listener
	o := &outboundTarget{dial: dial}
	for p := 29700; p < 29800 && ln == nil; p++ {
		if l, err := net.Listen("tcp", net.JoinHostPort(listen, fmt.Sprint(p))); err == nil {
			ln, o.port = l, p
		}
	}
	if ln == nil {
		t.Fatalf("no free port in 29700-29799 on %s", listen)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go o.serve(c)
		}
	}()
	return o
}

// serve answers one connection: no SSL, a cleartext password (dblink
// requires one), and each query, after a SET, a row of the connection's
// source address.
func (o *outboundTarget) serve(c net.Conn) {
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(time.Minute))
	host, _, _ := net.SplitHostPort(c.RemoteAddr().String())
	o.mu.Lock()
	o.from = append(o.from, host)
	o.mu.Unlock()
	be := pgproto3.NewBackend(c, c)
	for {
		msg, err := be.ReceiveStartupMessage()
		if err != nil {
			return
		}
		if _, ok := msg.(*pgproto3.StartupMessage); ok {
			break
		}
		switch msg.(type) {
		case *pgproto3.SSLRequest, *pgproto3.GSSEncRequest:
			if _, err := c.Write([]byte("N")); err != nil {
				return
			}
		default:
			return
		}
	}
	be.Send(&pgproto3.AuthenticationCleartextPassword{})
	if be.Flush() != nil || be.SetAuthType(pgproto3.AuthTypeCleartextPassword) != nil {
		return
	}
	msg, err := be.Receive()
	if err != nil {
		return
	}
	if pw, ok := msg.(*pgproto3.PasswordMessage); !ok || pw.Password != "outbound-pw" {
		be.Send(&pgproto3.ErrorResponse{Severity: "FATAL", Code: "28P01", Message: "password authentication failed"})
		_ = be.Flush()
		return
	}
	be.Send(&pgproto3.AuthenticationOk{})
	for k, v := range map[string]string{"server_version": "16.0", "server_encoding": "UTF8", "client_encoding": "UTF8",
		"standard_conforming_strings": "on", "DateStyle": "ISO, MDY", "integer_datetimes": "on"} {
		be.Send(&pgproto3.ParameterStatus{Name: k, Value: v})
	}
	be.Send(&pgproto3.BackendKeyData{ProcessID: 1, SecretKey: []byte{0, 0, 0, 1}})
	be.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	if be.Flush() != nil {
		return
	}
	for {
		msg, err := be.Receive()
		if err != nil {
			return
		}
		switch m := msg.(type) {
		case *pgproto3.Query:
			if strings.HasPrefix(strings.ToLower(strings.TrimSpace(m.String)), "set ") {
				be.Send(&pgproto3.CommandComplete{CommandTag: []byte("SET")})
			} else {
				be.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{{Name: []byte("source"), DataTypeOID: 25, DataTypeSize: -1, TypeModifier: -1}}})
				be.Send(&pgproto3.DataRow{Values: [][]byte{[]byte(host)}})
				be.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
			}
			be.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
			if be.Flush() != nil {
				return
			}
		case *pgproto3.Terminate:
			return
		default:
			be.Send(&pgproto3.ErrorResponse{Severity: "ERROR", Code: "0A000", Message: fmt.Sprintf("%T is not served", m)})
			be.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
			if be.Flush() != nil {
				return
			}
		}
	}
}
