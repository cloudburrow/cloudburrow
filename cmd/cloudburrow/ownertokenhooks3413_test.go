package main

import (
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/metadata"
)

// TestOwnerTokenHooksDoNotDeadlock (#3413): a mint's OnIssue hook that
// itself presents the owner token (the BigQuery and Firestore fronts'
// token pushes) is told after the owner token's lock is released; told
// under it, every mint, the token endpoint's included, hung for ever.
func TestOwnerTokenHooksDoNotDeadlock(t *testing.T) {
	creds, err := metadata.LoadOrCreate(t.TempDir(), "p", "http://127.0.0.1/token")
	if err != nil {
		t.Fatal(err)
	}
	ownerTokens.Lock()
	saved := ownerTokens.creds
	ownerTokens.Unlock()
	t.Cleanup(func() {
		ownerTokens.Lock()
		ownerTokens.creds, ownerTokens.tok = saved, ""
		ownerTokens.Unlock()
	})
	useAPIAuth(creds)
	calls := 0
	creds.OnIssue(func(metadata.IssuedToken) {
		calls++
		if ownerToken() == "" {
			t.Error("the hook got no owner token")
		}
	})
	done := make(chan string, 1)
	go func() {
		creds.MintAccessTokenFor("sa@p.iam.gserviceaccount.com", time.Minute) // the token endpoint's mint
		done <- ownerToken()
	}()
	select {
	case tok := <-done:
		if _, ok := creds.BearerAccount(tok, time.Now()); !ok {
			t.Error("the owner token is not one the instance accepts")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("minting with a hook that presents the owner token deadlocked")
	}
	if calls < 2 {
		t.Errorf("the hook was told of %d mints, want both the service account's and the owner's", calls)
	}
}
