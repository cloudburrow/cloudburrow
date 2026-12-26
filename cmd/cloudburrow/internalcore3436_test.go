package main

import (
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/metadata"
)

// TestServicePodTokensAreTheInstances (#3436): a front's own call, with the
// token the metadata server mints the instance's own service pods, is
// judged as the instance's, as such calls were before #3413 when they
// carried none; the same account's ordinary token, a workload's, is not.
func TestServicePodTokensAreTheInstances(t *testing.T) {
	creds, err := metadata.LoadOrCreate(t.TempDir(), "demo-local", "")
	if err != nil {
		t.Fatal(err)
	}
	compute := metadata.DefaultComputeAccount("demo-local")
	if c := tokenCaller(creds, creds.MintServiceAccessTokenFor(compute, time.Hour)); !c.Owner || c.Invalid {
		t.Errorf("tokenCaller(a service pod's token) = %+v, want the instance's", c)
	}
	if c := tokenCaller(creds, creds.MintAccessTokenFor(compute, time.Hour)); c.Owner || c.Invalid || c.Email != compute {
		t.Errorf("tokenCaller(a workload's token for %s) = %+v, want that account alone", compute, c)
	}
}
