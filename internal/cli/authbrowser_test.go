package cli

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zalando/go-keyring"

	"github.com/bronto-community/bronto-cli/internal/api"
	"github.com/bronto-community/bronto-cli/internal/auth"
	"github.com/bronto-community/bronto-cli/internal/clierr"
	"github.com/bronto-community/bronto-cli/internal/secrets"
)

// fakeIDToken builds an unsigned JWT with the claims the CLI reads; the user
// is always sub-alice, whatever the email.
func fakeIDToken(t *testing.T, email, org string, exp time.Time) string {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"email": email, "custom:org_id": org, "exp": exp.Unix(), "sub": "sub-alice"})
	return "eyJhbGciOiJub25lIn0." + base64.RawURLEncoding.EncodeToString(b) + ".sig"
}

// subToken is an unsigned JWT for the given Cognito user id; label makes
// tokens of one user distinguishable.
func subToken(sub, label string) string {
	b, _ := json.Marshal(map[string]any{"sub": sub, "jti": label})
	return "eyJhbGciOiJub25lIn0." + base64.RawURLEncoding.EncodeToString(b) + ".sig"
}

// aliceTok is a stand-in ID token for the stub refresher's user.
func aliceTok(label string) string { return subToken("sub-alice", label) }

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

// --email pre-fills the web page; it isn't an email the sign-in has to use.
func TestBrowserLoginEmailIsALoginHint(t *testing.T) {
	browserLoginEnv(t)
	opened, open := webApp("", nil)
	stubVar(t, &browserOpen, open)
	if _, _, err := runCLI(t, "auth", "login", "--signup", "--region", "eu", "--email", "ada+cli@example.com", "-o", "json"); err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(<-opened)
	if u.Query().Get("login_hint") != "ada+cli@example.com" || u.Query().Get("mode") != "signup" {
		t.Fatalf("signup URL %s", u)
	}
	// Attributed to the CLI by default, so the web app tags the sign-up.
	if u.Query().Get("utm_source") != "bronto-cli" || u.Query().Get("utm_medium") != "cli" || u.Query().Has("utm_campaign") {
		t.Fatalf("UTMs in %s", u)
	}
	_, _, err := runCLI(t, "auth", "login", "--browser", "--region", "eu", "--email", "not-an-email")
	_ = wantCLIErr(t, err, "usage_invalid_flag", 2)
}

// The --utm-* flags replace the defaults, so an agent can pass on the
// campaign of the page it was sent to.
func TestBrowserLoginUTMFlags(t *testing.T) {
	browserLoginEnv(t)
	opened, open := webApp("", nil)
	stubVar(t, &browserOpen, open)
	if _, _, err := runCLI(t, "auth", "login", "--signup", "--region", "eu", "-o", "json",
		"--utm-source", "agent-setup-page", "--utm-medium", "agent", "--utm-content", "claude-code"); err != nil {
		t.Fatal(err)
	}
	q := func() url.Values { u, _ := url.Parse(<-opened); return u.Query() }()
	if q.Get("utm_source") != "agent-setup-page" || q.Get("utm_medium") != "agent" || q.Get("utm_content") != "claude-code" {
		t.Fatalf("UTMs %v", q)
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

func TestBrowserLoginConfiguredRegionOverridesTheSessionShortcut(t *testing.T) {
	for _, tc := range []struct {
		name, envRegion, wantStatus string
	}{
		{"region from the environment differs", "us", "logged_in"},
		{"region from the environment matches", "eu", "already_logged_in"},
		{"only the built-in default", "", "already_logged_in"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			browserLoginEnv(t)
			t.Setenv("BRONTO_REGION", tc.envRegion)
			storeSession(t, secrets.Session{Region: "eu", Pool: "social", ClientID: "client-1",
				RefreshToken: "rt-secret", IDToken: "still-valid", ExpiresAt: time.Now().Add(time.Hour),
				Email: "alice@example.com", OrgID: "org-1"})
			opened, open := webApp("", func(h *auth.Handoff) { h.Region = "us" })
			stubVar(t, &browserOpen, open)
			stdout, _, err := runCLI(t, "auth", "login", "--browser", "-o", "json")
			if err != nil {
				t.Fatal(err)
			}
			if l := jsonLines(t, stdout); l[len(l)-1]["status"] != tc.wantStatus {
				t.Fatalf("stdout %q, want status %s", stdout, tc.wantStatus)
			}
			if tc.wantStatus == "logged_in" {
				<-opened
				if s := storedSession(t, "default"); s.Region != "us" {
					t.Errorf("stored session region %q, want us", s.Region)
				}
			}
		})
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
				RefreshToken: "rt-secret", IDToken: aliceTok("old"), ExpiresAt: time.Now().Add(tc.expiresAt)})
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
			if s := storedSession(t, "default"); s.IDToken == aliceTok("old") {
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

// freePort returns a port nothing listens on right now.
func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	return ln.Addr().(*net.TCPAddr).Port
}

func TestBrowserLoginPortBindsThatPort(t *testing.T) {
	browserLoginEnv(t)
	port := freePort(t)
	opened, open := webApp("", nil)
	stubVar(t, &browserOpen, open)
	if _, _, err := runCLI(t, "auth", "login", "--browser", "--port", fmt.Sprint(port), "--region", "eu", "-o", "json"); err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(<-opened)
	if got, want := u.Query().Get("redirect_uri"), fmt.Sprintf("http://127.0.0.1:%d/callback", port); got != want {
		t.Fatalf("redirect_uri %q, want %q", got, want)
	}
}

// --port implies --browser, like --no-browser and --signup do.
func TestBrowserLoginPortImpliesBrowser(t *testing.T) {
	browserLoginEnv(t)
	port := freePort(t)
	opened, open := webApp("", nil)
	stubVar(t, &browserOpen, open)
	if _, _, err := runCLI(t, "login", "--port", fmt.Sprint(port), "--region", "eu", "-o", "json"); err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(<-opened)
	if !strings.Contains(u.Query().Get("redirect_uri"), fmt.Sprintf(":%d/", port)) {
		t.Fatalf("redirect_uri %q", u.Query().Get("redirect_uri"))
	}
}

func TestBrowserLoginPortOutOfRange(t *testing.T) {
	browserLoginEnv(t)
	for _, p := range []string{"-1", "0", "1", "80", "1023", "65536", "99999"} {
		_, _, err := runCLI(t, "auth", "login", "--browser", "--port", p, "--region", "eu", "--wait", "1s")
		ce := wantCLIErr(t, err, "usage_invalid_flags", 2)
		if !strings.Contains(ce.Message, p) {
			t.Fatalf("message %q", ce.Message)
		}
	}
}

func TestBrowserLoginPortInUse(t *testing.T) {
	browserLoginEnv(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	port := ln.Addr().(*net.TCPAddr).Port
	_, _, err = runCLI(t, "auth", "login", "--browser", "--port", fmt.Sprint(port), "--region", "eu", "--wait", "1s")
	ce := wantCLIErr(t, err, "auth_listener_failed", 3)
	if !strings.Contains(ce.Hint, "is in use") {
		t.Fatalf("hint %q", ce.Hint)
	}
}

// Without --port, --no-browser prints the forward for the random port and
// suggests --port.
func TestBrowserLoginNoBrowserRandomPortHint(t *testing.T) {
	browserLoginEnv(t)
	_, stderr, err := runCLI(t, "auth", "login", "--no-browser", "--region", "eu", "--wait", "300ms")
	_ = wantCLIErr(t, err, "timeout", 5)
	if !strings.Contains(stderr, "ssh -N -o ExitOnForwardFailure=yes -L ") || !strings.Contains(stderr, "Pass --port") {
		t.Fatalf("stderr = %q", stderr)
	}
}

// The ssh forward is for --no-browser only.
func TestBrowserLoginNoSSHHintWithoutNoBrowser(t *testing.T) {
	browserLoginEnv(t)
	opened, open := webApp("", nil)
	stubVar(t, &browserOpen, open)
	_, stderr, err := runCLI(t, "auth", "login", "--browser", "--region", "eu")
	if err != nil {
		t.Fatal(err)
	}
	<-opened
	if strings.Contains(stderr, "ssh ") {
		t.Fatalf("stderr = %q", stderr)
	}
}

// --port 0 is a set flag: out of range, never the API-key prompt or a
// silent random port, with or without --browser or --key-stdin.
func TestBrowserLoginPortZeroIsRejected(t *testing.T) {
	browserLoginEnv(t)
	for _, args := range [][]string{
		{"auth", "login", "--port", "0", "--region", "eu"},
		{"auth", "login", "--port", "0", "--key-stdin", "--region", "eu"},
		{"auth", "login", "--browser", "--port", "0", "--region", "eu"},
	} {
		_, _, err := runCLI(t, args...)
		ce := wantCLIErr(t, err, "usage_invalid_flags", 2)
		if args[3] == "0" && args[4] != "--key-stdin" && !strings.Contains(ce.Message, "--port 0") && !strings.Contains(ce.Message, "--key-stdin") {
			t.Fatalf("%v: message %q", args, ce.Message)
		}
	}
}

func TestBrowserLoginNoBrowserPrintsSSHForward(t *testing.T) {
	browserLoginEnv(t) // fails the test if a browser is opened
	port := freePort(t)
	_, stderr, err := runCLI(t, "auth", "login", "--no-browser", "--port", fmt.Sprint(port), "--region", "eu", "--wait", "300ms")
	_ = wantCLIErr(t, err, "timeout", 5)
	want := fmt.Sprintf("ssh -N -o ExitOnForwardFailure=yes -L %d:127.0.0.1:%d <user>@<this-host>", port, port)
	if !strings.Contains(stderr, want) {
		t.Fatalf("stderr = %q, want %q", stderr, want)
	}
	if strings.Contains(stderr, "Pass --port") {
		t.Fatalf("stderr suggests --port although it was passed: %q", stderr)
	}
	// --quiet silences the hint but still prints the URL.
	// (Without a TTY the URL goes out as a JSON line on stdout.)
	stdout, stderr, err := runCLI(t, "auth", "login", "--no-browser", "--port", fmt.Sprint(port), "--region", "eu", "--wait", "300ms", "--quiet")
	_ = wantCLIErr(t, err, "timeout", 5)
	if strings.Contains(stderr, want) || !strings.Contains(stdout, "/cli/authorize?") {
		t.Fatalf("quiet stdout = %q, stderr = %q", stdout, stderr)
	}
}

func TestBrowserLoginRejectsKeyStdin(t *testing.T) {
	browserLoginEnv(t)
	_, _, err := runCLI(t, "auth", "login", "--browser", "--key-stdin", "--region", "eu")
	if clierr.ExitCode(err) != 2 {
		t.Fatalf("want usage error, got %v", err)
	}
}

// auth status checks a browser session against the API, like an API key,
// and names the signed-in user instead of printing a token.
func TestAuthStatusWithBrowserSession(t *testing.T) {
	browserLoginEnv(t)
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		gotAuth = req.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	storeSession(t, secrets.Session{Region: "eu", Pool: "social", ClientID: "client-1",
		RefreshToken: "rt-secret", IDToken: "id-token-secret", ExpiresAt: time.Now().Add(time.Hour),
		Email: "alice@example.com", OrgID: "org-1"})

	stdout, _, err := runCLI(t, "auth", "status", "--base-url", srv.URL, "-o", "json")
	if err != nil {
		t.Fatalf("auth status: %v (stdout %q)", err, stdout)
	}
	if gotAuth != "Bearer id-token-secret" {
		t.Errorf("live check sent Authorization %q", gotAuth)
	}
	if strings.Contains(stdout, "id-token-secret") || strings.Contains(stdout, "rt-secret") {
		t.Fatalf("status printed a token: %s", stdout)
	}
	var rows []map[string]any
	if err := json.Unmarshal([]byte(stdout), &rows); err != nil || len(rows) != 1 {
		t.Fatalf("stdout %q: %v", stdout, err)
	}
	if r := rows[0]; r["status"] != "ok" || r["key_source"] != "session" || r["key"] != "alice@example.com" {
		t.Errorf("row = %v", r)
	}

	// A session the API rejects is reported like a rejected key: exit 3.
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(401) })
	if _, _, err := runCLI(t, "auth", "status", "--base-url", srv.URL, "-o", "json"); clierr.ExitCode(err) != 3 {
		t.Errorf("rejected session: err = %v, want exit 3", err)
	}
}

// search --local makes no API request, so it neither refreshes the
// session nor fails when the session can't be refreshed.
func TestLocalSearchIgnoresTheSession(t *testing.T) {
	r := browserLoginEnv(t)
	r.tok = func() (*auth.Tokens, error) { return nil, clierr.New("auth_expired", "revoked") }
	storeSession(t, secrets.Session{Region: "eu", Pool: "social", ClientID: "client-1",
		RefreshToken: "rt-secret", IDToken: aliceTok("expired"), ExpiresAt: time.Now().Add(-time.Hour)})
	file := filepath.Join(t.TempDir(), "events.jsonl")
	if err := os.WriteFile(file, []byte(`{"status":502}`+"\n"+`{"status":200}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stdout, _, err := runCLI(t, "search", "--local", file, "status >= 500", "-o", "jsonl")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(stdout, "\n") != 1 || !strings.Contains(stdout, "502") {
		t.Fatalf("stdout %q", stdout)
	}
	if r.calls != 0 {
		t.Fatalf("refreshed the session %d times for an offline search", r.calls)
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
		RefreshToken: "rt-secret", IDToken: aliceTok("about-to-expire"), ExpiresAt: time.Now().Add(time.Minute)})

	if _, _, err := runCLI(t, "ping", "--base-url", srv.URL); err != nil {
		t.Fatal(err)
	}
	s := storedSession(t, "default")
	if r.calls != 1 || s.IDToken == aliceTok("about-to-expire") || s.Email != "alice@example.com" {
		t.Fatalf("calls %d, stored %+v", r.calls, s)
	}
	if gotAuth != "Bearer "+s.IDToken || gotKey != "" {
		t.Fatalf("Authorization %q, X-BRONTO-API-KEY %q", gotAuth, gotKey)
	}
}

func TestExpiredSessionFailsCommandsWithAuthExpired(t *testing.T) {
	r := browserLoginEnv(t)
	r.tok = func() (*auth.Tokens, error) {
		return nil, clierr.New("auth_expired", "revoked").WithHint("Run 'bronto auth login --browser' to sign in again.")
	}
	storeSession(t, secrets.Session{Region: "eu", Pool: "social", ClientID: "client-1",
		RefreshToken: "rt-secret", IDToken: aliceTok("expired"), ExpiresAt: time.Now().Add(-time.Minute)})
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

// A session's ID token lasts an hour. A long-running command (tail,
// exports --wait) must refresh it as it goes instead of sending an expired
// token: the transport asks sessionTokens for the token on every request.
func TestSessionTokenRefreshesDuringALongRun(t *testing.T) {
	r := browserLoginEnv(t)
	now := time.Now()
	stubVar(t, &timeNow, func() time.Time { return now })
	r.tok = func() (*auth.Tokens, error) {
		exp := now.Add(time.Hour)
		return &auth.Tokens{IDToken: fakeIDToken(t, "alice@example.com", "org-1", exp), ExpiresAt: exp}, nil
	}
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		seen = append(seen, req.Header.Get("Authorization"))
		mu.Unlock()
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	storeSession(t, secrets.Session{Region: "eu", Pool: "social", ClientID: "client-1",
		RefreshToken: "rt-secret", IDToken: aliceTok("first"), ExpiresAt: now.Add(time.Hour)})

	root := NewRootCmd()
	cmd, _, err := root.Find([]string{"ping"})
	if err != nil {
		t.Fatal(err)
	}
	app, err := NewApp(cmd)
	if err != nil {
		t.Fatal(err)
	}
	get := func() {
		t.Helper()
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/logs", nil)
		if _, err := api.Do(app.HTTPClient, req); err != nil {
			t.Fatal(err)
		}
	}
	get()
	if r.calls != 0 || seen[0] != "Bearer "+aliceTok("first") {
		t.Fatalf("calls %d, sent %q", r.calls, seen[0])
	}

	// 58 minutes on, the token is within the refresh margin: requests made
	// concurrently share one refresh.
	now = now.Add(58 * time.Minute)
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() { defer wg.Done(); get() }()
	}
	wg.Wait()
	if r.calls != 1 {
		t.Fatalf("refreshed %d times, want once", r.calls)
	}
	stored := storedSession(t, "default")
	for _, a := range seen[1:] {
		if a != "Bearer "+stored.IDToken || stored.IDToken == aliceTok("first") {
			t.Fatalf("sent %q, stored token %q", a, stored.IDToken)
		}
	}
}

// Another bronto process refreshed the profile's session: use its stored
// token instead of refreshing again (Cognito may have rotated the refresh
// token this process holds).
func TestSessionTokenAdoptsAFresherStoredSession(t *testing.T) {
	r := browserLoginEnv(t)
	now := time.Now()
	stubVar(t, &timeNow, func() time.Time { return now })
	storeSession(t, secrets.Session{Region: "eu", Pool: "social", ClientID: "client-1",
		RefreshToken: "rt-new", IDToken: aliceTok("from-other-process"), ExpiresAt: now.Add(time.Hour)})
	src := &sessionTokens{profile: "default", s: &secrets.Session{Region: "eu", Pool: "social", ClientID: "client-1",
		RefreshToken: "rt-old", IDToken: aliceTok("stale"), ExpiresAt: now.Add(time.Minute)}}
	tok, err := src.Token(context.Background())
	if err != nil || tok != aliceTok("from-other-process") || r.calls != 0 {
		t.Fatalf("token %q, err %v, refreshes %d", tok, err, r.calls)
	}
}

// A refresh that fails mid-run fails the request with the refresh's typed
// error (auth_expired, exit 3), not a network error.
func TestSessionTokenRefreshFailureIsTyped(t *testing.T) {
	r := browserLoginEnv(t)
	r.tok = func() (*auth.Tokens, error) {
		return nil, clierr.New("auth_expired", "the session has expired or was revoked")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{}`)) }))
	defer srv.Close()
	client := api.NewHTTPClient("", "test")
	client.Transport.(*api.Transport).BearerSource = &sessionTokens{profile: "default",
		s: &secrets.Session{Region: "eu", ClientID: "client-1", RefreshToken: "rt-secret", IDToken: "x", ExpiresAt: time.Now()}}
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
	_, err := api.Do(client, req)
	var ce *clierr.Error
	if !errors.As(err, &ce) || ce.Code != "auth_expired" || clierr.ExitCode(err) != 3 {
		t.Fatalf("err = %#v", err)
	}
}

// --- revoke on logout, offline commands, retry and concurrent-change guards ---

type refresherFunc func(clientID, rt string) (*auth.Tokens, error)

func (f refresherFunc) Refresh(_ context.Context, clientID, rt string) (*auth.Tokens, error) {
	return f(clientID, rt)
}

type stubRevoker struct {
	calls             int
	clientID, refresh string
	err               error
}

func (r *stubRevoker) Revoke(_ context.Context, clientID, rt string) error {
	r.calls++
	r.clientID, r.refresh = clientID, rt
	return r.err
}

func stubRevokerVar(t *testing.T, r *stubRevoker) {
	t.Helper()
	stubVar(t, &newRevoker, func(auth.Endpoints) interface {
		Revoke(ctx context.Context, clientID, refreshToken string) error
	} {
		return r
	})
}

func expiredSession() secrets.Session {
	return secrets.Session{Region: "eu", Pool: "social", ClientID: "client-1", OrgID: "org-1",
		RefreshToken: "rt-secret", IDToken: aliceTok("expired"), ExpiresAt: time.Now().Add(-time.Hour)}
}

func requireAuthExpired(t *testing.T, err error, msgPart string) {
	t.Helper()
	var ce *clierr.Error
	if !errors.As(err, &ce) || ce.Code != "auth_expired" || !strings.Contains(ce.Message, msgPart) {
		t.Fatalf("err = %v, want auth_expired containing %q", err, msgPart)
	}
}

func requireNothingStored(t *testing.T) {
	t.Helper()
	if _, _, err := secrets.Get("default"); !errors.Is(err, secrets.ErrNotFound) {
		t.Fatalf("store holds a credential, err %v", err)
	}
}

func TestLogoutRevokesTheSessionWithoutRefreshing(t *testing.T) {
	r := browserLoginEnv(t)
	rev := &stubRevoker{}
	stubRevokerVar(t, rev)
	storeSession(t, expiredSession())
	_, _, err := runCLI(t, "auth", "logout")
	if err != nil {
		t.Fatal(err)
	}
	if rev.calls != 1 || rev.clientID != "client-1" || rev.refresh != "rt-secret" {
		t.Fatalf("revoker %+v", rev)
	}
	if r.calls != 0 {
		t.Fatalf("logout refreshed the session %d times", r.calls)
	}
	requireNothingStored(t)
}

func TestLogoutStillDeletesWhenRevokeFails(t *testing.T) {
	browserLoginEnv(t)
	rev := &stubRevoker{err: errors.New("offline")}
	stubRevokerVar(t, rev)
	storeSession(t, expiredSession())
	stdout, stderr, err := runCLI(t, "auth", "logout")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stderr, "could not revoke") || strings.Contains(stdout+stderr, "rt-secret") {
		t.Fatalf("stderr %q", stderr)
	}
	requireNothingStored(t)
}

func TestLogoutOfAnAPIKeyDoesNotRevoke(t *testing.T) {
	browserLoginEnv(t)
	rev := &stubRevoker{}
	stubRevokerVar(t, rev)
	if _, err := secrets.Store("default", "an-api-key"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runCLI(t, "auth", "logout"); err != nil {
		t.Fatal(err)
	}
	if rev.calls != 0 {
		t.Fatal("revoked an API key login")
	}
	requireNothingStored(t)
}

// Commands that make no API request must not refresh the session.
func TestLocalOnlyCommandsDoNotRefreshTheSession(t *testing.T) {
	r := browserLoginEnv(t)
	r.tok = func() (*auth.Tokens, error) { return nil, clierr.New("auth_expired", "revoked") }
	storeSession(t, expiredSession())
	for _, args := range [][]string{{"query", "check", "status >= 500"}, {"config", "list"}} {
		if _, _, err := runCLI(t, args...); err != nil {
			t.Errorf("%v: %v", args, err)
		}
	}
	if r.calls != 0 {
		t.Fatalf("refreshed %d times", r.calls)
	}
}

func TestLoadSessionRetriesWithAReplacedStoredSession(t *testing.T) {
	browserLoginEnv(t)
	calls := 0
	stubVar(t, &newRefresher, func(auth.Endpoints) auth.Refresher {
		return refresherFunc(func(_, rt string) (*auth.Tokens, error) {
			calls++
			if rt != "rt-new" {
				return nil, clierr.New("auth_expired", "rotated")
			}
			exp := time.Now().Add(time.Hour)
			return &auth.Tokens{IDToken: aliceTok("fresh"), ExpiresAt: exp}, nil
		})
	})
	old := expiredSession()
	oldEnc, _ := secrets.EncodeSession(old)
	cur := old
	cur.RefreshToken = "rt-new"
	storeSession(t, cur)
	s, err := loadSession(context.Background(), "default", oldEnc, io.Discard)
	if err != nil || s.IDToken != aliceTok("fresh") || calls != 1 { // the newer stored refresh token is used up front
		t.Fatalf("session %v, err %v, calls %d", s, err, calls)
	}
	if got := storedSession(t, "default"); got.IDToken != aliceTok("fresh") {
		t.Fatalf("stored %+v", got)
	}
}

func TestLoadSessionDoesNotRetryAnUnchangedStore(t *testing.T) {
	r := browserLoginEnv(t)
	r.tok = func() (*auth.Tokens, error) { return nil, clierr.New("auth_expired", "revoked") }
	stubVar(t, &newRefresher, func(auth.Endpoints) auth.Refresher {
		return refresherFunc(func(c, rt string) (*auth.Tokens, error) { return r.Refresh(context.Background(), c, rt) })
	})
	s := expiredSession()
	enc, _ := secrets.EncodeSession(s)
	storeSession(t, s)
	_, err := loadSession(context.Background(), "default", enc, io.Discard)
	requireAuthExpired(t, err, "revoked")
	_ = err
	if r.calls != 1 {
		t.Fatalf("refreshed %d times, want 1", r.calls)
	}
}

func staleSource(s secrets.Session) *sessionTokens {
	s.ExpiresAt = time.Now().Add(time.Minute)
	s.IDToken = aliceTok("stale")
	return &sessionTokens{profile: "default", s: &s}
}

func TestTokenDoesNotAdoptAnotherLogin(t *testing.T) {
	cases := map[string]func(*secrets.Session){
		"region":    func(s *secrets.Session) { s.Region = "us" },
		"client id": func(s *secrets.Session) { s.ClientID = "client-2" },
		"org":       func(s *secrets.Session) { s.OrgID = "org-2" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			r := browserLoginEnv(t)
			other := expiredSession()
			mutate(&other)
			other.IDToken, other.ExpiresAt = "other-login", time.Now().Add(time.Hour)
			storeSession(t, other)
			_, err := staleSource(expiredSession()).Token(context.Background())
			requireAuthExpired(t, err, "credentials changed")
			if r.calls != 0 {
				t.Fatal("refreshed")
			}
			if got := storedSession(t, "default"); got.IDToken != "other-login" || got.ClientID != other.ClientID {
				t.Fatalf("store changed: %+v", got)
			}
		})
	}
}

func TestTokenStopsWhenTheCredentialIsGone(t *testing.T) {
	r := browserLoginEnv(t)
	_, err := staleSource(expiredSession()).Token(context.Background())
	requireAuthExpired(t, err, "credentials changed")
	if r.calls != 0 {
		t.Fatal("refreshed")
	}
	requireNothingStored(t)
}

func TestTokenStopsWhenTheCredentialIsNowAnAPIKey(t *testing.T) {
	r := browserLoginEnv(t)
	if _, err := secrets.Store("default", "an-api-key"); err != nil {
		t.Fatal(err)
	}
	_, err := staleSource(expiredSession()).Token(context.Background())
	requireAuthExpired(t, err, "credentials changed")
	if got, _, _ := secrets.Get("default"); got != "an-api-key" || r.calls != 0 {
		t.Fatalf("stored %q, refreshes %d", got, r.calls)
	}
}

func TestTokenAdoptsAFresherSessionOfTheSameLogin(t *testing.T) {
	r := browserLoginEnv(t)
	fresh := expiredSession()
	fresh.RefreshToken, fresh.IDToken, fresh.ExpiresAt = "rt-new", aliceTok("from-other-process"), time.Now().Add(time.Hour)
	storeSession(t, fresh)
	tok, err := staleSource(expiredSession()).Token(context.Background())
	if err != nil || tok != aliceTok("from-other-process") || r.calls != 0 {
		t.Fatalf("token %q, err %v, refreshes %d", tok, err, r.calls)
	}
}

// The profile switches to another login while the refresh call is in
// flight: the refreshed session must not overwrite it.
func TestTokenDoesNotStoreOverAChangeDuringRefresh(t *testing.T) {
	browserLoginEnv(t)
	other := expiredSession()
	other.ClientID, other.IDToken, other.ExpiresAt = "client-2", "other-login", time.Now().Add(time.Hour)
	stubVar(t, &newRefresher, func(auth.Endpoints) auth.Refresher {
		return refresherFunc(func(_, _ string) (*auth.Tokens, error) {
			storeSession(t, other)
			exp := time.Now().Add(time.Hour)
			return &auth.Tokens{IDToken: "mine", ExpiresAt: exp}, nil
		})
	})
	storeSession(t, expiredSession())
	tok, err := staleSource(expiredSession()).Token(context.Background())
	if err != nil || tok != "mine" {
		t.Fatalf("token %q, err %v", tok, err)
	}
	if got := storedSession(t, "default"); got.ClientID != "client-2" || got.IDToken != "other-login" {
		t.Fatalf("overwritten: %+v", got)
	}
}

func TestLoadSessionDoesNotStoreOverAChangeDuringRefresh(t *testing.T) {
	browserLoginEnv(t)
	stubVar(t, &newRefresher, func(auth.Endpoints) auth.Refresher {
		return refresherFunc(func(_, _ string) (*auth.Tokens, error) {
			if err := secrets.Delete("default"); err != nil { // auth logout
				t.Error(err)
			}
			if _, err := secrets.Store("default", "an-api-key"); err != nil {
				t.Error(err)
			}
			exp := time.Now().Add(time.Hour)
			return &auth.Tokens{IDToken: "mine", ExpiresAt: exp}, nil
		})
	})
	s := expiredSession()
	enc, _ := secrets.EncodeSession(s)
	storeSession(t, s)
	_, err := loadSession(context.Background(), "default", enc, io.Discard)
	requireAuthExpired(t, err, "credentials changed")
	if got, _, _ := secrets.Get("default"); got != "an-api-key" {
		t.Fatalf("overwritten: %q", got)
	}

	// Another login replaced it: same outcome.
	other := expiredSession()
	other.ClientID = "client-2"
	storeSession(t, other)
	stubVar(t, &newRefresher, func(auth.Endpoints) auth.Refresher {
		return refresherFunc(func(_, _ string) (*auth.Tokens, error) {
			exp := time.Now().Add(time.Hour)
			return &auth.Tokens{IDToken: "mine", ExpiresAt: exp}, nil
		})
	})
	_, err = loadSession(context.Background(), "default", enc, io.Discard)
	requireAuthExpired(t, err, "credentials changed")
	if got := storedSession(t, "default"); got.ClientID != "client-2" {
		t.Fatalf("overwritten: %+v", got)
	}
}

// Two users of one organization are different logins: a stored session with
// the same region, pool, client and org but another sub is not adopted, and
// nothing is written over it.
func TestTokenDoesNotAdoptAnotherUserOfTheSameOrg(t *testing.T) {
	r := browserLoginEnv(t)
	other := expiredSession()
	other.IDToken, other.ExpiresAt = subToken("sub-bob", "bob"), time.Now().Add(time.Hour)
	storeSession(t, other)
	_, err := staleSource(expiredSession()).Token(context.Background())
	requireAuthExpired(t, err, "credentials changed")
	if r.calls != 0 {
		t.Fatal("refreshed")
	}
	if got := storedSession(t, "default"); got.IDToken != other.IDToken {
		t.Fatalf("store changed: %+v", got)
	}
}

// A refresh may change the org claim; the Cognito user is the same, so the
// refreshed session is still ours to store.
func TestRefreshThatChangesTheOrgIsStillTheSameLogin(t *testing.T) {
	browserLoginEnv(t)
	stubVar(t, &newRefresher, func(auth.Endpoints) auth.Refresher {
		return refresherFunc(func(_, _ string) (*auth.Tokens, error) {
			exp := time.Now().Add(time.Hour)
			return &auth.Tokens{IDToken: fakeIDToken(t, "alice@new.example.com", "org-2", exp), ExpiresAt: exp}, nil
		})
	})
	s := expiredSession()
	enc, _ := secrets.EncodeSession(s)
	storeSession(t, s)
	got, err := loadSession(context.Background(), "default", enc, io.Discard)
	if err != nil || got.OrgID != "org-2" {
		t.Fatalf("session %+v, err %v", got, err)
	}
	if st := storedSession(t, "default"); st.OrgID != "org-2" {
		t.Fatalf("stored %+v", st)
	}
}

// A session whose ID token can't be read has no identity: fail closed.
func TestSameLoginFailsClosedOnAnUnreadableIDToken(t *testing.T) {
	good := expiredSession()
	for name, tok := range map[string]string{"garbage": "not-a-jwt", "empty": "", "no sub": subToken("", "x")} {
		bad := good
		bad.IDToken = tok
		if sameLogin(&good, &bad) || sameLogin(&bad, &good) || sameLogin(&bad, &bad) {
			t.Errorf("%s: treated as the same login", name)
		}
	}
	if !sameLogin(&good, &good) {
		t.Error("a session is not the same login as itself")
	}
}

// --- review fixes: status on a dead session, local commands, flag order, logout warnings ---

// failingRefresher makes any refresh attempt fail the test.
func failingRefresher(t *testing.T) *stubRefresher {
	t.Helper()
	r := browserLoginEnv(t)
	r.tok = func() (*auth.Tokens, error) {
		t.Error("session refreshed unexpectedly")
		return nil, clierr.New("auth_expired", "the session has expired or was revoked")
	}
	return r
}

func TestAuthStatusReportsAnExpiredSessionInItsRow(t *testing.T) {
	r := browserLoginEnv(t)
	r.tok = func() (*auth.Tokens, error) {
		return nil, clierr.New("auth_expired", "the session has expired or was revoked")
	}
	storeSession(t, expiredSession())
	stdout, _, err := runCLI(t, "auth", "status", "-o", "json")
	_ = wantCLIErr(t, err, "auth_status_not_ok", 3)
	var rows []map[string]any
	if err := json.Unmarshal([]byte(stdout), &rows); err != nil {
		t.Fatalf("stdout %q: %v", stdout, err)
	}
	if len(rows) != 1 || rows[0]["profile"] != "default" || rows[0]["region"] == nil ||
		!strings.Contains(fmt.Sprint(rows[0]["status"]), "expired") {
		t.Fatalf("stdout %q", stdout)
	}
}

func TestAuthStatusKeepsATransientRefreshFailure(t *testing.T) {
	r := browserLoginEnv(t)
	r.tok = func() (*auth.Tokens, error) {
		return nil, clierr.New("timeout", "could not reach Cognito to refresh the session").WithRetryable()
	}
	storeSession(t, expiredSession())
	stdout, _, err := runCLI(t, "auth", "status", "-o", "json")
	_ = wantCLIErr(t, err, "timeout", 5)
	var rows []map[string]any
	if err := json.Unmarshal([]byte(stdout), &rows); err != nil || len(rows) != 1 {
		t.Fatalf("stdout %q: %v", stdout, err)
	}
}

func TestLocalCommandsNeverTouchTheSession(t *testing.T) {
	r := failingRefresher(t)
	storeSession(t, expiredSession())
	for _, args := range [][]string{{"plugins", "list"}, {"auth", "switch", "default"}} {
		if _, _, err := runCLI(t, args...); err != nil {
			t.Errorf("%v: %v", args, err)
		}
	}
	if r.calls != 0 {
		t.Fatalf("refreshed %d times", r.calls)
	}
}

func TestFlagUsageErrorBeatsAnExpiredSession(t *testing.T) {
	r := browserLoginEnv(t)
	r.tok = func() (*auth.Tokens, error) {
		return nil, clierr.New("auth_expired", "the session has expired or was revoked")
	}
	storeSession(t, expiredSession())
	_, _, err := runCLI(t, "ping", "--raw-output")
	_ = wantCLIErr(t, err, "usage_invalid_flags", 2)
	if r.calls != 0 {
		t.Fatalf("refreshed %d times before the flag check", r.calls)
	}
}

func TestLogoutWarnsEvenWhenQuiet(t *testing.T) {
	browserLoginEnv(t)
	stubRevokerVar(t, &stubRevoker{err: errors.New("offline")})
	storeSession(t, expiredSession())
	_, stderr, err := runCLI(t, "auth", "logout", "--quiet")
	if err != nil || !strings.Contains(stderr, "could not revoke") || strings.Contains(stderr, "Logged out") {
		t.Fatalf("err %v, stderr %q", err, stderr)
	}
	requireNothingStored(t)
}

func TestLogoutWarnsWhenTheSessionCannotBeRevoked(t *testing.T) {
	cases := map[string]struct {
		stored string
		want   string
	}{
		"unreadable": {`{"not":"a session"}`, "could not read the stored session"},
		"region": {func() string {
			s := expiredSession()
			s.Region = "nowhere"
			enc, _ := secrets.EncodeSession(s)
			return enc
		}(), "could not resolve the session's region"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			browserLoginEnv(t)
			rev := &stubRevoker{}
			stubRevokerVar(t, rev)
			if _, err := secrets.Store("default", tc.stored); err != nil {
				t.Fatal(err)
			}
			_, stderr, err := runCLI(t, "auth", "logout", "--quiet")
			if err != nil || !strings.Contains(stderr, tc.want) || rev.calls != 0 {
				t.Fatalf("err %v, calls %d, stderr %q", err, rev.calls, stderr)
			}
			requireNothingStored(t)
		})
	}
}
