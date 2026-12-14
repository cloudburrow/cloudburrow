//go:build browser

package browser

import (
	"context"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/kb"

	"github.com/cloudburrow/cloudburrow/internal/console"
)

// TestADialogKeepsFocusWhenItsFieldsChange (Landing 170 run 46073901317,
// TestCloudRunFunctionsEventarcTriggersDeliverThroughTheBrowser: "key 3 of
// a Tab walk took focus out of the dialog"): a dialog's focus stays trapped
// while its fields change under the keyboard user, as an aria-modal dialog
// must (WCAG 2.1.2, 2.4.3). The focused field hidden (a ShowWhen turning
// it off) or removed drops focus to the document; the next Tab goes to the
// field after it, Shift+Tab to the one before, never to what lies outside
// the dialog, such as a snackbar's Dismiss, which stays out of the page's
// inert. Focus moved outside by script comes back into the dialog.
func TestADialogKeepsFocusWhenItsFieldsChange(t *testing.T) {
	p := open(t)
	p.navigate("/")
	p.waitFor(settled)
	p.eval(`(() => {
		notify("a snackbar outside the dialog", "error");
		const { dialog } = openModal({ labelledBy: "focus-probe-title" });
		dialog.append(el("div", { class: "modal-body" }, el("h2", { id: "focus-probe-title", text: "Focus probe" }),
			...["a", "b", "c", "d"].map((n) => el("input", { id: "probe-" + n, "aria-label": n })),
			el("div", { class: "modal-actions" }, el("button", { type: "button", id: "probe-done", text: "Done" }))));
		return true; })()`, nil)
	p.waitFor(`document.querySelector(".modal.is-open #probe-a") !== null`)
	active := func() string {
		var id string
		p.eval(`(() => { const m = document.querySelector(".modal.is-open"); const a = document.activeElement;
			return m && m.contains(a) && a !== m ? a.id : "outside:" + (a ? a.tagName + "#" + a.id + "." + a.className : "none"); })()`, &id)
		return id
	}
	tab := func(back bool) {
		if back {
			p.run(chromedp.KeyEvent(kb.Tab, chromedp.KeyModifiers(chromedp.ModifierShift)))
		} else {
			p.run(chromedp.KeyEvent(kb.Tab))
		}
	}

	p.eval(`document.getElementById("probe-b").focus(); document.getElementById("probe-b").hidden = true; true`, nil)
	tab(false)
	if got := active(); got != "probe-c" {
		t.Errorf("Tab after the focused field was hidden went to %s, want probe-c", got)
	}
	p.eval(`document.getElementById("probe-c").remove(); true`, nil)
	tab(true)
	if got := active(); got != "probe-a" {
		t.Errorf("Shift+Tab after the focused field was removed went to %s, want probe-a", got)
	}
	p.eval(`document.querySelector("#snackbars .snackbar-close").focus(); true`, nil)
	if got := active(); got == "" || got[0] == 'o' {
		t.Errorf("focus moved to the snackbar outside the dialog stayed there: %s", got)
	}
	// The trap still wraps at both ends.
	p.eval(`document.getElementById("probe-done").focus(); true`, nil)
	tab(false)
	if got := active(); got != "probe-a" {
		t.Errorf("Tab from the last control went to %s, want probe-a", got)
	}
	tab(true)
	if got := active(); got != "probe-done" {
		t.Errorf("Shift+Tab from the first control went to %s, want probe-done", got)
	}
}

// TestADialogKeepsFocusWhatItsContentDoes (#2934, main run 49221467433:
// "key 4 of a Tab walk took focus out of the dialog", in the same Add
// trigger with Cloud Audit Logs dialog): a dialog's trap holds whatever
// the dialog's content does, and whenever it does it. Its body arrives
// after it opened, or is redrawn under the focused control; controls the
// browser does not stop on (a hidden input, one hidden by its style, an
// unchecked radio of a group) sit at either end. A Tab walk either way of
// each never leaves the dialog. It runs on a console of its own, in
// process, so it needs no instance.
func TestADialogKeepsFocusWhatItsContentDoes(t *testing.T) {
	s := console.New("", func(context.Context) console.Status { return console.Status{} })
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	p := openAt(t, strings.TrimPrefix(srv.URL, "http://"))
	// This console has no Resource Manager, so the project picker's read
	// is a 404, and Chrome's own background requests are sinkholed: neither
	// is the dialog under test.
	t.Cleanup(p.forgive)
	p.navigate("/")
	p.waitFor(`typeof openModal === "function" && document.readyState === "complete"`)
	// body(suffix, before, after) is a dialog body: a heading, then a field,
	// a list and a button, with what else is given before and after them.
	const body = `const body = (suffix, before = [], after = []) => el("div", { class: "modal-body" },
		el("h2", { id: "probe-title", text: "Focus probe" }), ...before,
		el("input", { id: "first" + suffix, "aria-label": "first" }),
		el("select", { id: "middle" + suffix, "aria-label": "middle" }, el("option", { text: "one" })),
		el("button", { type: "button", id: "last" + suffix, text: "Done" }), ...after);
		const { dialog } = openModal({ labelledBy: "probe-title" });`
	cases := []struct {
		name, js string
	}{
		{"its body arriving after it opened",
			`setTimeout(() => dialog.append(body("")), 50);`},
		{"its body redrawn under the focused first control",
			`dialog.append(body("-old")); document.getElementById("first-old").focus();
			setTimeout(() => setChildren(dialog, body("")), 50);`},
		{"its body redrawn under the focused last control",
			`dialog.append(body("-old")); document.getElementById("last-old").focus();
			setTimeout(() => setChildren(dialog, body("")), 50);`},
		{"controls the browser skips at its ends",
			`dialog.append(body("",
				[el("button", { type: "button", id: "unseen", style: "visibility:hidden", text: "unseen" }),
				 el("input", { type: "hidden", id: "carried", value: "x" })],
				[el("input", { type: "hidden", id: "carried-2", value: "y" }),
				 el("button", { type: "button", id: "styled-off", style: "display:none", text: "off" }),
				 el("details", {}, el("summary", { id: "more", text: "More" }), el("button", { type: "button", id: "folded", text: "folded" }))]));
			document.getElementById("first").focus();`},
		{"an unchecked radio group last",
			`dialog.append(body("", [], ["a", "b", "c"].map((v) => el("input", { type: "radio", name: "probe-radio", value: v, id: "radio-" + v, "aria-label": v }))));
			document.getElementById("first").focus();`},
	}
	inside := `(() => { const m = document.querySelector(".modal.is-open"); const a = document.activeElement;
		return m && m.contains(a) && a !== m ? a.id : "outside:" + (a ? a.tagName + "#" + a.id : "none"); })()`
	for _, c := range cases {
		for _, back := range []bool{false, true} {
			p.eval(`(() => { for (const m of document.querySelectorAll(".modal")) m.remove(); OPEN_MODALS.length = 0;
				document.getElementById("main").focus(); `+body+c.js+` return true; })()`, nil)
			p.waitFor(`document.querySelector(".modal.is-open #last") !== null`)
			var stops []string
			for i := 0; i < 8; i++ {
				if back {
					p.run(chromedp.KeyEvent(kb.Tab, chromedp.KeyModifiers(chromedp.ModifierShift)))
				} else {
					p.run(chromedp.KeyEvent(kb.Tab))
				}
				var id string
				p.eval(inside, &id)
				stops = append(stops, id)
				if strings.HasPrefix(id, "outside:") {
					t.Errorf("%s, Shift=%v: key %d of a Tab walk took focus out of the dialog: %v", c.name, back, i+1, stops)
					break
				}
				if id == "unseen" || id == "carried" || id == "carried-2" || id == "styled-off" || id == "folded" || id == "radio-b" {
					t.Errorf("%s, Shift=%v: key %d of a Tab walk stopped on %s, which the browser never stops on: %v", c.name, back, i+1, id, stops)
					break
				}
			}
			// Every control the browser stops on is reached.
			for _, want := range []string{"first", "middle", "last"} {
				if !slices.Contains(stops, want) {
					t.Errorf("%s, Shift=%v: the Tab walk never reached %s: %v", c.name, back, want, stops)
				}
			}
		}
	}
}
