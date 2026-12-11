package auth

import (
	"context"
	"crypto/rand"
	"errors"
	"math/big"
	"net/http"
	"strings"
	"time"

	"github.com/bronto-community/bronto-cli/internal/clierr"
)

// DefaultSignupPhone is sent when no phone number is given: the user pool
// requires one. It is in the range reserved for fiction (555-0100 to 0199),
// so it belongs to no one.
const DefaultSignupPhone = "+12025550100"

// NewUser is what a sign-up sends about the person and their organization.
// Phone is optional: DefaultSignupPhone stands in when it is empty.
type NewUser struct {
	Email, FirstName, LastName, Org, Phone string
}

// NewPoolCognito returns a client for a password pool's Cognito endpoint.
// Its timeout is long: the first sign-in after verification can take well
// over 30 seconds.
func NewPoolCognito(p PasswordPool) *Cognito {
	return &Cognito{Endpoint: p.Endpoint(), HTTP: &http.Client{Timeout: 90 * time.Second}}
}

// SignUp creates an unverified account; Cognito emails the verification
// link. The error is a *CognitoError for Cognito's own refusals.
func (c *Cognito) SignUp(ctx context.Context, p PasswordPool, u NewUser, password string) error {
	phone := u.Phone
	if phone == "" {
		phone = DefaultSignupPhone
	}
	return c.do(ctx, "SignUp", "sign up", map[string]any{
		"ClientId": p.ClientID, "Username": u.Email, "Password": password,
		"UserAttributes": []map[string]string{
			{"Name": "email", "Value": u.Email},
			{"Name": "name", "Value": u.FirstName},
			{"Name": "family_name", "Value": u.LastName},
			{"Name": "phone_number", "Value": phone},
			{"Name": "custom:organization", "Value": u.Org},
		},
	}, nil)
}

// SignIn runs USER_SRP_AUTH and returns the ID token, the bearer the Bronto
// API accepts. An unverified account fails with UserNotConfirmedException.
func (c *Cognito) SignIn(ctx context.Context, p PasswordPool, email, password string) (string, error) {
	aBytes := make([]byte, 128)
	if _, err := rand.Read(aBytes); err != nil {
		return "", err
	}
	a := new(big.Int).SetBytes(aBytes)
	var ch struct {
		ChallengeName       string
		ChallengeParameters map[string]string
	}
	err := c.do(ctx, "InitiateAuth", "sign in", map[string]any{
		"ClientId": p.ClientID, "AuthFlow": "USER_SRP_AUTH",
		"AuthParameters": map[string]string{"USERNAME": email, "SRP_A": srpA(a).Text(16)},
	}, &ch)
	if err != nil {
		return "", err
	}
	if ch.ChallengeName != "PASSWORD_VERIFIER" {
		return "", clierr.New("auth_signup_failed",
			"the sign-in needs a step the bronto CLI doesn't support ("+ch.ChallengeName+")").
			WithHint("Sign in through the web app instead.")
	}
	q := ch.ChallengeParameters
	srvB, ok := new(big.Int).SetString(q["SRP_B"], 16)
	if !ok {
		return "", signinChallengeError(errBadChallenge)
	}
	ts := time.Now().UTC().Format("Mon Jan 2 15:04:05 UTC 2006")
	_, poolName, _ := strings.Cut(p.ID, "_")
	sig, err := srpSignature(poolName, q["USER_ID_FOR_SRP"], password, q["SALT"], q["SECRET_BLOCK"], ts, a, srvB)
	if err != nil {
		return "", signinChallengeError(err)
	}
	var res struct {
		ChallengeName        string
		AuthenticationResult struct{ IdToken string }
	}
	err = c.do(ctx, "RespondToAuthChallenge", "sign in", map[string]any{
		"ClientId": p.ClientID, "ChallengeName": ch.ChallengeName,
		"ChallengeResponses": map[string]string{
			"USERNAME": q["USER_ID_FOR_SRP"], "PASSWORD_CLAIM_SECRET_BLOCK": q["SECRET_BLOCK"],
			"TIMESTAMP": ts, "PASSWORD_CLAIM_SIGNATURE": sig,
		},
	}, &res)
	if err != nil {
		return "", err
	}
	if res.AuthenticationResult.IdToken == "" {
		return "", clierr.New("auth_signup_failed",
			"the sign-in needs a further step the bronto CLI doesn't support ("+res.ChallengeName+")").
			WithHint("Sign in through the web app instead.")
	}
	return res.AuthenticationResult.IdToken, nil
}

func signinChallengeError(err error) error {
	if errors.Is(err, errBadChallenge) {
		return clierr.New("auth_signup_failed", err.Error())
	}
	return err
}

// IsTriggerError reports a refusal by one of Bronto's sign-up checks.
func IsTriggerError(err error, trigger string) bool {
	var e *CognitoError
	return errors.As(err, &e) && e.Type == "UserLambdaValidationException" && strings.Contains(e.Message, trigger)
}

// TriggerMessage returns what a trigger's rejection said, without the
// "PreSignUp failed with error " prefix Cognito adds.
func TriggerMessage(err error, trigger string) string {
	var e *CognitoError
	if !errors.As(err, &e) {
		return ""
	}
	return strings.TrimSpace(strings.TrimPrefix(e.Message, trigger+" failed with error "))
}
