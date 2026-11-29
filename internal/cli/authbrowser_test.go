package cli

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zalando/go-keyring"

	"github.com/bronto-community/bronto-cli/internal/auth"
	"github.com/bronto-community/bronto-cli/internal/clierr"
	"github.com/bronto-community/bronto-cli/internal/secrets"
)

// fakeIDToken builds an unsigned JWT with the claims the CLI reads.
func fakeIDToken(t *testing.T, email, org string, exp time.Time) string {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"email": email, "custom:org_id": org, "exp": exp.Unix()})
	return "eyJhbGciOiJub25lIn0." + base64.RawURLEncoding.EncodeToString(b) + ".sig"
}

type stubRefresher struct {
	mu    sync.Mutex
	calls int
	tok   func() (*auth.Tokens, error)
}

func (s *stubRefresher) Refresh(_ context.Context, clientID, rt string) (*auth.Tokens, error) {
	s.mu.Lock()
	s.calls++
	s.mu.Unlock()
	if clientID != "client-1" || rt != "rt-secret" {
		return nil, errors.New("unexpected client or refresh token")
	}
	return s.tok()
}

// browserLoginEnv isolates keychain and config, and installs a refresher
// that issues a valid ID token for alice.
func browserLoginEnv(t *testing.T) *stubRefresher {
	t.Helper()
	keyring.MockInit()
	stubVar(t, &secretLookup, secrets.Get) // TestMain stubs it to "not found"
	t.Setenv("BRONTO_API_KEY", "")
	t.Setenv("BRONTO_CONFIG_DIR", t.TempDir())
	t.Setenv("BRONTO_APP_URL", "")
	r := &stubRefresher{tok: func() (*auth.Tokens, error) {
		exp := time.Now().Add(time.Hour)
		return &auth.Tokens{IDToken: fakeIDToken(t, "alice@example.com", "org-1", exp), ExpiresAt: exp}, nil
	}}
	stubVar(t, &newRefresher, func(auth.Endpoints) auth.Refresher { return r })
	stubVar(t, &browserOpen, func(string) error {
		t.Error("browser opened unexpectedly")
		return nil
	})
	return r
}

func stubVar[T any](t *testing.T, p *T, v T) {
	t.Helper()
	old := *p
	*p = v
	t.Cleanup(func() { *p = old })
}

// webApp stands in for the browser and the web app: it reads the
// authorize URL, then either seals a hand-off to the CLI's key or
// redirects with the given error.
func webApp(errCode string, mutate func(*auth.Handoff)) (opened chan string, fn func(string) error) {
	opened = make(chan string, 1)
	return opened, func(raw string) error {
		opened <- raw
		u, err := url.Parse(raw)
		if err != nil {
			return err
		}
		q := u.Query()
		cb := url.Values{"state": {q.Get("state")}}
		if errCode != "" {
			cb.Set("error", errCode)
		} else {
			h := auth.Handoff{V: 1, RefreshToken: "rt-secret", Region: "eu", Pool: "social",
				ClientID: "client-1", Email: "alice@example.com", OrgID: "org-1"}
			if mutate != nil {
				mutate(&h)
			}
			s, err := auth.Seal(q.Get("key"), q.Get("state"), h)
			if err != nil {
				return err
			}
			cb.Set("epk", s.EPK)
			cb.Set("iv", s.IV)
			cb.Set("ct", s.CT)
		}
		go func() {
			resp, err := http.Get(q.Get("redirect_uri") + "?" + cb.Encode()) // #nosec G107 -- test listener
			if err == nil {
				_ = resp.Body.Close()
			}
		}()
		return nil
	}
}

// jsonLines decodes each stdout line as a JSON object.
func jsonLines(t *testing.T, s string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(s), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("stdout line %q is not JSON: %v", line, err)
		}
		out = append(out, m)
	}
	return out
}

func storedSession(t *testing.T, profile string) *secrets.Session {
	t.Helper()
	raw, _, err := secrets.Get(profile)
	if err != nil {
		t.Fatalf("no stored credential: %v", err)
	}
	s, err := secrets.ParseSession(raw)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func storeSession(t *testing.T, s secrets.Session) {
	t.Helper()
	enc, err := secrets.EncodeSession(s)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := secrets.Store("default", enc); err != nil {
		t.Fatal(err)
	}
}

func TestBrowserLoginJSON(t *testing.T) {
	browserLoginEnv(t)
	opened, open := webApp("", nil)
	stubVar(t, &browserOpen, open)

	stdout, _, err := runCLI(t, "auth", "login", "--browser", "--region", "eu", "--profile", "p", "-o", "json")
	if err != nil {
		t.Fatal(err)
	}
	lines := jsonLines(t, stdout)
	if len(lines) != 2 {
		t.Fatalf("want 2 JSON lines, got %q", stdout)
	}
	u, _ := url.Parse(lines[0]["url"].(string))
	if lines[0]["status"] != "awaiting_browser" || u.Host != "app.eu.bronto.io" || u.Path != "/cli/authorize" ||
		u.Query().Get("mode") != "" {
		t.Fatalf("first line %v", lines[0])
	}
	if got := <-opened; got != lines[0]["url"] {
		t.Fatalf("opened %q, printed %q", got, lines[0]["url"])
	}
	want := map[string]any{"status": "logged_in", "profile": "p", "email": "alice@example.com", "org_id": "org-1", "region": "eu"}
	for k, v := range want {
		if lines[1][k] != v {
			t.Fatalf("result %v, want %v", lines[1], want)
		}
	}
	s := storedSession(t, "p")
	if s.RefreshToken != "rt-secret" || s.ClientID != "client-1" || s.Pool != "social" || s.IDToken == "" ||
		s.ExpiresAt.Before(time.Now()) {
		t.Fatalf("stored %+v", s)
	}
	if strings.Contains(stdout, "rt-secret") || strings.Contains(stdout, s.IDToken) {
		t.Fatal("token printed on stdout")
	}
}

func TestBrowserLoginHumanOutput(t *testing.T) {
	browserLoginEnv(t)
	_, open := webApp("", nil)
	stubVar(t, &browserOpen, open)
	stubVar(t, &stdoutIsTTY, func() bool { return true })

	stdout, stderr, err := runCLI(t, "login", "--browser", "--region", "eu")
	if err != nil {
		t.Fatal(err)
	}
	if stdout != "" {
		t.Fatalf("stdout = %q", stdout)
	}
	if !strings.Contains(stderr, "https://app.eu.bronto.io/cli/authorize?") ||
		!strings.Contains(stderr, "Signed in as alice@example.com (org org-1, region eu)") {
		t.Fatalf("stderr = %q", stderr)
	}
}

func TestBrowserLoginSignupURL(t *testing.T) {
	browserLoginEnv(t)
	opened, open := webApp("", nil)
	stubVar(t, &browserOpen, open)
	if _, _, err := runCLI(t, "auth", "login", "--signup", "--region", "eu", "-o", "json"); err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(<-opened)
	if u.Query().Get("mode") != "signup" || u.Path != "/cli/authorize" {
		t.Fatalf("signup URL %s", u)
	}
}

func TestBrowserLoginAlreadyLoggedIn(t *testing.T) {
	r := browserLoginEnv(t)
	storeSession(t, secrets.Session{Region: "eu", Pool: "social", ClientID: "client-1",
		RefreshToken: "rt-secret", IDToken: "still-valid", ExpiresAt: time.Now().Add(time.Hour), Email: "alice@example.com", OrgID: "org-1"})

	stdout, _, err := runCLI(t, "auth", "login", "--browser", "-o", "json")
	if err != nil {
		t.Fatal(err)
	}
	if l := jsonLines(t, stdout); len(l) != 1 || l[0]["status"] != "already_logged_in" || l[0]["email"] != "alice@example.com" {
		t.Fatalf("stdout %q", stdout)
	}
	if r.calls != 0 {
		t.Fatalf("refreshed a valid session %d times", r.calls)
	}
}

func TestBrowserLoginForceAndUnrefreshableSessionSignInAgain(t *testing.T) {
	for _, tc := range []struct {
		name      string
		force     bool
		expiresAt time.Duration
	}{
		{"force", true, time.Hour},
		{"revoked session", false, -time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := browserLoginEnv(t)
			storeSession(t, secrets.Session{Region: "eu", Pool: "social", ClientID: "client-1",
				RefreshToken: "rt-secret", IDToken: "old", ExpiresAt: time.Now().Add(tc.expiresAt)})
			if !tc.force {
				// The stored session's refresh is rejected; the hand-off's works.
				first := true
				r.tok = func() (*auth.Tokens, error) {
					if first {
						first = false
						return nil, clierr.New("auth_expired", "revoked")
					}
					exp := time.Now().Add(time.Hour)
					return &auth.Tokens{IDToken: fakeIDToken(t, "alice@example.com", "org-1", exp), ExpiresAt: exp}, nil
				}
			}
			_, open := webApp("", nil)
			stubVar(t, &browserOpen, open)
			args := []string{"auth", "login", "--browser", "--region", "eu", "-o", "json"}
			if tc.force {
				args = append(args, "--force")
			}
			stdout, _, err := runCLI(t, args...)
			if err != nil {
				t.Fatal(err)
			}
			if l := jsonLines(t, stdout); l[len(l)-1]["status"] != "logged_in" {
				t.Fatalf("stdout %q", stdout)
			}
			if s := storedSession(t, "default"); s.IDToken == "old" {
				t.Fatal("session not replaced")
			}
		})
	}
}

func TestBrowserLoginFailuresStoreNothing(t *testing.T) {
	cases := []struct {
		name     string
		args     []string
		errCode  string // the web app's error parameter
		mutate   func(*auth.Handoff)
		refresh  error
		wantCode string
		wantExit int
	}{
		{name: "denied", errCode: "access_denied", wantCode: "auth_login_denied", wantExit: 3},
		{name: "cli login disabled", errCode: "cli_login_disabled", wantCode: "auth_login_failed", wantExit: 3},
		{name: "wrong region", mutate: func(h *auth.Handoff) { h.Region = "us" }, wantCode: "auth_login_failed", wantExit: 3},
		{name: "refresh rejected", refresh: clierr.New("auth_expired", "revoked"), wantCode: "auth_expired", wantExit: 3},
		{name: "timeout", args: []string{"--no-browser", "--wait", "50ms"}, wantCode: "timeout", wantExit: 5},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := browserLoginEnv(t)
			if tc.refresh != nil {
				r.tok = func() (*auth.Tokens, error) { return nil, tc.refresh }
			}
			if tc.args == nil {
				_, open := webApp(tc.errCode, tc.mutate)
				stubVar(t, &browserOpen, open)
			}
			args := append([]string{"auth", "login", "--browser", "--region", "eu", "-o", "json"}, tc.args...)
			_, _, err := runCLI(t, args...)
			var ce *clierr.Error
			if !errors.As(err, &ce) || ce.Code != tc.wantCode || clierr.ExitCode(err) != tc.wantExit {
				t.Fatalf("want %s (exit %d), got %v", tc.wantCode, tc.wantExit, err)
			}
			if _, _, err := secrets.Get("default"); !errors.Is(err, secrets.ErrNotFound) {
				t.Fatalf("a credential was stored: %v", err)
			}
		})
	}
}

func TestBrowserLoginInterruptReturnsContextError(t *testing.T) {
	browserLoginEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	stubVar(t, &browserOpen, func(string) error { cancel(); return nil })
	root := NewRootCmd()
	root.SetOut(&bytes.Buffer{})
	root.SetErr(&bytes.Buffer{})
	root.SetArgs([]string{"auth", "login", "--browser", "--region", "eu", "-o", "json"})
	if err := root.ExecuteContext(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
	if _, _, err := secrets.Get("default"); !errors.Is(err, secrets.ErrNotFound) {
		t.Fatalf("a credential was stored: %v", err)
	}
}

func TestBrowserLoginNeedsRegionWhenHeadless(t *testing.T) {
	browserLoginEnv(t)
	stubVar(t, &stdinIsTTY, func() bool { return false })
	_, _, err := runCLI(t, "auth", "login", "--browser", "-o", "json")
	var ce *clierr.Error
	if !errors.As(err, &ce) || ce.Code != "usage_region_required" {
		t.Fatalf("got %v", err)
	}
}

func TestBrowserLoginRejectsKeyStdin(t *testing.T) {
	browserLoginEnv(t)
	_, _, err := runCLI(t, "auth", "login", "--browser", "--key-stdin", "--region", "eu")
	if clierr.ExitCode(err) != 2 {
		t.Fatalf("want usage error, got %v", err)
	}
}

// A stored session authenticates other commands with its ID token, and
// is refreshed first when near expiry.
func TestStoredSessionSendsBearerAndRefreshes(t *testing.T) {
	r := browserLoginEnv(t)
	var gotAuth, gotKey string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		gotAuth, gotKey = req.Header.Get("Authorization"), req.Header.Get("X-BRONTO-API-KEY")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	storeSession(t, secrets.Session{Region: "eu", Pool: "social", ClientID: "client-1",
		RefreshToken: "rt-secret", IDToken: "about-to-expire", ExpiresAt: time.Now().Add(time.Minute)})

	if _, _, err := runCLI(t, "ping", "--base-url", srv.URL); err != nil {
		t.Fatal(err)
	}
	s := storedSession(t, "default")
	if r.calls != 1 || s.IDToken == "about-to-expire" || s.Email != "alice@example.com" {
		t.Fatalf("calls %d, stored %+v", r.calls, s)
	}
	if gotAuth != "Bearer "+s.IDToken || gotKey != "" {
		t.Fatalf("Authorization %q, X-BRONTO-API-KEY %q", gotAuth, gotKey)
	}
}

func TestExpiredSessionFailsCommandsWithAuthExpired(t *testing.T) {
	r := browserLoginEnv(t)
	r.tok = func() (*auth.Tokens, error) {
		return nil, clierr.New("auth_expired", "revoked").WithHint("Run 'bronto auth login' to sign in again.")
	}
	storeSession(t, secrets.Session{Region: "eu", Pool: "social", ClientID: "client-1",
		RefreshToken: "rt-secret", IDToken: "expired", ExpiresAt: time.Now().Add(-time.Minute)})
	_, _, err := runCLI(t, "ping", "--base-url", "http://127.0.0.1:1")
	var ce *clierr.Error
	if !errors.As(err, &ce) || ce.Code != "auth_expired" || clierr.ExitCode(err) != 3 {
		t.Fatalf("got %v", err)
	}
}

// app_url points the sign-in at another deployment of the web app, such
// as staging, while the region still picks the Cognito endpoint.
func TestBrowserLoginUsesAppURL(t *testing.T) {
	browserLoginEnv(t)
	t.Setenv("BRONTO_APP_URL", "http://localhost:3000/")
	opened, open := webApp("", nil)
	stubVar(t, &browserOpen, open)
	if _, _, err := runCLI(t, "auth", "login", "--browser", "--region", "eu", "-o", "json"); err != nil {
		t.Fatal(err)
	}
	if got := <-opened; !strings.HasPrefix(got, "http://localhost:3000/cli/authorize?") {
		t.Fatalf("opened %s", got)
	}
}

func TestAuthTokenExplainsBrowserSession(t *testing.T) {
	browserLoginEnv(t)
	storeSession(t, secrets.Session{Region: "eu", Pool: "social", ClientID: "client-1",
		RefreshToken: "rt-secret", IDToken: "still-valid", ExpiresAt: time.Now().Add(time.Hour), Email: "alice@example.com", OrgID: "org-1"})

	stdout, _, err := runCLI(t, "auth", "token")
	if err == nil || clierr.ExitCode(err) != 3 || !strings.Contains(err.Error(), "signed in through the browser") {
		t.Fatalf("want exit 3 naming the browser session, got %v", err)
	}
	if strings.Contains(stdout, "still-valid") || strings.Contains(stdout, "rt-secret") {
		t.Fatalf("auth token printed session tokens: %q", stdout)
	}
}
