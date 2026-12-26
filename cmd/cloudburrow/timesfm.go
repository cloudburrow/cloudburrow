package main

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/hostguard"
	"github.com/cloudburrow/cloudburrow/internal/modelgarden"
	"github.com/cloudburrow/cloudburrow/internal/portrange"
	"github.com/cloudburrow/cloudburrow/internal/service/sqladmin"
)

// BigQuery's TimesFM (#2293): AI.FORECAST, AI.DETECT_ANOMALIES and
// AI.EVALUATE run on a TimesFM the instance manages, as BigQuery's run on
// the one built into BigQuery ML, with no endpoint for the user to deploy
// (internal/modelgarden's TimesFMService). Its broker is bound with
// BigQuery on a port chosen when `up` starts, and published to the cluster
// through cloudburrow-host, where the BigQuery front reaches it
// (--timesfm); the workload itself starts on the cluster the first time
// one of the functions runs. CloudBurrow's own API, not a Google one.

// timesFMEnabled is whether `up` serves BigQuery's TimesFM.
func timesFMEnabled(cfg config.Config) bool {
	return serviceEnabled(cfg, config.ServiceBigQuery)
}

// timesFMService serves the broker on loopback, behind hostguard.
type timesFMService struct {
	addr string
	out  io.Writer
	h    *modelgarden.TimesFMService
	// g serves the models behind a non-commercial licence the end user
	// accepts (#2295): TimesFM 3.0 and TabFM, on the same broker.
	g   *modelgarden.GatedService
	srv *http.Server
	ln  net.Listener
}

// ServeHTTP routes the gated models' paths to g, the rest to h.
func (s *timesFMService) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if s.g != nil && s.g.Handles(r.URL.Path) {
		s.g.ServeHTTP(w, r)
		return
	}
	s.h.ServeHTTP(w, r)
}

// gatedFixture reports whether `up` runs the compat tests' fixture for
// the gated models (modelgarden.FixtureEnv=1): a fake hub, the fixture
// headers, never a Google checkpoint.
func gatedFixture() bool { return os.Getenv(modelgarden.FixtureEnv) == "1" }

// termsLedgerPath is the instance's record of the gated models'
// acceptances.
func termsLedgerPath(cfg config.Config) string {
	return filepath.Join(cfg.InstanceDir(), modelgarden.TermsFile)
}

// readGatedTerms is the instance's record of the gated models' licences
// accepted: nil when none is.
func readGatedTerms(cfg config.Config) map[string]*modelgarden.TermsAcceptance {
	all := modelgarden.ReadTermsLedger(termsLedgerPath(cfg))
	if len(all) == 0 {
		return nil
	}
	return all
}

// gatedTermsLines are status's lines for the gated models' licences.
func gatedTermsLines(terms map[string]*modelgarden.TermsAcceptance) []string {
	var out []string
	for _, key := range []string{modelgarden.TermsTimesFM, modelgarden.TermsTabFM} {
		licence, _ := modelgarden.LicenceOf(key, "")
		if a := terms[key]; a != nil && a.Accepted() {
			out = append(out, fmt.Sprintf("%s: accepted by %s at %s via %s (non-commercial, non-production use only)",
				licence, a.AcceptedBy, a.AcceptedAt, a.Describe(key)))
			continue
		}
		out = append(out, fmt.Sprintf("%s: not accepted; BigQuery's %s forms answer 501 (cloudburrow up %s, %s=Y, or the "+
			"console's Query settings checkbox accepts it)", licence, map[string]string{modelgarden.TermsTimesFM: "TimesFM 3.0 and multivariate AI.FORECAST",
			modelgarden.TermsTabFM: "AI.EVALUATE TabFM"}[key], modelgarden.TermsFlag(key), modelgarden.TermsEnv(key)))
	}
	return out
}

// gatedTermsOf are the acceptances cfg was started with (`up
// --accept-timesfm-noncommercial-terms` /
// --accept-tabfm-noncommercial-terms or their variables), made by the
// user running `up`, at now.
func gatedTermsOf(cfg config.Config, now time.Time) map[string]*modelgarden.TermsAcceptance {
	out := map[string]*modelgarden.TermsAcceptance{}
	for key, on := range map[string]struct {
		accepted bool
		source   string
	}{
		modelgarden.TermsTimesFM: {cfg.AcceptTimesFMTerms, cfg.Source.TimesFMTerms},
		modelgarden.TermsTabFM:   {cfg.AcceptTabFMTerms, cfg.Source.TabFMTerms},
	} {
		if !on.accepted {
			continue
		}
		via := modelgarden.TermsViaFlag
		if on.source == "env" {
			via = modelgarden.TermsViaEnv
		}
		licence, url := modelgarden.LicenceOf(key, cfg.TabFMVersion)
		out[key] = &modelgarden.TermsAcceptance{Licence: licence, LicenceURL: url, AcceptedBy: sqladmin.LocalUser(),
			AcceptedAt: now.UTC().Format(time.RFC3339), Via: via}
	}
	return out
}

// pinTimesFMPort chooses the broker's port and holds it until the broker
// binds it, so the BigQuery front's arguments can name it.
func pinTimesFMPort(cfg config.Config) (string, error) {
	port, err := holdPort(cfg.BindAddress)
	if err != nil {
		return "", fmt.Errorf("choose a port for BigQuery's TimesFM: %w", err)
	}
	return net.JoinHostPort(cfg.BindAddress, strconv.Itoa(port)), nil
}

// newTimesFMService is the broker on addr, or nil when timesFMEnabled is
// false or addr is empty.
func newTimesFMService(cfg config.Config, addr string, out io.Writer) *timesFMService {
	if !timesFMEnabled(cfg) || addr == "" {
		return nil
	}
	logf := func(format string, args ...any) { fmt.Fprintf(out, "cloudburrow: "+format+"\n", args...) }
	kube := &modelgarden.KubeCluster{Kubeconfig: cfg.KubeconfigPath(), Namespace: cfg.Cluster.Namespace,
		Instance: cfg.Name, ClusterName: cfg.ClusterName(), Proxy: cfg.LocalAI.ModelGardenProxy}
	s := &timesFMService{addr: addr, out: out, h: &modelgarden.TimesFMService{Cluster: kube, Logf: logf}}
	// The gated models (#2295): the acceptances `up` was started with
	// are recorded, an earlier flag's dropped, the console's kept.
	ledger := &modelgarden.TermsLedger{Path: termsLedgerPath(cfg)}
	if err := ledger.StartUp(gatedTermsOf(cfg, time.Now())); err != nil {
		logf("BigQuery: recording the non-commercial licences' acceptance: %v", err)
	}
	for key, a := range ledger.All() {
		logf("BigQuery: the %s (%s) was accepted by %s at %s via %s: %s", a.Licence, a.LicenceURL, a.AcceptedBy, a.AcceptedAt,
			a.Describe(key), map[string]string{modelgarden.TermsTimesFM: "TimesFM 3.0 and multivariate AI.FORECAST are served, " +
				"for non-commercial, non-production use only", modelgarden.TermsTabFM: "AI.EVALUATE's TabFM form is served, " +
				"for non-commercial, non-production use only"}[key])
	}
	s.g = &modelgarden.GatedService{Cluster: kube, Terms: ledger, TabFMVersion: cfg.TabFMVersion, Logf: logf, User: sqladmin.LocalUser}
	if gatedFixture() {
		// The compat tests' fixture: the pods reach the broker's fake hub
		// through cloudburrow-host, as the front reaches the broker.
		_, port, _ := net.SplitHostPort(addr)
		s.g.Fixture = true
		s.g.FakeHubKey = rand.Text()
		s.g.FakeHubURL = fmt.Sprintf("http://%s.%s.svc.cluster.local:%s/v1/gated-models/fakehub/%s", ClusterHostService, cfg.Cluster.Namespace, port, s.g.FakeHubKey)
		logf("BigQuery: %s=1: the gated models' test fixture (a fake hub and a stub model; no licence is accepted, "+
			"no Google checkpoint is downloaded)", modelgarden.FixtureEnv)
	}
	return s
}

func (s *timesFMService) Name() string { return "bigquery-timesfm" }

func (s *timesFMService) Start(context.Context) error {
	ln := takeHeldPort(s.addr)
	if ln == nil {
		var err error
		if ln, err = portrange.Listen("tcp", s.addr); err != nil {
			return fmt.Errorf("bigquery timesfm: listen on %s: %w", s.addr, err)
		}
	}
	s.ln = ln
	// Loopback-only, but a rebound or cross-site page reaches loopback
	// too (#676); the front names cloudburrow-host, which Wrap accepts.
	s.srv = &http.Server{Handler: hostguard.Wrap(runnerAuth(s, s.fakeHubRequest)), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = s.srv.Serve(ln) }()
	return nil
}

// fakeHubRequest is a fixture pod's download from the fake hub, which
// carries the hub's key in its path, not an instance credential; none
// outside the compat tests' fixture.
func (s *timesFMService) fakeHubRequest(r *http.Request) bool {
	return s.g != nil && s.g.FakeHubRequest(r)
}

func (s *timesFMService) Stop(ctx context.Context) error {
	if s.srv == nil {
		return nil
	}
	err := s.srv.Shutdown(ctx)
	// The workload stays on the cluster, which keeps it; its tunnel goes.
	s.h.Close()
	if s.g != nil {
		s.g.Close()
	}
	return err
}

// Addr is the bound address, "" before Start or for a nil broker.
func (s *timesFMService) Addr() string {
	if s == nil || s.ln == nil {
		return ""
	}
	return s.ln.Addr().String()
}
