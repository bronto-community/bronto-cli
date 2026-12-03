// Command devlogin stands in for the web app's /cli/authorize page, so
// browser login can be tested end to end against a real Cognito user pool
// before logchat-ui has that page. It serves /cli/authorize on
// localhost:3000, sends the browser to the pool's managed login with a
// CLI app client and PKCE, takes the code back on /sso, exchanges it, and
// hands the refresh token to the bronto CLI encrypted exactly as the web
// app will (auth.Seal).
//
// localhost:3000/sso is a registered callback on the cli_sso, cli_oidc and
// cli_social app clients (tf-brontoio cli_oauth_clients.tf). cli_primary
// has no code flow: password users of the primary pool can't be tested
// this way. Example, against the staging social pool:
//
//	go run ./internal/tools/devlogin \
//	  -domain https://social.<staging zone> -client-id <cli_social id> -pool social -region eu
//
//	# in another terminal, with a profile whose app_url is http://localhost:3000
//	bronto auth login --browser --profile stg
//
// It never prints tokens.
package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/bronto-community/bronto-cli/internal/auth"
)

// callbackURI is the redirect URI registered on the CLI app clients.
const callbackURI = "http://localhost:3000/sso"

func main() {
	domain := flag.String("domain", "", "the user pool's managed login base URL, e.g. https://social.<zone>")
	clientID := flag.String("client-id", "", "the CLI app client ID (cli_social, cli_sso or cli_oidc)")
	pool := flag.String("pool", "social", "the pool the client belongs to: social, sso or oidc")
	region := flag.String("region", "eu", "the Bronto region the CLI signs in to")
	idp := flag.String("idp", "", "skip the managed login page and go straight to this identity provider, e.g. Google")
	flag.Parse()
	if *domain == "" || *clientID == "" {
		flag.Usage()
		os.Exit(2)
	}

	s := &server{
		domain:   strings.TrimRight(*domain, "/"),
		clientID: *clientID,
		pool:     *pool,
		region:   *region,
		idp:      *idp,
		http:     &http.Client{Timeout: 15 * time.Second},
		pending:  map[string]pending{},
		logf:     log.Printf,
	}
	// Browsers may resolve localhost to either loopback address.
	var listeners []net.Listener
	for _, addr := range []string{"127.0.0.1:3000", "[::1]:3000"} {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			log.Printf("not listening on %s: %v", addr, err)
			continue
		}
		listeners = append(listeners, ln)
	}
	if len(listeners) == 0 {
		log.Fatal("could not listen on localhost:3000")
	}
	log.Printf("devlogin on http://localhost:3000, managed login at %s, client %s (%s pool)", s.domain, s.clientID, s.pool)
	srv := &http.Server{Handler: s, ReadHeaderTimeout: 10 * time.Second}
	errc := make(chan error, len(listeners))
	for _, ln := range listeners {
		go func() { errc <- srv.Serve(ln) }()
	}
	log.Fatal(<-errc)
}

// pending is a CLI login waiting for Cognito to come back to /sso.
type pending struct {
	cliRedirect string
	cliState    string
	cliKey      string
	verifier    string
	created     time.Time
}

type server struct {
	domain, clientID, pool, region, idp string

	http *http.Client
	logf func(string, ...any)

	mu      sync.Mutex
	pending map[string]pending // by the state sent to Cognito
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/cli/authorize":
		s.authorize(w, r)
	case "/sso":
		s.callback(w, r)
	default:
		http.NotFound(w, r)
	}
}

// authorize checks the CLI's request as the web app will, then sends the
// browser to Cognito's managed login (or signup) page.
func (s *server) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	redirect, state, key := q.Get("redirect_uri"), q.Get("state"), q.Get("key")
	if !loopbackCallback(redirect) || state == "" || key == "" {
		http.Error(w, "redirect_uri must be http://127.0.0.1:<port>/callback or http://localhost:<port>/callback, with state and key", http.StatusBadRequest)
		return
	}
	verifier, err := randomString()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	oauthState, err := randomString()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.mu.Lock()
	for k, p := range s.pending {
		if time.Since(p.created) > 10*time.Minute {
			delete(s.pending, k)
		}
	}
	s.pending[oauthState] = pending{cliRedirect: redirect, cliState: state, cliKey: key, verifier: verifier, created: time.Now()}
	s.mu.Unlock()

	sum := sha256.Sum256([]byte(verifier))
	params := url.Values{
		"response_type":         {"code"},
		"client_id":             {s.clientID},
		"redirect_uri":          {callbackURI},
		"scope":                 {"openid email profile"},
		"state":                 {oauthState},
		"code_challenge":        {base64.RawURLEncoding.EncodeToString(sum[:])},
		"code_challenge_method": {"S256"},
	}
	endpoint := "/oauth2/authorize"
	switch {
	case q.Get("mode") == "signup":
		endpoint = "/signup"
	case s.idp != "":
		params.Set("identity_provider", s.idp)
	}
	s.logf("CLI login started (%s), sending the browser to %s%s", modeName(q.Get("mode")), s.domain, endpoint)
	http.Redirect(w, r, s.domain+endpoint+"?"+params.Encode(), http.StatusFound)
}

// callback takes Cognito's redirect, exchanges the code, and hands the
// refresh token to the CLI.
func (s *server) callback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	s.mu.Lock()
	p, ok := s.pending[q.Get("state")]
	delete(s.pending, q.Get("state"))
	s.mu.Unlock()
	if !ok {
		http.Error(w, "unknown or expired state: start again with 'bronto auth login --browser'", http.StatusBadRequest)
		return
	}
	if code := q.Get("error"); code != "" {
		s.logf("Cognito returned %s: %s", code, q.Get("error_description"))
		s.toCLI(w, r, p, url.Values{"error": {code}, "error_description": {q.Get("error_description")}})
		return
	}
	h, err := s.exchange(r, p, q.Get("code"))
	if err != nil {
		s.logf("token exchange failed: %v", err)
		s.toCLI(w, r, p, url.Values{"error": {"server_error"}, "error_description": {err.Error()}})
		return
	}
	sealed, err := auth.Seal(p.cliKey, p.cliState, *h)
	if err != nil {
		s.logf("sealing the hand-off failed: %v", err)
		s.toCLI(w, r, p, url.Values{"error": {"server_error"}, "error_description": {"could not encrypt the hand-off"}})
		return
	}
	org := h.OrgID
	if org == "" {
		org = "none: the ID token has no custom:org_id, so the API gateway will reject it"
	}
	s.logf("signed in %s (org %s), handing off to the CLI", h.Email, org)
	s.toCLI(w, r, p, url.Values{"epk": {sealed.EPK}, "iv": {sealed.IV}, "ct": {sealed.CT}})
}

func (s *server) toCLI(w http.ResponseWriter, r *http.Request, p pending, v url.Values) {
	v.Set("state", p.cliState)
	w.Header().Set("Referrer-Policy", "no-referrer")
	http.Redirect(w, r, p.cliRedirect+"?"+v.Encode(), http.StatusFound)
}

// exchange redeems the authorization code at the token endpoint.
func (s *server) exchange(r *http.Request, p pending, code string) (*auth.Handoff, error) {
	if code == "" {
		return nil, errors.New("no code in the callback")
	}
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {s.clientID},
		"code":          {code},
		"redirect_uri":  {callbackURI},
		"code_verifier": {p.verifier},
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, s.domain+"/oauth2/token", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := s.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	var out struct {
		IDToken      string `json:"id_token"`
		RefreshToken string `json:"refresh_token"` // #nosec G117 -- decoded to hand off, never printed
		Error        string `json:"error"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("token endpoint returned %s", resp.Status)
	}
	if resp.StatusCode != http.StatusOK || out.Error != "" {
		return nil, fmt.Errorf("token endpoint returned %s: %s", resp.Status, out.Error)
	}
	if out.RefreshToken == "" {
		return nil, errors.New("token endpoint returned no refresh token")
	}
	claims, err := auth.ParseIDToken(out.IDToken)
	if err != nil {
		return nil, fmt.Errorf("ID token: %w", err)
	}
	return &auth.Handoff{V: 1, RefreshToken: out.RefreshToken, Region: s.region, Pool: s.pool,
		ClientID: s.clientID, Email: claims.Email, OrgID: claims.OrgID}, nil
}

// loopbackCallback is the web app's redirect_uri rule.
func loopbackCallback(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.Path != "/callback" || u.Port() == "" ||
		u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	return u.Hostname() == "127.0.0.1" || u.Hostname() == "localhost"
}

func randomString() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func modeName(mode string) string {
	if mode == "signup" {
		return "signup"
	}
	return "sign in"
}
