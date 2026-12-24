package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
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
	// A cluster node's pull through the mirror is the service agent's
	// only with the node pull key its hosts.toml carries (#3413).
	registry.UseNodePullKey(registryNodePullKey(creds))
	// The package formats and Secure Source Manager's git URLs serve a
	// request with no credential only a read of a repository allUsers may
	// read, whatever --iam-enforcement (#3413, runadapter's pkgauth.go).
	runadapter.UseAnonymousHolds(func(ctx context.Context, service, permission, resource string) bool {
		svc := iameval.ArtifactRegistry
		if service == "securesourcemanager.googleapis.com" {
			svc = iameval.SecureSourceManager
		}
		return e.AnonymousHolds(ctx, svc, permission, resource)
	})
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
				// The cluster's own pull, through the mirror with the
				// node pull key: the service agent's
				// (registry.clusterPull).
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

// registryNodePullKey is the key a cluster node's containerd presents to
// the registry (registry.NodePullHeader, written into each node's
// hosts.toml by registryMirrorHosts): an HMAC of a fixed label under the
// instance's private key, so it is the same for every start of the
// instance, and a node stopped and started again still holds it, and no
// other instance's. "" without credentials, when no pull is the cluster's.
func registryNodePullKey(creds *metadata.Credentials) string {
	if creds == nil || creds.PrivateKey == nil {
		return ""
	}
	m := hmac.New(sha256.New, creds.PrivateKey.D.Bytes())
	m.Write([]byte("cloudburrow registry node pull key"))
	return hex.EncodeToString(m.Sum(nil))
}
