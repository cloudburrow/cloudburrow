//go:build browser

package browser

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/kb"
)

// TestDataformFileSearchThroughThePage1868 (#1868): a development
// workspace's Files pane has Google's "Type to search" field; text
// searches the workspace's files and directories by path through
// SearchFiles, the found files opening their pages; a filter in the API's
// syntax (path="*.sqlx") is sent as it is; a search that matches nothing
// says so; Clear shows every file again; the search stays in the address,
// so a reload keeps it. The keyboard subtest searches with Enter; the WCAG
// subtest audits the pane with a search in force.
func TestDataformFileSearchThroughThePage1868(t *testing.T) {
	needService(t, "dataform")
	project := servedProject(t)
	suffix := fmt.Sprintf("%d", time.Now().UnixNano()%1e9)
	repoID := "browser-search-" + suffix
	repo := "projects/" + project + "/locations/us-central1/repositories/" + repoID
	q := "?project=" + url.QueryEscape(project)
	act := func(path []string, action string, values map[string]string) {
		t.Helper()
		b, _ := json.Marshal(map[string]any{"Path": path, "Action": action, "Values": values})
		if code, body := consoleDo(t, http.MethodPost, "/api/actions/dataform"+q, string(b)); code != http.StatusOK {
			t.Fatalf("%s on %v = %d: %s", action, path, code, body)
		}
	}
	b, _ := json.Marshal(map[string]string{"repositoryId": repoID, "region": "us-central1"})
	if code, body := consoleDo(t, http.MethodPost, "/api/resources/dataform"+q, string(b)); code != http.StatusOK {
		t.Fatalf("Create repository = %d: %s", code, body)
	}
	t.Cleanup(func() {
		b, _ := json.Marshal(map[string]any{"Path": []string{repo}, "Action": "delete", "Values": map[string]string{}})
		consoleDo(t, http.MethodPost, "/api/actions/dataform"+q, string(b))
	})
	act([]string{repo}, "createworkspace", map[string]string{"workspaceId": "dev"})
	ws := []string{repo, "workspaces", "dev"}
	for _, f := range []string{"definitions/orders.sqlx", "definitions/staging/orders_raw.sqlx", "includes/constants.js"} {
		act(ws, "createfile", map[string]string{"path": f, "contents": "select 1\n"})
	}

	p := open(t)
	p.navigate("/bigquery-dataform" + q)
	p.follow(repo)
	p.follow("dev")
	var wsPath string
	p.eval(`location.pathname + location.search`, &wsPath)
	rows := `[...document.querySelectorAll("#view tbody tr")].map((r) => r.querySelector("td, th").textContent.trim()).join(",")`
	search := func(p *tab, text string) {
		p.t.Helper()
		p.waitFor(`document.querySelector("#section-filter-files") !== null`)
		p.setField("#section-filter-files", text)
		p.run(chromedp.Click(chromedp.CSS("#section-filter-files-apply")))
		p.waitFor(fmt.Sprintf(`new URLSearchParams(location.search).get("sfilter.files") === %q && document.querySelector("#section-filter-files") !== null &&
			document.querySelector("#section-filter-files").value === %q`, text, text))
	}
	p.waitFor(`document.querySelector("#section-filter-files") !== null && document.querySelector("#section-filter-files").placeholder === "Type to search"`)
	var label string
	p.eval(`document.querySelector('label[for="section-filter-files"]').textContent`, &label)
	if label != "Type to search" {
		t.Errorf("the search field's label = %q", label)
	}

	search(p, "orders")
	p.waitFor(fmt.Sprintf(`%s === "definitions/orders.sqlx,definitions/staging/orders_raw.sqlx"`, rows))
	// A reload keeps the search.
	var here string
	p.eval(`location.pathname + location.search`, &here)
	p.navigate(here)
	p.waitFor(fmt.Sprintf(`%s === "definitions/orders.sqlx,definitions/staging/orders_raw.sqlx" && document.querySelector("#section-filter-files").value === "orders"`, rows))
	// A found file opens its page.
	p.follow("definitions/staging/orders_raw.sqlx")
	p.waitFor(`document.querySelector("#view").textContent.includes("select 1")`)

	p.navigate(here)
	search(p, `path="*.sqlx"`)
	p.waitFor(fmt.Sprintf(`%s === "definitions/orders.sqlx,definitions/staging/orders_raw.sqlx"`, rows))
	search(p, "staging")
	p.waitFor(fmt.Sprintf(`%s === "definitions/staging/,definitions/staging/orders_raw.sqlx"`, rows))
	search(p, "no-such-file")
	p.waitFor(`document.querySelector("#view tbody tr") === null && document.querySelector("#view").textContent.includes("No files match")`)
	// A filter SearchFiles refuses: its message under the field.
	search(p, `name="x"`)
	p.waitFor(`document.querySelector("#section-filter-files-error") !== null && document.querySelector("#section-filter-files-error").textContent.includes("path")`)
	p.run(chromedp.Click(chromedp.CSS("#section-filter-files-clear")))
	p.waitFor(fmt.Sprintf(`!new URLSearchParams(location.search).has("sfilter.files") && %s.split(",").length === 6`, rows))

	t.Run("keyboard", func(t *testing.T) {
		k := open(t)
		k.navigate(wsPath)
		k.waitFor(`document.querySelector("#section-filter-files") !== null`)
		k.tabTo(`a.id === "section-filter-files"`)
		k.run(chromedp.SendKeys("#section-filter-files", "constants"), chromedp.KeyEvent(kb.Enter))
		k.waitFor(fmt.Sprintf(`%s === "includes/constants.js"`, rows))
	})
	t.Run("wcag", func(t *testing.T) {
		with := wsPath + "&sfilter.files=orders"
		if !strings.Contains(wsPath, "?") {
			with = wsPath + "?sfilter.files=orders"
		}
		auditScreens(t, []a11yPage{
			{"Dataform workspace Files search", with, `document.querySelector("#view tbody tr") !== null && document.querySelector("#section-filter-files") !== null`, ""},
			{"Dataform workspace Files search refused", strings.Replace(with, "sfilter.files=orders", "sfilter.files="+url.QueryEscape(`name="x"`), 1),
				`document.querySelector("#section-filter-files-error") !== null`, ""},
		})
	})
}
