package storageserver

import (
	"net/http"

	"github.com/cloudburrow/cloudburrow/internal/apiauth/apiauthtest"
)

// Every request needs a credential the instance issued (#3413): the
// package's tests are clients given one, through http.DefaultTransport,
// unless a test of what a caller without one is answered sends through
// anonClient.

// anonClient sends no credential.
var anonClient = &http.Client{Transport: http.DefaultTransport}

func init() {
	apiauthtest.Token()
	http.DefaultTransport = apiauthtest.Transport(anonClient.Transport)
}
