package storage

import (
	"context"
	"net/http"

	"github.com/cloudburrow/cloudburrow/internal/apiauth"
	"github.com/cloudburrow/cloudburrow/internal/apiauth/apiauthtest"
)

// Every request needs a credential the instance issued (#3413). The
// package's tests are clients given one, as `cloudburrow env` gives a
// client the instance's token: every request through http.DefaultTransport
// (http.Get, http.DefaultClient) presents apiauthtest's token unless it
// names its own Authorization. A test of what a caller with no credential
// is answered sends through anonTransport.

// anonTransport is http.DefaultTransport as it was: no credential.
var anonTransport = http.DefaultTransport

// testAccepted are the bearer credentials the process's verifier accepts
// beside apiauthtest's: the tokens the tests' hosts name callers by.
var testAccepted = map[string]bool{"tok-reader": true, testBearer: true}

func init() {
	apiauthtest.Token()
	http.DefaultTransport = apiauthtest.Transport(anonTransport)
	apiauth.Use(func(_ context.Context, bearer string) bool { return testAccepted[bearer] })
}

// anonClient sends no credential.
var anonClient = &http.Client{Transport: anonTransport}
