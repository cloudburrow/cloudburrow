//go:build compat

package compat

// external_search_fdw (#2317), AlloyDB's read-only foreign data wrapper
// over Elasticsearch, OpenSearch and Solr (docs.cloud.google.com/alloydb/
// docs/solr-search, elastic-search and opensearch, read 2026-12-01), on
// CloudBurrow's PostgreSQL engine, against Apache Solr (Apache-2.0) run on
// this machine, never a service on the internet.

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"os/exec"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"github.com/jackc/pgx/v5"
)

// alloyDBSolrImage is the Solr the check searches: the official image,
// Apache-2.0.
const alloyDBSolrImage = "solr:9.8.1-slim"

// alloyDBSolrSecurity is Solr's BasicAuthPlugin with its documented user
// solr, password SolrRocks (Solr's "Basic Authentication Plugin" page).
const alloyDBSolrSecurity = `{"authentication":{"blockUnknown":true,"class":"solr.BasicAuthPlugin",` +
	`"credentials":{"solr":"IV0EHq1OnNrj6gvRCwvFwTrZ1+z1oBbnQdiVC3otuq0= Ndd7LKvVBAaZIF0QAVi1ekCfAJXr1GGfLtRUXhgrF8c="}},` +
	`"authorization":{"class":"solr.RuleBasedAuthorizationPlugin","permissions":[{"name":"all","role":"admin"}],"user-role":{"solr":"admin"}}}`

// alloyDBSolr starts Solr with basic authentication and a collection docs
// of four documents on a free port of this machine, and answers its URL.
func alloyDBSolr(t *testing.T) string {
	t.Helper()
	port := 0
	for p := 29830; p < 29900; p++ {
		if l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p)); err == nil {
			_ = l.Close()
			port = p
			break
		}
	}
	if port == 0 {
		t.Fatal("no free port in 29830-29899 for Solr")
	}
	name := fmt.Sprintf("cb-compat-solr-%d", time.Now().UnixNano()%1e9)
	out, err := exec.Command("docker", "run", "-d", "--name", name, "-p", fmt.Sprintf("127.0.0.1:%d:8983", port),
		"-e", "SEC="+alloyDBSolrSecurity, "-e", "SOLR_JAVA_MEM=-Xms256m -Xmx256m", alloyDBSolrImage,
		"bash", "-c", `init-var-solr && printf %s "$SEC" > /var/solr/data/security.json && exec solr-precreate docs`).CombinedOutput()
	if err != nil {
		t.Fatalf("docker run %s: %v: %s", alloyDBSolrImage, err, out)
	}
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", "-v", name).Run() })
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	call := func(method, path, body string) (int, string) {
		req, _ := http.NewRequest(method, base+path, strings.NewReader(body))
		req.SetBasicAuth("solr", "SolrRocks")
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, err.Error()
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	deadline := time.Now().Add(3 * time.Minute)
	for {
		if code, _ := call("GET", "/solr/docs/admin/ping", ""); code == 200 {
			break
		}
		if time.Now().After(deadline) {
			logs, _ := exec.Command("docker", "logs", "--tail", "30", name).CombinedOutput()
			t.Fatalf("Solr did not answer in 3 minutes: %s", logs)
		}
		time.Sleep(time.Second)
	}
	if code, body := call("POST", "/solr/docs/schema", `{"add-field":[`+
		`{"name":"title","type":"text_general","stored":true,"multiValued":false},`+
		`{"name":"body","type":"text_general","stored":true,"multiValued":false},`+
		`{"name":"qubits","type":"pint","stored":true,"multiValued":false}]}`); code != 200 {
		t.Fatalf("Solr's schema API: %d %s", code, body)
	}
	if code, body := call("POST", "/solr/docs/update?commit=true", `[`+
		`{"id":"1","title":"Quantum computing","body":"quantum computers count qubits","qubits":100},`+
		`{"id":"2","title":"Search engines","body":"a search engine indexes documents","qubits":0},`+
		`{"id":"3","title":"Quantum supremacy","body":"a quantum advantage shown","qubits":105},`+
		`{"id":"4","title":"Cloud databases","body":"databases in the cloud, and a quantum one","qubits":20}]`); code != 200 {
		t.Fatalf("indexing Solr's documents: %d %s", code, body)
	}
	return base
}

// alloyDBCheckExternalSearch checks external_search_fdw on member (a
// member of alloydbsuperuser) on a primary of version: on 14 to 16 it is
// not available, as Google's extensions page lists it only on 17 and
// later; on 17 and 18, Google's Solr page's steps: the credentials as a
// base64 "username:password" secret made with the official Secret Manager
// client, CREATE EXTENSION, CREATE SERVER ... OPTIONS (server,
// search_provider 'solr', auth_mode 'secret_manager', auth_method
// 'Basic', secret_path), the user mapping and a foreign table of Solr's
// collection; a Lucene search with a filter and the filter sent to Solr
// (EXPLAIN VERBOSE); Google's Query DSL example's form (query, filter,
// sort) with LIMIT 1; every document read in pages of 2
// (pagination_num_results, Solr's cursorMark); the table read-only; a
// wrong secret answered with Solr's 401; and a server on the internet
// refused.
func alloyDBCheckExternalSearch(ctx context.Context, t *testing.T, h *Harness, member *pgx.Conn, version alloydbpb.DatabaseVersion) {
	want := "1.0"
	if version == alloydbpb.DatabaseVersion_POSTGRES_14 || version == alloydbpb.DatabaseVersion_POSTGRES_15 || version == alloydbpb.DatabaseVersion_POSTGRES_16 {
		want = "none"
	}
	if got := alloyDBScalar(ctx, t, member, "SELECT coalesce(max(default_version), 'none') FROM pg_available_extensions WHERE name = 'external_search_fdw'"); got != want {
		t.Fatalf("%s: external_search_fdw %s, want %s", version, got, want)
	}
	if want == "none" {
		if _, err := member.Exec(ctx, "CREATE EXTENSION external_search_fdw"); err == nil {
			t.Errorf("%s: CREATE EXTENSION external_search_fdw made it", version)
		}
		return
	}

	shardEndpoint(h, envCloudSQLSecrets, EnvSecrets)
	sm := secretsClient(t, h)
	solr := alloyDBSolr(t)
	parent := "projects/" + h.Project()
	secret := func(id, value string) string {
		if _, err := sm.CreateSecret(ctx, &secretmanagerpb.CreateSecretRequest{Parent: parent, SecretId: id,
			Secret: &secretmanagerpb.Secret{Replication: &secretmanagerpb.Replication{
				Replication: &secretmanagerpb.Replication_Automatic_{Automatic: &secretmanagerpb.Replication_Automatic{}}}}}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = sm.DeleteSecret(context.Background(), &secretmanagerpb.DeleteSecretRequest{Name: parent + "/secrets/" + id})
		})
		v, err := sm.AddSecretVersion(ctx, &secretmanagerpb.AddSecretVersionRequest{Parent: parent + "/secrets/" + id,
			Payload: &secretmanagerpb.SecretPayload{Data: []byte(value)}})
		if err != nil {
			t.Fatal(err)
		}
		return v.GetName()
	}
	suffix := time.Now().UnixNano() % 1e6
	good := secret(fmt.Sprintf("solr-%d", suffix), base64.StdEncoding.EncodeToString([]byte("solr:SolrRocks")))
	bad := secret(fmt.Sprintf("solr-bad-%d", suffix), base64.StdEncoding.EncodeToString([]byte("solr:wrong")))

	alloyDBExec(ctx, t, member, "CREATE EXTENSION external_search_fdw",
		fmt.Sprintf(`CREATE SERVER solr FOREIGN DATA WRAPPER external_search_fdw OPTIONS (
			server '%s', search_provider 'solr', auth_mode 'secret_manager', auth_method 'Basic', secret_path '%s')`, solr, good),
		"CREATE USER MAPPING FOR CURRENT_USER SERVER solr",
		`CREATE FOREIGN TABLE solr_t (metadata external_search_fdw_schema.OpaqueMetadata, id text, title text, body text, qubits integer)
			SERVER solr OPTIONS (remote_table_name 'docs')`)
	if v := alloyDBScalar(ctx, t, member, "SELECT extversion FROM pg_extension WHERE extname = 'external_search_fdw'"); v != "1.0" {
		t.Errorf("external_search_fdw %s, want 1.0", v)
	}

	rows := func(q string) (string, error) {
		r, err := member.Query(ctx, q, pgx.QueryExecModeSimpleProtocol)
		if err != nil {
			return "", err
		}
		defer r.Close()
		var out []string
		for r.Next() {
			var cols []string
			for _, v := range r.RawValues() {
				cols = append(cols, string(v))
			}
			out = append(out, strings.Join(cols, " | "))
		}
		return strings.Join(out, "\n"), r.Err()
	}
	// Google's standard SQL form: a Lucene search and a filter.
	lucene := "SELECT id, body FROM solr_t WHERE qubits < 105 ORDER BY metadata <@> 'body:quantum'"
	if v, err := rows("SELECT id FROM (" + lucene + ") s ORDER BY id"); err != nil || v != "1\n4" {
		t.Errorf("%s: %q, %v, want ids 1 and 4", lucene, v, err)
	}
	if v, err := rows("EXPLAIN (VERBOSE, COSTS OFF) " + lucene); err != nil || !strings.Contains(v, "Search Provider: solr") ||
		!strings.Contains(v, "Remote Index: docs") || !strings.Contains(v, "Remote Query: body:quantum") || !strings.Contains(v, "Remote Filters:") || !strings.Contains(v, "qubits") {
		t.Errorf("EXPLAIN VERBOSE %s:\n%s\n%v", lucene, v, err)
	}
	// Google's Query DSL form.
	if v, err := rows(`SELECT id, title FROM solr_t ORDER BY metadata <@> $${"query": "title:quantum", "filter": ["qubits:[1 TO *]"], "sort": "qubits desc"}$$ LIMIT 1`); err != nil || v != "3 | Quantum supremacy" {
		t.Errorf("the Query DSL search: %q, %v, want 3 | Quantum supremacy", v, err)
	}
	// Every document, in pages of two.
	alloyDBExec(ctx, t, member, "ALTER SERVER solr OPTIONS (ADD pagination_num_results '2')")
	if v, err := rows("SELECT string_agg(id || ':' || qubits, ',' ORDER BY id) FROM solr_t"); err != nil || v != "1:100,2:0,3:105,4:20" {
		t.Errorf("every document in pages of 2: %q, %v", v, err)
	}
	// Read-only, as Google's limitations say.
	if _, err := member.Exec(ctx, "INSERT INTO solr_t (id, title) VALUES ('5', 'x')"); err == nil {
		t.Error("INSERT into the foreign table succeeded, want refused")
	}
	// A wrong password: Solr's 401.
	alloyDBExec(ctx, t, member, fmt.Sprintf("ALTER SERVER solr OPTIONS (SET secret_path '%s')", bad))
	if _, err := rows("SELECT id FROM solr_t ORDER BY metadata <@> 'body:quantum'"); err == nil || !strings.Contains(err.Error(), "401") {
		t.Errorf("a wrong secret: %v, want Solr's 401", err)
	}
	// A server on the internet is never called.
	alloyDBExec(ctx, t, member, `CREATE SERVER solr_public FOREIGN DATA WRAPPER external_search_fdw OPTIONS (
			server 'https://203.0.113.10:8983', search_provider 'solr', auth_mode 'secret_manager', auth_method 'Basic', secret_path '`+good+`')`,
		"CREATE USER MAPPING FOR CURRENT_USER SERVER solr_public",
		"CREATE FOREIGN TABLE solr_pub (metadata external_search_fdw_schema.OpaqueMetadata, id text) SERVER solr_public OPTIONS (remote_table_name 'docs')")
	if _, err := rows("SELECT id FROM solr_pub ORDER BY metadata <@> 'body:quantum'"); err == nil || !strings.Contains(err.Error(), "not on this machine or a private network") {
		t.Errorf("a server on the internet: %v, want refused", err)
	}
}
