package config

import (
	"io"
	"strings"
	"testing"
)

// The non-commercial licences of the models BigQuery's TimesFM 3.0 and
// TabFM forms run on (#2295) are accepted only by the user's own flag or
// variable, never by default nor a configuration file. This test never
// sets either (test/repo's gatedterms2295_test.go holds every test to
// that): it checks the default, that no file field carries them, and the
// flags' words.
func TestGatedModelTermsAreTheUsers(t *testing.T) {
	dir := t.TempDir()
	cfg, err := Load(Options{Getenv: func(string) string { return "" }, WorkDir: dir})
	if err != nil || cfg.AcceptTimesFMTerms || cfg.AcceptTabFMTerms || cfg.Source.TimesFMTerms != "" || cfg.Source.TabFMTerms != "" {
		t.Fatalf("default: %v %+v", err, cfg)
	}
	if cfg.TabFMVersion != "" {
		t.Errorf("TabFMVersion = %q, want the broker's default", cfg.TabFMVersion)
	}
	fs, _ := newFlagSet(io.Discard)
	for name, url := range map[string]string{"accept-timesfm-noncommercial-terms": TimesFMTermsURL, "accept-tabfm-noncommercial-terms": TabFMTermsURL} {
		f := fs.Lookup(name)
		if f == nil {
			t.Fatalf("no --%s", name)
		}
		if f.DefValue != "false" || !strings.Contains(f.Usage, "forbids production and commercial use") || !strings.Contains(f.Usage, url) {
			t.Errorf("--%s: default %s, usage %q", name, f.DefValue, f.Usage)
		}
	}
}

// TestTabFMVersion: CLOUDBURROW_TABFM_VERSION names a published TabFM
// checkpoint.
func TestTabFMVersion(t *testing.T) {
	for v, ok := range map[string]bool{"1.0.0": true, "1.1.0": true, "2.0.0": false, "latest": false} {
		cfg, err := Load(Options{Getenv: func(k string) string {
			if k == EnvPrefix+"TABFM_VERSION" {
				return v
			}
			return ""
		}, WorkDir: t.TempDir()})
		if ok && (err != nil || cfg.TabFMVersion != v) || !ok && err == nil {
			t.Errorf("%s: %v %q", v, err, cfg.TabFMVersion)
		}
		cfg, err = Load(Options{Args: []string{"--tabfm-version", v}, Getenv: func(string) string { return "" }, WorkDir: t.TempDir()})
		if err == nil {
			err = cfg.Validate()
		}
		if ok && (err != nil || cfg.TabFMVersion != v) || !ok && err == nil {
			t.Errorf("--tabfm-version %s: %v %q", v, err, cfg.TabFMVersion)
		}
	}
}
