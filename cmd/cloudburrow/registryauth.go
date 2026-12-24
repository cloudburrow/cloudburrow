package main

import (
	"context"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	runadapter "github.com/cloudburrow/cloudburrow/internal/adapter/run"
	"github.com/cloudburrow/cloudburrow/internal/iameval"
	"github.com/cloudburrow/cloudburrow/internal/metadata"
	"github.com/cloudburrow/cloudburrow/internal/registry"
)

// registryTokenTTL is how long a token the registry's token endpoint
// mints for a key file is good for: an hour, as Google's access tokens.
const registryTokenTTL = time.Hour

// useRegistryAuth gives the Docker registry its token auth (#2111): a
// login with an access token this instance minted (oauth2accesstoken, or a
// credential helper's username) is issued that token, and one with a key
// file the instance holds (_json_key, _json_key_base64) a token minted for
// the key's account. Every request needs those credentials, whatever
// --iam-enforcement (#3413), as Google's registry does: credentials the
// instance does not accept are refused, and a request with none is
// allUsers alone, which pulls only from a repository whose policy grants
// it and never pushes (ADR-0006, Artifact Registry's amendment). With
// --iam-enforcement=on, each credentialed request is checked against the
// repository's policy and its project's, through the one evaluator, as
// Artifact Registry's API is.
func useRegistryAuth(e *iameval.Enforcer, creds *metadata.Credentials) {
	on := func() bool { return e != nil && e.On != nil && e.On() }
	accepted := func(tok string) bool {
		if creds == nil {
			return false
		}
		_, ok := creds.BearerAccount(tok, time.Now())
		return ok
	}
	runadapter.UseRegistryAuth(&registry.Auth{
		Required: func() bool { return true },
		Login: func(user, password string) (string, error) {
			if registry.IsAccessTokenUser(user) {
				if creds != nil {
					if _, ok := creds.TokenAccount(password, time.Now()); ok {
						return password, nil
					}
				}
			} else if key, ok := registry.KeyCredential(user, password); ok && creds != nil {
				if tok, _, ok := creds.MintAccessTokenForKeyFile(key, registryTokenTTL, time.Now()); ok {
					return tok, nil
				}
			}
			return "", registry.ErrUnauthenticated
		},
		Authorize: func(bearer, permission, resource string) error {
			if bearer == "" {
				// The cluster's own pull, through the mirror: the
				// service agent's (registry.clusterPull).
				return nil
			}
			if bearer == registry.AnonymousToken {
				// No credentials: allUsers alone, which may pull from a
				// repository whose policy grants it, and never push
				// (ADR-0006, Artifact Registry's amendment).
				if permission == "" {
					return nil
				}
				if permission == registry.PermissionDownload && e.AnonymousHolds(context.Background(), iameval.ArtifactRegistry, permission, resource) {
					return nil
				}
				return &registry.DeniedError{Permission: permission, Resource: resource, Anonymous: true}
			}
			if !accepted(bearer) {
				return registry.ErrUnauthenticated
			}
			if !on() || permission == "" {
				return nil
			}
			err := e.Authorize(context.Background(), iameval.ArtifactRegistry, bearer, permission, resource)
			switch status.Code(err) {
			case codes.OK:
				return nil
			case codes.Unauthenticated:
				return registry.ErrUnauthenticated
			}
			return &registry.DeniedError{Permission: permission, Resource: resource}
		},
	})
}
