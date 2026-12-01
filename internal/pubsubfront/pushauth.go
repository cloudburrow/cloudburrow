package pubsubfront

// Push authentication and payload unwrapping (#2341). Google's push
// subscription sends, when push_config.oidc_token is set, an
// "Authorization: Bearer <JWT>" header whose token is an OpenID Connect ID
// token of the service account for the audience, the push endpoint's URL
// when none is set (PushConfig.OidcToken.audience: "if not specified, the
// Push endpoint URL will be used";
// https://docs.cloud.google.com/pubsub/docs/authenticate-push-subscriptions,
// read 2026-11-30). With push_config.no_wrapper it sends the message's data
// as the body, with no JSON envelope and no media type, and with
// write_metadata the message's metadata in x-goog-pubsub-* headers and its
// attributes as headers of their own
// (https://docs.cloud.google.com/pubsub/docs/payload-unwrapping, read
// 2026-11-30).
//
// The emulator sends no token, and its own unwrapping is not Google's
// (relayOptions, push.go). So the front gives the emulator neither: the
// OIDC token and the wrapper travel in the relay's address for the
// subscription, which every client reads back as the push config's, and
// the emulator pushes the wrapped envelope to the relay, which makes it the
// request Google's would be. The token
// is minted by the host, which holds the instance's key (an ID token
// verifies against the instance's /certs, as one generateIdToken mints
// does), at PushTokenPath on the Resource Manager port the pod reaches
// through cloudburrow-host, authenticated with a key only `up` gives the
// front.

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"

	"github.com/cloudburrow/cloudburrow/internal/resource"
)

// PushTokenPath is the host's endpoint that mints a push subscription's
// OIDC token, on the Resource Manager port.
const PushTokenPath = "/cloudburrow/v1/pubsub:pushToken"

// PushTokenRequest asks the host for an ID token of ServiceAccount for
// Audience.
type PushTokenRequest struct {
	ServiceAccount string `json:"serviceAccount"`
	Audience       string `json:"audience"`
}

// PushTokenResponse is the host's answer.
type PushTokenResponse struct {
	Token string `json:"token"`
}

// PushTokenKeyHeader carries the front's key. It is not Authorization,
// which the host reads as a caller's bearer token with IAM enforcement on.
const PushTokenKeyHeader = "X-Cloudburrow-Push-Token-Key"

// AuthorizedPushTokenRequest reports whether r carries key, compared in
// constant time; an empty key authorizes nothing.
func AuthorizedPushTokenRequest(r *http.Request, key string) bool {
	got := r.Header.Get(PushTokenKeyHeader)
	return key != "" && subtle.ConstantTimeCompare([]byte(got), []byte(key)) == 1
}

// pushTokenReuse is how long a minted token is sent again. Google's push
// tokens are reused too ("The tokens attached to requests sent to push
// endpoints may be up to an hour old"), for no documented time; here a
// token is minted again after a few seconds, so an account disabled or
// deleted after the subscription was set stops its pushes at once, the
// host refusing the token (metadata.Credentials.PushIDToken).
const pushTokenReuse = 10 * time.Second

type mintedToken struct {
	token string
	at    time.Time
}

// pushTokens mints push tokens through the host.
type pushTokens struct {
	base, key string
	client    *http.Client

	mu    sync.Mutex
	cache map[[2]string]mintedToken
}

// UsePushTokens makes the relay mint push subscriptions' OIDC tokens at
// base (the host's "http://host:port"), authenticated with key. Without it
// a push whose subscription has an OIDC token fails, as it could not be
// sent as Google sends it.
func (f *Front) UsePushTokens(base, key string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if base == "" || key == "" {
		f.tokens = nil
		return
	}
	f.tokens = &pushTokens{base: strings.TrimSuffix(base, "/"), key: key,
		client: &http.Client{Timeout: 30 * time.Second}, cache: map[[2]string]mintedToken{}}
}

func (f *Front) pushTokenSource() *pushTokens {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.tokens
}

// pushServiceAgent is the account a push token names when the OIDC token
// names none: the Pub/Sub service agent of the subscription's project
// ("If you don't specify one, Pub/Sub creates a service account in the
// format service-{PROJECT_NUMBER}@gcp-sa-pubsub.iam.gserviceaccount.com",
// https://docs.cloud.google.com/pubsub/docs/create-push-subscription).
func pushServiceAgent(sub string) string {
	return "service-" + strconv.FormatInt(resource.ProjectNumber(projectOf(sub)), 10) + "@" + pubsubAgentDomain
}

// token is an ID token of account for audience, minted or reused.
func (p *pushTokens) token(ctx context.Context, account, audience string) (string, error) {
	key := [2]string{account, audience}
	p.mu.Lock()
	if m, ok := p.cache[key]; ok && time.Since(m.at) < pushTokenReuse {
		p.mu.Unlock()
		return m.token, nil
	}
	p.mu.Unlock()
	body, _ := json.Marshal(PushTokenRequest{ServiceAccount: account, Audience: audience})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.base+PushTokenPath, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(PushTokenKeyHeader, p.key)
	resp, err := p.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("the host refused the token for %s: %d %s", account, resp.StatusCode, strings.TrimSpace(string(b)))
	}
	var out PushTokenResponse
	if err := json.Unmarshal(b, &out); err != nil || out.Token == "" {
		return "", fmt.Errorf("the host's token answer for %s: %q", account, b)
	}
	p.mu.Lock()
	p.cache[key] = mintedToken{token: out.Token, at: time.Now()}
	p.mu.Unlock()
	return out.Token, nil
}

// pushEnvelope is the wrapped push the emulator sends, Google's format
// (https://docs.cloud.google.com/pubsub/docs/push#receive_push).
type pushEnvelope struct {
	Message *struct {
		Data []byte `json:"data"`
	} `json:"message"`
}

// unwrap is the data of the emulator's wrapped push, sent as Google sends an
// unwrapped push without Write metadata: the body alone, with no media type
// ("Pub/Sub doesn't automatically set a media type header field in your
// request") and none of the metadata or attributes.
func unwrap(body []byte, h http.Header) ([]byte, error) {
	var env pushEnvelope
	if err := json.Unmarshal(body, &env); err != nil || env.Message == nil {
		return nil, fmt.Errorf("the emulator's push is not a push envelope: %v", err)
	}
	h.Del("Content-Type")
	h.Del("Content-Length")
	return env.Message.Data, nil
}

// javaDefaultContentType is the media type Java's HttpURLConnection gives a
// POST that sets none, under its own spelling of the header's name: what the
// emulator's unwrapped push carries when the message has no Content-Type
// attribute (measured: "Content-type: application/x-www-form-urlencoded").
const (
	javaContentTypeName  = "Content-type"
	javaDefaultMediaType = "application/x-www-form-urlencoded"
)

// emulatorOrderingKey is the header the emulator writes a message's
// ordering key in, where Google writes x-goog-pubsub-ordering-key.
const emulatorOrderingKey = "X-Goog-Ordering-Key"

// fixMetadata makes the emulator's unwrapped push with Write metadata
// Google's: the ordering key under x-goog-pubsub-ordering-key, and no media
// type the message's attributes did not set. raw is the push's header block
// as the emulator wrote it, which tells Java's default media type from a
// Content-Type attribute by the spelling of its name.
func fixMetadata(h http.Header, raw []byte) {
	if k := h.Get(emulatorOrderingKey); k != "" {
		h.Set("X-Goog-Pubsub-Ordering-Key", k)
	}
	h.Del(emulatorOrderingKey)
	if h.Get("Content-Type") == javaDefaultMediaType && rawHeaderNamed(raw, javaContentTypeName, javaDefaultMediaType) {
		h.Del("Content-Type")
	}
}

// rawHeaderNamed reports whether the header block raw has a line whose name
// is spelled exactly name and whose value is value.
func rawHeaderNamed(raw []byte, name, value string) bool {
	for _, line := range strings.Split(string(raw), "\r\n") {
		n, v, ok := strings.Cut(line, ":")
		if ok && n == name && strings.TrimSpace(v) == value {
			return true
		}
	}
	return false
}

// errNoTokens is a push whose subscription has an OIDC token through a
// front that cannot mint one.
var errNoTokens = errors.New("this front mints no push tokens (no --resourcemanager and --push-token-key)")

// preparePush makes the request the relay sends for one push of sub, given
// opts, the OIDC token and payload wrapper its relay address carries:
// unwrapped when no_wrapper is set, with an OIDC token when oidc_token is.
// raw is the push's header block as the emulator wrote it.
func (f *Front) preparePush(ctx context.Context, sub, endpoint string, opts *pubsubpb.PushConfig, body []byte, h http.Header, raw []byte) ([]byte, error) {
	if nw := opts.GetNoWrapper(); nw != nil {
		if nw.GetWriteMetadata() {
			// The emulator unwrapped it, with the metadata (relayOptions).
			fixMetadata(h, raw)
		} else {
			var err error
			if body, err = unwrap(body, h); err != nil {
				return nil, err
			}
		}
	}
	if o := opts.GetOidcToken(); o != nil {
		p := f.pushTokenSource()
		if p == nil {
			return nil, errNoTokens
		}
		account := strings.TrimSpace(o.GetServiceAccountEmail())
		if account == "" {
			account = pushServiceAgent(sub)
		}
		audience := o.GetAudience()
		if audience == "" {
			audience = endpoint
		}
		if err := f.checkPushSigner(ctx, sub, account); err != nil {
			return nil, err
		}
		tok, err := p.token(ctx, account, audience)
		if err != nil {
			return nil, err
		}
		h.Set("Authorization", "Bearer "+tok)
	}
	return body, nil
}

// maxRawHeader is the most of a push's header block the relay keeps.
const maxRawHeader = 64 << 10

type rawHeaderKey struct{}

// rawHeaderListener's connections keep their first bytes, up to the end of
// the header block: the relay serves one push per connection.
type rawHeaderListener struct{ net.Listener }

func (l rawHeaderListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &rawHeaderConn{Conn: c}, nil
}

type rawHeaderConn struct {
	net.Conn
	mu   sync.Mutex
	head []byte
	done bool
}

func (c *rawHeaderConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	c.mu.Lock()
	if !c.done && n > 0 {
		c.head = append(c.head, b[:n]...)
		if i := bytes.Index(c.head, []byte("\r\n\r\n")); i >= 0 {
			c.head, c.done = c.head[:i], true
		} else if len(c.head) > maxRawHeader {
			c.head, c.done = c.head[:maxRawHeader], true
		}
	}
	c.mu.Unlock()
	return n, err
}

func (c *rawHeaderConn) header() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]byte(nil), c.head...)
}

// rawHeaderContext puts the connection in its requests' context.
func rawHeaderContext(ctx context.Context, c net.Conn) context.Context {
	if rc, ok := c.(*rawHeaderConn); ok {
		return context.WithValue(ctx, rawHeaderKey{}, rc)
	}
	return ctx
}

// rawHeaderOf is the header block of the push ctx is the request of, nil
// when it is not known.
func rawHeaderOf(ctx context.Context) []byte {
	if rc, ok := ctx.Value(rawHeaderKey{}).(*rawHeaderConn); ok {
		return rc.header()
	}
	return nil
}
