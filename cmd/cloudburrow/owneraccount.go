package main

import (
	"fmt"
	"io"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/metadata"
	"github.com/cloudburrow/cloudburrow/internal/resource"
	"github.com/cloudburrow/cloudburrow/internal/service/resourcemanager"
)

// warnOwnerIDAccounts names, on up, the service accounts with the
// instance owner's account ID (resource.OwnerServiceAccountID) that the
// state holds (#3402). A release before #3402 let a user create one, and
// in the instance's project its email is the instance's own, so a
// workload given it was minted the owner's tokens. Such an account now
// gets no credentials (the registry resolves it for none, the metadata
// server, Workbench and IAM Credentials mint nothing for it, and a token
// for its email that was not minted as the owner's names nobody); the
// tokens an earlier release logged for an owner-ID email are revoked,
// since that log cannot tell the instance's from the account's. It
// returns the accounts named.
func warnOwnerIDAccounts(w io.Writer, creds *metadata.Credentials, reg *resourcemanager.Registry) []string {
	if reg == nil {
		return nil
	}
	accts := reg.OwnerIDAccounts()
	if len(accts) == 0 {
		return nil
	}
	revoked := 0
	if creds != nil {
		revoked = creds.RevokeLegacyOwnerTokens()
	}
	fmt.Fprintf(w, "cloudburrow up: warning: the service account(s) %s have the account ID %q, which is the instance's own "+
		"account's; they get no credentials and never the owner's rights (#3402). Delete them and give their workloads "+
		"an account of their own (gcloud iam service-accounts delete EMAIL).",
		strings.Join(accts, ", "), resource.OwnerServiceAccountID)
	if revoked > 0 {
		fmt.Fprintf(w, " %d access token(s) an earlier release minted for that email were revoked; the instance's own clients mint new ones.", revoked)
	}
	fmt.Fprintln(w)
	return accts
}
