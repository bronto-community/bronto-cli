package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/bronto-community/bronto-cli/internal/auth"
	"github.com/bronto-community/bronto-cli/internal/clierr"
	"github.com/bronto-community/bronto-cli/internal/config"
	"github.com/bronto-community/bronto-cli/internal/output"
	"github.com/bronto-community/bronto-cli/internal/secrets"
	"github.com/bronto-community/bronto-cli/internal/termsafe"
)

// newRefresher returns the Cognito client for a region. Seam for tests.
var newRefresher = func(e auth.Endpoints) auth.Refresher { return auth.NewCognito(e) }

// newRevoker returns the Cognito client used by logout. Seam for tests.
var newRevoker = func(e auth.Endpoints) interface {
	Revoke(ctx context.Context, clientID, refreshToken string) error
} {
	return auth.NewCognito(e)
}

// timeNow is the clock for session expiry. Seam for tests.
var timeNow = time.Now

type browserLoginOpts struct {
	browser   bool
	signup    bool
	noBrowser bool
	port      int
	portSet   bool // --port was given, even as 0
	force     bool
	wait      time.Duration
}

// addBrowserLoginFlags registers the browser-login flags.
func addBrowserLoginFlags(cmd *cobra.Command, o *browserLoginOpts) {
	f := cmd.Flags()
	f.BoolVar(&o.browser, "browser", false, "sign in through the Bronto web app instead of storing an API key")
	f.BoolVar(&o.signup, "signup", false, "create a Bronto account in the web app, then sign in (implies --browser)")
	f.BoolVar(&o.noBrowser, "no-browser", false, "print the sign-in URL without opening a browser (implies --browser)")
	f.IntVar(&o.port, "port", 0, "listen for the sign-in on this fixed port (1024-65535) instead of a random one, so an SSH tunnel can be set up in advance (implies --browser)")
	f.BoolVar(&o.force, "force", false, "sign in again even if the profile already has a valid session")
	f.DurationVar(&o.wait, "wait", 5*time.Minute, "how long to wait for the browser sign-in")
}

func (o browserLoginOpts) wanted() bool { return o.browser || o.signup || o.noBrowser || o.portSet }

// sessionTokens is the transport's bearer-token source for a browser
// session. loadSession refreshes the token at startup; this keeps it fresh
// for the rest of the run, so a 'tail' or 'exports --wait' that outlives
// the ID token (an hour) refreshes it instead of failing with a 401.
type sessionTokens struct {
	profile string

	mu sync.Mutex // one refresh at a time; concurrent requests wait for it
	s  *secrets.Session
}

// sameLogin reports whether two sessions belong to the same login: the
// same region, pool, app client and Cognito user (the ID token's sub). A
// refresh rotates tokens, never these; the organization is not compared,
// because two users of one organization are different logins and a refresh
// may fill in or change the org claim. If either sub can't be read the
// answer is no: an unidentifiable session is never adopted or written over.
func sameLogin(a, b *secrets.Session) bool {
	if a.Region != b.Region || a.Pool != b.Pool || a.ClientID != b.ClientID {
		return false
	}
	sa, sb := sessionSub(a), sessionSub(b)
	return sa != "" && sa == sb
}

// sessionSub returns the Cognito user id from the session's ID token, or ""
// when the token can't be parsed.
func sessionSub(s *secrets.Session) string {
	c, err := auth.ParseIDToken(s.IDToken)
	if err != nil {
		return ""
	}
	return c.Sub
}

// errCredentialsChanged is returned when the profile's stored credential was
// removed or replaced while a command was running (auth logout, auth login,
// a new API key). The command stops instead of writing its session back.
func errCredentialsChanged() error {
	return clierr.New("auth_expired", "the profile's credentials changed while this command was running").
		WithHint("Run the command again.")
}

// storedLogin re-reads the profile's stored credential. It returns the
// stored session when it is still ours (sameLogin). changed is true when
// the credential is gone, is an API key, or belongs to another login: the
// caller must neither refresh nor write. err is any other store failure
// (a keychain error), where the callers keep their previous behavior.
func storedLogin(profile string, ours *secrets.Session) (stored *secrets.Session, changed bool, err error) {
	raw, _, err := secrets.Get(profile)
	switch {
	case errors.Is(err, secrets.ErrNotFound):
		return nil, true, nil
	case err != nil:
		return nil, false, err
	case !secrets.IsSession(raw):
		return nil, true, nil
	}
	s, perr := secrets.ParseSession(raw)
	if perr != nil {
		return nil, true, perr // not a session we can use: treated as changed
	}
	if !sameLogin(s, ours) {
		return nil, true, nil
	}
	return s, false, nil
}

// storeRefreshed writes a refreshed session back, unless the profile now
// holds something else, in which case it reports stored=false and writes
// nothing. The read-check-write window is not locked, so a logout landing
// between the check and the write can still be undone; 'auth logout' now
// revokes the refresh token, which closes that in practice: the written-back
// session can no longer refresh.
func storeRefreshed(profile string, s *secrets.Session) (stored bool, err error) {
	// An unreadable store (a keychain error) keeps the previous behavior: write.
	if _, changed, _ := storedLogin(profile, s); changed {
		return false, nil
	}
	enc, err := secrets.EncodeSession(*s)
	if err != nil {
		return false, err
	}
	if _, err := secrets.Store(profile, enc); err != nil {
		return false, err
	}
	return true, nil
}

func (t *sessionTokens) Token(ctx context.Context) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.s.IDToken != "" && timeNow().Add(auth.RefreshMargin).Before(t.s.ExpiresAt) {
		return t.s.IDToken, nil
	}
	// A logout or a new login must stop this run, not be overwritten by it.
	// Another bronto process may also have refreshed the same login meanwhile
	// (and Cognito may have rotated the refresh token): take the stored copy
	// when it is fresher than ours.
	stored, changed, err := storedLogin(t.profile, t.s)
	if changed {
		return "", errCredentialsChanged()
	}
	if err == nil && stored.ExpiresAt.After(t.s.ExpiresAt) {
		t.s = stored
	}
	e, err := auth.EndpointsFor(t.s.Region, "")
	if err != nil {
		return "", err
	}
	refreshed, err := auth.EnsureFresh(ctx, t.s, newRefresher(e), timeNow())
	if err != nil {
		return "", err
	}
	if refreshed {
		// Not stored when the profile changed during the refresh: this run
		// still gets its token, but must not overwrite the other login.
		if _, err := storeRefreshed(t.profile, t.s); err != nil {
			return "", err
		}
	}
	return t.s.IDToken, nil
}

// loadSession parses a stored session and refreshes it when its ID token
// is near expiry, storing the refreshed session back.
func loadSession(ctx context.Context, profile, stored string) (*secrets.Session, error) {
	return loadSessionRetry(ctx, profile, stored, true)
}

func loadSessionRetry(ctx context.Context, profile, stored string, retry bool) (*secrets.Session, error) {
	s, err := secrets.ParseSession(stored)
	if err != nil {
		return nil, err
	}
	// Refreshing only needs the Cognito region, so app_url is irrelevant.
	e, err := auth.EndpointsFor(s.Region, "")
	if err != nil {
		return nil, err
	}
	refreshed, err := auth.EnsureFresh(ctx, s, newRefresher(e), timeNow())
	if err != nil {
		// A parallel bronto run may have refreshed first, and Cognito may
		// have rotated the refresh token: retry once with the stored copy
		// when it changed and is still the same login.
		var ce *clierr.Error
		if !retry || !errors.As(err, &ce) || ce.Code != "auth_expired" {
			return nil, err
		}
		latest, _, gerr := secrets.Get(profile)
		if gerr != nil || latest == stored || !secrets.IsSession(latest) {
			return nil, err
		}
		if ls, perr := secrets.ParseSession(latest); perr != nil || !sameLogin(ls, s) {
			return nil, err
		}
		return loadSessionRetry(ctx, profile, latest, false)
	}
	if refreshed {
		ok, err := storeRefreshed(profile, s)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, errCredentialsChanged()
		}
	}
	return s, nil
}

func runBrowserLogin(cmd *cobra.Command, o browserLoginOpts) error {
	if o.wait <= 0 {
		return clierr.New("usage_invalid_flags", "--wait must be positive")
	}
	if o.portSet && (o.port < 1024 || o.port > 65535) {
		return clierr.New("usage_invalid_flags", fmt.Sprintf("--port %d is out of range", o.port)).
			WithHint("Use a port from 1024 to 65535 (lower ports need elevated privileges), or omit --port for a random one.")
	}
	app, err := newApp(cmd, appOptions{allowNewProfile: true})
	if err != nil {
		return err
	}
	format, err := app.DetectFormat(false)
	if err != nil {
		return err
	}
	// Machine output is one JSON object per line, even with -o json: the
	// awaiting_browser line must be readable before the login finishes.
	machine := format == output.FormatJSON || format == output.FormatJSONL
	profile := profileOrDefault(app.Config.Profile())
	regionFlag, _ := cmd.Flags().GetString("region")

	// A valid session counts as already logged in unless another region
	// was asked for: by --region, BRONTO_REGION or the profile's region,
	// but not by the built-in default, which says nothing about intent.
	wantRegion := regionFlag
	if v, ok := app.Config.Get("region"); wantRegion == "" && ok && v.Source != config.SourceDefault {
		wantRegion = v.Val
	}
	if s := app.Session; s != nil && !o.force && !o.signup && (wantRegion == "" || wantRegion == s.Region) {
		return reportLogin(app, machine, "already_logged_in", profile, s, false)
	}

	region, err := loginRegion(cmd, app, regionFlag)
	if err != nil {
		return err
	}
	appURL := ""
	if v, ok := app.Config.Get("app_url"); ok {
		appURL = v.Val
	}
	e, err := auth.EndpointsFor(region, appURL)
	if err != nil {
		return err
	}
	key, err := auth.NewKey()
	if err != nil {
		return err
	}
	state, err := auth.NewState()
	if err != nil {
		return err
	}
	ln, err := auth.Listen(key, state, o.port)
	if err != nil {
		ce := clierr.New("auth_listener_failed", fmt.Sprintf("could not listen on 127.0.0.1 for the sign-in: %v", err))
		if o.portSet {
			if isAddrInUse(err) {
				ce = ce.WithHint(fmt.Sprintf("Port %d is in use. Pick another with --port, or drop --port for a random one.", o.port))
			} else {
				ce = ce.WithHint("Pick another port with --port, or drop --port for a random one.")
			}
		}
		return ce
	}
	u := e.AuthorizeURL(ln.RedirectURI(), state, auth.PublicKeyParam(key), o.signup)

	// The URL is printed before anything else can fail or block: it is the
	// fallback when no browser opens, and an agent shows it to the person.
	if machine {
		p, err := app.PrinterFor(output.FormatJSONL)
		if err != nil {
			_ = ln.Close()
			return err
		}
		if err := p.PrintJSON(map[string]any{"status": "awaiting_browser", "url": u}); err != nil {
			_ = ln.Close()
			return err
		}
	} else {
		_, _ = fmt.Fprintf(app.Stderr, "Open this URL to sign in:\n\n  %s\n\n", u)
	}
	if o.noBrowser {
		port := ln.Port()
		// ExitOnForwardFailure makes ssh exit when the local port is busy;
		// without it ssh only warns, stays connected, and the sign-in
		// silently times out.
		hint := fmt.Sprintf("If your browser is on another machine, forward the port from there first:\n\n"+
			"  ssh -N -o ExitOnForwardFailure=yes -L %d:127.0.0.1:%d <user>@<this-host>\n\n", port, port)
		if !o.portSet {
			hint += "Pass --port to pick a port you can set the tunnel up for in advance.\n\n"
		}
		app.Notef("%s", hint)
	} else {
		if err := browserOpen(u); err != nil {
			app.Notef("Could not open a browser (%v). Open the URL above instead.\n", err)
		}
	}
	app.Notef("Waiting for the sign-in to finish in the browser (Ctrl-C to cancel)...\n")

	wctx, cancel := context.WithTimeout(cmd.Context(), o.wait)
	defer cancel()
	h, err := ln.Wait(wctx)
	if err != nil {
		return loginWaitError(cmd.Context(), err, o.wait)
	}
	if h.Region != region {
		return clierr.New("auth_login_failed",
			fmt.Sprintf("the web app signed in to region %q, but the bronto CLI asked for %q", h.Region, region))
	}

	s := secrets.Session{Region: region, Pool: h.Pool, ClientID: h.ClientID, RefreshToken: h.RefreshToken,
		Email: h.Email, OrgID: h.OrgID}
	// Fetch the ID token now: it confirms the refresh token works before
	// anything is stored.
	tok, err := newRefresher(e).Refresh(cmd.Context(), s.ClientID, s.RefreshToken)
	if err != nil {
		return err
	}
	auth.ApplyTokens(&s, tok)
	enc, err := secrets.EncodeSession(s)
	if err != nil {
		return err
	}
	fallback, err := secrets.Store(profile, enc)
	if err != nil {
		return err
	}
	dir, err := configDir()
	if err != nil {
		return err
	}
	if err := config.SetUserValue(dir, profile, "region", region); err != nil {
		return err
	}
	if err := config.SetDefaultProfile(dir, profile); err != nil {
		return err
	}
	return reportLogin(app, machine, "logged_in", profile, &s, fallback)
}

// loginRegion picks the region to sign in to: --region, else the
// profile's configured region, else a prompt. The built-in default is
// not used: signing a US user in to the EU web app would just fail there.
func loginRegion(cmd *cobra.Command, app *App, regionFlag string) (string, error) {
	if regionFlag != "" {
		return regionFlag, nil
	}
	if v, ok := app.Config.Get("region"); ok && v.Source != config.SourceDefault {
		return v.Val, nil
	}
	if !stdinIsTTY() || !stdoutIsTTY() {
		return "", clierr.New("usage_region_required", "no region to sign in to").
			WithHint("Pass --region eu or --region us.")
	}
	_, _ = fmt.Fprint(app.Stderr, "Bronto region (eu or us): ")
	line, err := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
	region := strings.ToLower(strings.TrimSpace(line))
	if err != nil && region == "" {
		return "", clierr.New("usage_region_required", "no region to sign in to").
			WithHint("Pass --region eu or --region us.")
	}
	return region, nil
}

// loginWaitError maps how the wait for the browser ended to the error
// contract. An interrupt passes through as-is: main exits 130 for it.
func loginWaitError(parent context.Context, err error, wait time.Duration) error {
	var ce *auth.CallbackError
	switch {
	case parent.Err() != nil:
		return err
	case errors.Is(err, context.DeadlineExceeded):
		return clierr.New("timeout", fmt.Sprintf("the browser sign-in did not finish within %s", wait)).
			WithHint("Run 'bronto auth login --browser' again, or allow longer with --wait.")
	case errors.As(err, &ce) && ce.Code == "access_denied":
		return clierr.New("auth_login_denied", "the sign-in was cancelled or denied in the browser")
	case errors.As(err, &ce):
		return clierr.New("auth_login_failed", "the web app ended the sign-in: "+ce.Error())
	case errors.Is(err, auth.ErrBadHandoff):
		return clierr.New("auth_login_failed", err.Error()).
			WithHint("Run 'bronto auth login --browser' again.")
	}
	return err
}

func reportLogin(app *App, machine bool, status, profile string, s *secrets.Session, fallback bool) error {
	if machine {
		p, err := app.PrinterFor(output.FormatJSONL)
		if err != nil {
			return err
		}
		return p.PrintJSON(map[string]any{
			"status": status, "profile": profile, "email": s.Email, "org_id": s.OrgID, "region": s.Region,
		})
	}
	// Email and org come from the web app and the token: not ours to trust
	// on a terminal.
	who, org := termsafe.Text(s.Email), termsafe.Text(s.OrgID)
	if who == "" {
		who = "(unknown email)"
	}
	if status == "already_logged_in" {
		app.Notef("Already signed in as %s (org %s, region %s), profile %q. Pass --force to sign in again.\n",
			who, org, s.Region, profile)
		return nil
	}
	where := "OS keychain"
	if fallback {
		where = "credentials file"
	}
	app.Notef("Signed in as %s (org %s, region %s), profile %q. Session stored in the %s.\n",
		who, org, s.Region, profile, where)
	return nil
}
