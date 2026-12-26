package main

import (
	"strconv"
	"sync"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/metadata"
	"github.com/cloudburrow/cloudburrow/internal/resource"
	"github.com/cloudburrow/cloudburrow/internal/service/alloydb"
)

// Service agents' credentials (#3413). Where Google documents that a
// product calls another API as a service account of its own (AlloyDB AI
// calls the Agent Platform as the AlloyDB service agent, Cloud SQL as the
// instance's service account), the instance's call presents a token minted
// for that account, never the owner's: with IAM enforcement on, the called
// API allows or refuses it by the account's roles, as Google does.
//
// With enforcement off the token is minted as one of the instance's own
// services' (metadata.IssuedToken.Service): it still names the agent, but
// BigQuery's front, which checks a minted token's roles whether or not
// enforcement is on (#1767), serves it as the instance's account, as it
// served these calls before they presented a credential.

type agentKey struct {
	email    string
	enforced bool
}

type agentToken struct {
	tok string
	at  time.Time
}

// agentTokens mints and keeps the agents' tokens, each for half its life,
// so the log of issued tokens does not grow with every model call.
type agentTokens struct {
	creds *metadata.Credentials
	// enforced reports whether IAM enforcement is on.
	enforced bool

	mu   sync.Mutex
	toks map[agentKey]agentToken
}

// serviceAgents are the process's, nil before up has credentials.
var serviceAgents *agentTokens

// token is a live access token for the service account email, "" without
// credentials or an email. The mint's OnIssue hooks call the instance's
// services themselves, so it is made with no lock held.
func (a *agentTokens) token(email string) string {
	if a == nil || a.creds == nil || email == "" {
		return ""
	}
	k := agentKey{email, a.enforced}
	a.mu.Lock()
	t := a.toks[k]
	a.mu.Unlock()
	if t.tok != "" && time.Since(t.at) < metadata.TokenTTL/2 {
		return t.tok
	}
	t = agentToken{tok: a.mint(email), at: time.Now()}
	a.mu.Lock()
	if a.toks == nil {
		a.toks = map[agentKey]agentToken{}
	}
	a.toks[k] = t
	a.mu.Unlock()
	return t.tok
}

// mint is a new access token for the service account email, for a run that
// may last its whole life, "" without credentials.
func (a *agentTokens) mint(email string) string {
	if a == nil || a.creds == nil || email == "" {
		return ""
	}
	if a.enforced {
		return a.creds.MintAccessTokenFor(email, metadata.TokenTTL)
	}
	return a.creds.MintServiceAccessTokenFor(email, metadata.TokenTTL)
}

// alloyDBAgent is project's AlloyDB service agent, which AlloyDB calls the
// Agent Platform as
// (https://docs.cloud.google.com/alloydb/docs/ai/configure-vertex-ai, re-read
// 2026-12-26: grant it roles/aiplatform.user in the endpoint's project).
// bigquery_fdw queries BigQuery as the cluster's serviceAccountEmail
// (https://docs.cloud.google.com/alloydb/docs/configure-access-real-time-data,
// re-read 2026-12-26), whose form that page does not give; it is taken to be
// this agent (UNVERIFIED).
func alloyDBAgent(project string) string {
	if project == "" {
		return ""
	}
	return "service-" + strconv.FormatInt(resource.ProjectNumber(project), 10) + "@" + alloydb.AgentDomain
}
