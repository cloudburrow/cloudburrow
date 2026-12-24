package storageserver

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/metadata"
)

// A standalone server's own credentials (#3386, #3413).
//
// Under `up`, this server asks the host whether a bearer credential is one
// the instance issued (--resourcemanager). Run alone, it has no host to
// ask, so with --credentials DIR it is its own issuer, as an instance is:
// DIR holds the instance-style key and its ADC fixture
// (metadata.CredentialsFileName), whose token_uri is this server's own
// token endpoint, under credentialsPrefix. A client with that fixture as
// its application default credentials exchanges the fixture's signed
// assertion there for an access token, and the methods that need a
// credential accept that token, or a self-signed JWT of the fixture's key.
// Without --credentials (and without --resourcemanager) they accept
// nothing: every caller is refused, never let through.

// credentialsPrefix is where the token endpoint and the key's public
// certificates are served. A bucket name cannot start with "_", so no
// XML path-style request is ever one of these.
const credentialsPrefix = "/_cloudburrow"

// localCredentials checks bearer credentials against the server's own
// issuer.
type localCredentials struct{ creds *metadata.Credentials }

// Accepts reports whether bearer is a live credential this server issued.
func (l localCredentials) Accepts(_ context.Context, bearer string) bool {
	if l.creds == nil {
		return false
	}
	_, ok := l.creds.BearerAccount(strings.TrimSpace(bearer), time.Now())
	return ok
}

// standaloneCredentials loads (or makes) the issuer in dir for a server
// listening on listen, writes its ADC fixture there and returns the
// handler of its token endpoint, to serve under credentialsPrefix.
func standaloneCredentials(dir, project, listen string) (*metadata.Credentials, http.Handler, string, error) {
	host, portText, err := net.SplitHostPort(listen)
	if err != nil {
		return nil, nil, "", fmt.Errorf("--listen %q: %w", listen, err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		return nil, nil, "", fmt.Errorf("--listen %q: %w", listen, err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, nil, "", fmt.Errorf("--credentials %s: %w", dir, err)
	}
	tokenURI := "http://" + net.JoinHostPort(host, portText) + credentialsPrefix + "/token"
	creds, err := metadata.LoadOrCreate(dir, project, tokenURI)
	if err != nil {
		return nil, nil, "", fmt.Errorf("--credentials %s: %w", dir, err)
	}
	fixture, err := creds.WriteADC(dir)
	if err != nil {
		return nil, nil, "", fmt.Errorf("--credentials %s: %w", dir, err)
	}
	md := metadata.NewServer(creds, project, host, port).Handler()
	return creds, http.StripPrefix(credentialsPrefix, md), fixture, nil
}

// withCredentials serves the issuer's endpoints under credentialsPrefix
// and everything else from next.
func withCredentials(issuer, next http.Handler) http.Handler {
	if issuer == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if p := r.URL.Path; p == credentialsPrefix+"/token" || p == credentialsPrefix+"/certs" {
			issuer.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}
