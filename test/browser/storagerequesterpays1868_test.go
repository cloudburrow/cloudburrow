//go:build browser

package browser

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/chromedp/chromedp"
)

// TestStorageRequesterPaysAndWebsiteThroughTheBrowser1868, in the storage
// shard. On the Buckets list, a bucket's Requester pays column reads Off;
// clicking it opens the Requester pays window, whose Turn on the official
// client then reads as requester pays on, and the column reads On. The
// bucket overflow menu's Edit website configuration is Google's dialog of
// the main page and the error page, ending in Save, which the official
// client reads back. The bucket's Configuration tab shows both, Requester
// pays with Turn off beside it, which turns it off again. The list, the
// window, the dialog and the tab pass the WCAG 2.1 AA audit.
func TestStorageRequesterPaysAndWebsiteThroughTheBrowser1868(t *testing.T) {
	needService(t, "storage")
	gcs, _ := storageSDK(t)
	ctx := context.Background()
	project := uniqueProject(t)
	q := "?project=" + project
	bucket := project + "-rp"
	if err := gcs.Bucket(bucket).Create(ctx, project, nil); err != nil {
		t.Fatalf("create %s with the official client: %v", bucket, err)
	}
	t.Cleanup(func() { _ = gcs.Bucket(bucket).Delete(context.Background()) })

	p := open(t)
	list := "/storage/browser" + q
	cell := fmt.Sprintf(`button.row-cell-action[aria-label^="Requester pays: %%s. "][aria-label$=" for %s"]`, bucket)
	p.navigate(list)
	p.waitFor(fmt.Sprintf(`document.querySelector(%q) !== null`, fmt.Sprintf(cell, "Off")))
	var header bool
	p.eval(`[...document.querySelectorAll("#view thead th")].some((th) => th.textContent.trim().startsWith("Requester pays"))`, &header)
	if !header {
		t.Error("the Buckets list has no Requester pays column")
	}
	p.run(chromedp.Click(chromedp.CSS(fmt.Sprintf(cell, "Off"))))
	p.waitFor(`document.querySelector(".modal.is-open #confirm-title") !== null`)
	var win struct{ Title, Submit, Detail string }
	p.eval(`({ Title: document.querySelector(".modal.is-open #confirm-title").textContent,
		Submit: document.querySelector(".modal.is-open button[type=submit]").textContent,
		Detail: document.querySelector(".modal.is-open .confirm-detail").textContent })`, &win)
	if win.Title != "Requester pays" || win.Submit != "Turn on" || !strings.Contains(win.Detail, "billing.requesterPays") {
		t.Errorf("the Requester pays window reads %+v", win)
	}
	p.clickText(".modal.is-open button[type=submit]", "Turn on")
	p.waitFor(`document.querySelector(".modal") === null`)
	eventually(t, "requester pays on", func() bool {
		a, err := gcs.Bucket(bucket).Attrs(ctx)
		return err == nil && a.RequesterPays
	})
	p.waitFor(fmt.Sprintf(`document.querySelector(%q) !== null`, fmt.Sprintf(cell, "On")))

	// The bucket overflow menu's Edit website configuration.
	p.cellMenu(bucket, "Edit website configuration")
	p.waitFor(`document.querySelector(".modal.is-open #f-mainPageSuffix") !== null`)
	var dialog struct{ Title, Submit, Labels string }
	p.eval(`({ Title: document.querySelector(".modal.is-open h2").textContent,
		Submit: document.querySelector(".modal.is-open button[type=submit]").textContent,
		Labels: [...document.querySelectorAll(".modal.is-open label")].map((l) => l.textContent.trim()).join("|") })`, &dialog)
	if !strings.HasPrefix(dialog.Title, "Edit website configuration") || dialog.Submit != "Save" ||
		!strings.Contains(dialog.Labels, "Index (main) page suffix") || !strings.Contains(dialog.Labels, "Error (404 not found) page") {
		t.Errorf("the website dialog reads %+v", dialog)
	}
	p.run(chromedp.SendKeys(chromedp.CSS(`.modal.is-open #f-mainPageSuffix`), "index.html"),
		chromedp.SendKeys(chromedp.CSS(`.modal.is-open #f-notFoundPage`), "404.html"))
	p.clickText(".modal.is-open button[type=submit]", "Save")
	p.waitFor(`document.querySelector(".modal") === null`)
	eventually(t, "the website configuration", func() bool {
		a, err := gcs.Bucket(bucket).Attrs(ctx)
		return err == nil && a.Website != nil && a.Website.MainPageSuffix == "index.html" && a.Website.NotFoundPage == "404.html"
	})

	// The Configuration tab: both, and Turn off beside Requester pays.
	config := "/storage/browser/" + bucket + q + "&tab=configuration"
	p.navigate(config)
	p.waitFor(`[...document.querySelectorAll("#view a.property-action")].some((a) => a.textContent === "Turn off")`)
	var tab string
	p.eval(`document.querySelector("#view [role=tabpanel]:not([hidden])")?.textContent || document.querySelector("#view").textContent`, &tab)
	for _, want := range []string{"Requester pays", "index.html", "404.html", "Edit website configuration"} {
		if !strings.Contains(tab, want) {
			t.Errorf("the Configuration tab does not show %q", want)
		}
	}
	p.eval(`[...document.querySelectorAll("#view a.property-action")].find((a) => a.textContent === "Turn off").click(), true`, nil)
	p.waitFor(`document.querySelector(".modal.is-open button[type=submit]")?.textContent === "Turn off"`)
	p.clickText(".modal.is-open button[type=submit]", "Turn off")
	p.waitFor(`document.querySelector(".modal") === null`)
	eventually(t, "requester pays off", func() bool {
		a, err := gcs.Bucket(bucket).Attrs(ctx)
		return err == nil && !a.RequesterPays
	})

	ready := fmt.Sprintf(`document.querySelector(%q) !== null`, fmt.Sprintf(cell, "Off"))
	auditScreens(t, []a11yPage{
		{"buckets list with Requester pays", list, settled + " && " + ready, ""},
		{"Requester pays window", list, settled + " && " + ready,
			fmt.Sprintf(`document.querySelector(%q).click()`, fmt.Sprintf(cell, "Off"))},
		{"Edit website configuration dialog", list, settled + " && " + ready,
			fmt.Sprintf(`document.querySelector('button[aria-label="Actions for %s"]').click();
			[...document.querySelectorAll(".overflow-menu:not([hidden]) [role=menuitem]")].find((b) => b.textContent === "Edit website configuration").click()`, bucket)},
		{"bucket Configuration tab", config, settled + ` && document.querySelector("#view a.property-action") !== null`, ""},
	})
}
