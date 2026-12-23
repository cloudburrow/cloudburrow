package iamcheck

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
)

// The methods that answer credential material need a bearer credential the
// instance issued (#3385, #3386). The servers in the cluster (Cloud
// Storage's HMAC keys, Firestore's user credentials) cannot tell one
// themselves: the instance's minted tokens and keys are the host's. They
// ask the host at CredentialPath, on the Resource Manager port they
// already reach through cloudburrow-host, whatever --iam-enforcement.

// CredentialPath is the host's credential check.
const CredentialPath = "/cloudburrow/v1/credentials:check"

// credentialQuestion and credentialAnswer are its request and answer.
type credentialQuestion struct {
	Bearer string `json:"bearer"`
}

type credentialAnswer struct {
	Accepted bool `json:"accepted"`
}

// CredentialHandler answers CredentialPath with check's verdict. A nil
// check accepts nothing.
func CredentialHandler(check func(bearer string) bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		var q credentialQuestion
		if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&q); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		ok := check != nil && strings.TrimSpace(q.Bearer) != "" && check(strings.TrimSpace(q.Bearer))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(credentialAnswer{Accepted: ok})
	})
}

// Credentials asks the host at Base whether it accepts a bearer
// credential.
type Credentials struct {
	// Base is http://host:port of the host's Resource Manager.
	Base string
	// Client is the HTTP client; nil is a 10-second one.
	Client *http.Client
}

// Accepts reports whether the host accepts bearer. Anything that keeps
// the host from answering is a refusal: the check fails closed.
func (c *Credentials) Accepts(ctx context.Context, bearer string) bool {
	if c == nil || c.Base == "" || strings.TrimSpace(bearer) == "" {
		return false
	}
	body, err := json.Marshal(credentialQuestion{Bearer: bearer})
	if err != nil {
		return false
	}
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(c.Base, "/")+CredentialPath, bytes.NewReader(body))
	if err != nil {
		return false
	}
	hr.Header.Set("Content-Type", "application/json")
	hc := c.Client
	if hc == nil {
		hc = defaultClient
	}
	resp, err := hc.Do(hr)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	var a credentialAnswer
	if json.NewDecoder(io.LimitReader(resp.Body, 4<<10)).Decode(&a) != nil {
		return false
	}
	return a.Accepted
}
