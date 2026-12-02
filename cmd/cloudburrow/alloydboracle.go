package main

// oracle_fdw 1.2, opt-in (#2316, internal/service/alloydb's oracle.go): a
// server whose cluster's record says who accepted Oracle Instant Client's
// terms runs the image components.AlloyDBOracleFDWBuild makes over the
// image it would run otherwise, which downloads Instant Client and builds
// oracle_fdw; every other server runs as before, and CREATE EXTENSION
// oracle_fdw answers that it is not available.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/service/alloydb"
	"github.com/cloudburrow/cloudburrow/internal/service/sqladmin"
)

// oracleTermsOf is the acceptance of Oracle Instant Client's terms cfg was
// started with (`up --accept-oracle-instant-client-terms`,
// CLOUDBURROW_ACCEPT_ORACLE_INSTANT_CLIENT_TERMS=Y or a named
// configuration file's alloydb.acceptOracleInstantClientTerms), recorded
// as made by the user running `up`, now; nil when it was not.
func oracleTermsOf(cfg config.Config, now string) *alloydb.OracleAcceptance {
	if !cfg.AlloyDB.AcceptOracleInstantClientTerms {
		return nil
	}
	via := alloydb.OracleViaFile
	switch cfg.Source.OracleTerms {
	case "flag":
		via = alloydb.OracleViaFlag
	case "env":
		via = alloydb.OracleViaEnv
	}
	return &alloydb.OracleAcceptance{AcceptedBy: sqladmin.LocalUser(), AcceptedAt: now, Via: via}
}

// oracleTermsFile is where `up` records the acceptance it was started
// with, in the instance's directory, for `status`; it is removed when `up`
// is started without one.
const oracleTermsFile = "alloydb-oracle-instant-client-terms.json"

func recordOracleTerms(cfg config.Config, a *alloydb.OracleAcceptance) error {
	path := filepath.Join(cfg.InstanceDir(), oracleTermsFile)
	if a == nil {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	b, err := json.MarshalIndent(a, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(cfg.InstanceDir(), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o600)
}

// oracleTermsStatus is what `status` says of Oracle Instant Client's
// terms: the acceptance `up` was started with, and that of each cluster
// whose servers have oracle_fdw.
type oracleTermsStatus struct {
	Up       *alloydb.OracleAcceptance            `json:"up,omitempty"`
	Clusters map[string]*alloydb.OracleAcceptance `json:"clusters,omitempty"`
}

func readOracleTermsStatus(cfg config.Config) oracleTermsStatus {
	var st oracleTermsStatus
	if b, err := os.ReadFile(filepath.Join(cfg.InstanceDir(), oracleTermsFile)); err == nil {
		var a alloydb.OracleAcceptance
		if json.Unmarshal(b, &a) == nil {
			st.Up = &a
		}
	}
	if b, err := os.ReadFile(filepath.Join(cfg.InstanceDir(), "alloydb.json")); err == nil {
		var recs struct {
			Oracle map[string]*alloydb.OracleAcceptance `json:"oracle"`
		}
		if json.Unmarshal(b, &recs) == nil && len(recs.Oracle) > 0 {
			st.Clusters = recs.Oracle
		}
	}
	return st
}

// oracleTermsLines are status's lines for st.
func oracleTermsLines(st oracleTermsStatus) []string {
	var out []string
	if st.Up != nil {
		out = append(out, fmt.Sprintf("Oracle Instant Client terms: accepted by %s at %s via %s", st.Up.AcceptedBy, st.Up.AcceptedAt, st.Up.Via))
	} else {
		out = append(out, "Oracle Instant Client terms: not accepted; AlloyDB's oracle_fdw is not available "+
			"(cloudburrow up --accept-oracle-instant-client-terms accepts them for every new cluster)")
	}
	names := make([]string, 0, len(st.Clusters))
	for n := range st.Clusters {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if a := st.Clusters[n]; a.Accepted() {
			out = append(out, fmt.Sprintf("  %s: has oracle_fdw, accepted by %s at %s via %s", n, a.AcceptedBy, a.AcceptedAt, a.Via))
		}
	}
	return out
}

// oracleTermsReportOf is status --format json's
// alloydb_oracle_instant_client_terms: nil when there is nothing to report.
func oracleTermsReportOf(st oracleTermsStatus) *oracleTermsStatus {
	if st.Up == nil && len(st.Clusters) == 0 {
		return nil
	}
	return &st
}

// runningOracleTerms is runningMSSQLEULA for Oracle Instant Client's terms.
func runningOracleTerms(st oracleTermsStatus, info runtimeInfo, live bool) oracleTermsStatus {
	if live && info.Settings != nil && !info.Settings.AcceptOracleInstantClientTerms {
		st.Up = nil
	}
	return st
}

// ensureOracleFDW builds and loads the oracle_fdw image over the image
// spec's server would run, when its cluster's record says who accepted
// Oracle Instant Client's terms, and only then: once per base image. A
// server without the record, or on AlloyDB Omni's image, is left as it is.
// A build that fails leaves the server on its image without oracle_fdw,
// and says why; it is not retried until the next `up`.
func (e *alloyDBEngine) ensureOracleFDW(ctx context.Context, spec alloydb.ServerSpec) {
	if !spec.OracleFDW.Accepted() {
		return
	}
	if spec.Omni.Accepted() && components.AlloyDBOmniImage(spec.Version) != "" {
		return
	}
	base := e.backend(spec).Image
	e.oracleMu.Lock()
	defer e.oracleMu.Unlock()
	if e.oracleImages[base] || e.oracle[base] != "" || e.oracleFailed[base] {
		return
	}
	tag, args, ok := components.AlloyDBOracleFDWBuild(spec.Version, base)
	if !ok {
		return
	}
	build := e.buildOracle
	if build == nil {
		build = func(ctx context.Context, tag string, args []string, dockerfile string) error {
			return alloyDBBuild(ctx, e.cfg, tag, args, dockerfile)
		}
	}
	load := e.loadImage
	if load == nil {
		load = func(ctx context.Context, tag string) error { return alloyDBLoad(ctx, e.cfg, tag) }
	}
	err := build(ctx, tag, args, components.AlloyDBOracleFDWDockerfile)
	if err == nil {
		err = load(ctx, tag)
	}
	if err != nil {
		e.logf("AlloyDB: oracle_fdw is not available on %s's servers of %s: its image (Oracle Instant Client, accepted by %s via %s): %v",
			spec.Version, base, spec.OracleFDW.AcceptedBy, spec.OracleFDW.Via, err)
		if e.oracleFailed == nil {
			e.oracleFailed = map[string]bool{}
		}
		e.oracleFailed[base] = true
		return
	}
	if e.oracle == nil {
		e.oracle, e.oracleImages = map[string]string{}, map[string]bool{}
	}
	e.oracle[base] = tag
	e.oracleImages[tag] = true
}

// withOracleFDW runs b, spec's server, from the oracle_fdw image built over
// its image, when its cluster's record says who accepted Oracle Instant
// Client's terms and the image is built.
func (e *alloyDBEngine) withOracleFDW(b components.Backend, spec alloydb.ServerSpec) components.Backend {
	if !spec.OracleFDW.Accepted() {
		return b
	}
	e.oracleMu.Lock()
	img := e.oracle[b.Image]
	e.oracleMu.Unlock()
	if img == "" {
		return b
	}
	b.Image, b.PullPolicy = img, "Never"
	return b
}

// oracleFDWLabel is the console's oracle_fdw of a cluster whose servers
// have it under a (nil: they do not).
func oracleFDWLabel(a *alloydb.OracleAcceptance) string {
	if !a.Accepted() {
		return "Not available (Oracle Instant Client's terms were not accepted for this cluster)"
	}
	return fmt.Sprintf("Available (Oracle Instant Client's terms accepted by %s at %s via %s)", a.AcceptedBy, a.AcceptedAt, a.Via)
}
