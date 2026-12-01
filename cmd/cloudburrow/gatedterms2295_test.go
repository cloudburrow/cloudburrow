package main

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/modelgarden"
)

// TestGatedTermsOf (#2295): `up` records the licences it was started
// accepting, each with its licence, who, when and how; none by default.
// (The config fields are set here directly: no test sets the flags or
// variables, test/repo's gatedterms2295_test.go.)
func TestGatedTermsOf(t *testing.T) {
	now := time.Date(2026, 12, 1, 15, 4, 5, 0, time.FixedZone("EST", -5*3600))
	if got := gatedTermsOf(config.Config{}, now); len(got) != 0 {
		t.Fatalf("default = %v", got)
	}
	cfg := config.Config{AcceptTimesFMTerms: true, AcceptTabFMTerms: true, TabFMVersion: "1.0.0"}
	cfg.Source.TimesFMTerms, cfg.Source.TabFMTerms = "flag", "env"
	got := gatedTermsOf(cfg, now)
	tf, tab := got[modelgarden.TermsTimesFM], got[modelgarden.TermsTabFM]
	if tf == nil || tf.Via != modelgarden.TermsViaFlag || tf.AcceptedAt != "2026-12-01T20:04:05Z" || tf.Licence != "TimesFM Non-Commercial License v1.0" ||
		tf.LicenceURL != config.TimesFMTermsURL || !tf.Accepted() {
		t.Errorf("timesfm = %+v", tf)
	}
	if tab == nil || tab.Via != modelgarden.TermsViaEnv || !strings.Contains(tab.LicenceURL, "tabfm-1.0.0-pytorch") {
		t.Errorf("tabfm = %+v", tab)
	}
}

// TestGatedTermsStatus: status names each licence, accepted or not, and
// how to accept it.
func TestGatedTermsStatus(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Config{StateDir: dir, Name: "x"}
	if readGatedTerms(cfg) != nil {
		t.Fatal("terms with no ledger")
	}
	lines := gatedTermsLines(nil)
	if len(lines) != 2 || !strings.Contains(lines[0], "TimesFM Non-Commercial License v1.0: not accepted") ||
		!strings.Contains(lines[0], "--accept-timesfm-noncommercial-terms") || !strings.Contains(lines[1], "CLOUDBURROW_ACCEPT_TABFM_NONCOMMERCIAL_TERMS=Y") {
		t.Errorf("none = %q", lines)
	}
	l := &modelgarden.TermsLedger{Path: termsLedgerPath(cfg)}
	if err := l.Record(modelgarden.TermsTabFM, &modelgarden.TermsAcceptance{Licence: "TabFM Non-Commercial License v1.0",
		AcceptedBy: "someone", AcceptedAt: "2026-12-01T20:04:05Z", Via: modelgarden.TermsViaConsole}); err != nil {
		t.Fatal(err)
	}
	terms := readGatedTerms(cfg)
	lines = gatedTermsLines(terms)
	if terms[modelgarden.TermsTabFM] == nil || !strings.Contains(lines[1], "accepted by someone at 2026-12-01T20:04:05Z via the console's Query settings checkbox") ||
		!strings.Contains(lines[0], "not accepted") {
		t.Errorf("console = %q", lines)
	}
}

// TestStudioTermsHeaders: Query settings' checkboxes send the licences'
// headers, and only when checked.
func TestStudioTermsHeaders(t *testing.T) {
	h := http.Header{}
	studioTermsHeaders(h, studioQuery{})
	if len(h) != 0 {
		t.Errorf("unchecked = %v", h)
	}
	studioTermsHeaders(h, studioQuery{AcceptTabFMTerms: true})
	if h.Get(modelgarden.TermsHeader(modelgarden.TermsTabFM)) != "Y" || h.Get(modelgarden.TermsHeader(modelgarden.TermsTimesFM)) != "" {
		t.Errorf("tabfm = %v", h)
	}
}

// TestGatedFixtureIsOff: `up` serves no fixture unless the compat tests
// ask for it.
func TestGatedFixtureIsOff(t *testing.T) {
	t.Setenv(modelgarden.FixtureEnv, "")
	if gatedFixture() {
		t.Error("fixture on")
	}
}
