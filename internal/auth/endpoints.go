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
// signup, opens on account creation) and redirects back to redirectURI.
func (e Endpoints) AuthorizeURL(redirectURI, state, publicKey string, signup bool) string {
	q := url.Values{
		"redirect_uri": {redirectURI},
		"state":        {state},
		"key":          {publicKey},
	}
	if signup {
		q.Set("mode", "signup")
	}
	return e.LoginURL + "/cli/authorize?" + q.Encode()
}

// CognitoEndpoint is the Cognito Identity Provider API for the region.
func (e Endpoints) CognitoEndpoint() string {
	return "https://cognito-idp." + e.CognitoRegion + ".amazonaws.com/"
}
