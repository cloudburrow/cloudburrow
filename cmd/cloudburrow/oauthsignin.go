package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/admin"
	"github.com/cloudburrow/cloudburrow/internal/authplatform"
	"github.com/cloudburrow/cloudburrow/internal/byoc"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/lifecycle"
)

// Signing a browser in to the instance's OAuth authorization endpoint
// (#3399). Google shows its consent screen only to a browser signed in to
// the user's account; here, a browser is signed in by a one-time link
// minted through the admin API, so only someone holding the instance's
// admin token (the developer, through `cloudburrow signin`, or a test
// harness) can sign a browser in, and only a signed-in browser's Allow
// issues an authorization code.

// oauthSignInPath is the admin route that mints a sign-in link.
const oauthSignInPath = "/admin/oauth/signin"

// mountOAuthSignIn serves POST /admin/oauth/signin on the control port.
func mountOAuthSignIn(control *lifecycle.ControlServer, api *admin.API, e *authplatform.Endpoints, metaAddr func() string) {
	control.Mount(func(mux *http.ServeMux) {
		mux.HandleFunc("POST /admin/oauth/signin", oauthSignInHandler(api, e, metaAddr))
	})
}

// oauthSignInHandler answers, behind the admin token, a one-time sign-in
// link for e, on the metadata server at metaAddr.
func oauthSignInHandler(api *admin.API, e *authplatform.Endpoints, metaAddr func() string) http.HandlerFunc {
	return api.Authorized(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		addr := metaAddr()
		if addr == "" {
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "the authorization endpoint is not served yet"})
			return
		}
		path := e.SignInPath()
		_ = json.NewEncoder(w).Encode(map[string]any{"url": hostURL(addr) + path, "path": path,
			"expiresIn": int(authplatform.SignInLinkTTL.Seconds())})
	})
}

// runSignIn is `cloudburrow signin [--no-browser]`: it mints a sign-in link
// through the running instance's admin API and opens it in the default
// browser (or prints it), signing that browser in to the instance's OAuth
// consent screen.
func runSignIn(args []string, stdout, stderr io.Writer) error {
	v, found, rest, err := splitFlag(args, "no-browser", true)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return errUsage
	}
	noBrowser := found && v != "false"
	cfg, err := config.Load(config.Options{Args: rest, Output: stderr})
	if err != nil {
		return err
	}
	info, ok := running(cfg)
	if !ok {
		return notRunning(cfg)
	}
	status, b, err := adminCall(cfg, info, http.MethodPost, oauthSignInPath, nil, nil)
	if err != nil {
		return err
	}
	if status == http.StatusNotFound {
		return errors.New("signin: this instance's `up` predates browser sign-in; restart it with this binary")
	}
	var res struct {
		URL       string `json:"url"`
		ExpiresIn int    `json:"expiresIn"`
	}
	if status != http.StatusOK || json.Unmarshal(b, &res) != nil || res.URL == "" {
		return fmt.Errorf("signin: %s", adminError(status, b))
	}
	ttl := time.Duration(res.ExpiresIn) * time.Second
	if !noBrowser {
		if err := byoc.OpenURL(res.URL); err == nil {
			fmt.Fprintf(stdout, "Opened a sign-in link for instance %q in your browser. Return to the app's consent page; it continues by itself.\n", cfg.Name)
			return nil
		}
	}
	fmt.Fprintf(stdout, "Open this link in the browser that shows the consent page (it works once, within %s):\n\n  %s\n\n", ttl, res.URL)
	return nil
}
