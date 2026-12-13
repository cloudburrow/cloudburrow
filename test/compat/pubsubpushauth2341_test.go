//go:build compat

package compat

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/pubsub/v2"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"google.golang.org/api/idtoken"
	"google.golang.org/api/option"
)

// pushed is one request a push endpoint received.
type pushed struct {
	path   string
	header http.Header
	body   []byte
}

// podReachableEndpoint serves a push endpoint the instance's pods reach,
// as `up` reaches this machine from the cluster (cmd/cloudburrow/clusterhost.go):
// at the address host.docker.internal resolves to in the kind node, which
// Docker Desktop forwards to this machine's loopback, or else on the kind
// network's gateway. It answers 204 and sends each request it gets on the
// returned channel, and returns its base URL.
func podReachableEndpoint(t *testing.T) (string, <-chan pushed) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cluster := strings.TrimSpace(os.Getenv("CLOUDBURROW_TEST_CLUSTER"))
	if cluster == "" {
		t.Skip("CLOUDBURROW_TEST_CLUSTER is not set: the push endpoint needs the address the cluster reaches this machine at")
	}
	listen, dial := "", ""
	// On Docker Engine the node is not asked (#2871): the gateway is used.
	if nodeMayAskHostDockerInternal(ctx) {
		if out, err := exec.CommandContext(ctx, "docker", "exec", cluster+"-control-plane", "getent", "ahostsv4",
			"host.docker.internal").Output(); err == nil {
			if f := strings.Fields(string(out)); len(f) > 0 && net.ParseIP(f[0]) != nil {
				listen, dial = "127.0.0.1", f[0]
			}
		}
	}
	if listen == "" {
		out, err := exec.CommandContext(ctx, "docker", "network", "inspect", "kind",
			"--format", "{{range .IPAM.Config}}{{.Gateway}} {{end}}").Output()
		if err != nil {
			t.Fatalf("find the kind network's gateway: %v", err)
		}
		for _, f := range strings.Fields(string(out)) {
			if ip := net.ParseIP(f); ip != nil && ip.To4() != nil {
				listen, dial = f, f
				break
			}
		}
	}
	if listen == "" {
		t.Fatal("no address the cluster reaches this machine at")
	}
	l, err := net.Listen("tcp", net.JoinHostPort(listen, "0"))
	if err != nil {
		t.Fatalf("listen on %s: %v", listen, err)
	}
	got := make(chan pushed, 64)
	srv := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		select {
		case got <- pushed{path: r.URL.RequestURI(), header: r.Header.Clone(), body: b}:
		default:
		}
		w.WriteHeader(http.StatusNoContent)
	})}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })
	_, port, _ := net.SplitHostPort(l.Addr().String())
	return "http://" + net.JoinHostPort(dial, port), got
}

// certsOnly answers Google's certificate URL, the one idtoken's validator
// fetches for an RS256 token, with the instance's /certs, and refuses
// every other request: nothing reaches Google.
type certsOnly struct{ certs string }

func (c certsOnly) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.String() != "https://www.googleapis.com/oauth2/v3/certs" {
		return nil, fmt.Errorf("refused %s: only Google's certificate URL is answered, from the instance", r.URL)
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, c.certs, nil)
	if err != nil {
		return nil, err
	}
	return http.DefaultTransport.RoundTrip(req)
}

// TestPubSubPushOIDCAndPayloadUnwrapping (#2341), through the official
// Pub/Sub and IAM clients and google.golang.org/api/idtoken, with an
// endpoint on this machine the cluster reaches. As
// https://docs.cloud.google.com/pubsub/docs/authenticate-push-subscriptions
// and https://docs.cloud.google.com/pubsub/docs/payload-unwrapping describe:
//   - a subscription with push_config.oidc_token is pushed with
//     "Authorization: Bearer" an ID token that idtoken's validator accepts,
//     its certificates the instance's (/certs, in place of Google's), for
//     the endpoint's URL when no audience is set and for the audience when
//     one is, with iss https://accounts.google.com, the service account's
//     email, email_verified true, and sub and azp its unique ID;
//   - no_wrapper sends the message's data as the body with no media type,
//     and with write_metadata the x-goog-pubsub-subscription-name,
//     -message-id, -publish-time and -ordering-key headers and each
//     attribute as a header (a Content-Type attribute the media type);
//     without write_metadata, neither;
//   - every client reads the push config back as it was set, and
//     ModifyPushConfig turns authentication on for a subscription made
//     without it.
//
// covers: google.pubsub.v1.Subscriber/CreateSubscription, google.pubsub.v1.Subscriber/GetSubscription, google.pubsub.v1.Subscriber/ModifyPushConfig, google.pubsub.v1.Publisher/Publish
func TestPubSubPushOIDCAndPayloadUnwrapping(t *testing.T) {
	h := New(t)
	meta := strings.TrimPrefix(h.Endpoint(EnvMetadata), "http://")
	h.Endpoint(EnvResourceManager)
	c := pubsubClient(t, h)
	ctx := h.Context()
	base, got := podReachableEndpoint(t)
	// A project of the test's own, so the push account is an IAM service
	// account with a unique ID, the token's subject.
	project := iamProject(t, h, "psauth-")
	sa := newServiceAccount(t, h, project, "pusher")
	topicName := "projects/" + project + "/topics/push-auth-2341"
	if _, err := c.TopicAdminClient.CreateTopic(ctx, &pubsubpb.Topic{Name: topicName}); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}
	t.Cleanup(func() {
		_ = c.TopicAdminClient.DeleteTopic(context.Background(), &pubsubpb.DeleteTopicRequest{Topic: topicName})
	})
	name := func(id string) string { return fmt.Sprintf("projects/%s/subscriptions/push-auth-%s", project, id) }
	oidc := func(aud string) *pubsubpb.PushConfig_OidcToken_ {
		return &pubsubpb.PushConfig_OidcToken_{OidcToken: &pubsubpb.PushConfig_OidcToken{ServiceAccountEmail: sa.GetEmail(), Audience: aud}}
	}
	const audience = "https://receiver.example/push"
	configs := map[string]*pubsubpb.PushConfig{
		"wrapped": {PushEndpoint: base + "/wrapped?token=1", AuthenticationMethod: oidc("")},
		"meta": {PushEndpoint: base + "/meta", AuthenticationMethod: oidc(audience),
			Wrapper: &pubsubpb.PushConfig_NoWrapper_{NoWrapper: &pubsubpb.PushConfig_NoWrapper{WriteMetadata: true}}},
		"bare": {PushEndpoint: base + "/bare", Wrapper: &pubsubpb.PushConfig_NoWrapper_{NoWrapper: &pubsubpb.PushConfig_NoWrapper{}}},
	}
	for id, cfg := range configs {
		n := name(id)
		s, err := c.SubscriptionAdminClient.CreateSubscription(ctx, &pubsubpb.Subscription{Name: n, Topic: topicName,
			PushConfig: cfg, EnableMessageOrdering: true})
		if err != nil {
			t.Fatalf("CreateSubscription %s: %v", id, err)
		}
		t.Cleanup(func() {
			_ = c.SubscriptionAdminClient.DeleteSubscription(context.Background(), &pubsubpb.DeleteSubscriptionRequest{Subscription: n})
		})
		read, err := c.SubscriptionAdminClient.GetSubscription(ctx, &pubsubpb.GetSubscriptionRequest{Subscription: n})
		for what, p := range map[string]*pubsubpb.PushConfig{"CreateSubscription": s.GetPushConfig(), "GetSubscription": read.GetPushConfig()} {
			if err != nil || p.GetPushEndpoint() != cfg.GetPushEndpoint() ||
				p.GetOidcToken().GetServiceAccountEmail() != cfg.GetOidcToken().GetServiceAccountEmail() ||
				p.GetOidcToken().GetAudience() != cfg.GetOidcToken().GetAudience() ||
				(p.GetNoWrapper() == nil) != (cfg.GetNoWrapper() == nil) || p.GetNoWrapper().GetWriteMetadata() != cfg.GetNoWrapper().GetWriteMetadata() {
				t.Errorf("%s %s reads %v (%v); want %v", what, id, p, err, cfg)
			}
		}
	}

	pub := c.Publisher(topicName)
	pub.EnableMessageOrdering = true
	t.Cleanup(pub.Stop)
	data := `{"order":2341}`
	id, err := pub.Publish(ctx, &pubsub.Message{Data: []byte(data), OrderingKey: "key-1",
		Attributes: map[string]string{"Content-Type": "application/json", "color": "red"}}).Get(ctx)
	if err != nil {
		t.Fatalf("Publish: %v", err)
	}

	byPath := map[string]pushed{}
	deadline := time.After(90 * time.Second)
	for len(byPath) < 3 {
		select {
		case p := <-got:
			path, _, _ := strings.Cut(p.path, "?")
			byPath[strings.TrimPrefix(path, "/")] = p
		case <-deadline:
			t.Fatalf("90s on, the endpoint received pushes for %v only", pushedPaths(byPath))
		}
	}

	validator, err := idtoken.NewValidator(ctx, option.WithHTTPClient(&http.Client{Transport: certsOnly{certs: "http://" + meta + "/certs"}}))
	if err != nil {
		t.Fatal(err)
	}
	checkToken := func(id, aud string) {
		t.Helper()
		header := byPath[id].header.Get("Authorization")
		tok, ok := strings.CutPrefix(header, "Bearer ")
		if !ok {
			t.Errorf("%s: Authorization %.20q, want Bearer and an ID token", id, header)
			return
		}
		payload, err := validator.Validate(ctx, tok, aud)
		if err != nil {
			t.Errorf("%s: the token does not validate for %s against the instance's certificates: %v", id, aud, err)
			return
		}
		if payload.Issuer != "https://accounts.google.com" || payload.Subject != sa.GetUniqueId() ||
			payload.Claims["email"] != sa.GetEmail() || payload.Claims["email_verified"] != true || payload.Claims["azp"] != sa.GetUniqueId() {
			t.Errorf("%s: claims iss %s sub %s %v; want Google's, for %s (%s)", id, payload.Issuer, payload.Subject, payload.Claims,
				sa.GetEmail(), sa.GetUniqueId())
		}
		if time.Unix(payload.IssuedAt, 0).After(time.Now().Add(time.Minute)) || time.Unix(payload.Expires, 0).Before(time.Now()) {
			t.Errorf("%s: iat %d exp %d", id, payload.IssuedAt, payload.Expires)
		}
	}

	// Wrapped, with a token for the endpoint's URL.
	checkToken("wrapped", configs["wrapped"].GetPushEndpoint())
	w := byPath["wrapped"]
	var env struct {
		Message struct {
			Data       string            `json:"data"`
			Attributes map[string]string `json:"attributes"`
			MessageID  string            `json:"messageId"`
		} `json:"message"`
		Subscription string `json:"subscription"`
	}
	if err := json.Unmarshal(w.body, &env); err != nil || env.Message.Data != base64.StdEncoding.EncodeToString([]byte(data)) ||
		env.Message.MessageID != id || env.Subscription != name("wrapped") || env.Message.Attributes["color"] != "red" ||
		!strings.HasPrefix(w.header.Get("Content-Type"), "application/json") {
		t.Errorf("the wrapped push was %s %v (%v)", w.body, w.header, err)
	}

	// Unwrapped with metadata, with a token for the audience.
	checkToken("meta", audience)
	m := byPath["meta"]
	if string(m.body) != data {
		t.Errorf("the unwrapped push's body is %q, want the data %q", m.body, data)
	}
	for k, want := range map[string]string{"X-Goog-Pubsub-Subscription-Name": name("meta"), "X-Goog-Pubsub-Message-Id": id,
		"X-Goog-Pubsub-Ordering-Key": "key-1", "Content-Type": "application/json", "Color": "red"} {
		if m.header.Get(k) != want {
			t.Errorf("the unwrapped push's %s is %q, want %q", k, m.header.Get(k), want)
		}
	}
	if ts, err := time.Parse(time.RFC3339Nano, m.header.Get("X-Goog-Pubsub-Publish-Time")); err != nil || time.Since(ts) > 5*time.Minute {
		t.Errorf("x-goog-pubsub-publish-time %q (%v)", m.header.Get("X-Goog-Pubsub-Publish-Time"), err)
	}

	// Unwrapped without metadata: the data alone, no token.
	b := byPath["bare"]
	if string(b.body) != data || b.header.Get("Content-Type") != "" || b.header.Get("Authorization") != "" || b.header.Get("Color") != "" {
		t.Errorf("the bare push was %q with %v", b.body, b.header)
	}
	for k := range b.header {
		if strings.HasPrefix(strings.ToLower(k), "x-goog-pubsub-") {
			t.Errorf("the bare push carries %s", k)
		}
	}

	// ModifyPushConfig turns authentication on for the bare one.
	bare := clonePush(configs["bare"])
	bare.AuthenticationMethod = oidc("")
	if err := c.SubscriptionAdminClient.ModifyPushConfig(ctx, &pubsubpb.ModifyPushConfigRequest{Subscription: name("bare"), PushConfig: bare}); err != nil {
		t.Fatalf("ModifyPushConfig: %v", err)
	}
	if _, err := pub.Publish(ctx, &pubsub.Message{Data: []byte("second"), OrderingKey: "key-1"}).Get(ctx); err != nil {
		t.Fatal(err)
	}
	// The second message has no Content-Type attribute: its unwrapped
	// push with metadata has no media type.
	second := map[string]pushed{}
	deadline = time.After(90 * time.Second)
	for len(second) < 2 {
		select {
		case p := <-got:
			path, _, _ := strings.Cut(strings.TrimPrefix(p.path, "/"), "?")
			if string(p.body) == "second" && (path == "bare" || path == "meta") {
				second[path] = p
			}
		case <-deadline:
			t.Fatalf("90s on, the second message reached only %v", pushedPaths(second))
		}
	}
	byPath["bare"] = second["bare"]
	checkToken("bare", configs["bare"].GetPushEndpoint())
	if m := second["meta"]; m.header.Get("Content-Type") != "" || m.header.Get("X-Goog-Pubsub-Ordering-Key") != "key-1" ||
		m.header.Get("X-Goog-Pubsub-Message-Id") == "" || m.header.Get("X-Goog-Ordering-Key") != "" {
		t.Errorf("the unwrapped push with metadata of a message with no Content-Type attribute has %v", m.header)
	}
}

// clonePush is a copy of a push config.
func clonePush(p *pubsubpb.PushConfig) *pubsubpb.PushConfig {
	return &pubsubpb.PushConfig{PushEndpoint: p.GetPushEndpoint(), Attributes: p.GetAttributes(),
		AuthenticationMethod: p.GetAuthenticationMethod(), Wrapper: p.GetWrapper()}
}

func pushedPaths(m map[string]pushed) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}
