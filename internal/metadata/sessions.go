package metadata

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"sync"
	"time"
)

// Console terminal sessions (#3413). The console's terminal is opened only
// from the console session, the instance owner's, and acts as the console's
// user, as Cloud Shell acts as the signed-in user. Each shell is given a
// credential of its own: an authorized_user whose refresh token this
// instance made for that session alone, which its token endpoint exchanges
// for the owner's access tokens of SessionTokenTTL. The session's end drops
// the refresh token and every access token minted with it. Nothing about
// it is in the pod's environment, spec or a Secret, and the pod's metadata
// server never mints the owner's token (#3388).

// SessionTokenTTL is a session access token's life: short, as it may be
// read off the shell's processes by anything else the shell runs, and
// refreshed by its clients for a long session.
const SessionTokenTTL = 10 * time.Minute

// SessionMaxLife bounds a session's refresh token, however long the shell
// stays open.
const SessionMaxLife = 12 * time.Hour

type sessionGrant struct {
	expires time.Time
	minted  []string // access token hashes
}

type sessionStore struct {
	mu sync.Mutex
	m  map[string]*sessionGrant // by refresh token hash
}

func (c *Credentials) sessionStore() *sessionStore {
	c.sessionsOnce.Do(func() { c.sessions = &sessionStore{m: map[string]*sessionGrant{}} })
	return c.sessions
}

// IssueSessionRefreshToken makes a refresh token for one terminal session,
// live until EndSession or SessionMaxLife.
func (c *Credentials) IssueSessionRefreshToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	tok := "1//cbs-" + base64.RawURLEncoding.EncodeToString(b)
	st := c.sessionStore()
	st.mu.Lock()
	defer st.mu.Unlock()
	now := time.Now()
	for h, g := range st.m {
		if !g.expires.After(now) {
			delete(st.m, h)
		}
	}
	st.m[TokenHash(tok)] = &sessionGrant{expires: now.Add(SessionMaxLife)}
	return tok, nil
}

// SessionAccessToken mints the owner's access token for a live session
// refresh token, and reports whether it was one.
func (c *Credentials) SessionAccessToken(refresh string) (string, bool) {
	st := c.sessionStore()
	st.mu.Lock()
	g, ok := st.m[TokenHash(refresh)]
	if !ok || !g.expires.After(time.Now()) {
		st.mu.Unlock()
		return "", false
	}
	st.mu.Unlock()
	tok := c.MintOwnerAccessToken(SessionTokenTTL)
	st.mu.Lock()
	if g, ok := st.m[TokenHash(refresh)]; ok {
		g.minted = append(g.minted, TokenHash(tok))
		st.mu.Unlock()
		return tok, true
	}
	st.mu.Unlock()
	// Ended while minting.
	c.revokeHashes([]string{TokenHash(tok)})
	return "", false
}

// EndSession drops a session's refresh token and revokes every access
// token minted with it.
func (c *Credentials) EndSession(refresh string) {
	st := c.sessionStore()
	st.mu.Lock()
	g := st.m[TokenHash(refresh)]
	delete(st.m, TokenHash(refresh))
	st.mu.Unlock()
	if g != nil {
		c.revokeHashes(g.minted)
	}
}

// SessionCredentialFile is a terminal session's authorized_user credential
// file: refresh at tokenURI, the instance's token endpoint as the pod
// reaches it.
func SessionCredentialFile(refresh, tokenURI, user string) ([]byte, error) {
	return json.MarshalIndent(gcloudFile{
		Type:         "authorized_user",
		ClientID:     GcloudClientID,
		ClientSecret: gcloudClientSecret,
		RefreshToken: refresh,
		TokenURI:     tokenURI,
		Comment: "This console terminal session's credential, as " + user + ": only this CloudBurrow " +
			"instance's token endpoint answers it, and only while the session is open.",
	}, "", "  ")
}

// revokeHashes drops issued tokens by hash.
func (c *Credentials) revokeHashes(hashes []string) {
	if len(hashes) == 0 {
		return
	}
	l := c.issued()
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, h := range hashes {
		delete(l.tokens, h)
	}
	l.saveLocked()
}
