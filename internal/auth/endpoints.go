package auth

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/bronto-community/bronto-cli/internal/clierr"
)

// Endpoints are where browser login runs for one Bronto region. They are
// public: the web app's URL and the AWS region of its Cognito user pools.
type Endpoints struct {
	LoginURL      string // web app base URL, e.g. https://app.eu.bronto.io
	CognitoRegion string // AWS region of the region's user pools
}

var regionEndpoints = map[string]Endpoints{
	"eu": {LoginURL: "https://app.eu.bronto.io", CognitoRegion: "eu-west-1"},
	"us": {LoginURL: "https://app.us.bronto.io", CognitoRegion: "us-east-1"},
}

// EndpointsFor resolves a Bronto region's endpoints. appURL, the app_url
// setting, replaces the web app URL when set, so a profile can sign in
// through another deployment of the web app (staging, or one running
// locally) that uses the region's user pools. The Cognito region always
// comes from the Bronto region, never from the web app's response.
func EndpointsFor(region, appURL string) (Endpoints, error) {
	e, ok := regionEndpoints[region]
	if !ok {
		return Endpoints{}, clierr.New("usage_invalid_region",
			fmt.Sprintf("--region must be \"eu\" or \"us\", got %q", region))
	}
	if appURL != "" {
		e.LoginURL = strings.TrimRight(appURL, "/")
	}
	return e, nil
}

// AuthorizeURL is the web app page that runs the sign-in (or, with
// signup, opens on account creation) and redirects back to redirectURI. A
// loginHint is an email the page pre-fills; the person can change it. extra
// adds parameters such as utm_source, which attribute a sign-up.
func (e Endpoints) AuthorizeURL(redirectURI, state, publicKey string, signup bool, loginHint string, extra url.Values) string {
	q := url.Values{}
	for k, v := range extra {
		q[k] = v
	}
	q.Set("redirect_uri", redirectURI)
	q.Set("state", state)
	q.Set("key", publicKey)
	if signup {
		q.Set("mode", "signup")
	}
	if loginHint != "" {
		q.Set("login_hint", loginHint)
	}
	return e.LoginURL + "/cli/authorize?" + q.Encode()
}

// PasswordPool is a region's email-and-password user pool and the CLI's app
// client in it. Both ids are public: the client has no secret.
type PasswordPool struct {
	ID       string // e.g. eu-west-1_AbCdEf
	ClientID string
}

// passwordPools are the pools 'bronto auth login --signup --headless'
// creates accounts in, through each pool's CLI app client.
var passwordPools = map[string]PasswordPool{
	"eu": {ID: "eu-west-1_NgWzeEpmy", ClientID: "7v32taf4tku80s2af96mkcks8r"},
	"us": {ID: "us-east-1_rmSsdIXDF", ClientID: "feoa6lsai3ak9btc4kj0s55u6"},
}

// Environment overrides for the password pool, for another deployment of
// Bronto. Deliberately not config keys: a profile never needs them.
const (
	UserPoolEnv       = "BRONTO_USER_POOL"
	UserPoolClientEnv = "BRONTO_USER_POOL_CLIENT"
)

// PasswordPoolFor resolves a region's password pool; pool and client
// replace it, and must be set together: one without the other would
// quietly fall back to the built-in pool.
func PasswordPoolFor(region, pool, client string) (PasswordPool, error) {
	p, ok := passwordPools[region]
	if !ok {
		return PasswordPool{}, clierr.New("usage_invalid_region",
			fmt.Sprintf("--region must be \"eu\" or \"us\", got %q", region))
	}
	if (pool == "") != (client == "") {
		return PasswordPool{}, clierr.New("config_invalid_user_pool",
			UserPoolEnv+" and "+UserPoolClientEnv+" must be set together")
	}
	if pool != "" {
		p = PasswordPool{ID: pool, ClientID: client}
	}
	if p.ID == "" || p.ClientID == "" {
		return PasswordPool{}, clierr.New("auth_headless_unavailable",
			fmt.Sprintf("signing up without a browser isn't available in region %q yet", region)).
			WithHint("Use 'bronto auth login --signup', or add --no-browser to open the sign-up on another machine.")
	}
	if _, _, ok := strings.Cut(p.ID, "_"); !ok {
		return PasswordPool{}, clierr.New("config_invalid_user_pool", fmt.Sprintf("user pool id %q is not <aws-region>_<id>", p.ID))
	}
	if !strings.HasPrefix(p.Region(), region+"-") {
		return PasswordPool{}, clierr.New("config_invalid_user_pool",
			fmt.Sprintf("user pool %q is not in region %q", p.ID, region))
	}
	return p, nil
}

// Region is the region the pool is in.
func (p PasswordPool) Region() string {
	r, _, _ := strings.Cut(p.ID, "_")
	return r
}

// Endpoint is the Cognito Identity Provider API for the pool.
func (p PasswordPool) Endpoint() string {
	return "https://cognito-idp." + p.Region() + ".amazonaws.com/"
}

// CognitoEndpoint is the Cognito Identity Provider API for the region.
func (e Endpoints) CognitoEndpoint() string {
	return "https://cognito-idp." + e.CognitoRegion + ".amazonaws.com/"
}
