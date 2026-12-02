package pubsubfront

// The push relay (#880): the emulator makes a push subscription's pushes
// itself, so the front could not see whether one succeeded, and a push
// subscription never expired. Google counts "successful pushes" as activity
// (https://cloud.google.com/pubsub/docs/subscription-properties). With the
// relay on, the front hands the emulator a push endpoint of its own for every
// push subscription, an address on the pod's loopback that names the
// subscription and the real endpoint, and restores the real endpoint in
// every subscription the emulator returns, so no client ever sees the relay's.
// The relay forwards each push to the real endpoint with the emulator's
// headers and body, made into Google's request where the emulator's is not
// (an OIDC token, an unwrapped payload: pushauth.go, #2341), gives the
// emulator the endpoint's own answer, and counts a success, as Google
// defines one, as activity on the subscription.
//
// The relay's address is stateless: it carries the subscription and the
// endpoint, and the OIDC token and payload wrapper when set (#2341), base64url
// encoded, so nothing is lost if the front restarts, and
// a subscription saved by `cloudburrow state save` is saved with its real
// endpoint.

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/cloudburrow/cloudburrow/internal/hostguard"
)

// relayPath is the relay's path prefix.
const relayPath = "/push/"

// maxPushBody is the most of a push the relay reads: a 10 MB message, the
// most Pub/Sub accepts, base64-encoded in its envelope, with room for its
// attributes.
const maxPushBody = 16 << 20

// pushSucceeded is Google's list of the status codes a push endpoint
// acknowledges a message with: "To acknowledge the message, return one of
// the following status codes: 102, 200, 201, 202, 204"
// (https://cloud.google.com/pubsub/docs/push). Anything else is a failed
// push.
func pushSucceeded(code int) bool {
	switch code {
	case 102, 200, 201, 202, 204:
		return true
	}
	return false
}

// RelayPushes serves the push relay on l until ctx ends, and from then on
// the front rewrites push endpoints to it. It must be called before the
// front serves its first call.
func (f *Front) RelayPushes(ctx context.Context, l net.Listener) {
	f.mu.Lock()
	f.relayBase = "http://" + l.Addr().String() + relayPath
	f.mu.Unlock()
	// The emulator pushes to the relay's loopback address, which the Host
	// check passes, with no Origin (#1587).
	srv := &http.Server{Handler: hostguard.Wrap(http.HandlerFunc(f.relay)), ReadHeaderTimeout: 30 * time.Second,
		ConnContext: rawHeaderContext}
	// One push per connection, so a connection's first bytes are its
	// push's header block, as the emulator wrote it (pushauth.go).
	srv.SetKeepAlivesEnabled(false)
	l = rawHeaderListener{l}
	go func() {
		<-ctx.Done()
		_ = srv.Close()
	}()
	go func() {
		if err := srv.Serve(l); err != nil && !errors.Is(err, http.ErrServerClosed) {
			f.logf("pubsub front: push relay: %v", err)
		}
	}()
}

// relaying is the relay's URL prefix, or "" when the relay is off.
func (f *Front) relaying() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.relayBase
}

var b64 = base64.RawURLEncoding

// relayEndpoint is what the emulator is given in place of endpoint, the push
// endpoint of subscription sub. With the relay off, or no endpoint, it is
// endpoint unchanged.
func (f *Front) relayEndpoint(sub, endpoint string) string {
	return f.relayEndpointWith(sub, endpoint, nil)
}

// relayEndpointWith is relayEndpoint carrying opts, the push config's OIDC
// token and payload wrapper (#2341), which the relay acts on in the
// emulator's place: a third segment of the address, their JSON.
func (f *Front) relayEndpointWith(sub, endpoint string, opts *pubsubpb.PushConfig) string {
	base := f.relaying()
	if base == "" || endpoint == "" || strings.HasPrefix(endpoint, base) {
		return endpoint
	}
	u := base + b64.EncodeToString([]byte(sub)) + "/" + b64.EncodeToString([]byte(endpoint))
	if opts != nil {
		if j, err := protojson.Marshal(opts); err == nil {
			u += "/" + b64.EncodeToString(j)
		}
	}
	return u
}

// relayOptions are what of p the relay acts on in the emulator's place: its
// OIDC token and its payload unwrapping (#2341), or nil for neither. The
// emulator sends no token, and its own unwrapping is not Google's: it names
// the ordering key x-goog-ordering-key, and Java gives a push with no media
// type application/x-www-form-urlencoded (measured). So it is given no
// token, and unwraps only with Write metadata, whose headers alone carry the
// ordering key (its wrapped envelope has none); otherwise it pushes the
// wrapped envelope, which the relay unwraps.
func relayOptions(p *pubsubpb.PushConfig) *pubsubpb.PushConfig {
	if p.GetOidcToken() == nil && p.GetNoWrapper() == nil {
		return nil
	}
	o := &pubsubpb.PushConfig{}
	if p.GetOidcToken() != nil {
		o.AuthenticationMethod = p.AuthenticationMethod
	}
	if p.GetNoWrapper() != nil {
		o.Wrapper = p.Wrapper
	}
	return o
}

// parseRelay reads a relay path's subscription, endpoint and options (nil
// for none).
func parseRelay(rest string) (sub, endpoint string, opts *pubsubpb.PushConfig, ok bool) {
	parts := strings.Split(rest, "/")
	if len(parts) != 2 && len(parts) != 3 {
		return "", "", nil, false
	}
	s, err1 := b64.DecodeString(parts[0])
	e, err2 := b64.DecodeString(parts[1])
	if err1 != nil || err2 != nil || len(s) == 0 || len(e) == 0 {
		return "", "", nil, false
	}
	if len(parts) == 3 {
		j, err := b64.DecodeString(parts[2])
		opts = &pubsubpb.PushConfig{}
		if err != nil || protojson.Unmarshal(j, opts) != nil {
			return "", "", nil, false
		}
	}
	return string(s), string(e), opts, true
}

// realPush is the endpoint a relay URL stands for and the options it
// carries; ok is false when u is no relay URL.
func (f *Front) realPush(u string) (endpoint string, opts *pubsubpb.PushConfig, ok bool) {
	base := f.relaying()
	if base == "" || !strings.HasPrefix(u, base) {
		return u, nil, false
	}
	_, e, o, ok := parseRelay(strings.TrimPrefix(u, base))
	if !ok {
		return u, nil, false
	}
	return e, o, true
}

// toRelay rewrites a subscription's push endpoint to the relay; it reports
// whether it changed anything.
func (f *Front) toRelay(s *pubsubpb.Subscription) bool {
	return f.toRelayPush(s.GetName(), s.GetPushConfig())
}

// toRelayPush rewrites subscription sub's push config p for the emulator:
// its endpoint the relay's, carrying the OIDC token and payload wrapper,
// which leave p. It reports whether it changed anything.
func (f *Front) toRelayPush(sub string, p *pubsubpb.PushConfig) bool {
	if p.GetPushEndpoint() == "" {
		return false
	}
	opts := relayOptions(p)
	r := f.relayEndpointWith(sub, p.GetPushEndpoint(), opts)
	if r == p.PushEndpoint {
		return false
	}
	p.PushEndpoint = r
	if p.GetOidcToken() != nil {
		p.AuthenticationMethod = nil
	}
	if nw := p.GetNoWrapper(); nw != nil {
		p.Wrapper = nil
		if nw.GetWriteMetadata() {
			p.Wrapper = &pubsubpb.PushConfig_NoWrapper_{NoWrapper: &pubsubpb.PushConfig_NoWrapper{WriteMetadata: true}}
		}
	}
	return true
}

// fromRelay restores a subscription's real push endpoint, OIDC token and
// payload wrapper; it reports whether it changed anything.
func (f *Front) fromRelay(s *pubsubpb.Subscription) bool {
	p := s.GetPushConfig()
	if p.GetPushEndpoint() == "" {
		return false
	}
	e, opts, ok := f.realPush(p.GetPushEndpoint())
	if !ok {
		return false
	}
	p.PushEndpoint = e
	if opts.GetOidcToken() != nil {
		p.AuthenticationMethod = opts.AuthenticationMethod
	}
	if opts.GetNoWrapper() != nil {
		p.Wrapper = opts.Wrapper
	}
	return true
}

// hopByHop are the headers a proxy does not pass on (RFC 9110, 7.6.1).
var hopByHop = map[string]bool{
	"Connection": true, "Keep-Alive": true, "Proxy-Authenticate": true, "Proxy-Authorization": true,
	"Te": true, "Trailer": true, "Transfer-Encoding": true, "Upgrade": true, "Proxy-Connection": true,
}

func copyHeaders(dst, src http.Header) {
	for k, v := range src {
		if hopByHop[http.CanonicalHeaderKey(k)] {
			continue
		}
		dst[k] = append([]string(nil), v...)
	}
}

// relay forwards one push to its real endpoint.
func (f *Front) relay(w http.ResponseWriter, r *http.Request) {
	sub, endpoint, opts, ok := parseRelay(strings.TrimPrefix(r.URL.Path, relayPath))
	if !ok || !strings.HasPrefix(r.URL.Path, relayPath) {
		http.Error(w, "not a push relay address", http.StatusNotFound)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxPushBody+1))
	if err != nil || len(body) > maxPushBody {
		http.Error(w, "the emulator's push could not be read", http.StatusBadRequest)
		return
	}
	header := http.Header{}
	copyHeaders(header, r.Header)
	body, err = f.preparePush(r.Context(), sub, endpoint, opts, body, header, rawHeaderOf(r.Context()))
	if err != nil {
		f.logf("pubsub front: push for %s: %v", sub, err)
		http.Error(w, "push: "+err.Error(), http.StatusBadGateway)
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, endpoint, bytes.NewReader(body))
	if err != nil {
		http.Error(w, "push endpoint: "+err.Error(), http.StatusBadGateway)
		return
	}
	req.Header = header
	req.ContentLength = int64(len(body))
	resp, err := f.pushClient.Do(req)
	if err != nil {
		// A push that reached nothing failed; the emulator retries it.
		http.Error(w, "push endpoint: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	if pushSucceeded(resp.StatusCode) {
		f.touch(sub)
	}
	copyHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}
