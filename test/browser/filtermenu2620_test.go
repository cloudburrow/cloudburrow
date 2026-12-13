//go:build browser

package browser

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/kb"

	"github.com/cloudburrow/cloudburrow/internal/console"
)

// filterMenuConsole is an in-process console showing the shared list filter
// (filterBar) at the top of the view, with a button after it: the component
// under test on its own, over a page with nothing else asking for the
// keyboard.
func filterMenuConsole(t *testing.T) *tab {
	t.Helper()
	s := console.New("", func(context.Context) console.Status { return console.Status{} })
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	p := openAt(t, strings.TrimPrefix(srv.URL, "http://"))
	// This console has no backends, so the page's own reads can fail; they
	// are not the component under test.
	t.Cleanup(p.forgive)
	p.run(reducedMotion())
	showFilterMenu(p)
	return p
}

// showFilterMenu loads the dashboard and puts a filter bar, and a button
// after it, at the top of its view.
func showFilterMenu(p *tab) {
	p.t.Helper()
	p.navigate("/")
	p.waitFor(settled)
	p.eval(`(() => {
	  const f = filterBar({ noun: "rows", columns: () => ["Status", "Name", "Location"], onChange: () => {},
	    valuesOf: (c) => c === "Status" ? ["Ready", "Failed"] : [] });
	  f.node.id = "fm-under-test";
	  f.input.id = "fm-input";
	  document.querySelector("#view").prepend(f.node, f.chips,
	    Object.assign(document.createElement("button"), { id: "fm-after", type: "button", textContent: "After" }));
	  return true;
	})()`, nil)
}

// fmFocus describes where focus is: the element's id or text, whether it is
// one of the filter menu's options, whether it is on screen, and whether the
// menu is open.
const fmFocus = `(() => {
  const a = document.activeElement, r = a.getBoundingClientRect(), s = getComputedStyle(a);
  const menu = document.querySelector("#fm-under-test .filter-menu");
  return { What: a.id || a.textContent.trim().slice(0, 40), Option: a.classList.contains("filter-menu-item"),
           Visible: r.width > 0 && r.height > 0 && s.visibility === "visible", Open: !menu.hidden };
})()`

type fmState struct {
	What                  string
	Option, Visible, Open bool
}

// TestFilterMenuOptionsAreNeverTabStops (#2620): the list filter's property
// menu, which opens as its box takes focus, is a listbox as Google's
// console's is: its options are reached with the arrow keys while it is open,
// never with Tab. Tab from the box goes on to the next control and closes the
// menu, so no Tab stop is an option of a menu that closes under it (main run
// 47796761772: "Tab stops on ... filter-menu-item ... which is not on
// screen", once the menu's deferred close landed before the audit's read).
// Tab from an option the arrows reached also closes the menu and leaves focus
// on screen; Escape closes it and puts focus back in the box. And the page's
// whole Tab walk passes the audit, read slowly enough for any deferred close
// to have landed.
func TestFilterMenuOptionsAreNeverTabStops(t *testing.T) {
	p := filterMenuConsole(t)
	settle := func() {
		// Longer than any deferred close or animation the console has.
		p.eval(`new Promise((r) => setTimeout(() => r(true), 400))`, nil, awaitPromise)
	}
	var st fmState

	// Into the box: the menu opens.
	p.eval(`document.querySelector("#fm-after").focus(), true`, nil)
	p.run(chromedp.KeyEvent(kb.Tab, chromedp.KeyModifiers(chromedp.ModifierShift)))
	p.eval(fmFocus, &st)
	if !st.Open {
		t.Fatalf("the filter box took focus and its menu did not open: %+v", st)
	}
	var tabbable int
	p.eval(`[...document.querySelectorAll("#fm-under-test .filter-menu-item")].filter((b) => b.tabIndex >= 0).length`, &tabbable)
	if tabbable != 0 {
		t.Errorf("%d of the open menu's options are in the Tab order; a listbox's options are reached with the arrow keys", tabbable)
	}

	// Tab from the box: the next control, the menu closed, at once and after.
	p.run(chromedp.KeyEvent(kb.Tab))
	p.eval(fmFocus, &st)
	if st.Option || st.What != "fm-after" || st.Open {
		t.Errorf("Tab from the filter box: focus on %q (an option %v), menu open %v; want the next control and the menu closed", st.What, st.Option, st.Open)
	}
	settle()
	p.eval(fmFocus, &st)
	if st.Option || !st.Visible {
		t.Errorf("Tab from the filter box, once settled: focus on %q (an option %v), on screen %v", st.What, st.Option, st.Visible)
	}

	// Back into the box, and down into the menu with the arrow keys.
	p.run(chromedp.KeyEvent(kb.Tab, chromedp.KeyModifiers(chromedp.ModifierShift)))
	p.eval(fmFocus, &st)
	if !st.Open {
		t.Fatalf("Shift+Tab back into the filter box: the menu did not open: %+v", st)
	}
	p.run(chromedp.KeyEvent(kb.ArrowDown))
	p.eval(fmFocus, &st)
	if !st.Option || st.What != "Status" || !st.Visible {
		t.Fatalf("ArrowDown from the open menu's box: focus on %q (an option %v, on screen %v), want the first option", st.What, st.Option, st.Visible)
	}
	p.run(chromedp.KeyEvent(kb.ArrowDown))
	p.eval(fmFocus, &st)
	if st.What != "Name" {
		t.Errorf("ArrowDown in the menu: focus on %q, want the next option", st.What)
	}
	p.run(chromedp.KeyEvent(kb.Escape))
	p.eval(fmFocus, &st)
	if st.Open || st.What != "fm-input" {
		t.Errorf("Escape in the menu: focus on %q (an option %v), menu open %v; want the box and the menu closed", st.What, st.Option, st.Open)
	}

	// ArrowDown in the closed menu's box opens it on its first option, as a
	// combobox's does.
	p.run(chromedp.KeyEvent(kb.ArrowDown))
	p.eval(fmFocus, &st)
	if !st.Open || st.What != "Status" {
		t.Fatalf("ArrowDown in the box of a closed menu: focus on %q, menu open %v; want the menu open on its first option", st.What, st.Open)
	}

	// Tab from an option: the next control, the menu closed, at once and
	// once settled, never an option that is gone.
	p.run(chromedp.KeyEvent(kb.Tab))
	p.eval(fmFocus, &st)
	if st.Option || st.Open || st.What != "fm-after" {
		t.Errorf("Tab from an option: focus on %q (an option %v), menu open %v; want the next control and the menu closed", st.What, st.Option, st.Open)
	}
	settle()
	p.eval(fmFocus, &st)
	if st.Option || st.Open || !st.Visible {
		t.Errorf("Tab from an option, once settled: focus on %q (an option %v, on screen %v), menu open %v", st.What, st.Option, st.Visible, st.Open)
	}

	// A click on an option still chooses it: the box keeps focus, so the
	// menu's closing on focus leaving does not take the click away.
	p.run(chromedp.Click(chromedp.CSS(`#fm-input`)))
	p.waitFor(`!document.querySelector("#fm-under-test .filter-menu").hidden`)
	p.clickText("#fm-under-test .filter-menu-item", "Status")
	p.waitFor(`document.querySelector("#fm-input").value === "Status: " && [...document.querySelectorAll("#fm-under-test .filter-menu-item")].some((b) => b.textContent === "Ready")`)
	p.clickText("#fm-under-test .filter-menu-item", "Ready")
	p.waitFor(`[...document.querySelectorAll("#view .filter-chips .chip")].some((c) => c.textContent.includes("Status: Ready"))`)

	// The audit's whole-page Tab walk.
	showFilterMenu(p)
	for _, fl := range p.keyboardFailures() {
		t.Errorf("the page's Tab walk: %s", fl)
	}
}
