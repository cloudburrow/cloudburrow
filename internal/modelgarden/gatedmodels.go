package modelgarden

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/k8s"
)

// BigQuery's non-commercial models, an end-user opt-in (#2295, after
// #2207's AlloyDB Omni terms).
//
// BigQuery's AI.FORECAST and AI.DETECT_ANOMALIES with model => 'TimesFM
// 3.0', AI.FORECAST's multivariate form (target_cols,
// past_covariate_cols, future_covariate_cols) and AI.EVALUATE's TabFM form
// (label_col, n_ensembles) run in BigQuery on models Google publishes for
// local use only under non-commercial licences: google/timesfm-3.0-pytorch
// under the TimesFM Non-Commercial License v1.0, and
// google/tabfm-1.0.0-pytorch and google/tabfm-1.1.0-pytorch under the
// TabFM Non-Commercial License v1.0 (the Hub's API, read anonymously
// 2026-12-01: license:other, not gated). Both licences bind whoever
// downloads the model and forbid production and commercial use, so
// CloudBurrow never downloads them on its own: only the end user may
// accept a licence, for their instance, with `cloudburrow up
// --accept-timesfm-noncommercial-terms` /
// --accept-tabfm-noncommercial-terms, the matching
// CLOUDBURROW_ACCEPT_..._TERMS=Y, or the BigQuery Studio query editor's
// Query settings checkbox, which sends TermsHeader(key): Y with the query.
// Who accepted, when and how is recorded (TermsLedger, the instance's
// bigquery-model-terms.json) and shown by `cloudburrow status`. Only then
// does GatedService start the model's workload on the instance's cluster,
// whose pod downloads the checkpoint at its pinned revision and checks
// every file against its pinned hash (runtime/fetch_pinned.py) before
// anything loads it. Without an acceptance the BigQuery front answers
// those forms with an error naming the opt-in, and nothing is run or
// downloaded.
//
// The code that runs the models is Apache-2.0: timesfm 3.0.2's timesfm3
// package (already the timesfm runtime's) and tabfm 1.0.1, on PyTorch's
// CPU build. Only the checkpoints are under the non-commercial licences.

// The terms' keys.
const (
	TermsTimesFM = "timesfm"
	TermsTabFM   = "tabfm"
)

// PinnedFile is one checkpoint file: its path in the repository, its size
// and its hash, the LFS object's SHA-256 for a large file or the git blob's
// SHA-1 for a small one (both from the Hub's API, ?blobs=true).
type PinnedFile struct {
	Path    string
	Size    int64
	SHA256  string
	GitSHA1 string
}

// GatedModel is a model behind a licence the end user accepts.
type GatedModel struct {
	Key        string // TermsTimesFM or TermsTabFM
	Title      string
	Licence    string
	LicenceURL string
	HFID       string
	Revision   string
	Files      []PinnedFile
}

// TimesFM3Model is google/timesfm-3.0-pytorch at its pinned commit.
var TimesFM3Model = GatedModel{
	Key: TermsTimesFM, Title: "TimesFM 3.0", Licence: "TimesFM Non-Commercial License v1.0",
	LicenceURL: "https://huggingface.co/google/timesfm-3.0-pytorch/blob/297aa8f81ab7e152fa70c00de64e2da596d50572/LICENSE",
	HFID:       "google/timesfm-3.0-pytorch", Revision: "297aa8f81ab7e152fa70c00de64e2da596d50572",
	Files: []PinnedFile{
		{Path: "config.json", Size: 1273, GitSHA1: "c1de41214b9c86940224b802a0d1744d65ad7781"},
		{Path: "model.safetensors", Size: 1322898824, SHA256: "a7592b0a8432baee54483254e5647856911ce69e09d09a9bb65904b2d98f17da"},
	},
}

// TabFMModels are google/tabfm-1.0.0-pytorch and -1.1.0-pytorch at their
// pinned commits: a classification and a regression checkpoint each, which
// tabfm 1.0.1's loader reads from those subfolders.
var TabFMModels = map[string]GatedModel{
	"1.0.0": {
		Key: TermsTabFM, Title: "TabFM 1.0.0", Licence: "TabFM Non-Commercial License v1.0",
		LicenceURL: "https://huggingface.co/google/tabfm-1.0.0-pytorch/blob/77cb9cc1b4fd3a9c77fbb9552c218200bb4dab83/LICENSE",
		HFID:       "google/tabfm-1.0.0-pytorch", Revision: "77cb9cc1b4fd3a9c77fbb9552c218200bb4dab83",
		Files: []PinnedFile{
			{Path: "classification/config.json", Size: 324, GitSHA1: "92473880ee9cccf321d9b010d5cf7fbb46ed583b"},
			{Path: "classification/model.safetensors", Size: 6557888408, SHA256: "928cb350becdc77cdb7a9e8c36deda88917bfd14a3091894a2dc516db58a2085"},
			{Path: "regression/config.json", Size: 325, GitSHA1: "61e3f1b7e6042b89fcfb21ef8e866c32b5f43cde"},
			{Path: "regression/model.safetensors", Size: 6591243724, SHA256: "bd5a615b0322a8f04a895038de6df6fbd71430eca750e1d792f31048654674a9"},
		},
	},
	"1.1.0": {
		Key: TermsTabFM, Title: "TabFM 1.1.0", Licence: "TabFM Non-Commercial License v1.0",
		LicenceURL: "https://huggingface.co/google/tabfm-1.1.0-pytorch/blob/d7cfd3b8d184d7c8fed4210aeba9e1c967d45f2a/LICENSE",
		HFID:       "google/tabfm-1.1.0-pytorch", Revision: "d7cfd3b8d184d7c8fed4210aeba9e1c967d45f2a",
		Files: []PinnedFile{
			{Path: "classification/config.json", Size: 324, GitSHA1: "3ece4eac352ad3e265858b1e29ceebb5937790ae"},
			{Path: "classification/model.safetensors", Size: 820550772, SHA256: "c34b2acf1274b2e7e2ccaf60b191e625a35da5416f1548dcd5b732f2aad1e717"},
			{Path: "regression/config.json", Size: 325, GitSHA1: "d0381b11fb161c11f8c22b5d92fff88df0857c54"},
			{Path: "regression/model.safetensors", Size: 824695714, SHA256: "6b75cf04d5ace29209dde0106c7969233fda9808983a145b3a742aaee0903d0e"},
		},
	},
}

// DefaultTabFMVersion is the TabFM checkpoint served unless
// CLOUDBURROW_TABFM_VERSION names the other: 1.1.0, the newer and the
// smaller (1.6 GB against 13 GB, which a CPU node of a laptop's cluster
// can hold). Which one BigQuery runs is not documented (UNVERIFIED, re-read 2026-12-01).
const DefaultTabFMVersion = "1.1.0"

// TabFMModel is the pinned checkpoint of version ("" for the default).
func TabFMModel(version string) (GatedModel, error) {
	if version == "" {
		version = DefaultTabFMVersion
	}
	m, ok := TabFMModels[version]
	if !ok {
		return GatedModel{}, fmt.Errorf("unknown TabFM version %q: 1.0.0 or 1.1.0", version)
	}
	return m, nil
}

// TermsFlag, TermsEnv and TermsHeader are how the end user accepts key's
// licence: the `up` flag, its environment variable (exactly Y) and the
// request header (Y) the console's Query settings checkbox sends.
func TermsFlag(key string) string { return "--accept-" + key + "-noncommercial-terms" }
func TermsEnv(key string) string {
	return "CLOUDBURROW_ACCEPT_" + strings.ToUpper(key) + "_NONCOMMERCIAL_TERMS"
}
func TermsHeader(key string) string {
	return "X-CloudBurrow-Accept-" + termsName(key) + "-NonCommercial-Terms"
}

func termsName(key string) string {
	if key == TermsTabFM {
		return "TabFM"
	}
	return "TimesFM"
}

// LicenceOf is key's licence name and link.
func LicenceOf(key, tabfmVersion string) (string, string) {
	if key == TermsTabFM {
		m, err := TabFMModel(tabfmVersion)
		if err != nil {
			m = TabFMModels[DefaultTabFMVersion]
		}
		return m.Licence, m.LicenceURL
	}
	return TimesFM3Model.Licence, TimesFM3Model.LicenceURL
}

// The ways an acceptance is made.
const (
	TermsViaFlag    = "flag"
	TermsViaEnv     = "env"
	TermsViaConsole = "console"
	// TermsViaFixture is the compat tests' fixture (GatedService.Fixture):
	// no terms are accepted, as its hub serves no Google checkpoint.
	TermsViaFixture = "test-fixture"
)

// TermsAcceptance is who accepted a licence, when and how.
type TermsAcceptance struct {
	Licence    string `json:"licence"`
	LicenceURL string `json:"licenceUrl"`
	AcceptedBy string `json:"acceptedBy"`
	AcceptedAt string `json:"acceptedAt"`
	Via        string `json:"via"`
}

// Accepted reports whether a is an acceptance.
func (a *TermsAcceptance) Accepted() bool {
	return a != nil && a.AcceptedAt != "" && a.AcceptedBy != ""
}

// Describe is a's how, in words.
func (a *TermsAcceptance) Describe(key string) string {
	switch a.Via {
	case TermsViaFlag:
		return "`cloudburrow up " + TermsFlag(key) + "`"
	case TermsViaEnv:
		return TermsEnv(key) + "=Y"
	case TermsViaConsole:
		return "the console's Query settings checkbox (request header " + TermsHeader(key) + ": Y)"
	case TermsViaFixture:
		return "a compat test fixture, which accepts no terms (its hub serves no Google checkpoint)"
	}
	return a.Via
}

// TermsFile is where an instance records the acceptances, in its
// directory.
const TermsFile = "bigquery-model-terms.json"

// TermsLedger is the instance's record of the acceptances, by key, kept
// in a file (empty Path: in memory only).
type TermsLedger struct {
	Path string
	mu   sync.Mutex
	recs map[string]*TermsAcceptance
	read bool
}

func (l *TermsLedger) load() {
	if l.read {
		return
	}
	l.read = true
	l.recs = map[string]*TermsAcceptance{}
	if l.Path == "" {
		return
	}
	if b, err := os.ReadFile(l.Path); err == nil {
		_ = json.Unmarshal(b, &l.recs)
	}
}

func (l *TermsLedger) save() error {
	if l.Path == "" {
		return nil
	}
	if len(l.recs) == 0 {
		if err := os.Remove(l.Path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	b, err := json.MarshalIndent(l.recs, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(l.Path), 0o700); err != nil {
		return err
	}
	tmp := l.Path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, l.Path)
}

// Get is key's acceptance, nil when there is none.
func (l *TermsLedger) Get(key string) *TermsAcceptance {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.load()
	if a := l.recs[key]; a.Accepted() {
		c := *a
		return &c
	}
	return nil
}

// All are the acceptances, by key.
func (l *TermsLedger) All() map[string]*TermsAcceptance {
	out := map[string]*TermsAcceptance{}
	for _, k := range []string{TermsTimesFM, TermsTabFM} {
		if a := l.Get(k); a != nil {
			out[k] = a
		}
	}
	return out
}

// Record records a as key's acceptance.
func (l *TermsLedger) Record(key string, a *TermsAcceptance) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.load()
	l.recs[key] = a
	return l.save()
}

// StartUp records what `up` was started with: a non-nil acceptance of a
// key replaces its record; a nil one removes an earlier flag's or
// variable's (an `up` started without them no longer accepts), keeping a
// console acceptance, which was made in the instance itself.
func (l *TermsLedger) StartUp(accepted map[string]*TermsAcceptance) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.load()
	for _, k := range []string{TermsTimesFM, TermsTabFM} {
		if a := accepted[k]; a.Accepted() {
			l.recs[k] = a
			continue
		}
		if r := l.recs[k]; r != nil && r.Via != TermsViaConsole {
			delete(l.recs, k)
		}
	}
	return l.save()
}

// ReadTermsLedger reads an instance's record without keeping it.
func ReadTermsLedger(path string) map[string]*TermsAcceptance {
	return (&TermsLedger{Path: path}).All()
}

// The broker's routes (GatedService) beside TimesFMForecastPath.
const (
	GatedTermsPath        = "/v1/gated-models"
	TimesFM3ForecastPath  = "/v1/timesfm3:forecast"
	TabFMPredictPath      = "/v1/tabfm:predict"
	gatedFakeHubPrefix    = "/v1/gated-models/fakehub/"
	TimesFM3ServiceName   = "bigquery-timesfm3"
	TabFMServiceName      = "bigquery-tabfm"
	EngineTimesFM3        = "timesfm3"
	EngineTabFM           = "tabfm"
	TermsRefusedErrorCode = "terms-not-accepted"
)

// The compat tests' fixture headers (GatedService.Fixture), answered only
// by a fixture instance: FixtureAcceptHeader names a key whose download
// to attempt from the fixture's fake hub, FixtureModelHeader: stub answers
// from StubTimesFM3 and StubTabFM, with nothing downloaded.
const (
	FixtureAcceptHeader = "X-CloudBurrow-Test-Fixture-Accept"
	FixtureModelHeader  = "X-CloudBurrow-Test-Fixture-Model"
	// FixtureEnv turns the fixture on, on the instance (`up`) and for the
	// compat tests.
	FixtureEnv = "CLOUDBURROW_TEST_GATED_MODEL_FIXTURE"
)

// GatedService runs the gated models on the instance's cluster, for the
// BigQuery front, once their licence is accepted.
type GatedService struct {
	Cluster Cluster
	Client  *http.Client
	Terms   *TermsLedger
	// TabFMVersion is the TabFM checkpoint, DefaultTabFMVersion when "".
	TabFMVersion string
	// ReadyTimeout bounds a workload's first start (PyTorch, the packages
	// and the checkpoint); 40 minutes when zero.
	ReadyTimeout time.Duration
	Logf         func(format string, args ...any)
	// User is who accepts through the console (the user running `up`),
	// Now the clock.
	User func() string
	Now  func() time.Time
	// Fixture is the compat tests' fixture (FixtureEnv): the workloads
	// download from FakeHubURL, the broker's own fake hub, which serves
	// bytes that are no Google checkpoint (so they fail their pinned hash),
	// and the fixture headers are answered. Never Hugging Face.
	Fixture    bool
	FakeHubURL string
	// FakeHubKey is the path segment after the fake hub's prefix that a
	// fixture pod's download must name (#3413): Hugging Face's client has
	// no credential of this instance's to present, so the key, which only
	// the pod is given (in FakeHubURL), stands for one. Empty serves the
	// fake hub to nobody.
	FakeHubKey string

	start  sync.Mutex
	mu     sync.Mutex
	ports  map[string]int
	hubLog []string
	// pinFailed is each workload whose checkpoint failed its pinned hash,
	// with the failure: it is not started again (and nothing downloaded
	// again) until the broker restarts with `up`.
	pinFailed map[string]string
}

// TermsPinFailedCode is the broker's error code for a checkpoint that
// failed its pinned hash: a failure no retry mends.
const TermsPinFailedCode = "checkpoint-pin-failed"

// pinFailure is the error of a checkpoint that failed its pin.
type pinFailure struct{ msg string }

func (e pinFailure) Error() string { return e.msg }

// GatedWorkload is model's workload: engine's pod (the timesfm3 or tabfm
// runtime), the pinned download first, labelled BigQuery's.
func GatedWorkload(name, engine string, m GatedModel, a *TermsAcceptance, hub string) Workload {
	eng := engines[engine]
	pod := eng.Pod(Plan{HFID: m.HFID, Revision: m.Revision})
	var pins []string
	for _, f := range m.Files {
		h := "sha256:" + f.SHA256
		if f.SHA256 == "" {
			h = "gitsha1:" + f.GitSHA1
		}
		pins = append(pins, f.Path+" "+strconv.FormatInt(f.Size, 10)+" "+h)
	}
	pod.Env["MODEL_PINS"] = strings.Join(pins, "\n")
	pod.Env["HF_HUB_DISABLE_IMPLICIT_TOKEN"] = "1"
	pod.Env["HF_HUB_OFFLINE"] = "1" // the libraries read /data/model only
	// The acceptance the download goes ahead on: fetch_pinned.py
	// downloads nothing without one.
	pod.Env["TERMS_LICENCE"] = m.Licence
	pod.Env["TERMS_LICENCE_URL"] = m.LicenceURL
	pod.Env["TERMS_ACCEPTED_BY"] = a.AcceptedBy
	pod.Env["TERMS_ACCEPTED_AT"] = a.AcceptedAt
	pod.Env["TERMS_VIA"] = a.Via
	if hub != "" {
		pod.Env["HF_ENDPOINT"] = hub
	}
	return Workload{Name: name, Image: eng.Image, Command: pod.Command, Args: pod.Args, Env: pod.Env,
		Files: pod.Files, HealthRoute: eng.HealthRoute, Labels: map[string]string{k8s.ServiceLabel: "bigquery"}}
}

func (s *GatedService) client() *http.Client {
	if s.Client != nil {
		return s.Client
	}
	return &http.Client{}
}

func (s *GatedService) logf(format string, args ...any) {
	if s.Logf != nil {
		s.Logf(format, args...)
	}
}

func (s *GatedService) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *GatedService) user() string {
	if s.User != nil {
		return s.User()
	}
	return "unknown"
}

// model is key's pinned checkpoint.
func (s *GatedService) model(key string) (GatedModel, string, string) {
	if key == TermsTabFM {
		m, err := TabFMModel(s.TabFMVersion)
		if err != nil {
			m = TabFMModels[DefaultTabFMVersion]
		}
		return m, TabFMServiceName, EngineTabFM
	}
	return TimesFM3Model, TimesFM3ServiceName, EngineTimesFM3
}

// GatedStatus is GET GatedTermsPath's answer: each licence, its
// acceptance, and (a fixture only) the fake hub's requests.
type GatedStatus struct {
	Models          map[string]GatedModelStatus `json:"models"`
	Fixture         bool                        `json:"fixture,omitempty"`
	FakeHubRequests []string                    `json:"fakeHubRequests,omitempty"`
}

// GatedModelStatus is one licence's.
type GatedModelStatus struct {
	Title      string           `json:"title"`
	Model      string           `json:"model"`
	Revision   string           `json:"revision"`
	Licence    string           `json:"licence"`
	LicenceURL string           `json:"licenceUrl"`
	Flag       string           `json:"flag"`
	Env        string           `json:"env"`
	Header     string           `json:"header"`
	Accepted   *TermsAcceptance `json:"accepted,omitempty"`
}

// Status is the licences' state.
func (s *GatedService) Status() GatedStatus {
	st := GatedStatus{Models: map[string]GatedModelStatus{}, Fixture: s.Fixture}
	for _, k := range []string{TermsTimesFM, TermsTabFM} {
		m, _, _ := s.model(k)
		st.Models[k] = GatedModelStatus{Title: m.Title, Model: m.HFID, Revision: m.Revision, Licence: m.Licence,
			LicenceURL: m.LicenceURL, Flag: TermsFlag(k), Env: TermsEnv(k), Header: TermsHeader(k), Accepted: s.accepted(k)}
	}
	if s.Fixture {
		s.mu.Lock()
		st.FakeHubRequests = append([]string(nil), s.hubLog...)
		s.mu.Unlock()
	}
	return st
}

// accepted is key's acceptance: the ledger's. A fixture instance has
// none: its fixture acceptance (accept) holds only for the request that
// carries the fixture's header, so a test without it still sees the
// refusal whatever ran before it.
func (s *GatedService) accepted(key string) *TermsAcceptance {
	if s.Fixture {
		return nil
	}
	return s.Terms.Get(key)
}

// RefusalMessage is what the front says when key's licence is not
// accepted: the licence, where to read it, and the three ways to accept
// it.
func RefusalMessage(key, licence, licenceURL string) string {
	return fmt.Sprintf("this form runs on %s, published under the %s (%s), which forbids production and commercial use and "+
		"which only you can accept, for your instance; CloudBurrow never accepts it nor downloads the model for you. "+
		"To accept it, start the instance with `cloudburrow up %s` (or %s=Y), or check \"I accept the %s\" in the "+
		"console's BigQuery Studio, Edit > Query settings, and run the query again. Nothing was run or downloaded.",
		map[string]string{TermsTimesFM: "TimesFM 3.0 (google/timesfm-3.0-pytorch)", TermsTabFM: "TabFM (google/tabfm-*-pytorch)"}[key],
		licence, licenceURL, TermsFlag(key), TermsEnv(key), licence)
}

// accept records a console (or fixture) acceptance a request carries,
// and returns key's acceptance.
func (s *GatedService) accept(r *http.Request, key string) (*TermsAcceptance, error) {
	m, _, _ := s.model(key)
	if s.Fixture && strings.EqualFold(r.Header.Get(FixtureAcceptHeader), key) {
		a := &TermsAcceptance{Licence: m.Licence, LicenceURL: m.LicenceURL, AcceptedBy: "test fixture (no terms accepted)",
			AcceptedAt: s.now().UTC().Format(time.RFC3339), Via: TermsViaFixture}
		return a, s.Terms.Record(key, a)
	}
	if !s.Fixture && r.Header.Get(TermsHeader(key)) == "Y" {
		if a := s.Terms.Get(key); a != nil {
			return a, nil
		}
		a := &TermsAcceptance{Licence: m.Licence, LicenceURL: m.LicenceURL, AcceptedBy: s.user(),
			AcceptedAt: s.now().UTC().Format(time.RFC3339), Via: TermsViaConsole}
		s.logf("BigQuery: %s accepted the %s (%s) in the console's query editor, for %s", a.AcceptedBy, m.Licence, m.LicenceURL, m.HFID)
		return a, s.Terms.Record(key, a)
	}
	return s.accepted(key), nil
}

// Ensure starts key's workload when it is not running, under a, and
// returns the host port of its tunnel.
func (s *GatedService) Ensure(ctx context.Context, key string, a *TermsAcceptance) (int, error) {
	if s.Cluster == nil {
		return 0, fmt.Errorf("this instance has no cluster to run the model on")
	}
	m, name, engine := s.model(key)
	s.mu.Lock()
	port := s.ports[name]
	s.mu.Unlock()
	if port > 0 && s.healthy(ctx, port) {
		return port, nil
	}
	s.start.Lock()
	defer s.start.Unlock()
	s.mu.Lock()
	failed := s.pinFailed[name]
	s.mu.Unlock()
	if failed != "" {
		return 0, pinFailure{failed + " (not started again until `cloudburrow up` restarts the instance)"}
	}
	o, err := s.Cluster.Observe(ctx, name)
	if err != nil {
		return 0, fmt.Errorf("read the %s workload: %w", m.Title, err)
	}
	if o.Phase == PhaseMissing || o.Phase == PhaseFailed {
		if o.Phase == PhaseFailed {
			_ = s.Cluster.Remove(ctx, name)
		}
		hub := ""
		if s.Fixture {
			hub = s.FakeHubURL
		}
		s.logf("starting BigQuery's %s (%s @ %s) on the instance's cluster, its %s accepted by %s at %s via %s: the first run "+
			"installs PyTorch's CPU build and the runtime and downloads the checkpoint, checked against its pinned hashes",
			m.Title, m.HFID, m.Revision[:12], m.Licence, a.AcceptedBy, a.AcceptedAt, a.Describe(key))
		if err := s.Cluster.Apply(ctx, GatedWorkload(name, engine, m, a, hub), ""); err != nil {
			return 0, err
		}
	}
	timeout := s.ReadyTimeout
	if timeout <= 0 {
		timeout = 40 * time.Minute
	}
	deadline := time.Now().Add(timeout)
	for {
		o, err := s.Cluster.Observe(ctx, name)
		if err == nil {
			switch o.Phase {
			case PhaseFailed:
				// A download that failed its hash, or any other failure:
				// the workload goes, so its pod does not download again
				// and again; the next query applies it afresh.
				logs := s.Cluster.Logs(context.Background(), name, 12)
				_ = s.Cluster.Remove(context.Background(), name)
				msg := fmt.Sprintf("%s did not start: %s %s", m.Title, o.Message, logs)
				if strings.Contains(o.Message+logs, "failed its pin") {
					s.mu.Lock()
					if s.pinFailed == nil {
						s.pinFailed = map[string]string{}
					}
					s.pinFailed[name] = msg
					s.mu.Unlock()
					return 0, pinFailure{msg}
				}
				return 0, errors.New(msg)
			case PhaseMissing:
				return 0, fmt.Errorf("the %s workload was deleted while it started", m.Title)
			case PhaseReady:
				if p, ferr := s.Cluster.Forward(ctx, name); ferr == nil && s.healthy(ctx, p) {
					s.mu.Lock()
					if s.ports == nil {
						s.ports = map[string]int{}
					}
					s.ports[name] = p
					s.mu.Unlock()
					s.logf("BigQuery's %s is ready", m.Title)
					return p, nil
				}
			}
		}
		if time.Now().After(deadline) {
			return 0, fmt.Errorf("%s did not become ready within %s: %s", m.Title, timeout, s.Cluster.Logs(context.Background(), name, 12))
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

func (s *GatedService) healthy(ctx context.Context, port int) bool {
	c, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(c, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/health", port), nil)
	resp, err := s.client().Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// Close closes the tunnels; the workloads stay, as the cluster keeps them.
func (s *GatedService) Close() {
	if s.Cluster != nil {
		s.Cluster.Unforward(TimesFM3ServiceName)
		s.Cluster.Unforward(TabFMServiceName)
	}
	s.mu.Lock()
	s.ports = nil
	s.mu.Unlock()
}

// Handles reports whether path is one of the service's routes.
func (s *GatedService) Handles(path string) bool {
	return path == GatedTermsPath || path == TimesFM3ForecastPath || path == TabFMPredictPath || strings.HasPrefix(path, gatedFakeHubPrefix)
}

// FakeHubRequest reports whether r is a fixture pod's download from the
// fake hub, by the key in its path.
func (s *GatedService) FakeHubRequest(r *http.Request) bool {
	rest, ok := strings.CutPrefix(r.URL.Path, gatedFakeHubPrefix)
	if !s.Fixture || s.FakeHubKey == "" || !ok || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
		return false
	}
	key, _, _ := strings.Cut(rest, "/")
	return subtle.ConstantTimeCompare([]byte(key), []byte(s.FakeHubKey)) == 1
}

// ServeHTTP serves the routes.
func (s *GatedService) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == GatedTermsPath && r.Method == http.MethodGet:
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(s.Status())
		return
	case strings.HasPrefix(r.URL.Path, gatedFakeHubPrefix):
		s.serveFakeHub(w, r)
		return
	case r.URL.Path != TimesFM3ForecastPath && r.URL.Path != TabFMPredictPath:
		http.NotFound(w, r)
		return
	case r.Method != http.MethodPost:
		w.Header().Set("Allow", http.MethodPost)
		writeJSONError(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	key := TermsTimesFM
	if r.URL.Path == TabFMPredictPath {
		key = TermsTabFM
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 512<<20))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if s.Fixture && strings.EqualFold(r.Header.Get(FixtureModelHeader), "stub") {
		// The compat tests' stub: no model, no download, no acceptance.
		out, err := stubAnswer(key, body)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
		return
	}
	a, err := s.accept(r, key)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "recording the acceptance: "+err.Error())
		return
	}
	if !a.Accepted() {
		m, _, _ := s.model(key)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": RefusalMessage(key, m.Licence, m.LicenceURL), "code": TermsRefusedErrorCode})
		return
	}
	port, err := s.Ensure(r.Context(), key, a)
	if err != nil {
		var pf pinFailure
		if errors.As(err, &pf) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error(), "code": TermsPinFailedCode})
			return
		}
		writeJSONError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, fmt.Sprintf("http://127.0.0.1:%d/predict", port), bytes.NewReader(body))
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client().Do(req)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "the model did not answer: "+err.Error())
		return
	}
	defer resp.Body.Close()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

// serveFakeHub is the fixture's hub: Hugging Face's resolve route,
// answering every file with bytes that are no checkpoint.
func (s *GatedService) serveFakeHub(w http.ResponseWriter, r *http.Request) {
	if !s.FakeHubRequest(r) {
		http.NotFound(w, r)
		return
	}
	p := strings.TrimPrefix(r.URL.Path, gatedFakeHubPrefix+s.FakeHubKey+"/")
	s.mu.Lock()
	s.hubLog = append(s.hubLog, r.Method+" /"+p)
	s.mu.Unlock()
	if !strings.Contains(p, "/resolve/") {
		http.NotFound(w, r)
		return
	}
	body := []byte("cloudburrow test fixture: not " + p + "\n")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.Header().Set("ETag", `"`+hex.EncodeToString(sha256Of(body))+`"`)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}

func sha256Of(b []byte) []byte { h := sha256.Sum256(b); return h[:] }

// stubAnswer is the fixture's stub model (FixtureModelHeader: stub):
// deterministic answers of the runtimes' shapes, for the SQL plumbing's
// tests. TimesFM 3.0's: each target's last value, the deciles that ±(k−4)
// times the context's standard deviation (1 when it has none) around it.
// TabFM's: the training labels' most frequent class (the first in
// order, on a tie), or their mean.
func stubAnswer(key string, body []byte) (map[string]any, error) {
	if key == TermsTabFM {
		var req TabFMRequest
		if err := json.Unmarshal(body, &req); err != nil {
			return nil, err
		}
		preds := make([]any, len(req.Test))
		if req.Task == "classification" {
			counts := map[string]int{}
			var order []string
			for _, l := range req.Label {
				s := fmt.Sprint(l)
				if counts[s] == 0 {
					order = append(order, s)
				}
				counts[s]++
			}
			sort.SliceStable(order, func(a, b int) bool { return counts[order[a]] > counts[order[b]] })
			for i := range preds {
				if len(order) > 0 {
					preds[i] = order[0]
				}
			}
		} else {
			var sum float64
			n := 0
			for _, l := range req.Label {
				if x, ok := l.(float64); ok {
					sum += x
					n++
				}
			}
			for i := range preds {
				preds[i] = sum / math.Max(1, float64(n))
			}
		}
		return map[string]any{"predictions": preds}, nil
	}
	var req struct {
		Instances []TimesFM3Instance `json:"instances"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	var preds []map[string]any
	for i, in := range req.Instances {
		if len(in.Targets) == 0 || in.Horizon < 1 {
			return nil, fmt.Errorf("Instance %d: targets and a positive horizon are required", i)
		}
		p := map[string]any{}
		point := make([][]float64, len(in.Targets))
		dec := make([][][]float64, 9)
		for d := range dec {
			dec[d] = make([][]float64, len(in.Targets))
		}
		for t, series := range in.Targets {
			last, sd := stubLastAndSD(series)
			point[t] = make([]float64, in.Horizon)
			for d := range dec {
				dec[d][t] = make([]float64, in.Horizon)
			}
			for k := 0; k < in.Horizon; k++ {
				point[t][k] = last
				for d := range dec {
					dec[d][t][k] = last + float64(d-4)*sd
				}
			}
		}
		p["point_forecast"] = point
		for d := range dec {
			p["p"+strconv.Itoa((d+1)*10)] = dec[d]
		}
		preds = append(preds, p)
	}
	return map[string]any{"predictions": preds}, nil
}

func stubLastAndSD(series []*float64) (float64, float64) {
	var vals []float64
	for _, v := range series {
		if v != nil {
			vals = append(vals, *v)
		}
	}
	if len(vals) == 0 {
		return 0, 1
	}
	var mean float64
	for _, v := range vals {
		mean += v
	}
	mean /= float64(len(vals))
	var ss float64
	for _, v := range vals {
		ss += (v - mean) * (v - mean)
	}
	sd := math.Sqrt(ss / float64(len(vals)))
	if sd == 0 {
		sd = 1
	}
	return vals[len(vals)-1], sd
}

// TimesFM3Instance is one series sent to TimesFM 3.0 (runtime/
// timesfm3_server.py): its targets' context (NULLs as null), its past
// covariates over the context, its future covariates over the context and
// the horizon, and the horizon.
type TimesFM3Instance struct {
	Targets          [][]*float64 `json:"targets"`
	PastCovariates   [][]*float64 `json:"past_covariates,omitempty"`
	FutureCovariates [][]*float64 `json:"future_covariates,omitempty"`
	Horizon          int          `json:"horizon"`
}

// TabFMRequest is one AI.EVALUATE call sent to TabFM (runtime/
// tabfm_server.py): the feature columns and their BigQuery types, the
// training rows and labels, the rows to predict, and the ensemble's size.
type TabFMRequest struct {
	Task        string   `json:"task"` // classification or regression
	Columns     []string `json:"columns"`
	Types       []string `json:"types"`
	Train       [][]any  `json:"train"`
	Label       []any    `json:"label"`
	Test        [][]any  `json:"test"`
	NEstimators int      `json:"n_estimators"`
}
