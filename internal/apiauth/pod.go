package apiauth

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

// A front in the cluster calls other services of the instance (Cloud
// Storage's notifications to Pub/Sub, BigQuery's loads from Cloud Storage,
// CMEK's calls of Cloud KMS, ...). On Google those calls are a service
// agent's; here the front is a pod, and presents what a GKE workload
// presents: the access token the metadata server gives its pod (#3388),
// which the instance minted, so the service's own check accepts it.
//
// The token goes only to the instance's own endpoints a front names
// (PodTransport's hosts, PodDial's connections), never to a URL a user
// chose (a push endpoint).

// podTokenPath is the metadata server's default account token.
const podTokenPath = "/computeMetadata/v1/instance/service-accounts/default/token"

// podTokenEarly is how long before its expiry a token is fetched again.
const podTokenEarly = 5 * time.Minute

// podTokenRetry is how long a failed fetch is remembered, so a front with
// no metadata server (one run outside a cluster) does not wait on every
// call.
const podTokenRetry = 5 * time.Second

// podTokenFetchTimeout bounds one fetch.
const podTokenFetchTimeout = 20 * time.Second

var podTokens struct {
	sync.Mutex
	tok    string
	expiry time.Time
	// failed is when the last fetch failed.
	failed time.Time
	// fetch is the fetch (tests replace it).
	fetch func(context.Context) (string, time.Time, error)
}

// metadataHost is where the pod's metadata server is: $GCE_METADATA_HOST,
// as every Google client library reads it, else 169.254.169.254.
func metadataHost() string {
	if h := os.Getenv("GCE_METADATA_HOST"); h != "" {
		return h
	}
	return "169.254.169.254"
}

func fetchPodToken(ctx context.Context) (string, time.Time, error) {
	return fetchMetadataToken(ctx, podTokenPath)
}

// fetchMetadataToken asks the pod's metadata server for the token at path.
func fetchMetadataToken(ctx context.Context, path string) (string, time.Time, error) {
	// Only a pod (or a process told where its metadata server is) has
	// one; anywhere else, such as a test of a front, there is no token.
	if os.Getenv("GCE_METADATA_HOST") == "" && os.Getenv("KUBERNETES_SERVICE_HOST") == "" {
		return "", time.Time{}, fmt.Errorf("not in a pod")
	}
	// The server names a pod by asking the cluster which pod has its
	// address (metadata.Server.WithPods), which can take seconds on a
	// busy node; a fetch given up early left a front with no credential
	// at all until its next try.
	ctx, cancel := context.WithTimeout(ctx, podTokenFetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+metadataHost()+path, nil)
	if err != nil {
		return "", time.Time{}, err
	}
	req.Header.Set("Metadata-Flavor", "Google")
	resp, err := (&http.Client{Transport: &http.Transport{Proxy: nil, DialContext: (&net.Dialer{Timeout: 2 * time.Second}).DialContext}}).Do(req)
	if err != nil {
		return "", time.Time{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", time.Time{}, fmt.Errorf("metadata server: %s", resp.Status)
	}
	var t struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&t); err != nil || t.AccessToken == "" {
		return "", time.Time{}, fmt.Errorf("metadata server: no access token")
	}
	return t.AccessToken, time.Now().Add(time.Duration(t.ExpiresIn) * time.Second), nil
}

// PodToken is the pod's access token, fetched from its metadata server and
// kept until shortly before it expires; "" when there is none (a front
// run outside a cluster, as tests do).
func PodToken(ctx context.Context) string {
	podTokens.Lock()
	defer podTokens.Unlock()
	if podTokens.tok != "" && time.Until(podTokens.expiry) > podTokenEarly {
		return podTokens.tok
	}
	if !podTokens.failed.IsZero() && time.Since(podTokens.failed) < podTokenRetry {
		return podTokens.tok
	}
	fetch := podTokens.fetch
	if fetch == nil {
		fetch = fetchPodToken
	}
	tok, exp, err := fetch(ctx)
	if err != nil {
		podTokens.failed = time.Now()
		return podTokens.tok
	}
	podTokens.tok, podTokens.expiry, podTokens.failed = tok, exp, time.Time{}
	return tok
}

// InstancePerRPC is InstanceToken as gRPC per-call credentials over the
// plaintext connections between the instance's services.
func InstancePerRPC() credentials.PerRPCCredentials { return tokenPerRPC{tok: InstanceToken} }

// InstanceDial is InstancePerRPC as a dial option.
func InstanceDial() grpc.DialOption { return grpc.WithPerRPCCredentials(InstancePerRPC()) }

// InstanceTransport is base (nil: http.DefaultTransport) adding
// InstanceToken to a request without an Authorization of its own whose host
// is one of hosts: the instance's endpoints, each a URL (http://host:port)
// or a host:port.
func InstanceTransport(base http.RoundTripper, hosts ...string) http.RoundTripper {
	return newTokenTransport(base, InstanceToken, hosts)
}

// PodPerRPC, PodDial and PodTransport are the Instance forms: in a front's
// pod they present its pod's token, as they did before `up` and the CLI
// had a credential source of their own (UseSelf).
func PodPerRPC() credentials.PerRPCCredentials { return InstancePerRPC() }

// PodDial is InstanceDial.
func PodDial() grpc.DialOption { return InstanceDial() }

// PodTransport is InstanceTransport.
func PodTransport(base http.RoundTripper, hosts ...string) http.RoundTripper {
	return InstanceTransport(base, hosts...)
}

func newTokenTransport(base http.RoundTripper, tok func(context.Context) string, hosts []string) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	t := tokenTransport{base: base, hosts: map[string]bool{}, tok: tok}
	for _, h := range hosts {
		if h == "" {
			continue
		}
		if u, err := url.Parse(h); err == nil && u.Host != "" {
			h = u.Host
		}
		t.hosts[hostKey(h)] = true
	}
	return t
}

func hostKey(h string) string { return strings.ToLower(h) }

// podAgentTokens are the service agents' tokens the pod's metadata server
// gave, each kept until shortly before it expires.
var podAgentTokens struct {
	sync.Mutex
	m map[string]podCached
}

type podCached struct {
	tok    string
	expiry time.Time
	failed time.Time
}

// podAgentToken is the metadata server's token for the service agent
// email, which it gives the instance's own service pods alone
// (metadata.Server.WithAgentTokens); "" when there is none.
func podAgentToken(ctx context.Context, email string) string {
	podAgentTokens.Lock()
	defer podAgentTokens.Unlock()
	if podAgentTokens.m == nil {
		podAgentTokens.m = map[string]podCached{}
	}
	c := podAgentTokens.m[email]
	if c.tok != "" && time.Until(c.expiry) > podTokenEarly {
		return c.tok
	}
	if !c.failed.IsZero() && time.Since(c.failed) < podTokenRetry {
		return c.tok
	}
	tok, exp, err := fetchMetadataToken(ctx, "/computeMetadata/v1/instance/service-accounts/"+url.PathEscape(email)+"/token")
	if err != nil {
		c.failed = time.Now()
		podAgentTokens.m[email] = c
		return c.tok
	}
	podAgentTokens.m[email] = podCached{tok: tok, expiry: exp}
	return tok
}
