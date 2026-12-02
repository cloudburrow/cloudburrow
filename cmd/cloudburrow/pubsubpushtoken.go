package main

// The host's half of Pub/Sub push authentication (#2341): Pub/Sub's front,
// in the cluster, relays each push and asks here for the OIDC token a push
// subscription with push_config.oidc_token sends, which only this process
// can sign (internal/pubsubfront/pushauth.go). The endpoint mints an ID
// token for any account it is asked for, so it answers only the front,
// which `up` gives a key derived from the instance's own.

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/metadata"
	"github.com/cloudburrow/cloudburrow/internal/pubsubfront"
)

// pubsubPushTokenKey is the key the front calls the endpoint with: an
// HMAC of a fixed label under the instance's private key, so it is the
// same for every start of the instance and no other.
func pubsubPushTokenKey(creds *metadata.Credentials) string {
	m := hmac.New(sha256.New, creds.PrivateKey.D.Bytes())
	m.Write([]byte("cloudburrow pubsub push token key"))
	return hex.EncodeToString(m.Sum(nil))
}

// pubsubPushTokens serves pubsubfront.PushTokenPath.
type pubsubPushTokens struct {
	creds *metadata.Credentials
	key   string
}

func (p pubsubPushTokens) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	if !pubsubfront.AuthorizedPushTokenRequest(r, p.key) {
		http.Error(w, "not the Pub/Sub front", http.StatusUnauthorized)
		return
	}
	var in pubsubfront.PushTokenRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&in); err != nil ||
		strings.TrimSpace(in.ServiceAccount) == "" || in.Audience == "" {
		http.Error(w, "a service account and an audience are required", http.StatusBadRequest)
		return
	}
	tok, err := p.creds.PushIDToken(strings.TrimSpace(in.ServiceAccount), in.Audience)
	if err != nil {
		http.Error(w, err.Error(), http.StatusFailedDependency)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(pubsubfront.PushTokenResponse{Token: tok})
}
