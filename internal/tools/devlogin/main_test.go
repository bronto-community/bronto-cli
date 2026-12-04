package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/bronto-community/bronto-cli/internal/auth"
)

// fakeCognito accepts one code, checking the PKCE verifier against the
// challenge the authorize redirect carried.
func fakeCognito(t *testing.T, challenge *string) *httptest.Server {
	t.Helper()
	claims, _ := json.Marshal(map[string]any{"email": "alice@example.com", "custom:org_id": "org-1"})
	idToken := "eyJhbGciOiJub25lIn0." + base64.RawURLEncoding.EncodeToString(claims) + ".sig"
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/oauth2/token" {
			http.NotFound(w, r)
			return
		}
		_ = r.ParseForm()
		sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
		if r.PostForm.Get("grant_type") != "authorization_code" || r.PostForm.Get("code") != "the-code" ||
			r.PostForm.Get("client_id") != "client-1" || r.PostForm.Get("redirect_uri") != callbackURI ||
			base64.RawURLEncoding.EncodeToString(sum[:]) != *challenge {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id_token": idToken, "access_token": "at", "refresh_token": "rt-secret"})
	}))
}

func noRedirects(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// location issues GET u and returns the redirect target.
func location(t *testing.T, h http.Handler, u string) *url.URL {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, u, nil))
	if rec.Code != http.StatusFound {
		t.Fatalf("GET %s: %d %s", u, rec.Code, rec.Body)
	}
	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

func TestFullFlowHandsOffToTheCLI(t *testing.T) {
	var challenge string
	cognito := fakeCognito(t, &challenge)
	defer cognito.Close()
	s := &server{domain: cognito.URL, clientID: "client-1", pool: "social", region: "eu",
		http: cognito.Client(), pending: map[string]pending{}, logf: t.Logf}

	// The CLI side, as bronto auth login sets it up.
	key, _ := auth.NewKey()
	state, _ := auth.NewState()
	ln, err := auth.Listen(key, state, 0)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan *auth.Handoff, 1)
	go func() {
		h, err := ln.Wait(ctx)
		if err != nil {
			t.Error(err)
		}
		done <- h
	}()

	authz := location(t, s, "/cli/authorize?"+url.Values{
		"redirect_uri": {ln.RedirectURI()}, "state": {state}, "key": {auth.PublicKeyParam(key)}}.Encode())
	aq := authz.Query()
	if authz.Path != "/oauth2/authorize" || aq.Get("client_id") != "client-1" || aq.Get("redirect_uri") != callbackURI ||
		aq.Get("code_challenge_method") != "S256" || aq.Get("scope") != "openid email profile" {
		t.Fatalf("authorize redirect %s", authz)
	}
	challenge = aq.Get("code_challenge")

	// Cognito sends the browser back to /sso; devlogin sends it on to the CLI.
	toCLI := location(t, s, "/sso?"+url.Values{"code": {"the-code"}, "state": {aq.Get("state")}}.Encode())
	client := &http.Client{CheckRedirect: noRedirects}
	resp, err := client.Get(toCLI.String())
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	h := <-done
	if h == nil || h.RefreshToken != "rt-secret" || h.Email != "alice@example.com" || h.OrgID != "org-1" ||
		h.Pool != "social" || h.ClientID != "client-1" || h.Region != "eu" {
		t.Fatalf("hand-off %v", h)
	}
}

func TestSignupAndIdentityProvider(t *testing.T) {
	s := &server{domain: "https://pool.example", clientID: "c", idp: "Google", pending: map[string]pending{}, logf: t.Logf}
	base := url.Values{"redirect_uri": {"http://127.0.0.1:5000/callback"}, "state": {"s"}, "key": {"k"}}
	if u := location(t, s, "/cli/authorize?"+base.Encode()); u.Path != "/oauth2/authorize" || u.Query().Get("identity_provider") != "Google" {
		t.Fatalf("sign in: %s", u)
	}
	base.Set("mode", "signup")
	if u := location(t, s, "/cli/authorize?"+base.Encode()); u.Path != "/signup" {
		t.Fatalf("signup: %s", u)
	}
}

func TestCognitoErrorReachesTheCLI(t *testing.T) {
	s := &server{domain: "https://pool.example", clientID: "c", pending: map[string]pending{}, logf: t.Logf}
	authz := location(t, s, "/cli/authorize?"+url.Values{
		"redirect_uri": {"http://127.0.0.1:5000/callback"}, "state": {"cli-state"}, "key": {"k"}}.Encode())
	u := location(t, s, "/sso?"+url.Values{"error": {"access_denied"}, "state": {authz.Query().Get("state")}}.Encode())
	if u.Host != "127.0.0.1:5000" || u.Query().Get("error") != "access_denied" || u.Query().Get("state") != "cli-state" {
		t.Fatalf("redirect %s", u)
	}
}

func TestRejects(t *testing.T) {
	s := &server{domain: "https://pool.example", clientID: "c", pending: map[string]pending{}, logf: t.Logf}
	for _, target := range []string{
		"/cli/authorize?redirect_uri=https://evil.example/callback&state=s&key=k",
		"/cli/authorize?redirect_uri=http://127.0.0.1/callback&state=s&key=k",
		"/cli/authorize?redirect_uri=http://127.0.0.1:5000/other&state=s&key=k",
		"/cli/authorize?redirect_uri=http://127.0.0.1:5000/callback&key=k",
		"/sso?code=x&state=unknown",
	} {
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", target, rec.Code)
		}
	}
}
