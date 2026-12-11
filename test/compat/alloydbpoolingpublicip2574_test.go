//go:build compat

package compat

import (
	"context"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"github.com/jackc/pgx/v5"
)

// covers: google.cloud.alloydb.v1.AlloyDBAdmin/CreateInstance, google.cloud.alloydb.v1.AlloyDBAdmin/GetInstance
//
// TestAlloyDBPoolingNotOverPublicIP2574 (#2574): "Managed connection
// pooling isn't supported for public IP connections"
// (docs.cloud.google.com/alloydb/docs/configure-managed-connection-pooling,
// re-read 2026-12-07). A primary created through the official Go client
// with public IP, the host's network authorized, and managed connection
// pooling on:
//   - pgx at the public IP's 5432 is served (an authorized network);
//   - pgx at the public IP's 6432 is reset before anything is read, though
//     the network is authorized (how Google answers is UNVERIFIED: no
//     message is documented; a reset is a port nothing listens on);
//   - pgx at the private IP's 6432 (the host port the console's Instances
//     list shows for the pooler) is pooled: with max_pool_size 1, in
//     transaction mode, two clients' statements run on one backend;
//   - the official Go connector still reaches the instance, pooled.
func TestAlloyDBPoolingNotOverPublicIP2574(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvAlloyDB)
	if alloyDBComputeAddr(h) == "" {
		// Without private services access the public IP is the instance's
		// only address, and nothing tells a public connection apart.
		t.Skip("Compute Engine is not served: no private services access, so no separate public IP")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	t.Cleanup(cancel)
	c := alloyDBClients(t, h)["grpc"]
	name, primary := alloyDBCluster(ctx, t, h, c, "us-central1", "adpoolpub", &alloydbpb.Instance{
		ConnectionPoolConfig: &alloydbpb.Instance_ConnectionPoolConfig{Enabled: true,
			Flags: map[string]string{"pool_mode": "transaction", "max_pool_size": "1"}}})
	in, err := c.GetInstance(ctx, &alloydbpb.GetInstanceRequest{Name: primary.GetName()})
	if err != nil {
		t.Fatal(err)
	}
	if !in.GetNetworkConfig().GetEnablePublicIp() || in.GetPublicIpAddress() == "" || in.GetPublicIpAddress() == in.GetIpAddress() ||
		!in.GetConnectionPoolConfig().GetEnabled() || in.GetConnectionPoolConfig().GetPoolerCount() != 1 {
		t.Fatalf("the primary: public IP %v at %q (private %q), pooling %v; want public IP apart from the private IP, and pooling",
			in.GetNetworkConfig().GetEnablePublicIp(), in.GetPublicIpAddress(), in.GetIpAddress(), in.GetConnectionPoolConfig())
	}

	direct, pooler := alloyDBInstancePorts(t, h, name, in)
	publicPooler := alloyDBInstanceFields(t, h, name, in)["Port 6432 (public IP, not pooled)"]
	t.Logf("the public IP's 5432 is at %s, its 6432 at %s; the private IP's 6432 at %s", direct, publicPooler, pooler)
	if !strings.Contains(publicPooler, ":") || publicPooler == pooler {
		t.Fatalf("the console's Instances list: the public IP's 6432 %q, the pooler %q; want the public IP's apart", publicPooler, pooler)
	}

	var one int
	if err := alloyDBDirectAt(ctx, t, direct, "postgres", "burrow-pw", "require").QueryRow(ctx, "SELECT 1").Scan(&one); err != nil || one != 1 {
		t.Errorf("the public IP's 5432 from an authorized network: %d, %v", one, err)
	}
	for _, mode := range []string{"require", "disable"} {
		dctx, dcancel := context.WithTimeout(ctx, 15*time.Second)
		conn, err := alloyDBDirectErrAt(dctx, publicPooler, "postgres", "burrow-pw", mode)
		dcancel()
		if err == nil {
			_ = conn.Close(ctx)
			t.Errorf("the public IP's 6432 (sslmode=%s): accepted, want refused", mode)
		} else if !strings.Contains(err.Error(), "reset") {
			t.Errorf("the public IP's 6432 (sslmode=%s): %v, want the connection reset", mode, err)
		}
	}

	x := alloyDBDirectAt(ctx, t, pooler, "postgres", "burrow-pw", "require")
	y := alloyDBDirectAt(ctx, t, pooler, "postgres", "burrow-pw", "require")
	if px, py := alloyDBBackend(ctx, t, x), alloyDBBackend(ctx, t, y); px != py {
		t.Errorf("two clients on the private IP's 6432 ran on backends %d and %d; want one, pooled", px, py)
	}

	d := alloyDBDialer(t, h)
	a := alloyDBConn(ctx, t, d, primary.GetName(), "postgres", "burrow-pw")
	if err := a.QueryRow(ctx, "SELECT 1", pgx.QueryExecModeSimpleProtocol).Scan(&one); err != nil || one != 1 {
		t.Errorf("the connector: %d, %v", one, err)
	}
}
