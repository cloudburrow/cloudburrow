//go:build browser

package browser

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/alloydbconn"
	"github.com/jackc/pgx/v5"
	"golang.org/x/oauth2"
)

// TestAlloyDBPoolMetricsThroughThePage2261 (#2261), in the sql shard. A
// cluster made on the Create cluster page with public IP, its primary
// given Managed Connection Pooling with Edit instance, and a client
// through the AlloyDB Go connector at the public IP, which the
// connectors' pooler pools: Metrics explorer lists
// the four database/conn_pool metrics under the AlloyDB Database resource
// (Google: "You can view these metrics using the Metrics Explorer") and
// tables client_connections' ACTIVE and WAITING series of the pooler for
// the postgres database. The screen meets WCAG 2.1 AA.
func TestAlloyDBPoolMetricsThroughThePage2261(t *testing.T) {
	needService(t, "alloydb")
	needService(t, "monitoring-explorer")
	project := uniqueProject(t)
	cluster := "projects/" + project + "/locations/us-central1/clusters/mcp-cl"
	detail := func() string {
		t.Helper()
		q := url.Values{"project": {project}, "name": {cluster}}
		code, body := consoleDo(t, http.MethodGet, "/api/detail/alloydb?"+q.Encode(), "")
		if code != http.StatusOK {
			t.Fatalf("read the cluster through the console API = %d: %s", code, body)
		}
		return body
	}
	ready := func(what string) {
		t.Helper()
		deadline := time.Now().Add(8 * time.Minute)
		for d := detail(); !strings.Contains(d, `"Ready"`) || strings.Contains(d, `"Creating"`) || strings.Contains(d, `"Updating"`) ||
			strings.Contains(d, `{"label":"Status","value":"Maintenance"}`) || !strings.Contains(d, what); d = detail() {
			if time.Now().After(deadline) {
				t.Fatalf("the cluster is not ready with %s: %s", what, d)
			}
			time.Sleep(2 * time.Second)
		}
	}

	// The tab outlives the waits below (a create, a restart with the
	// pooler, a sample a minute): three minutes ran out on a loaded runner
	// (main CI 47412096122, sql 18/22, 184 s).
	p := openWithin(t, 15*time.Minute)
	p.navigate("/alloydb/clusters/create?project=" + project)
	p.waitFor(`document.getElementById("f-clusterId") !== null`)
	// Enable Public IP: the test's client is outside the cluster's VPC
	// network, whose private services access range the primary's
	// ip_address is taken from (#2448), so the connector reaches it at
	// its public IP, as Google's does (connect-public-ip).
	alloyDBSubmitCluster(p, map[string]string{"clusterId": "mcp-cl", "password": "burrow-pw", "version": "POSTGRES_16", "instanceId": "primary",
		"publicIp": "true"})
	p.waitFor(listedRow("/alloydb/clusters", "mcp-cl"))
	t.Cleanup(func() {
		b, _ := json.Marshal(map[string]any{"Path": []string{cluster}, "Action": "delete", "Values": map[string]string{}})
		_, _ = consoleDo(t, http.MethodPost, "/api/actions/alloydb?project="+url.QueryEscape(project), string(b))
	})
	ready("primary")
	b, _ := json.Marshal(map[string]any{"Path": []string{cluster}, "Action": "edit-instance",
		"Values": map[string]string{"instance": "primary", "cpu": "2", "pooling": "true", "publicIp": "true"}})
	if code, body := consoleDo(t, http.MethodPost, "/api/actions/alloydb?project="+url.QueryEscape(project), string(b)); code != http.StatusOK {
		t.Fatalf("edit-instance with pooling = %d: %s", code, body)
	}
	// The update restarts the instance: wait, through the Admin API, until
	// it is READY again with its pooler.
	instance := cluster + "/instances/primary"
	for deadline := time.Now().Add(5 * time.Minute); ; {
		var in struct {
			State                string `json:"state"`
			ConnectionPoolConfig struct {
				Enabled bool `json:"enabled"`
			} `json:"connectionPoolConfig"`
			PublicIPAddress string `json:"publicIpAddress"`
		}
		if r, err := instanceHTTP.Get("http://" + endpoint(t, envAlloyDBBrowser) + "/v1/" + instance); err == nil {
			_ = json.NewDecoder(r.Body).Decode(&in)
			r.Body.Close()
		}
		if in.State == "READY" && in.ConnectionPoolConfig.Enabled && in.PublicIPAddress != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the primary is %s, pooling %v, public IP %q, 5 minutes after Edit instance", in.State, in.ConnectionPoolConfig.Enabled, in.PublicIPAddress)
		}
		time.Sleep(3 * time.Second)
	}

	// A client through the connector, held open while the sampler reads
	// the connectors' pooler.
	conn := alloyDBPoolClient(t, instance)
	var one int
	if err := conn.QueryRow(context.Background(), "SELECT 1", pgx.QueryExecModeSimpleProtocol).Scan(&one); err != nil {
		t.Fatal(err)
	}

	metric := "alloydb.googleapis.com/database/conn_pool/client_connections"
	filter := `resource.labels.cluster_id = "mcp-cl" AND resource.labels.instance_id = "primary" AND resource.labels.database = "postgres"`
	explorer := "/monitoring/metrics-explorer?project=" + url.QueryEscape(project) + "&resource=" + url.QueryEscape("alloydb.googleapis.com/Database") +
		"&metric=" + url.QueryEscape(metric) + "&filter=" + url.QueryEscape(filter)
	p.navigate(explorer)
	p.waitFor(fmt.Sprintf(`[...document.querySelectorAll("#explorer-metric option")].some((o) => o.value === %q)`, metric))
	var metrics []string
	p.eval(`[...document.querySelectorAll("#explorer-metric option")].map((o) => o.value)`, &metrics)
	for _, want := range []string{"client_connections", "server_connections", "num_pools", "client_connections_avg_wait_time"} {
		if !contains(metrics, "alloydb.googleapis.com/database/conn_pool/"+want) {
			t.Errorf("Metrics explorer's Database metrics lack conn_pool/%s: %v", want, metrics)
		}
	}
	// Sampled every 60 seconds: reload until the pooler's series show.
	for deadline := time.Now().Add(4 * time.Minute); ; {
		var rows []string
		p.eval(`[...document.querySelectorAll("#view .explorer-table tbody tr")].map((r) => r.textContent)`, &rows)
		all := strings.Join(rows, "|")
		if strings.Contains(all, "ACTIVE") && strings.Contains(all, "WAITING") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("Metrics explorer shows no ACTIVE and WAITING client_connections for the primary's postgres database: %q", rows)
		}
		time.Sleep(15 * time.Second)
		p.navigate(explorer)
		p.waitFor(fmt.Sprintf(`[...document.querySelectorAll("#explorer-metric option")].some((o) => o.value === %q)`, metric))
	}

	auditScreens(t, []a11yPage{
		{"AlloyDB connection pooling in Metrics explorer", explorer, settled + ` && document.querySelector("#view .explorer-table tbody tr") !== null`, ""},
	})
}

// alloyDBPoolClient is a connection as postgres to instance through the
// official AlloyDB Go connector, closed when the test ends.
func alloyDBPoolClient(t *testing.T, instance string) *pgx.Conn {
	t.Helper()
	// The Admin API calls present a token the instance issued (#3413).
	ts := oauth2.StaticTokenSource(&oauth2.Token{AccessToken: instanceBearer(t), Expiry: time.Now().Add(25 * time.Minute)})
	opts := []alloydbconn.Option{
		alloydbconn.WithAdminAPIEndpoint("http://" + endpoint(t, envAlloyDBBrowser)),
		alloydbconn.WithTokenSource(ts),
		alloydbconn.WithOptOutOfBuiltInTelemetry(),
		// An HTTP client keeps the connector's own Cloud Monitoring
		// client from starting, so nothing leaves the machine (the compat
		// suite's alloyDBDialer). The connector uses it as it is, without
		// the token source, so it presents the token itself.
		alloydbconn.WithHTTPClient(&http.Client{Transport: &oauth2.Transport{Source: ts, Base: &http.Transport{}}}),
		// The host is outside the cluster's VPC network: the instance's
		// public IP (the compat suite's alloyDBDialer, #2455).
		alloydbconn.WithDefaultDialOptions(alloydbconn.WithPublicIP()),
	}
	if listener := os.Getenv("CLOUDBURROW_TEST_ALLOYDB_CONNECTOR"); listener != "" {
		// The connector dials the instance's public IP at 5433, where the
		// instance serves on the moved listener's port: only the port is
		// redirected, so the server certificate still names the address
		// dialed (127.0.0.2 onwards on Linux, #3379).
		_, lport, err := net.SplitHostPort(listener)
		if err != nil {
			t.Fatalf("CLOUDBURROW_TEST_ALLOYDB_CONNECTOR %q: %v", listener, err)
		}
		opts = append(opts, alloydbconn.WithDialFunc(func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, _ := net.SplitHostPort(addr)
			if port != "5433" {
				return nil, fmt.Errorf("the connector dialed %s, want port 5433", addr)
			}
			return (&net.Dialer{}).DialContext(ctx, network, net.JoinHostPort(host, lport))
		}))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	d, err := alloydbconn.NewDialer(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	cfg, err := pgx.ParseConfig("user=postgres password=burrow-pw dbname=postgres sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	cfg.DialFunc = func(ctx context.Context, _, _ string) (net.Conn, error) { return d.Dial(ctx, instance) }
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("connecting to %s through the connector: %v", instance, err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	return conn
}
