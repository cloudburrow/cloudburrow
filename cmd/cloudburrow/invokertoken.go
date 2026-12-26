package main

import (
	"time"

	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/metadata"
)

// invokerIDToken mints an ID token of a service account for an audience,
// which Cloud Run's invoke check judges (runinvoke.go). It is "" unless IAM
// is enforced: with enforcement off nothing checks one, and the container
// called would get a header it did not before.
func invokerIDToken(cfg config.Config) func(account, audience string) string {
	return func(account, audience string) string {
		ownerTokens.Lock()
		creds := ownerTokens.creds
		ownerTokens.Unlock()
		if creds == nil || !cfg.IAMEnforced() || account == "" {
			return ""
		}
		tok, err := creds.MintIDTokenFor(account, audience, time.Now(), metadata.TokenTTL)
		if err != nil {
			return ""
		}
		return tok
	}
}
