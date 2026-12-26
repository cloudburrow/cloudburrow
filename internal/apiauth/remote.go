package apiauth

import (
	"context"
	"crypto/sha256"
	"sync"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/iamcheck"
)

// The fronts in the cluster (Cloud Storage, the Pub/Sub, Bigtable and
// BigQuery fronts, the call front before Spanner, Firestore and Datastore)
// cannot tell a credential themselves: the instance's minted tokens and
// keys are the host's. They ask the host at iamcheck.CredentialPath, on the
// Resource Manager port they already reach through cloudburrow-host, and
// keep its verdict for a short while, so a client's calls are not each a
// round trip.

// Remote cache lifetimes. An accepted token is kept for a minute: a token
// lives an hour (metadata.TokenTTL), or ten minutes for a console terminal
// session's, which its session's end revokes, so this accepts nothing the
// host would not, except a token that expired or was revoked in the last
// minute. A refusal is kept for a few seconds, so a client retrying
// with a bad token does not hammer the host, and a token minted just after
// a refusal is still seen soon.
const (
	remoteAccepted = time.Minute
	remoteRefused  = 5 * time.Second
	remoteMax      = 4096
)

// Remote is a verifier that asks the host at base
// (http://cloudburrow-host...:port of its Resource Manager). Anything that
// keeps the host from answering refuses the call, and is not remembered: a
// front starts before the host's Resource Manager serves, and its callers
// in `up` present the owner's token from then on, so a remembered refusal
// had the owner's own calls (a start seed, a gs:// read) answered 401 for
// seconds after the instance was ready (#3413).
func Remote(base string) Verifier {
	c := &remote{ask: (&iamcheck.Credentials{Base: base}).Ask, m: map[[32]byte]verdict{}, now: time.Now}
	return c.accepts
}

type verdict struct {
	ok    bool
	until time.Time
}

type remote struct {
	ask func(ctx context.Context, bearer string) (bool, error)
	now func() time.Time

	mu sync.Mutex
	m  map[[32]byte]verdict
}

func (c *remote) accepts(ctx context.Context, bearer string) bool {
	key := sha256.Sum256([]byte(bearer))
	now := c.now()
	c.mu.Lock()
	if v, ok := c.m[key]; ok && now.Before(v.until) {
		c.mu.Unlock()
		return v.ok
	}
	c.mu.Unlock()
	ok, err := c.ask(ctx, bearer)
	if err != nil {
		// The host did not answer, or the caller went away; nothing was
		// learnt.
		return false
	}
	ttl := remoteRefused
	if ok {
		ttl = remoteAccepted
	}
	c.mu.Lock()
	if len(c.m) >= remoteMax {
		for k, v := range c.m {
			if !now.Before(v.until) {
				delete(c.m, k)
			}
		}
		if len(c.m) >= remoteMax {
			c.m = map[[32]byte]verdict{}
		}
	}
	c.m[key] = verdict{ok: ok, until: now.Add(ttl)}
	c.mu.Unlock()
	return ok
}
