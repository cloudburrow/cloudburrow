package alloydb

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// AlloyDB AI's model gateway (#2285). A PostgreSQL-engine server's
// google_ml_integration (internal/components/alloydbml) sends each model
// call here, through cloudburrow-host, as an envelope naming the model and
// the provider request its PL/pgSQL made. The gateway
//
//   - answers a Vertex AI URL (REGION-aiplatform.googleapis.com and the
//     global aiplatform.googleapis.com) from this instance's local Agent
//     Platform endpoint, the one Vertex AI clients reach, so a model ID is
//     answered by the local model of that ID or refused as that endpoint
//     refuses it: nothing is substituted;
//   - calls a custom, OpenAI, Anthropic or Hugging Face URL only when its
//     host is this machine or a private network (Google's custom endpoints
//     are internal IP addresses, register-model-endpoint), and refuses
//     every other host, so nothing reaches a provider on the internet;
//   - never calls Google;
//   - adds a Secret Manager secret's value (secret_manager authentication)
//     as Google does: Authorization: Bearer, or x-api-key for Anthropic;
//   - counts the calls, errors and latencies node/mlintegration/* report.

// MLCall is one model call's envelope (google_ml._call).
type MLCall struct {
	Server        string          `json:"server"`
	Database      string          `json:"database"`
	User          string          `json:"user"`
	Function      string          `json:"function"`
	CountFunction bool            `json:"count_function"`
	ModelID       string          `json:"model_id"`
	Provider      string          `json:"provider"`
	ModelType     string          `json:"model_type"`
	QualifiedName string          `json:"model_qualified_name"`
	URL           string          `json:"url"`
	AuthType      string          `json:"auth_type"`
	SecretPath    string          `json:"secret_path"`
	Headers       map[string]any  `json:"headers"`
	Body          json.RawMessage `json:"body"`
}

// mlReply is the gateway's answer: the provider's status and body, or why
// no request was sent.
type mlReply struct {
	Status int    `json:"status"`
	Body   string `json:"body"`
	Error  string `json:"error,omitempty"`
}

// MLModel is one registered model, for node/mlintegration/registered_models.
type MLModel struct {
	ModelID       string `json:"model_id"`
	Provider      string `json:"provider"`
	ModelType     string `json:"model_type"`
	QualifiedName string `json:"model_qualified_name"`
	Database      string `json:"database,omitempty"`
}

// MLCallKey is one model's call counts' labels.
type MLCallKey struct{ Provider, ModelType, QualifiedName string }

// MLErrorKey is one model's error counts' labels.
type MLErrorKey struct {
	ErrorCode string
	MLCallKey
}

// MLLatencyKey is one prediction function's latencies' labels.
type MLLatencyKey struct{ Function, Model string }

// MLStats are one server's cumulative model call counts, since this
// process started or the server's first call.
type MLStats struct {
	Calls     map[MLCallKey]int64
	Errors    map[MLErrorKey]int64
	Functions map[string]int64
	Latencies map[MLLatencyKey]Histogram
	// Models are the models registered in the server's databases.
	Models []MLModel
	// Events are auto embeddings' calls and optimized functions'
	// redirections to the LLM, by kind and status (#2286).
	Events map[MLEventKey]int64
	// ProxyModels are the proxy models stored in the server's databases,
	// by function type; ProxyRows and ProxyTokens the rows they evaluated
	// and the tokens they saved, by function type (#2286).
	ProxyModels map[string]int64
	ProxyRows   map[string]int64
	ProxyTokens map[string]float64
}

type mlState struct {
	calls     map[MLCallKey]int64
	errors    map[MLErrorKey]int64
	functions map[string]int64
	latencies map[MLLatencyKey]*Histogram
	events    map[MLEventKey]int64
	rows      map[string]int64
	tokens    map[string]float64
}

// MLBackends are what the gateway calls: the local Agent Platform
// endpoint's address (host:port, "" when it is not served), the
// instance's Secret Manager, and its BigQuery's base URL (http://host:port,
// "" when it is not served), which bigquery_fdw's scans query (#2317).
type MLBackends struct {
	LocalAI  func() string
	Secret   func(ctx context.Context, version string) ([]byte, error)
	BigQuery func() string
	// AgentToken is an access token of the service account Google would
	// call the Agent Platform and BigQuery as for server: the AlloyDB
	// service agent, a Cloud SQL instance's service account (#3413). It is
	// sent to those two endpoints of this instance alone, never to a model
	// endpoint a user registered. nil or "" sends none.
	AgentToken func(server string) string
}

// agentAuth is the Authorization header of server's service agent, "" for
// none.
func (b MLBackends) agentAuth(server string) string {
	if b.AgentToken != nil {
		if tok := b.AgentToken(server); tok != "" {
			return "Bearer " + tok
		}
	}
	return ""
}

type mlGateway struct {
	mu       sync.Mutex
	backends MLBackends
	stats    map[string]*mlState
	client   *http.Client
	// lookup resolves a host's addresses (net.DefaultResolver).
	lookup func(ctx context.Context, host string) ([]net.IPAddr, error)
}

// SetMLBackends sets what the model gateway calls.
func (s *Server) SetMLBackends(b MLBackends) {
	g := s.gateway()
	g.mu.Lock()
	g.backends = b
	g.mu.Unlock()
}

func (s *Server) gateway() *mlGateway {
	s.mlOnce.Do(func() {
		s.ml = &mlGateway{stats: map[string]*mlState{}, lookup: net.DefaultResolver.LookupIPAddr,
			client: &http.Client{
				// A local model on CPU can take minutes; the server's own
				// timeout (cloudburrow.ml_timeout_ms) ends a call first.
				Timeout: 15 * time.Minute,
				CheckRedirect: func(*http.Request, []*http.Request) error {
					return http.ErrUseLastResponse
				},
				// A private endpoint's certificate is its own: there is no
				// public CA to check it against (register-model-endpoint's
				// custom endpoints are internal addresses).
				Transport: &http.Transport{Proxy: nil, TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // private endpoints only, see dial
					ForceAttemptHTTP2: true, MaxIdleConnsPerHost: 8, IdleConnTimeout: time.Minute},
			}}
	})
	return s.ml
}

// MLHandler serves the model gateway: POST {prefix}/call and
// {prefix}/models among others, and the same under
// {prefix}/servers/{server}, the path a server is given
// (components.WithAlloyDBML).
func (s *Server) MLHandler(prefix string) http.Handler {
	g := s.gateway()
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+prefix+"/call", func(w http.ResponseWriter, r *http.Request) {
		var c MLCall
		if err := json.NewDecoder(io.LimitReader(r.Body, 64<<20)).Decode(&c); err != nil {
			http.Error(w, "malformed model call: "+err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(g.call(r.Context(), s, &c))
	})
	mux.HandleFunc("POST "+prefix+"/models", func(w http.ResponseWriter, r *http.Request) {
		var m struct {
			Server   string    `json:"server"`
			Database string    `json:"database"`
			Models   []MLModel `json:"models"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 16<<20)).Decode(&m); err != nil || m.Server == "" {
			http.Error(w, "malformed model list", http.StatusBadRequest)
			return
		}
		s.setMLModels(m.Server, m.Database, m.Models)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{}"))
	})
	s.proxyRoutes(mux, prefix, g)
	mux.HandleFunc("POST "+prefix+"/bigquery", func(w http.ResponseWriter, r *http.Request) { g.bigQueryFDW(s, w, r) })
	mux.HandleFunc("POST "+prefix+"/external_search", g.externalSearch)
	// The same under {prefix}/servers/{server}, the URL a server is given
	// since #3432. One started by an earlier release has {prefix} alone
	// until `up` starts it again.
	outer := http.NewServeMux()
	outer.Handle("/", mux)
	outer.HandleFunc("POST "+prefix+"/servers/{server}/{path...}", func(w http.ResponseWriter, r *http.Request) {
		r2 := r.Clone(context.WithValue(r.Context(), mlServerKey{}, r.PathValue("server")))
		r2.URL.Path, r2.URL.RawPath = prefix+"/"+r.PathValue("path"), ""
		mux.ServeHTTP(w, r2)
	})
	return outer
}

type mlServerKey struct{}

// mlServerOf is the server the gateway's request names in its path, "" for
// none.
func mlServerOf(ctx context.Context) string {
	s, _ := ctx.Value(mlServerKey{}).(string)
	return s
}

// NewModelGateway is a model gateway of its own, for servers other than
// AlloyDB's (#2420: Cloud SQL for PostgreSQL's google_ml_integration): it
// answers the calls of the servers known reports, from b, at prefix, as
// MLHandler does. Its registered models and counts are kept in memory.
func NewModelGateway(prefix string, b MLBackends, known func(server string) bool) http.Handler {
	s := &Server{mlKnown: known}
	s.clear()
	s.SetMLBackends(b)
	return s.MLHandler(prefix)
}

// setMLModels records a database's registered models, kept with the
// instance's state so the gauge survives a restart.
func (s *Server) setMLModels(server, database string, models []MLModel) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.mlModels == nil {
		s.mlModels = map[string]map[string][]MLModel{}
	}
	if s.mlModels[server] == nil {
		s.mlModels[server] = map[string][]MLModel{}
	}
	if len(models) == 0 {
		delete(s.mlModels[server], database)
	} else {
		s.mlModels[server][database] = models
	}
	_ = s.save()
}

// MLTelemetry is server's model call counts and registered models.
func (s *Server) MLTelemetry(server string) MLStats {
	out := MLStats{Calls: map[MLCallKey]int64{}, Errors: map[MLErrorKey]int64{}, Functions: map[string]int64{},
		Latencies: map[MLLatencyKey]Histogram{}, Events: map[MLEventKey]int64{}, ProxyModels: map[string]int64{},
		ProxyRows: map[string]int64{}, ProxyTokens: map[string]float64{}}
	s.mu.Lock()
	dbs := make([]string, 0, len(s.mlModels[server]))
	for db := range s.mlModels[server] {
		dbs = append(dbs, db)
	}
	sort.Strings(dbs)
	for _, db := range dbs {
		for _, m := range s.mlModels[server][db] {
			m.Database = db
			out.Models = append(out.Models, m)
		}
	}
	for _, types := range s.mlProxies[server] {
		for _, f := range types {
			out.ProxyModels[f]++
		}
	}
	s.mu.Unlock()
	g := s.gateway()
	g.mu.Lock()
	defer g.mu.Unlock()
	st := g.stats[server]
	if st == nil {
		return out
	}
	for k, v := range st.calls {
		out.Calls[k] = v
	}
	for k, v := range st.errors {
		out.Errors[k] = v
	}
	for k, v := range st.functions {
		out.Functions[k] = v
	}
	for k, v := range st.latencies {
		out.Latencies[k] = v.clone()
	}
	for k, v := range st.events {
		out.Events[k] = v
	}
	for k, v := range st.rows {
		out.ProxyRows[k] = v
	}
	for k, v := range st.tokens {
		out.ProxyTokens[k] = v
	}
	return out
}

func (g *mlGateway) state(server string) *mlState {
	st := g.stats[server]
	if st == nil {
		st = &mlState{calls: map[MLCallKey]int64{}, errors: map[MLErrorKey]int64{}, functions: map[string]int64{},
			latencies: map[MLLatencyKey]*Histogram{}, events: map[MLEventKey]int64{}, rows: map[string]int64{}, tokens: map[string]float64{}}
		g.stats[server] = st
	}
	return st
}

// vertexHostRE are Vertex AI's hosts: the global one and each region's.
var vertexHostRE = regexp.MustCompile(`^([a-z0-9-]+-)?aiplatform\.googleapis\.com$`)

// call makes c's provider request and records it.
func (g *mlGateway) call(ctx context.Context, s *Server, c *MLCall) mlReply {
	if !s.knownServer(c.Server) {
		return mlReply{Error: fmt.Sprintf("this gateway serves this instance's AlloyDB servers, not %q", c.Server)}
	}
	key := MLCallKey{Provider: labelOr(c.Provider, "unspecified"), ModelType: labelOr(c.ModelType, "unspecified"), QualifiedName: c.QualifiedName}
	started := time.Now()
	req, err := g.request(ctx, c)
	if err != nil {
		// Nothing was sent: not a call to the provider.
		g.record(c, key, started, 0, err, false)
		return mlReply{Error: err.Error()}
	}
	resp, err := g.client.Do(req)
	if err != nil {
		g.record(c, key, started, 0, err, true)
		return mlReply{Error: fmt.Sprintf("the request to %s failed: %v", req.URL.Redacted(), err)}
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		g.record(c, key, started, 0, err, true)
		return mlReply{Error: fmt.Sprintf("reading the response of %s: %v", req.URL.Redacted(), err)}
	}
	g.record(c, key, started, resp.StatusCode, nil, true)
	return mlReply{Status: resp.StatusCode, Body: string(body)}
}

func labelOr(v, dflt string) string {
	if v == "" {
		return dflt
	}
	return v
}

// record counts one call: model_call_count when a request was sent,
// model_error_count for its failure, the function's call and latency.
func (g *mlGateway) record(c *MLCall, key MLCallKey, started time.Time, status int, err error, sent bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	st := g.state(c.Server)
	if sent {
		st.calls[key]++
		code := ""
		switch {
		case err != nil:
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() || errors.Is(err, context.DeadlineExceeded) {
				code = "ERROR_TIMEOUT"
			} else {
				code = "ERROR_OTHERS"
			}
		case status == http.StatusTooManyRequests:
			code = "ERROR_QUOTA"
		case status == http.StatusRequestTimeout || status == http.StatusGatewayTimeout:
			code = "ERROR_TIMEOUT"
		case status >= 400 && status < 500:
			code = "ERROR_4XX"
		case status >= 500:
			code = "ERROR_5XX"
		}
		if code != "" {
			st.errors[MLErrorKey{ErrorCode: code, MLCallKey: key}]++
		}
	}
	if c.Function == "" {
		return
	}
	if c.CountFunction {
		st.functions[c.Function]++
	}
	lk := MLLatencyKey{Function: c.Function, Model: labelOr(c.QualifiedName, c.ModelID)}
	h := st.latencies[lk]
	if h == nil {
		h = &Histogram{}
		st.latencies[lk] = h
	}
	h.add(float64(time.Since(started).Microseconds()) / 1000)
}

// request is c's provider request, its URL mapped to where it is served
// here, or why it is not sent.
func (g *mlGateway) request(ctx context.Context, c *MLCall) (*http.Request, error) {
	u, err := url.Parse(c.URL)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, fmt.Errorf("model_request_url %q is not an http or https URL", c.URL)
	}
	g.mu.Lock()
	b := g.backends
	g.mu.Unlock()
	headers := http.Header{}
	for k, v := range c.Headers {
		switch v := v.(type) {
		case string:
			headers.Set(k, v)
		case nil:
		default:
			j, _ := json.Marshal(v)
			headers.Set(k, string(j))
		}
	}
	host := strings.ToLower(u.Hostname())
	target := *u
	switch {
	case vertexHostRE.MatchString(host):
		local := ""
		if b.LocalAI != nil {
			local = b.LocalAI()
		}
		if local == "" {
			return nil, fmt.Errorf("Vertex AI model %q is served by this instance's local Agent Platform endpoint, which is not running: "+
				"start CloudBurrow with --local-ai-model or --local-ai-embeddings (docs/alloydb.md)", labelOr(c.QualifiedName, c.ModelID))
		}
		target.Scheme, target.Host = "http", local
		// The local endpoint serves generation under v1beta1 (vertexai.APIVersion).
		if strings.HasSuffix(target.Path, ":generateContent") || strings.HasSuffix(target.Path, ":streamGenerateContent") {
			target.Path = strings.Replace(target.Path, "/v1/", "/v1beta1/", 1)
		}
		// The call is the service agent's, unless the model authenticates
		// with a secret of its own (below); whatever Authorization the
		// extension sent is not a credential of this instance.
		headers.Del("Authorization")
		if a := b.agentAuth(c.Server); a != "" && c.AuthType != "secret_manager" {
			headers.Set("Authorization", a)
		}
	case strings.HasSuffix(host, ".googleapis.com") || strings.HasSuffix(host, ".google.com"):
		return nil, fmt.Errorf("%s is not served locally, and CloudBurrow never calls Google: model %q cannot be called", host, c.ModelID)
	default:
		if err := g.private(ctx, host); err != nil {
			return nil, err
		}
	}
	if c.AuthType == "secret_manager" {
		if b.Secret == nil {
			return nil, errors.New("secret_manager authentication needs Secret Manager, which this instance does not serve")
		}
		v, err := b.Secret(ctx, c.SecretPath)
		if err != nil {
			return nil, fmt.Errorf("the secret %s: %v", c.SecretPath, err)
		}
		key := strings.TrimSpace(string(v))
		if c.Provider == "anthropic" {
			headers.Set("x-api-key", key)
		} else if headers.Get("Authorization") == "" {
			headers.Set("Authorization", "Bearer "+key)
		}
	}
	body := []byte(c.Body)
	if len(body) == 0 || string(body) == "null" {
		body = []byte("{}")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header = headers
	if req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, nil
}

// private refuses a host that is not this machine or a private network.
func (g *mlGateway) private(ctx context.Context, host string) error {
	ips := []net.IP{}
	if ip := net.ParseIP(host); ip != nil {
		ips = append(ips, ip)
	} else {
		addrs, err := g.lookup(ctx, host)
		if err != nil {
			return fmt.Errorf("model endpoint host %s: %v", host, err)
		}
		for _, a := range addrs {
			ips = append(ips, a.IP)
		}
	}
	if len(ips) == 0 {
		return fmt.Errorf("model endpoint host %s has no address", host)
	}
	for _, ip := range ips {
		if !(ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast()) {
			return fmt.Errorf("model endpoint %s (%s) is not on this machine or a private network: CloudBurrow calls no model provider on the internet", host, ip)
		}
	}
	return nil
}

// knownServer is whether server is one of this instance's servers.
func (s *Server) knownServer(server string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.knownServerLocked(server)
}

// pruneMLModelsLocked forgets the models of servers that are gone.
func (s *Server) pruneMLModelsLocked() {
	for srv := range s.mlModels {
		if !s.knownServerLocked(srv) {
			delete(s.mlModels, srv)
		}
	}
	for srv := range s.mlProxies {
		if !s.knownServerLocked(srv) {
			delete(s.mlProxies, srv)
		}
	}
}

// ServerProject is the project of the instance server belongs to, "" for
// no server of this instance's.
func (s *Server) ServerProject(server string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, in := range s.instances {
		for _, srv := range serversOf(in) {
			if srv == server {
				if p := strings.Split(in.GetName(), "/"); len(p) > 1 && p[0] == "projects" {
					return p[1]
				}
			}
		}
	}
	return ""
}

func (s *Server) knownServerLocked(server string) bool {
	if server == "" {
		return false
	}
	if s.mlKnown != nil {
		return s.mlKnown(server)
	}
	for _, in := range s.instances {
		for _, srv := range serversOf(in) {
			if srv == server {
				return true
			}
		}
	}
	return false
}
