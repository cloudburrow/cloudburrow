package vertexai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
	"google.golang.org/grpc/codes"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/cmek"
	"github.com/cloudburrow/cloudburrow/internal/prediction"
)

// Custom prediction through PredictionService (#1193).
//
// Vertex names an online prediction target
// projects/{p}/locations/{l}/endpoints/{endpoint}. CloudBurrow has no Endpoint
// resource: what it runs is a custom prediction container deployed as a Cloud
// Run service (docs/prediction.md). So {endpoint} is that service's ID, and a
// Predict or RawPredict on it is relayed to the container's predict route
// through the cluster ingress — the same request the console's Online
// prediction screen and `curl` in docs/prediction.md send. Nothing else is
// resolved: an ID that is not a deployed contract container is NOT_FOUND.

// EndpointResolver finds the deployed custom prediction container an endpoint
// name refers to.
type EndpointResolver interface {
	// PredictURL returns the URL the container's predict route is served at,
	// as the runtime advertises it, or an *apierror.Error saying why there is
	// none.
	PredictURL(ctx context.Context, project, location, endpoint string) (string, error)
}

// SetEndpoints installs the custom prediction resolver and the cluster
// ingress address requests go through. Nil leaves every endpoint request
// UNIMPLEMENTED, which is the answer on an instance without Cloud Run.
func (s *Server) SetEndpoints(r EndpointResolver, ingress func() string, client *http.Client) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.endpoints, s.ingress, s.client = r, ingress, client
}

// SetInvokerToken installs what mints the ID tokens the relay presents to
// the containers deployed models run in, "" for none. A container is a Cloud
// Run service here, whose invoke check (#1879) refuses a request with no
// identity: the relay's is the project's Agent Platform service agent
// (ServiceAgent), which deploying a model grants Cloud Run Invoker on its
// container (#3445). Whether the caller may predict was decided before, by
// aiplatform.endpoints.predict; the container never sees the caller's
// credential, nor the instance's own.
func (s *Server) SetInvokerToken(f func(account, audience string) string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.invokerToken = f
}

// ServiceAgent is project's Agent Platform service agent.
func ServiceAgent(project string) string { return cmek.ServiceAgent(project, aiplatformAgentDomain) }

// invokerAuth is the Authorization of the relay's request to a container at
// host for project's agent, "" for none.
func (s *Server) invokerAuth(project, host string) string {
	s.mu.RLock()
	f := s.invokerToken
	s.mu.RUnlock()
	if f == nil {
		return ""
	}
	if tok := f(ServiceAgent(project), "https://"+host); tok != "" {
		return "Bearer " + tok
	}
	return ""
}

// ServesEndpoints reports whether custom prediction endpoints are served.
func (s *Server) ServesEndpoints() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.endpoints != nil
}

// defaultInferenceTimeout bounds one relayed prediction to an endpoint
// whose client_connection_config sets no inference_timeout: "The default
// timeout duration for inference requests is 600 seconds (10 minutes)"
// (docs.cloud.google.com/vertex-ai/docs/predictions/create-public-endpoint,
// read 2026-12-06). A caller's shorter deadline still ends it sooner.
const defaultInferenceTimeout = 600 * time.Second

// endpointBodyLimit bounds a relayed response.
const endpointBodyLimit = 8 << 20

// endpointAnswer is a container's answer, unchanged.
type endpointAnswer struct {
	status      int
	contentType string
	body        []byte
	// deployedModel is the registry's deployed model that answered (#1940),
	// and model the model version it serves.
	deployedModel string
	model         *aiplatformpb.Model
}

// relay sends body to endpoint's predict route and returns what came back.
// It errs only when the request could not be delivered; a container's own
// refusal is an answer, which the caller maps.
func (s *Server) relay(ctx context.Context, project, location, endpoint string, body []byte, contentType string) (*endpointAnswer, error) {
	if g := s.gardenEndpoint(project, location, endpoint); g != nil {
		status, ct, out, err := g.RawPredict(ctx, project, location, endpoint, body, contentType)
		if err != nil {
			return nil, err
		}
		return &endpointAnswer{status: status, contentType: ct, body: out}, nil
	}
	if target, dm, model, ok, err := s.regTarget(project, location, endpoint); ok {
		if err != nil {
			return nil, err
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, s.registryInferenceTimeout(project, location, endpoint))
		defer cancel()
		a, err := s.forward(ctx, project, endpoint, target, body, contentType)
		if a != nil {
			a.deployedModel, a.model = dm, model
		}
		return a, err
	}
	s.mu.RLock()
	res := s.endpoints
	s.mu.RUnlock()
	if res == nil {
		return nil, apierror.Unimplemented(
			"custom prediction endpoints are not served on this instance: they are Cloud Run services, " +
				"and Cloud Run is not enabled (start with --services including run); see docs/prediction.md")
	}
	target, err := res.PredictURL(ctx, project, location, endpoint)
	if err != nil {
		return nil, err
	}
	// A Cloud Run endpoint has no client_connection_config: Google's default.
	ctx, cancel := context.WithTimeout(ctx, defaultInferenceTimeout)
	defer cancel()
	return s.forward(ctx, project, endpoint, target, body, contentType)
}

// registryInferenceTimeout is how long a prediction relayed to a Model
// Registry endpoint may take: its own inference_timeout
// (client_connection_config, #2623), else Google's default.
func (s *Server) registryInferenceTimeout(project, location, endpoint string) time.Duration {
	if d := s.registry().inferenceTimeout(project, location, endpoint); d > 0 {
		return d
	}
	return defaultInferenceTimeout
}

// forward posts body to a workload's URL in the cluster, through the
// cluster ingress, as project's Agent Platform service agent.
func (s *Server) forward(ctx context.Context, project, endpoint, target string, body []byte, contentType string) (*endpointAnswer, error) {
	s.mu.RLock()
	ingress, client := s.ingress, s.client
	s.mu.RUnlock()
	gateway := ""
	if ingress != nil {
		gateway = ingress()
	}
	if gateway == "" {
		return nil, &apierror.Error{Code: codes.Unavailable, Reason: "backendError", Message: "the cluster ingress is not published " +
			"on a host port, so the endpoint cannot be reached; `cloudburrow delete` then `cloudburrow up` publishes it"}
	}
	u, err := url.Parse(target)
	if err != nil || u.Host == "" {
		return nil, apierror.Internal(err, "endpoint %s advertises an unusable URL %q", endpoint, target)
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultInferenceTimeout)
		defer cancel()
	}
	// Knative routes on the Host header, so the request goes to the gateway
	// with the endpoint's own host.
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+gateway+u.RequestURI(), bytes.NewReader(body))
	if err != nil {
		return nil, apierror.Internal(err, "building the request: %v", err)
	}
	req.Host = u.Host
	if contentType == "" {
		contentType = "application/json"
	}
	req.Header.Set("Content-Type", contentType)
	if auth := s.invokerAuth(project, u.Hostname()); auth != "" {
		req.Header.Set("Authorization", auth)
	}
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, &apierror.Error{Code: codes.DeadlineExceeded, Reason: "deadlineExceeded",
				Message: fmt.Sprintf("endpoint %s did not answer before the deadline", endpoint)}
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, &apierror.Error{Code: codes.Unavailable, Reason: "backendError",
			Message: fmt.Sprintf("endpoint %s did not answer: %v", endpoint, err)}
	}
	defer resp.Body.Close()
	got, err := io.ReadAll(io.LimitReader(resp.Body, endpointBodyLimit+1))
	if err != nil {
		return nil, &apierror.Error{Code: codes.Unavailable, Reason: "backendError",
			Message: fmt.Sprintf("reading endpoint %s's answer: %v", endpoint, err)}
	}
	if len(got) > endpointBodyLimit {
		return nil, &apierror.Error{Code: codes.ResourceExhausted, Reason: "rateLimitExceeded",
			Message: fmt.Sprintf("endpoint %s answered more than %d bytes", endpoint, endpointBodyLimit)}
	}
	return &endpointAnswer{status: resp.StatusCode, contentType: resp.Header.Get("Content-Type"), body: got}, nil
}

// containerError turns a container's non-2xx answer into a status, keeping
// its own words: a paraphrase of a model's refusal is harder to act on.
func containerError(endpoint string, a *endpointAnswer) error {
	msg := strings.TrimSpace(string(a.body))
	var env struct {
		Error any `json:"error"`
	}
	if json.Unmarshal(a.body, &env) == nil {
		if m, ok := env.Error.(string); ok && m != "" {
			msg = m
		} else if o, ok := env.Error.(map[string]any); ok {
			if m, ok := o["message"].(string); ok && m != "" {
				msg = m
			}
		}
	}
	if len(msg) > 2048 {
		msg = msg[:2048]
	}
	return &apierror.Error{Code: codeForHTTP(a.status), Reason: "endpointError",
		Message: fmt.Sprintf("endpoint %s answered %d: %s", endpoint, a.status, msg)}
}

// codeForHTTP is the standard HTTP-to-google.rpc.Code mapping.
func codeForHTTP(status int) codes.Code {
	switch status {
	case http.StatusBadRequest:
		return codes.InvalidArgument
	case http.StatusUnauthorized:
		return codes.Unauthenticated
	case http.StatusForbidden:
		return codes.PermissionDenied
	case http.StatusNotFound:
		return codes.NotFound
	case http.StatusConflict:
		return codes.Aborted
	case http.StatusTooManyRequests:
		return codes.ResourceExhausted
	case 499:
		return codes.Canceled
	case http.StatusNotImplemented:
		return codes.Unimplemented
	case http.StatusServiceUnavailable:
		return codes.Unavailable
	case http.StatusGatewayTimeout:
		return codes.DeadlineExceeded
	}
	if status >= 400 && status < 500 {
		return codes.FailedPrecondition
	}
	return codes.Internal
}

// endpointPredict serves Predict on a custom endpoint, for the JSON route and
// gRPC alike. body is the JSON request. The answer is checked against the
// contract: one prediction per instance, or the predictions could be matched
// to the wrong inputs.
func (s *Server) endpointPredict(ctx context.Context, project, location, endpoint string, body []byte) (json.RawMessage, error) {
	if g := s.gardenEndpoint(project, location, endpoint); g != nil {
		return g.Predict(ctx, project, location, endpoint, body)
	}
	req, err := prediction.DecodeRequest(body)
	if err != nil {
		return nil, apierror.InvalidArgument("%v", err)
	}
	a, err := s.relay(ctx, project, location, endpoint, body, "application/json")
	if err != nil {
		return nil, err
	}
	if a.status < 200 || a.status > 299 {
		return nil, containerError(endpoint, a)
	}
	var resp prediction.Response
	if err := json.Unmarshal(a.body, &resp); err != nil {
		return nil, apierror.Internal(err, "endpoint %s answered something that is not a prediction response: %v", endpoint, err)
	}
	if err := prediction.ValidateResponse(req, resp); err != nil {
		return nil, apierror.Internal(err, "endpoint %s broke the prediction contract: %v", endpoint, err)
	}
	// Model Monitoring's request logging (modelmonitor.go, #2214).
	s.logPrediction(project, location, endpoint, a.deployedModel, a.model, req.Instances, resp.Predictions)
	if a.deployedModel != "" {
		return withDeployedModelID(a.body, a.deployedModel, a.model), nil
	}
	return a.body, nil
}

// handleEndpoint serves the JSON routes for custom endpoints:
// POST /v1/projects/{p}/locations/{l}/endpoints/{endpoint}:predict and
// :rawPredict, :streamRawPredict (#1285) and :explain (#1454).
func (s *Server) handleEndpoint(w http.ResponseWriter, r *http.Request) {
	endpoint, verb, ok := strings.Cut(r.PathValue("endpoint"), ":")
	if !ok {
		apierror.WriteJSON(w, apierror.NotFound("missing method: expected {endpoint}:predict or {endpoint}:rawPredict"))
		return
	}
	project, location := r.PathValue("project"), r.PathValue("location")
	body, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBytes+1))
	if err != nil {
		apierror.WriteJSON(w, apierror.InvalidArgument("reading the request: %v", err))
		return
	}
	if len(body) > maxRequestBytes {
		apierror.WriteJSON(w, apierror.InvalidArgument("the request is larger than %d bytes", maxRequestBytes))
		return
	}
	switch verb {
	case "predict":
		out, err := s.endpointPredict(r.Context(), project, location, endpoint, body)
		if err != nil {
			apierror.WriteJSON(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(out)
	case "rawPredict":
		a, err := s.relay(r.Context(), project, location, endpoint, body, r.Header.Get("Content-Type"))
		if err != nil {
			apierror.WriteJSON(w, err)
			return
		}
		if a.contentType != "" {
			w.Header().Set("Content-Type", a.contentType)
		}
		w.WriteHeader(a.status)
		_, _ = w.Write(a.body)
	case "explain":
		s.explainREST(w, r, target{project: project, location: location, endpoint: endpoint}, body)
	case "streamRawPredict":
		// The container's contract has no streaming route: its one answer (#1285).
		s.streamRawPredictREST(w, r, target{project: project, location: location, endpoint: endpoint}, body)
	default:
		if s.modelGarden() != nil || s.registry() != nil {
			// :undeployModel and the rest of EndpointService (#1840).
			s.serveREST(w, r, body)
			return
		}
		apierror.WriteJSON(w, apierror.Unimplemented(
			"method %q is not implemented for endpoints; only :predict, :rawPredict, :streamRawPredict and :explain are served", verb))
	}
}
