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

// TestBigQueryServesTheDefaultAccountAsTheInstanceWhenNotEnforced (#3436):
// with IAM enforcement off, a Compute Engine default account's token (a
// pod's, a Cloud Run revision's with no account of its own) is not given to
// the BigQuery front, which serves it as the instance, as every other
// service does; an account the user named is still given (#1767), and with
// enforcement on so is the default account.
func TestBigQueryServesTheDefaultAccountAsTheInstanceWhenNotEnforced(t *testing.T) {
	creds, err := metadata.LoadOrCreate(t.TempDir(), "demo-local", "")
	if err != nil {
		t.Fatal(err)
	}
	compute := metadata.DefaultComputeAccount("demo-local")
	named := "runner@demo-local.iam.gserviceaccount.com"
	creds.MintAccessTokenFor(compute, time.Hour)
	creds.MintAccessTokenFor(named, time.Hour)
	for _, enforced := range []bool{false, true} {
		b := &bigqueryIAM{creds: creds, enforced: enforced}
		got := map[string]bool{}
		for _, tok := range b.payload(time.Now()).Tokens {
			got[tok.Email] = true
		}
		if !got[named] {
			t.Errorf("enforced %v: the named account's token is not given", enforced)
		}
		if got[compute] != enforced {
			t.Errorf("enforced %v: the default account's token given = %v", enforced, got[compute])
		}
	}
}
