//go:build browser

package browser

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/kb"
)

// TestSpannerEmulatorBuildOnTheInstancePage2392 (#2392), in the emulators
// shard: the Instance page's Emulator builds card says which build of the
// Spanner emulator the instance runs, as GET /api/instance/emulators and
// `cloudburrow status` report it: CloudBurrow's patched build, with its
// version, or Google's stock image, with the missing archive and the exact
// command that fetches it. With CLOUDBURROW_REQUIRE_PATCHED_SPANNER set
// (ci.yml's compat job, whose CLI embeds the pinned build) it must be the
// patched one. WCAG: the card is labelled by its heading, every text meets
// contrast and nothing is unnamed.
func TestSpannerEmulatorBuildOnTheInstancePage2392(t *testing.T) {
	needService(t, "spanner")
	token := strings.TrimSpace(os.Getenv(envAdminToken))
	if token == "" {
		t.Fatalf("%s is not set; the Instance page needs the instance's admin token", envAdminToken)
	}
	code, body := consoleDo(t, http.MethodGet, "/api/instance/emulators", "")
	if code != http.StatusOK {
		t.Fatalf("GET /api/instance/emulators = %d: %s", code, body)
	}
	var api struct {
		Attached  bool
		Emulators []struct {
			Service, Build, Version, Image, Arch, Archive, Fetch, Reason string
		}
	}
	if err := json.Unmarshal([]byte(body), &api); err != nil {
		t.Fatal(err)
	}
	if !api.Attached {
		t.Fatalf("GET /api/instance/emulators = %s: the console is not attached to the instance", body)
	}
	var spanner *struct {
		Service, Build, Version, Image, Arch, Archive, Fetch, Reason string
	}
	for i := range api.Emulators {
		if api.Emulators[i].Service == "spanner" {
			spanner = &api.Emulators[i]
		}
	}
	if spanner == nil {
		t.Fatalf("GET /api/instance/emulators = %s: no Spanner build is recorded on an instance serving Spanner", body)
	}
	switch spanner.Build {
	case "patched":
		if !strings.Contains(spanner.Version, "-cb.") || !strings.HasPrefix(spanner.Image, "dev.local/cloudburrow-spanner-emulator:") {
			t.Errorf("the patched build is %+v, want a -cb. version and the locally built image", *spanner)
		}
	case "stock":
		if os.Getenv("CLOUDBURROW_REQUIRE_PATCHED_SPANNER") != "" {
			t.Errorf("the instance runs Google's stock Spanner emulator (%s), but CLOUDBURROW_REQUIRE_PATCHED_SPANNER is set", spanner.Reason)
		}
		if !strings.HasPrefix(spanner.Fetch, "sh scripts/spanner-emulator-fetch.sh -arch ") ||
			!strings.HasPrefix(spanner.Archive, "internal/spannerimage/bin/spanner-emulator-") {
			t.Errorf("the stock build is %+v, want the missing archive and the fetch command", *spanner)
		}
	default:
		t.Fatalf("the Spanner build is %q, want patched or stock", spanner.Build)
	}

	p := open(t)
	p.navigate("/instance")
	p.waitFor(`document.querySelector("#instance-token-form #instance-token") !== null`)
	p.forgive() // the page's first read is refused with 401, on purpose
	p.run(chromedp.SendKeys(chromedp.CSS(`#instance-token`), token), chromedp.KeyEvent(kb.Enter))
	p.waitFor(`document.querySelector("#instance-emulator-spanner") !== null`)
	text := func(id string) string {
		var s string
		p.eval(`(document.getElementById("`+id+`") || {}).textContent || ""`, &s)
		return s
	}
	var build string
	p.eval(`document.getElementById("instance-emulator-spanner").dataset.build`, &build)
	if build != spanner.Build {
		t.Errorf("the card says the Spanner build is %q; the API says %q", build, spanner.Build)
	}
	got := text("instance-emulator-spanner")
	if spanner.Build == "patched" {
		if !strings.HasPrefix(got, "Patched "+spanner.Version) || !strings.Contains(got, spanner.Image) {
			t.Errorf("the Spanner row is %q, want Patched %s and image %s", got, spanner.Version, spanner.Image)
		}
	} else {
		if !strings.Contains(got, "Stock: Google's image "+spanner.Image) {
			t.Errorf("the Spanner row is %q, want it to say Stock and name %s", got, spanner.Image)
		}
		if w := text("instance-emulator-spanner-warning"); !strings.Contains(w, spanner.Archive) {
			t.Errorf("the warning is %q, want it to name %s", w, spanner.Archive)
		}
		if f := text("instance-emulator-spanner-fetch"); f != spanner.Fetch {
			t.Errorf("the fetch command is %q, want %q", f, spanner.Fetch)
		}
	}

	t.Run("WCAG", func(t *testing.T) {
		for _, u := range p.unnamedControls() {
			t.Errorf("the Instance page: an unnamed %s", u)
		}
		for _, c := range p.contrastFailures() {
			t.Errorf("the Instance page: %s", c)
		}
		var labelled bool
		p.eval(`(() => { const c = document.getElementById("instance-emulators-card");
			const h = document.getElementById(c.getAttribute("aria-labelledby")); return !!h && h.textContent === "Emulator builds"; })()`, &labelled)
		if !labelled {
			t.Error("the Emulator builds card is not labelled by its heading")
		}
	})
}
