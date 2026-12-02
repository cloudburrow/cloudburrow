package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Oracle's Instant Client terms (#2316) are accepted only by the user's own
// flag, environment variable or a configuration file the user named, as
// Google's AlloyDB Omni terms are: never by default, never by a discovered
// ./cloudburrow.json, and never by an environment value other than Y. The
// flag and variable are parsed in process (Options.Args and a fake
// Getenv): the test sets neither in its own environment, starts nothing and
// downloads nothing.
func TestAcceptOracleInstantClientTerms(t *testing.T) {
	dir := t.TempDir()
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	load := func(args []string, e map[string]string) (Config, error) {
		return Load(Options{Args: args, Getenv: env(e), WorkDir: dir})
	}
	const flag, key = "--accept-oracle-instant-client-terms", "CLOUDBURROW_ACCEPT_ORACLE_INSTANT_CLIENT_TERMS"
	cfg, err := load(nil, nil)
	if err != nil || cfg.AlloyDB.AcceptOracleInstantClientTerms || cfg.Source.OracleTerms != "" {
		t.Fatalf("default: %v %v %q", err, cfg.AlloyDB.AcceptOracleInstantClientTerms, cfg.Source.OracleTerms)
	}
	if cfg, err = load([]string{flag}, nil); err != nil || !cfg.AlloyDB.AcceptOracleInstantClientTerms || cfg.Source.OracleTerms != "flag" {
		t.Errorf("flag: %v %v %q", err, cfg.AlloyDB.AcceptOracleInstantClientTerms, cfg.Source.OracleTerms)
	}
	if cfg.AlloyDB.AcceptOmniTerms {
		t.Error("the Oracle flag accepted the AlloyDB Omni terms")
	}
	if cfg, err = load(nil, map[string]string{key: "Y"}); err != nil || !cfg.AlloyDB.AcceptOracleInstantClientTerms || cfg.Source.OracleTerms != "env" {
		t.Errorf("env: %v %v %q", err, cfg.AlloyDB.AcceptOracleInstantClientTerms, cfg.Source.OracleTerms)
	}
	for _, v := range []string{"y", "yes", "1", "true"} {
		if _, err := load(nil, map[string]string{key: v}); err == nil || !strings.Contains(err.Error(), OracleInstantClientTermsURL) {
			t.Errorf("%s=%s: %v, want a refusal naming Oracle's terms", key, v, err)
		}
	}
	if cfg, err = load([]string{flag + "=false"}, map[string]string{key: "Y"}); err != nil || cfg.AlloyDB.AcceptOracleInstantClientTerms || cfg.Source.OracleTerms != "" {
		t.Errorf("flag false over env: %v %v %q", err, cfg.AlloyDB.AcceptOracleInstantClientTerms, cfg.Source.OracleTerms)
	}
	// The Omni terms do not accept Oracle's.
	if cfg, err = load([]string{"--accept-alloydb-omni-terms"}, nil); err != nil || cfg.AlloyDB.AcceptOracleInstantClientTerms {
		t.Errorf("Omni flag: %v %v", err, cfg.AlloyDB.AcceptOracleInstantClientTerms)
	}
	named := filepath.Join(t.TempDir(), "mine.json")
	if err := os.WriteFile(named, []byte(`{"alloydb": {"acceptOracleInstantClientTerms": true}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if cfg, err = load([]string{"--config", named}, nil); err != nil || !cfg.AlloyDB.AcceptOracleInstantClientTerms || cfg.Source.OracleTerms != "file" {
		t.Errorf("named file: %v %v %q", err, cfg.AlloyDB.AcceptOracleInstantClientTerms, cfg.Source.OracleTerms)
	}
	if err := os.WriteFile(filepath.Join(dir, DefaultFileName), []byte(`{"alloydb": {"acceptOracleInstantClientTerms": true}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = load(nil, nil); err == nil || !strings.Contains(err.Error(), flag) {
		t.Errorf("the discovered file: %v, want a refusal naming the flag", err)
	}
	if err := os.WriteFile(filepath.Join(dir, DefaultFileName), []byte(`{"alloydb": {"acceptOracleInstantClientTerms": false}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if cfg, err = load(nil, nil); err != nil || cfg.AlloyDB.AcceptOracleInstantClientTerms {
		t.Errorf("discovered false: %v %v", err, cfg.AlloyDB.AcceptOracleInstantClientTerms)
	}
}
