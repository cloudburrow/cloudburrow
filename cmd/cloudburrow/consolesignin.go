package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/admin"
	"github.com/cloudburrow/cloudburrow/internal/browsersession"
	"github.com/cloudburrow/cloudburrow/internal/byoc"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/lifecycle"
)

// Signing a browser in to the console (#3392). Google's console is served
// only to a browser signed in to the user's account. Here the console is
// served only to a browser holding the instance's browser session
// (internal/browsersession, shared with the OAuth consent screen of #3399),
// which a one-time link sets; the link is minted only for a caller holding
// the admin token: `up` prints one, `cloudburrow console` opens one, and
// test harnesses ask POST /admin/console/signin.

// consoleSignInPath is the admin route that mints a console sign-in link.
const consoleSignInPath = "/admin/console/signin"

// mountConsoleSignIn serves POST /admin/console/signin on the control port,
// for the console srv answers (nil until it is built, or with no console).
func mountConsoleSignIn(control *lifecycle.ControlServer, api *admin.API, srv func() *console.Server) {
	control.Mount(func(mux *http.ServeMux) {
		mux.HandleFunc("POST /admin/console/signin", consoleSignInHandler(api, srv))
	})
}

func consoleSignInHandler(api *admin.API, srv func() *console.Server) http.HandlerFunc {
	return api.Authorized(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		link := ""
		if s := srv(); s != nil {
			link = s.SignInURL()
		}
		if link == "" {
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "the console is not served (yet)"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"url": link, "expiresIn": int(browsersession.LinkTTL.Seconds())})
	})
}

// printConsoleSignIn is up's line under the console's address: a one-time
// link that signs the developer's browser in, and the command for later.
func printConsoleSignIn(w io.Writer, srv *console.Server, instance string) {
	if srv == nil {
		return
	}
	if link := srv.SignInURL(); link != "" {
		fmt.Fprintf(w, "  sign in:    %s\n", link)
		fmt.Fprintf(w, "              (works once, within %s; then or later: cloudburrow console --name %s)\n",
			browsersession.LinkTTL, instance)
	}
}

// runConsoleCmd is `cloudburrow console [--no-browser]`: it mints a console
// sign-in link through the running instance's admin API and opens it in
// the default browser (or prints it).
func runConsoleCmd(args []string, stdout, stderr io.Writer) error {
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
	status, b, err := adminCall(cfg, info, http.MethodPost, consoleSignInPath, nil, nil)
	if err != nil {
		return err
	}
	if status == http.StatusNotFound {
		return errors.New("console: this instance's `up` predates console sign-in; restart it with this binary")
	}
	var res struct {
		URL       string `json:"url"`
		ExpiresIn int    `json:"expiresIn"`
	}
	if status != http.StatusOK || json.Unmarshal(b, &res) != nil || res.URL == "" {
		return fmt.Errorf("console: %s", adminError(status, b))
	}
	ttl := time.Duration(res.ExpiresIn) * time.Second
	if !noBrowser {
		if err := byoc.OpenURL(res.URL); err == nil {
			fmt.Fprintf(stdout, "Opened the console of instance %q in your browser, signed in.\n", cfg.Name)
			return nil
		}
	}
	fmt.Fprintf(stdout, "Open this link to sign in to the console (it works once, within %s):\n\n  %s\n\n", ttl, res.URL)
	return nil
}
