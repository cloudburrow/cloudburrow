package pubsubfront

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"google.golang.org/protobuf/proto"

	"github.com/cloudburrow/cloudburrow/internal/apiauth/apiauthtest"
)

// tokenHost stands in for the host's push token endpoint: it answers a
// request with the front's key with a token naming what it was asked.
type tokenHost struct {
	srv  *httptest.Server
	mu   sync.Mutex
	asks []PushTokenRequest
	code int
}

const testPushKey = "front-key"

func newTokenHost(t *testing.T) *tokenHost {
	h := &tokenHost{code: http.StatusOK}
	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != PushTokenPath || !AuthorizedPushTokenRequest(r, testPushKey) {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		var in PushTokenRequest
		_ = json.NewDecoder(r.Body).Decode(&in)
		h.mu.Lock()
		h.asks = append(h.asks, in)
		code := h.code
		h.mu.Unlock()
		if code != http.StatusOK {
			http.Error(w, "refused", code)
			return
		}
		_ = json.NewEncoder(w).Encode(PushTokenResponse{Token: "tok:" + in.ServiceAccount + ":" + in.Audience})
	}))
	t.Cleanup(h.srv.Close)
	return h
}

func (h *tokenHost) asked() []PushTokenRequest {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]PushTokenRequest(nil), h.asks...)
}

// envelope is a push as the emulator sends it.
const envelope = `{"message":{"attributes":{"Content-Type":"application/json","k":"v","bad key":"x"},` +
	`"data":"eyJhIjoxfQ==","messageId":"42","message_id":"42","orderingKey":"ok-1",` +
	`"publishTime":"2026-11-30T12:00:00.123Z","publish_time":"2026-11-30T12:00:00.123Z"},` +
	`"subscription":"projects/front-test/subscriptions/%s"}`

// push posts the emulator's push of sub to the relay endpoint the emulator
// holds for it.
func (fx *fixture) push(t *testing.T, sub string) *http.Response {
	t.Helper()
	s, err := fx.upstream.SubscriptionAdminClient.GetSubscription(context.Background(), &pubsubpb.GetSubscriptionRequest{Subscription: sub})
	if err != nil {
		t.Fatal(err)
	}
	body := strings.Replace(envelope, "%s", sub[strings.LastIndex(sub, "/")+1:], 1)
	req, _ := http.NewRequest(http.MethodPost, s.GetPushConfig().GetPushEndpoint(), strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "emulator")
	resp, err := apiauthtest.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp
}

func (p *pushTarget) last(t *testing.T) (string, http.Header) {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.got) == 0 {
		t.Fatal("the endpoint received nothing")
	}
	return p.got[len(p.got)-1], p.hdr.Clone()
}

// A subscription with an OIDC token is pushed with an Authorization header
// whose token the host minted for its account, for its audience or, with
// none, for the endpoint's URL; with no account, for the Pub/Sub service
// agent. A token is reused, and a push whose token cannot be minted fails
// without reaching the endpoint.
func TestPushRelaySendsTheOIDCToken(t *testing.T) {
	fx := newFixtureWith(t, true)
	host := newTokenHost(t)
	fx.front.UsePushTokens(host.srv.URL, testPushKey)
	topic := fx.topic(t, "t")
	target := newPushTarget(t, http.StatusOK)
	endpoint := target.srv.URL + "/push?x=1"
	const sa = "pusher@front-test.iam.gserviceaccount.com"
	for id, o := range map[string]*pubsubpb.PushConfig_OidcToken{
		"default-aud": {ServiceAccountEmail: sa},
		"aud":         {ServiceAccountEmail: sa, Audience: "https://audience.example"},
		"agent":       {},
	} {
		if _, err := fx.create(t, &pubsubpb.Subscription{Name: subName(id), Topic: topic, PushConfig: &pubsubpb.PushConfig{
			PushEndpoint: endpoint, AuthenticationMethod: &pubsubpb.PushConfig_OidcToken_{OidcToken: o}}}); err != nil {
			t.Fatal(err)
		}
	}
	agent := pushServiceAgent(subName("agent"))
	if !strings.HasPrefix(agent, "service-") || !strings.HasSuffix(agent, "@gcp-sa-pubsub.iam.gserviceaccount.com") {
		t.Fatalf("the service agent is %q", agent)
	}
	for id, want := range map[string]string{
		"default-aud": "Bearer tok:" + sa + ":" + endpoint,
		"aud":         "Bearer tok:" + sa + ":https://audience.example",
		"agent":       "Bearer tok:" + agent + ":" + endpoint,
	} {
		if resp := fx.push(t, subName(id)); resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: the relay answered %d", id, resp.StatusCode)
		}
		got, h := target.last(t)
		if h.Get("Authorization") != want {
			t.Errorf("%s: Authorization %q, want %q", id, h.Get("Authorization"), want)
		}
		// Still wrapped: the envelope as the emulator sent it.
		if !strings.Contains(got, `"data":"eyJhIjoxfQ=="`) || h.Get("Content-Type") != "application/json" {
			t.Errorf("%s: the wrapped push arrived as %q, %v", id, got, h)
		}
	}
	fx.push(t, subName("aud"))
	if n := len(host.asked()); n != 3 {
		t.Errorf("the host was asked %d times for 4 pushes of 3 accounts and audiences, want 3 (a token is reused)", n)
	}

	// A token the host will not mint fails the push before the endpoint.
	host.mu.Lock()
	host.code = http.StatusFailedDependency
	host.mu.Unlock()
	if _, err := fx.create(t, &pubsubpb.Subscription{Name: subName("refused"), Topic: topic, PushConfig: &pubsubpb.PushConfig{
		PushEndpoint: target.srv.URL + "/refused", AuthenticationMethod: &pubsubpb.PushConfig_OidcToken_{
			OidcToken: &pubsubpb.PushConfig_OidcToken{ServiceAccountEmail: "disabled@front-test.iam.gserviceaccount.com"}}}}); err != nil {
		t.Fatal(err)
	}
	target.mu.Lock()
	before := len(target.got)
	target.mu.Unlock()
	if resp := fx.push(t, subName("refused")); resp.StatusCode != http.StatusBadGateway {
		t.Errorf("a push whose token was refused answered %d, want 502", resp.StatusCode)
	}
	// And through a front that mints none.
	fx.front.UsePushTokens("", "")
	if resp := fx.push(t, subName("aud")); resp.StatusCode != http.StatusBadGateway {
		t.Errorf("a push with no token source answered %d, want 502", resp.StatusCode)
	}
	target.mu.Lock()
	if len(target.got) != before {
		t.Errorf("pushes with no token reached the endpoint: %q", target.got[before:])
	}
	target.mu.Unlock()
}

// pushUnwrapped posts a push of sub to its relay endpoint as the emulator
// sends one it unwrapped with metadata (measured): the data as the body,
// each attribute a header, x-goog-pubsub-* headers with the ordering key
// as x-goog-ordering-key, and, when no attribute sets one, Java's default
// media type under Java's spelling of its name.
func (fx *fixture) pushUnwrapped(t *testing.T, sub string, attrs map[string]string) *http.Response {
	t.Helper()
	s, err := fx.upstream.SubscriptionAdminClient.GetSubscription(context.Background(), &pubsubpb.GetSubscriptionRequest{Subscription: sub})
	if err != nil {
		t.Fatal(err)
	}
	if !s.GetPushConfig().GetNoWrapper().GetWriteMetadata() {
		t.Fatalf("the emulator holds %v; want it to unwrap with metadata", s.GetPushConfig())
	}
	req, _ := http.NewRequest(http.MethodPost, s.GetPushConfig().GetPushEndpoint(), strings.NewReader(`{"a":1}`))
	for k, v := range attrs {
		req.Header[k] = []string{v} // as spelled
	}
	if _, ok := attrs["Content-Type"]; !ok {
		req.Header["Content-type"] = []string{"application/x-www-form-urlencoded"}
	}
	req.Header.Set("X-Goog-Pubsub-Subscription-Name", sub)
	req.Header.Set("X-Goog-Pubsub-Message-Id", "42")
	req.Header.Set("X-Goog-Pubsub-Publish-Time", "2026-11-30T12:00:00.123Z")
	req.Header.Set("X-Goog-Ordering-Key", "ok-1")
	req.Header.Set("User-Agent", "emulator")
	resp, err := apiauthtest.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp
}

// no_wrapper sends the message's data as the body with no media type; with
// write_metadata, the x-goog-pubsub-* headers (the ordering key under
// Google's name) and each attribute as a header, Content-Type only when an
// attribute sets it; without, neither.
func TestPushRelayUnwrapsThePayload(t *testing.T) {
	fx := newFixtureWith(t, true)
	topic := fx.topic(t, "t")
	target := newPushTarget(t, http.StatusNoContent)
	for id, meta := range map[string]bool{"meta": true, "bare": false} {
		if _, err := fx.create(t, &pubsubpb.Subscription{Name: subName(id), Topic: topic, PushConfig: &pubsubpb.PushConfig{
			PushEndpoint: target.srv.URL + "/" + id,
			Wrapper:      &pubsubpb.PushConfig_NoWrapper_{NoWrapper: &pubsubpb.PushConfig_NoWrapper{WriteMetadata: meta}}}}); err != nil {
			t.Fatal(err)
		}
	}
	// Without metadata the emulator is given no wrapper choice and pushes
	// the envelope, which the relay unwraps.
	if resp := fx.push(t, subName("bare")); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("the relay answered %d", resp.StatusCode)
	}
	got, h := target.last(t)
	if got != `/bare {"a":1}` || h.Get("Content-Type") != "" || h.Get("Authorization") != "" || h.Get("User-Agent") != "emulator" {
		t.Errorf("unwrapped without metadata: %q with %v", got, h)
	}
	for k := range h {
		if strings.HasPrefix(strings.ToLower(k), "x-goog-") || k == "K" {
			t.Errorf("unwrapped without metadata carries %s", k)
		}
	}

	want := map[string]string{
		"X-Goog-Pubsub-Subscription-Name": subName("meta"), "X-Goog-Pubsub-Message-Id": "42",
		"X-Goog-Pubsub-Publish-Time": "2026-11-30T12:00:00.123Z", "X-Goog-Pubsub-Ordering-Key": "ok-1",
		"K": "v", "X-Goog-Ordering-Key": "",
	}
	for _, ct := range []string{"application/json", "application/x-www-form-urlencoded", ""} {
		attrs := map[string]string{"K": "v"}
		if ct != "" {
			attrs["Content-Type"] = ct
		}
		if resp := fx.pushUnwrapped(t, subName("meta"), attrs); resp.StatusCode != http.StatusNoContent {
			t.Fatalf("the relay answered %d", resp.StatusCode)
		}
		got, h = target.last(t)
		if got != `/meta {"a":1}` {
			t.Errorf("unwrapped with metadata: body %q", got)
		}
		want["Content-Type"] = ct
		for k, v := range want {
			if h.Get(k) != v {
				t.Errorf("Content-Type attribute %q: %s = %q, want %q", ct, k, h.Get(k), v)
			}
		}
	}
}

// The OIDC token and the payload wrapper are carried in the relay's
// address, and every client reads them back as set: over gRPC on create,
// get, list and ModifyPushConfig, and over REST in either spelling. The
// emulator holds no token, and unwrapping only with Write metadata, which it
// does itself.
func TestPushOptionsTravelInTheRelayAddress(t *testing.T) {
	fx := newFixtureWith(t, true)
	ctx := context.Background()
	topic := fx.topic(t, "t")
	want := &pubsubpb.PushConfig{PushEndpoint: "https://receiver.example/p", Attributes: map[string]string{"x-goog-version": "v1"},
		AuthenticationMethod: &pubsubpb.PushConfig_OidcToken_{OidcToken: &pubsubpb.PushConfig_OidcToken{
			ServiceAccountEmail: "a@front-test.iam.gserviceaccount.com", Audience: "aud"}},
		Wrapper: &pubsubpb.PushConfig_NoWrapper_{NoWrapper: &pubsubpb.PushConfig_NoWrapper{WriteMetadata: true}}}
	same := func(what string, p *pubsubpb.PushConfig) {
		t.Helper()
		if p.GetPushEndpoint() != want.GetPushEndpoint() || p.GetAttributes()["x-goog-version"] != "v1" ||
			p.GetOidcToken().GetServiceAccountEmail() != want.GetOidcToken().GetServiceAccountEmail() ||
			p.GetOidcToken().GetAudience() != "aud" || !p.GetNoWrapper().GetWriteMetadata() {
			t.Errorf("%s reads %v, want %v", what, p, want)
		}
	}
	held := func(name string) *pubsubpb.PushConfig {
		t.Helper()
		s, err := fx.upstream.SubscriptionAdminClient.GetSubscription(ctx, &pubsubpb.GetSubscriptionRequest{Subscription: name})
		if err != nil {
			t.Fatal(err)
		}
		return s.GetPushConfig()
	}
	got, err := fx.create(t, &pubsubpb.Subscription{Name: subName("opts"), Topic: topic, PushConfig: want})
	if err != nil {
		t.Fatal(err)
	}
	same("CreateSubscription", got.GetPushConfig())
	if h := held(subName("opts")); h.GetOidcToken() != nil || !h.GetNoWrapper().GetWriteMetadata() || !strings.HasPrefix(h.GetPushEndpoint(), fx.front.relaying()) ||
		h.GetAttributes()["x-goog-version"] != "v1" {
		t.Errorf("the emulator holds %v; want the relay's endpoint, the attributes, no token and unwrapping with metadata", h)
	}
	read, err := fx.client.SubscriptionAdminClient.GetSubscription(ctx, &pubsubpb.GetSubscriptionRequest{Subscription: subName("opts")})
	if err != nil {
		t.Fatal(err)
	}
	same("GetSubscription", read.GetPushConfig())
	it := fx.client.SubscriptionAdminClient.ListSubscriptions(ctx, &pubsubpb.ListSubscriptionsRequest{Project: "projects/" + project})
	for s, err := it.Next(); err == nil; s, err = it.Next() {
		if s.GetName() == subName("opts") {
			same("ListSubscriptions", s.GetPushConfig())
		}
	}
	// ModifyPushConfig's config is rewritten as a subscription's is (the
	// in-memory Pub/Sub serves no ModifyPushConfig; the compat test sends
	// one to the emulator).
	mod := proto.Clone(want).(*pubsubpb.PushConfig)
	if !fx.front.toRelayPush(subName("mod"), mod) || mod.GetOidcToken() != nil || !mod.GetNoWrapper().GetWriteMetadata() {
		t.Errorf("ModifyPushConfig's config for the emulator is %v", mod)
	}
	back := &pubsubpb.Subscription{Name: subName("mod"), PushConfig: mod}
	fx.front.fromRelay(back)
	same("ModifyPushConfig's config read back", back.GetPushConfig())

	// REST: the emulator's copy and what a client reads.
	front := &Front{relayBase: fx.front.relaying()}
	for _, in := range []string{
		`{"pushEndpoint":"https://receiver.example/p","attributes":{"x-goog-version":"v1"},"oidcToken":{"serviceAccountEmail":"a@front-test.iam.gserviceaccount.com","audience":"aud"},"noWrapper":{"writeMetadata":true}}`,
		`{"push_endpoint":"https://receiver.example/p","attributes":{"x-goog-version":"v1"},"oidc_token":{"service_account_email":"a@front-test.iam.gserviceaccount.com","audience":"aud"},"no_wrapper":{"write_metadata":true}}`,
	} {
		sent, changed := front.relayPushJSON(subName("rest"), []byte(in))
		var m map[string]any
		_ = json.Unmarshal(sent, &m)
		nw, _ := m["noWrapper"].(map[string]any)
		if !changed || m["oidcToken"] != nil || m["oidc_token"] != nil || nw["writeMetadata"] != true || m["no_wrapper"] != nil || m["attributes"] == nil {
			t.Errorf("REST %s is sent to the emulator as %s", in, sent)
		}
		back, changed := front.realPushJSON(sent)
		var p pubsubpb.PushConfig
		if err := restJSON.Unmarshal(back, &p); err != nil || !changed {
			t.Fatalf("REST read back %s: %v", back, err)
		}
		same("REST "+in, &p)
	}
	// Without Write metadata the emulator is given no wrapper choice.
	bare := &pubsubpb.PushConfig{PushEndpoint: "https://receiver.example/b",
		Wrapper: &pubsubpb.PushConfig_NoWrapper_{NoWrapper: &pubsubpb.PushConfig_NoWrapper{}}}
	if !fx.front.toRelayPush(subName("b"), bare) || bare.GetWrapper() != nil {
		t.Errorf("unwrapping without metadata gives the emulator %v", bare)
	}
	if sent, _ := front.relayPushJSON(subName("b"), []byte(`{"pushEndpoint":"https://receiver.example/b","noWrapper":{}}`)); strings.Contains(string(sent), "noWrapper") {
		t.Errorf("REST unwrapping without metadata is sent as %s", sent)
	}
	// A push config with neither keeps the two-segment address.
	plain := fx.front.relayEndpointWith(subName("p"), "https://receiver.example/p", relayOptions(&pubsubpb.PushConfig{}))
	if strings.Count(strings.TrimPrefix(plain, fx.front.relaying()), "/") != 1 {
		t.Errorf("a plain push's relay address is %s", plain)
	}
}
