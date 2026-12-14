package auth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/bronto-community/bronto-cli/internal/clierr"
)

// fakeJWT builds an unsigned token with the given claims.
func fakeJWT(t *testing.T, claims map[string]any) string {
	t.Helper()
	b, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	return "eyJhbGciOiJub25lIn0." + base64.RawURLEncoding.EncodeToString(b) + ".sig"
}

func TestParseIDToken(t *testing.T) {
	tok := fakeJWT(t, map[string]any{"sub": "u-1", "email": "a@example.com", "custom:org_id": "org-1", "exp": 1900000000})
	c, err := ParseIDToken(tok)
	if err != nil {
		t.Fatal(err)
	}
	if c.Sub != "u-1" || c.Email != "a@example.com" || c.OrgID != "org-1" || c.ExpiresAt.Unix() != 1900000000 {
		t.Fatalf("%+v", c)
	}
	for _, bad := range []string{"", "a.b", "a.!!.c", "a." + base64.RawURLEncoding.EncodeToString([]byte("[]")) + ".c"} {
		if _, err := ParseIDToken(bad); err == nil {
			t.Errorf("%q: want error", bad)
		}
	}
}

func TestRefresh(t *testing.T) {
	exp := time.Now().Add(time.Hour).Truncate(time.Second)
	idTok := fakeJWT(t, map[string]any{"email": "a@example.com", "exp": exp.Unix()})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Amz-Target") != "AWSCognitoIdentityProviderService.InitiateAuth" ||
			r.Header.Get("Content-Type") != "application/x-amz-json-1.1" {
			t.Errorf("headers %v", r.Header)
		}
		b, _ := io.ReadAll(r.Body)
		var in map[string]any
		_ = json.Unmarshal(b, &in)
		params, _ := in["AuthParameters"].(map[string]any)
		if in["AuthFlow"] != "REFRESH_TOKEN_AUTH" || in["ClientId"] != "client-1" || params["REFRESH_TOKEN"] != "rt" {
			t.Errorf("body %s", b)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"AuthenticationResult": map[string]any{
			"IdToken": idTok, "AccessToken": "at", "ExpiresIn": 3600, "TokenType": "Bearer"}})
	}))
	defer srv.Close()
	c := &Cognito{Endpoint: srv.URL, HTTP: srv.Client()}
	tok, err := c.Refresh(context.Background(), "client-1", "rt")
	if err != nil {
		t.Fatal(err)
	}
	if tok.IDToken != idTok || !tok.ExpiresAt.Equal(exp) || tok.RefreshToken != "" {
		t.Fatalf("got exp %v rotated %q", tok.ExpiresAt, tok.RefreshToken)
	}
}

func TestRefreshErrors(t *testing.T) {
	cases := []struct {
		status int
		body   string
		code   string
	}{
		{400, `{"__type":"NotAuthorizedException","message":"Refresh Token has been revoked"}`, "auth_expired"},
		{400, `{"__type":"com.amazonaws.cognito#NotAuthorizedException"}`, "auth_expired"},
		{400, `{"__type":"TooManyRequestsException"}`, "rate_limited"},
		{400, `{"__type":"ResourceNotFoundException","message":"User pool client x does not exist."}`, "auth_refresh_failed"},
		{500, `oops`, "auth_refresh_failed"},
		{200, `{"AuthenticationResult":{}}`, "auth_refresh_failed"},
	}
	for _, tc := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(tc.status)
			_, _ = w.Write([]byte(tc.body))
		}))
		c := &Cognito{Endpoint: srv.URL, HTTP: srv.Client()}
		_, err := c.Refresh(context.Background(), "client-1", "rt-secret")
		srv.Close()
		var ce *clierr.Error
		if !errors.As(err, &ce) || ce.Code != tc.code {
			t.Errorf("%s: want %s, got %v", tc.body, tc.code, err)
			continue
		}
		if strings.Contains(ce.Message, "rt-secret") {
			t.Errorf("token in error message: %s", ce.Message)
		}
	}
}

func TestEndpoints(t *testing.T) {
	e, err := EndpointsFor("us", "")
	if err != nil || e.LoginURL != "https://app.us.bronto.io" || e.CognitoEndpoint() != "https://cognito-idp.us-east-1.amazonaws.com/" {
		t.Fatalf("%+v %v", e, err)
	}
	if _, err := EndpointsFor("ap", ""); err == nil {
		t.Fatal("unknown region: want error")
	}
	// app_url moves the web app, never the Cognito region.
	e, err = EndpointsFor("eu", "https://app.staging.example.com/")
	if err != nil || e.LoginURL != "https://app.staging.example.com" || e.CognitoRegion != "eu-west-1" {
		t.Fatalf("app_url: %+v %v", e, err)
	}
}

func TestAuthorizeURL(t *testing.T) {
	e := Endpoints{LoginURL: "https://app.eu.bronto.io"}
	for _, signup := range []bool{false, true} {
		u := e.AuthorizeURL("http://127.0.0.1:5000/callback", "st", "pk", signup, "", nil)
		want := "https://app.eu.bronto.io/cli/authorize?key=pk&redirect_uri=http%3A%2F%2F127.0.0.1%3A5000%2Fcallback&state=st"
		if signup {
			want = "https://app.eu.bronto.io/cli/authorize?key=pk&mode=signup&redirect_uri=http%3A%2F%2F127.0.0.1%3A5000%2Fcallback&state=st"
		}
		if u != want {
			t.Errorf("signup=%v:\n got %s\nwant %s", signup, u, want)
		}
	}
	u := e.AuthorizeURL("http://127.0.0.1:5000/callback", "st", "pk", true, "ada+cli@example.com", nil)
	if !strings.Contains(u, "&login_hint=ada%2Bcli%40example.com&") {
		t.Errorf("login hint: %s", u)
	}
	// Extra parameters never replace the sign-in's own.
	u = e.AuthorizeURL("http://127.0.0.1:5000/callback", "st", "pk", false, "",
		url.Values{"utm_source": {"bronto-cli"}, "state": {"forged"}})
	if q, _ := url.Parse(u); q.Query().Get("utm_source") != "bronto-cli" || q.Query().Get("state") != "st" {
		t.Errorf("extra parameters: %s", u)
	}
}

func TestRefreshTransportErrorsAreTyped(t *testing.T) {
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	defer slow.Close()
	// Headers arrive, then the body stops short of its Content-Length.
	cut := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"Authentic`))
		if hj, ok := w.(http.Hijacker); ok {
			conn, _, _ := hj.Hijack()
			_ = conn.Close()
		}
	}))
	defer cut.Close()

	cases := []struct {
		name, url string
		timeout   time.Duration
		code      string
	}{
		{"timeout", slow.URL, 50 * time.Millisecond, "timeout"},
		{"body cut off", cut.URL, 5 * time.Second, "network_error"},
		{"unreachable", "http://127.0.0.1:1", 5 * time.Second, "network_error"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := &Cognito{Endpoint: tc.url, HTTP: &http.Client{Timeout: tc.timeout}}
			_, err := c.Refresh(context.Background(), "client-1", "rt")
			var ce *clierr.Error
			if !errors.As(err, &ce) || ce.Code != tc.code || !ce.Retryable {
				t.Fatalf("err = %#v, want retryable %s", err, tc.code)
			}
			if !strings.Contains(ce.Message, "Cognito") {
				t.Errorf("message %q doesn't say what failed", ce.Message)
			}
		})
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c := &Cognito{Endpoint: slow.URL, HTTP: slow.Client()}
	if _, err := c.Refresh(ctx, "client-1", "rt"); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: err = %v, want context.Canceled", err)
	}
}

func TestRevoke(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Amz-Target") != "AWSCognitoIdentityProviderService.RevokeToken" ||
			r.Header.Get("Content-Type") != "application/x-amz-json-1.1" {
			t.Errorf("headers %v", r.Header)
		}
		b, _ := io.ReadAll(r.Body)
		var in map[string]any
		_ = json.Unmarshal(b, &in)
		if in["ClientId"] != "client-1" || in["Token"] != "rt" {
			t.Errorf("body %s", b)
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	c := &Cognito{Endpoint: srv.URL, HTTP: srv.Client()}
	if err := c.Revoke(context.Background(), "client-1", "rt"); err != nil {
		t.Fatal(err)
	}
}

func TestRevokeError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(400)
		_, _ = w.Write([]byte(`{"__type":"UnsupportedTokenTypeException","message":"revocation is not enabled"}`))
	}))
	defer srv.Close()
	c := &Cognito{Endpoint: srv.URL, HTTP: srv.Client()}
	err := c.Revoke(context.Background(), "client-1", "rt-secret")
	var ce *clierr.Error
	if !errors.As(err, &ce) || ce.Code != "auth_refresh_failed" || strings.Contains(ce.Message, "rt-secret") {
		t.Fatalf("got %v", err)
	}
}
