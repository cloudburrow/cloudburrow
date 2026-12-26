//go:build browser

package browser

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	secretmanager "cloud.google.com/go/secretmanager/apiv1"
	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"github.com/chromedp/chromedp"
	"google.golang.org/api/option"
	sqladmin "google.golang.org/api/sqladmin/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// TestCloudSQLMySQLVectorRunSQLAndTerminalThroughThePage2545 (#2545), in
// the sql shard: on a MySQL instance created with cloudsql_vector on and
// the Data API allowed, Cloud SQL's vector syntax reaches the server from
// the console's other SQL paths as they run it: the instance page's Run
// SQL (Data API), which makes a VECTOR(3) table and is refused 16,001
// dimensions with MySQL's 1074; and the console's terminal, whose shell
// runs `gcloud sql instances execute-sql` (the Data API, the password from
// a Secret Manager version), which makes a vector table and reads back its
// CHECK and a vector's length. The terminal is Google's Cloud SDK image,
// which has no MySQL client, so its SQL goes through gcloud, as it can on
// Google's.
func TestCloudSQLMySQLVectorRunSQLAndTerminalThroughThePage2545(t *testing.T) {
	needService(t, "cloudsql-instances")
	svc := sqlAdminSDK(t)
	project := servedProject(t)
	ctx := context.Background()
	sm, err := secretmanager.NewClient(ctx, option.WithEndpoint(endpoint(t, envSecrets)), option.WithoutAuthentication(), instanceGRPC(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sm.Close() })
	sfx := time.Now().UnixNano() % 1e6
	name := fmt.Sprintf("browser-vecsql-%d", sfx)
	op, err := svc.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: name, DatabaseVersion: "MYSQL_8_0", RootPassword: "Root-pass1",
		Settings: &sqladmin.Settings{Tier: "db-custom-2-7680", DataApiAccess: "ALLOW_DATA_API",
			DatabaseFlags: []*sqladmin.DatabaseFlags{{Name: "cloudsql_vector", Value: "on"}}}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if d, err := svc.Instances.Delete(project, name).Do(); err == nil {
			waitSQL(t, svc, project, d, 5*time.Minute)
		}
	})
	waitSQL(t, svc, project, op, 10*time.Minute)
	op, err = svc.Databases.Insert(project, name, &sqladmin.Database{Name: "vecdb"}).Do()
	if err != nil {
		t.Fatal(err)
	}
	waitSQL(t, svc, project, op, 2*time.Minute)
	secret := "projects/" + project + "/secrets/" + name + "-pw"
	if _, err := sm.CreateSecret(ctx, &secretmanagerpb.CreateSecretRequest{Parent: "projects/" + project, SecretId: name + "-pw",
		Secret: &secretmanagerpb.Secret{Replication: &secretmanagerpb.Replication{
			Replication: &secretmanagerpb.Replication_Automatic_{Automatic: &secretmanagerpb.Replication_Automatic{}}}}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sm.DeleteSecret(context.Background(), &secretmanagerpb.DeleteSecretRequest{Name: secret}) })
	ver, err := sm.AddSecretVersion(ctx, &secretmanagerpb.AddSecretVersionRequest{Parent: secret,
		Payload: &secretmanagerpb.SecretPayload{Data: []byte("Root-pass1")}})
	if err != nil {
		t.Fatal(err)
	}

	p := open(t)
	p.navigate("/cloudsql-instances/" + name + "?project=" + url.QueryEscape(project))
	runSQL := func(sql string) string {
		t.Helper()
		return p.pageAction("Run SQL (Data API)", map[string]string{"database": "vecdb", "user": "root",
			"passwordSecretVersion": ver.GetName(), "sql": sql, "rowLimit": "10"}, "")
	}
	runSQL("CREATE TABLE ds (id INT PRIMARY KEY, e VECTOR(3) USING VARBINARY)")
	if rows := runSQL("SELECT CONCAT('ds-', COUNT(*)) AS c FROM information_schema.CHECK_CONSTRAINTS WHERE CONSTRAINT_SCHEMA = 'vecdb' AND CONSTRAINT_NAME = 'ds_cloudsql_vector'"); !strings.Contains(rows, "ds-1") {
		t.Errorf("after Run SQL's CREATE TABLE, the vector column's CHECK: %q", rows)
	}
	// A refusal is the action's error, in the server's words: the action's
	// call answers 400, which the page shows.
	p.expected = append(p.expected, "/api/actions/cloudsql-instances")
	p.clickText(p.findAction("Run SQL (Data API)"), "Run SQL (Data API)")
	p.waitFor(`document.querySelector(".modal.is-open #f-sql") !== null`)
	for id, v := range map[string]string{"database": "vecdb", "user": "root", "passwordSecretVersion": ver.GetName(),
		"sql": "CREATE TABLE big (e VECTOR(16001) USING VARBINARY)", "rowLimit": "10"} {
		p.eval(fmt.Sprintf(`(() => { const f = document.querySelector(".modal.is-open #f-%s"); f.value = %q;
			f.dispatchEvent(new Event("input", { bubbles: true })); f.dispatchEvent(new Event("change", { bubbles: true })); return true; })()`, id, v), nil)
	}
	p.run(chromedp.Click(chromedp.CSS(`.modal.is-open button[type="submit"]`)))
	p.waitFor(`[...document.querySelectorAll(".modal.is-open .form-error")].some((e) => !e.hidden && e.textContent)`)
	var refusal string
	p.eval(`[...document.querySelectorAll(".modal.is-open .form-error")].filter((e) => !e.hidden).map((e) => e.textContent).join(" ")`, &refusal)
	if !strings.Contains(refusal, "1074") {
		t.Errorf("16,001 dimensions through Run SQL: %q; want MySQL's 1074", refusal)
	}

	// The terminal: gcloud sql instances execute-sql in the drawer's shell.
	p.navigate("/")
	p.waitFor(`document.querySelector("#view h1") !== null`)
	p.run(chromedp.Click(chromedp.CSS("#terminal-toggle")))
	p.waitFor(`!document.querySelector("#terminal-drawer").hidden`)
	p.awaitTerminal()
	exec := func(sql string) string {
		return fmt.Sprintf("gcloud sql instances execute-sql %s --project=%s --database=vecdb --user=root --password-secret-version=%s --sql=%q",
			name, project, ver.GetName(), sql)
	}
	p.typeInTerminal(exec("CREATE TABLE tv (id INT PRIMARY KEY, e VECTOR(3) USING VARBINARY)") + " && " +
		exec("INSERT INTO tv VALUES (1, string_to_vector('[1,2,3]'))") + " && " +
		exec("SELECT CONCAT('term', '-', (SELECT COUNT(*) FROM information_schema.CHECK_CONSTRAINTS WHERE CONSTRAINT_SCHEMA = 'vecdb' AND CONSTRAINT_NAME = 'tv_cloudsql_vector'), '-', octet_length(e)) AS v FROM tv"))
	deadline := time.Now().Add(2 * time.Minute)
	for !p.paneText(0, "term-1-12") {
		if time.Now().After(deadline) {
			var screen string
			p.eval(`document.querySelector("#terminal-screen .xterm-rows").innerText`, &screen)
			t.Fatalf("the terminal's execute-sql did not print term-1-12:\n%s", screen)
		}
		time.Sleep(time.Second)
	}
}
