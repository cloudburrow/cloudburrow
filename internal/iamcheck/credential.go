package iamcheck

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	ok, err := c.Ask(ctx, bearer)
	return err == nil && ok
}

// Ask is the host's verdict on bearer. An error is the host not answering
// (it has not started, or cannot be reached): nothing is known of bearer
// then, so a caller refuses it but must not remember the refusal (#3413).
func (c *Credentials) Ask(ctx context.Context, bearer string) (bool, error) {
	if c == nil || c.Base == "" {
		return false, errors.New("credential check: no host to ask")
	}
	if strings.TrimSpace(bearer) == "" {
		return false, nil
	}
	body, err := json.Marshal(credentialQuestion{Bearer: bearer})
	if err != nil {
		return false, err
	}
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(c.Base, "/")+CredentialPath, bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	hr.Header.Set("Content-Type", "application/json")
	hc := c.Client
	if hc == nil {
		hc = defaultClient
	}
	resp, err := hc.Do(hr)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("credential check: %s", resp.Status)
	}
	var a credentialAnswer
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<10)).Decode(&a); err != nil {
		return false, fmt.Errorf("credential check: %w", err)
	}
	return a.Accepted, nil
}

// ActAsPath is the host's check of whether a caller may name a service
// account for a service to act as: a push subscription's, task's, job's or
// trigger's OIDC token account (#3386). The instance's own account is its
// owner, whose tokens count as the owner's, so only a caller presenting the
// owner's credential may name it; any other account is left to IAM
// enforcement, as before.
const ActAsPath = "/cloudburrow/v1/credentials:actAs"

type actAsQuestion struct {
	Bearer  string `json:"bearer"`
	Account string `json:"account"`
}

type actAsAnswer struct {
	Allowed bool `json:"allowed"`
}

// ActAsHandler answers ActAsPath with mayActAs's verdict. A nil mayActAs
// allows nothing.
func ActAsHandler(mayActAs func(bearer, account string) bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		var q actAsQuestion
		if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&q); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		ok := mayActAs != nil && mayActAs(strings.TrimSpace(q.Bearer), strings.TrimSpace(q.Account))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(actAsAnswer{Allowed: ok})
	})
}

// MayActAs asks the host at Base whether bearer (possibly empty) may name
// account. Anything that keeps the host from answering is a refusal.
func (c *Credentials) MayActAs(ctx context.Context, bearer, account string) bool {
	if c == nil || c.Base == "" {
		return false
	}
	body, err := json.Marshal(actAsQuestion{Bearer: bearer, Account: account})
	if err != nil {
		return false
	}
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(c.Base, "/")+ActAsPath, bytes.NewReader(body))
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
	var a actAsAnswer
	if json.NewDecoder(io.LimitReader(resp.Body, 4<<10)).Decode(&a) != nil {
		return false
	}
	return a.Allowed
}
