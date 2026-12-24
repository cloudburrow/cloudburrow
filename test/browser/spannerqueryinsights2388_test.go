//go:build browser

package browser

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	"github.com/chromedp/chromedp"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/cloudburrow/cloudburrow/internal/localclient"
)

// TestSpannerQueryInsights2388 (#2388), in the emulators shard: a
// database's Query insights as Google's console has them (Monitor
// performance with Query insights, re-read 2026-12-02). Queries Spanner
// Studio runs fill the statistics tables; once their minute has ended the
// Query insights tab draws the Total CPU Utilization graph over the TopN
// queries and tags table, with the query's fingerprint, text, type,
// CPU (%), execution count and averages; its row opens the Query Details
// page (Avg. CPU, Avg. Latency, Avg. rows returned and scanned, Avg.
// bytes, the Query plan samples and the graphs), and a sample opens the
// sampled plan in the query plan visualizer.
//
// Round 2: the instance's Query insights, with its Databases list (All
// databases, or one) and Time range; a query no index serves has the
// Recommendation "Index recommendation", and its Query Details page the
// index advisor's CREATE INDEX; Lock insights draws Total lock wait over
// the Lock Insights table (Row range start key, Lock wait (seconds), Lock
// wait (%)) with the same pickers.
//
// Round 3: the Time range's Custom choice draws From and To boxes, which
// bound the dashboard; Transaction insights (the instance's and the
// database's) draws Average latency over its table of transactions
// (Fingerprint, Transaction tag, Tables affected, Table.column Read,
// Table.column Written, Avg latency (seconds)), whose row opens
// Transaction details (Average bytes, Average latency, Average commit
// latency, Total attempt count, Total abort count, Total attempts and
// aborts, Average participants); Lock insights' Sample lock requests link
// each column to Transaction insights filtered to it (View transactions).
func TestSpannerQueryInsights2388(t *testing.T) {
	needService(t, "spanner")
	project := uniqueProject(t)
	q := "?project=" + project
	inst := fmt.Sprintf("browser-qi-%d", time.Now().UnixNano()%1e8)
	body, _ := json.Marshal(map[string]string{"displayName": "Insights", "instance": inst, "edition": "Standard",
		"configType": "Regional", "regionalConfig": "regional-us-central1", "unit": "Nodes", "nodes": "1",
		"scaling": "Manual allocation"})
	if code, out := consoleDo(t, http.MethodPost, "/api/resources/spanner"+q, string(body)); code != http.StatusOK {
		t.Fatalf("Create instance through the console API = %d: %s", code, out)
	}
	t.Cleanup(func() {
		b, _ := json.Marshal(map[string]any{"Path": []string{inst}, "Action": "dropinstance"})
		consoleDo(t, http.MethodPost, "/api/actions/spanner"+q, string(b))
	})
	mk, _ := json.Marshal(map[string]any{"Path": []string{inst}, "Action": "createdatabase", "Values": map[string]string{"database": "qidb",
		"ddl": "CREATE TABLE Singers (SingerId INT64 NOT NULL, FirstName STRING(1024)) PRIMARY KEY (SingerId);"}})
	if code, out := consoleDo(t, http.MethodPost, "/api/actions/spanner"+q, string(mk)); code != http.StatusOK {
		t.Fatalf("Create database through the console API = %d: %s", code, out)
	}
	studio := func(sql string) {
		t.Helper()
		b, _ := json.Marshal(map[string]any{"instance": inst, "database": "qidb", "write": true, "sql": sql, "mode": "results"})
		if code, out := consoleDo(t, http.MethodPost, "/api/studio/spanner"+q+"&call=run", string(b)); code != http.StatusOK {
			t.Fatalf("%s through Spanner Studio = %d: %s", sql, code, out)
		}
	}
	mk2, _ := json.Marshal(map[string]any{"Path": []string{inst}, "Action": "createdatabase", "Values": map[string]string{"database": "qidb2",
		"ddl": "CREATE TABLE Items (Id INT64 NOT NULL) PRIMARY KEY (Id);"}})
	if code, out := consoleDo(t, http.MethodPost, "/api/actions/spanner"+q, string(mk2)); code != http.StatusOK {
		t.Fatalf("Create database qidb2 through the console API = %d: %s", code, out)
	}
	studio("INSERT INTO Singers (SingerId, FirstName) VALUES (1, 'Marc'), (2, 'Catalina'), (3, 'Alice'), (4, 'Lea'), (5, 'David'), " +
		"(6, 'Ana'), (7, 'Ben'), (8, 'Cy'), (9, 'Di'), (10, 'Ed'), (11, 'Flo'), (12, 'Gus')")
	const query = "SELECT FirstName FROM Singers WHERE SingerId > 1"
	for i := 0; i < 3; i++ {
		studio(query)
	}
	// a query no key or index serves: the index advisor's
	const unindexed = "SELECT SingerId FROM Singers WHERE FirstName = 'Marc'"
	studio(unindexed)
	// a lock wait: with the official client, a younger read-write
	// transaction waits for an older one's lock on Singers' row 2
	addr := strings.TrimSpace(os.Getenv(envSpanner))
	if addr == "" {
		t.Fatalf("%s is not set: the lock wait is made with the official client", envSpanner)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	c, err := localclient.Spanner(ctx, "projects/"+project+"/instances/"+inst+"/databases/qidb", option.WithEndpoint(addr), option.WithoutAuthentication(), instanceGRPC(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatalf("localclient.Spanner: %v", err)
	}
	defer c.Close()
	held, done := make(chan struct{}), make(chan error, 1)
	go func() {
		first := true
		_, err := c.ReadWriteTransactionWithOptions(ctx, func(ctx context.Context, tx *spanner.ReadWriteTransaction) error {
			if _, err := tx.Update(ctx, spanner.Statement{SQL: "UPDATE Singers SET FirstName = 'Held' WHERE SingerId = 2"}); err != nil {
				return err
			}
			if first {
				first = false
				close(held)
			}
			time.Sleep(1500 * time.Millisecond)
			return nil
		}, spanner.TransactionOptions{TransactionTag: "browser-holder"})
		done <- err
	}()
	select {
	case <-held:
	case err := <-done:
		t.Fatalf("the holding transaction: %v", err)
	}
	if _, err := c.ReadWriteTransaction(ctx, func(ctx context.Context, tx *spanner.ReadWriteTransaction) error {
		_, err := tx.Update(ctx, spanner.Statement{SQL: "UPDATE Singers SET FirstName = 'Waited' WHERE SingerId = 2"})
		return err
	}); err != nil {
		t.Fatalf("the waiting transaction: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("the holding transaction: %v", err)
	}
	// the minute's statistics are readable once it has ended
	time.Sleep(time.Until(time.Now().UTC().Truncate(time.Minute).Add(time.Minute + time.Second)))

	p := open(t)
	p.navigate("/spanner/" + inst + "/qidb" + q)
	p.waitFor(`document.querySelector("#view .side-nav #tab-query-insights") !== null`)
	p.run(chromedp.Click(chromedp.CSS(`#tab-query-insights`)))
	p.waitFor(fmt.Sprintf(`(document.querySelector("#view") || {}).textContent?.includes(%q)`, query))
	var text string
	p.eval(`document.querySelector("#view").textContent`, &text)
	for _, want := range []string{"Total CPU Utilization (All queries)", "TopN queries and tags", "Fingerprint", "Query or Request tag",
		"Query type", "CPU (%)", "Execution count", "Avg latency (ms)", "Avg rows scanned", "Avg rows returned", "Bytes returned", "QUERY"} {
		if !strings.Contains(text, want) {
			t.Errorf("the Query insights tab has no %q", want)
		}
	}
	// the query's row opens its Query Details page
	p.eval(fmt.Sprintf(`(() => { const row = [...document.querySelectorAll("#view tr")].find((r) => r.textContent.includes(%q));
		const a = row && row.querySelector("a"); if (a) a.click(); return !!a; })()`, query), nil)
	p.waitFor(`(document.querySelector("#view") || {}).textContent?.includes("Avg. Latency (ms)")`)
	p.eval(`document.querySelector("#view").textContent`, &text)
	for _, want := range []string{query, "Avg. CPU (ms)", "Avg. rows returned", "Avg. rows scanned", "Avg. bytes", "Query plan samples"} {
		if !strings.Contains(text, want) {
			t.Errorf("the Query Details page has no %q", want)
		}
	}
	// a sample opens in the visualizer
	p.eval(`(() => { const a = [...document.querySelectorAll("#view tr a")].find((x) => x.textContent.includes("UTC")); if (a) a.click(); return !!a; })()`, nil)
	p.waitFor(`document.querySelector("#spanner-plan-graph") !== null && document.querySelector("#spanner-plan-graph").textContent.includes("Distributed union")`)

	// the recommendation on the query's Query Details page
	p.navigate("/spanner/" + inst + "/qidb" + q + "&tab=query-insights")
	p.waitFor(fmt.Sprintf(`(document.querySelector("#view") || {}).textContent?.includes(%q)`, unindexed))
	var rec bool
	p.eval(fmt.Sprintf(`(() => { const row = [...document.querySelectorAll("#view tr")].find((r) => r.textContent.includes(%q));
		return !!row && row.textContent.includes("Index recommendation"); })()`, unindexed), &rec)
	if !rec {
		t.Error("the unindexed query's row has no Index recommendation")
	}
	p.eval(fmt.Sprintf(`(() => { const row = [...document.querySelectorAll("#view tr")].find((r) => r.textContent.includes(%q));
		const a = row && row.querySelector("a"); if (a) a.click(); return !!a; })()`, unindexed), nil)
	p.waitFor(`(document.querySelector("#view") || {}).textContent?.includes("CREATE INDEX IDX_Singers_FirstName ON Singers(FirstName)")`)

	// the instance's Query insights: All databases, then one
	p.navigate("/spanner/" + inst + q)
	p.waitFor(`document.querySelector("#view .side-nav #tab-query-insights") !== null`)
	p.run(chromedp.Click(chromedp.CSS(`#tab-query-insights`)))
	p.waitFor(fmt.Sprintf(`(document.querySelector("#view") || {}).textContent?.includes(%q)`, query))
	p.eval(`document.querySelector("#view").textContent`, &text)
	for _, want := range []string{"Databases", "All databases", "Time range", "Recommendation", "Database", "qidb"} {
		if !strings.Contains(text, want) {
			t.Errorf("the instance's Query insights has no %q", want)
		}
	}
	var ranges string
	p.eval(`[...document.querySelectorAll("#section-pick-query-insights-range option")].map((o) => o.textContent).join("|")`, &ranges)
	if ranges != "1 hour|6 hours|1 day|7 days|30 days|Custom" {
		t.Errorf("Time range options %q", ranges)
	}
	pick := func(sel, value string) {
		t.Helper()
		p.eval(fmt.Sprintf(`(() => { const s = document.querySelector(%q); s.value = %q; s.dispatchEvent(new Event("change")); return true; })()`, sel, value), nil)
	}
	pick("#section-pick-query-insights-database", "qidb2")
	p.waitFor(fmt.Sprintf(`(() => { const v = (document.querySelector("#view") || {}).textContent || ""; return v.includes("No queries") && !v.includes(%q); })()`, query))
	pick("#section-pick-query-insights-database", "qidb")
	p.waitFor(fmt.Sprintf(`(document.querySelector("#view") || {}).textContent?.includes(%q)`, query))
	pick("#section-pick-query-insights-range", "1d")
	p.waitFor(`location.search.includes("spick.range=1d") && (document.querySelector("#view") || {}).textContent?.includes("QUERY_STATS_TOP_10MINUTE")`)
	// round 3: a custom range, its From and To in UTC
	pick("#section-pick-query-insights-range", "custom")
	p.waitFor(`document.querySelector("#section-pick-query-insights-from") !== null && document.querySelector("#section-pick-query-insights-to") !== null`)
	box := func(sel, value string) {
		t.Helper()
		p.eval(fmt.Sprintf(`(() => { const s = document.querySelector(%q); s.value = %q; s.dispatchEvent(new Event("change")); return true; })()`, sel, value), nil)
	}
	const layout = "2006-01-02T15:04"
	now := time.Now().UTC()
	box("#section-pick-query-insights-from", now.Add(-3*time.Hour).Format(layout))
	p.waitFor(`location.search.includes("spick.from=") && document.querySelector("#section-pick-query-insights-to") !== null`)
	box("#section-pick-query-insights-to", now.Add(-2*time.Hour).Format(layout))
	p.waitFor(fmt.Sprintf(`(() => { const v = (document.querySelector("#view") || {}).textContent || ""; return v.includes("No queries") && v.includes(" UTC, which") && !v.includes(%q); })()`, query))
	box("#section-pick-query-insights-to", now.Add(5*time.Minute).Format(layout))
	p.waitFor(fmt.Sprintf(`(document.querySelector("#view") || {}).textContent?.includes(%q)`, query))

	// Lock insights: the graph and the table, with the same pickers
	p.navigate("/spanner/" + inst + q)
	p.waitFor(`document.querySelector("#view .side-nav #tab-lock-insights") !== null`)
	p.run(chromedp.Click(chromedp.CSS(`#tab-lock-insights`)))
	p.waitFor(`(document.querySelector("#view") || {}).textContent?.includes("Singers(")`)
	p.eval(`document.querySelector("#view").textContent`, &text)
	for _, want := range []string{"Total lock wait", "Lock Insights", "Row range start key", "Lock wait (seconds)", "Lock wait (%)", "All databases", "Time range", "qidb"} {
		if !strings.Contains(text, want) {
			t.Errorf("Lock insights has no %q", want)
		}
	}
	if strings.Contains(text, "Not available locally") {
		t.Error("Lock insights says it is not available locally")
	}
	// the row range's Sample lock requests
	p.eval(`(() => { const row = [...document.querySelectorAll("#view tr")].find((r) => r.textContent.includes("Singers("));
		const a = row && row.querySelector("a"); if (a) a.click(); return !!a; })()`, nil)
	p.waitFor(`(document.querySelector("#view") || {}).textContent?.includes("Sample lock requests") && document.querySelector("#view").textContent.includes("browser-holder")`)
	p.eval(`document.querySelector("#view").textContent`, &text)
	for _, want := range []string{"Sample column name", "Lock mode", "Singers.FirstName", "View transactions"} {
		if !strings.Contains(text, want) {
			t.Errorf("Sample lock requests has no %q", want)
		}
	}

	// round 3: View transactions opens Transaction insights filtered to
	// the column
	p.eval(`(() => { const row = [...document.querySelectorAll("#view tr")].find((r) => r.textContent.includes("Singers.FirstName") && r.textContent.includes("View transactions"));
		const a = row && [...row.querySelectorAll("a")].find((x) => x.textContent === "View transactions"); if (a) a.click(); return !!a; })()`, nil)
	p.waitFor(`location.search.includes("tab=transaction-insights") && (document.querySelector("#view") || {}).textContent?.includes("Average latency (all transactions)")`)
	p.waitFor(`(document.querySelector("#view") || {}).textContent?.includes("browser-holder")`)
	p.eval(`document.querySelector("#view").textContent`, &text)
	for _, want := range []string{"Transactions", "Fingerprint", "Transaction tag", "Tables affected", "Table.column Read", "Table.column Written",
		"Avg latency (seconds)", "Singers.FirstName"} {
		if !strings.Contains(text, want) {
			t.Errorf("Transaction insights has no %q", want)
		}
	}
	var filter string
	p.eval(`(document.querySelector("#view input[name='sfilter.transaction-insights']") || {}).value || new URLSearchParams(location.search).get("sfilter.transaction-insights")`, &filter)
	if filter != "Table.column = Singers.FirstName" {
		t.Errorf("View transactions' filter = %q", filter)
	}
	// a filter no transaction matches
	p.navigate("/spanner/" + inst + "/qidb" + q + "&tab=transaction-insights&sfilter.transaction-insights=" + "Tables%20affected%20%3D%20Nope")
	p.waitFor(`(document.querySelector("#view") || {}).textContent?.includes("Average latency (all transactions)") && !document.querySelector("#view").textContent.includes("browser-holder")`)
	// the transaction's details
	p.navigate("/spanner/" + inst + "/qidb" + q + "&tab=transaction-insights")
	p.waitFor(`(document.querySelector("#view") || {}).textContent?.includes("browser-holder")`)
	p.eval(`(() => { const row = [...document.querySelectorAll("#view tr")].find((r) => r.textContent.includes("browser-holder"));
		const a = row && row.querySelector("a"); if (a) a.click(); return !!a; })()`, nil)
	p.waitFor(`(document.querySelector("#view") || {}).textContent?.includes("Average commit latency")`)
	p.eval(`document.querySelector("#view").textContent`, &text)
	for _, want := range []string{"Average bytes", "Average latency", "Total attempt count", "Total abort count", "Total attempts", "Total aborts",
		"Average participants", "browser-holder", "Singers.FirstName"} {
		if !strings.Contains(text, want) {
			t.Errorf("Transaction details has no %q", want)
		}
	}
	// the instance's, with its Databases list
	p.navigate("/spanner/" + inst + q)
	p.waitFor(`document.querySelector("#view .side-nav #tab-transaction-insights") !== null`)
	p.run(chromedp.Click(chromedp.CSS(`#tab-transaction-insights`)))
	p.waitFor(`(document.querySelector("#view") || {}).textContent?.includes("browser-holder")`)
	p.eval(`document.querySelector("#view").textContent`, &text)
	for _, want := range []string{"All databases", "Time range", "Database", "qidb"} {
		if !strings.Contains(text, want) {
			t.Errorf("the instance's Transaction insights has no %q", want)
		}
	}
}
