package auth

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/bronto-community/bronto-cli/internal/api"
	"github.com/bronto-community/bronto-cli/internal/clierr"
)

// Tokens is the result of a refresh. The ID token is the one the API
// gateway accepts: only it carries custom:org_id.
type Tokens struct {
	IDToken   string
	ExpiresAt time.Time
	// RefreshToken is set only if Cognito rotated it.
	RefreshToken string
}

func (t Tokens) String() string { return "auth.Tokens{REDACTED}" }

// Cognito calls the public Cognito Identity Provider API. It needs no AWS
// credentials: the CLI app clients are public and have no secret.
type Cognito struct {
	Endpoint string
	HTTP     *http.Client
}

// NewCognito returns a client for the region's Cognito endpoint.
func NewCognito(e Endpoints) *Cognito {
	return &Cognito{Endpoint: e.CognitoEndpoint(), HTTP: &http.Client{Timeout: 15 * time.Second}}
}

// Refresh exchanges a refresh token for fresh tokens with InitiateAuth
// REFRESH_TOKEN_AUTH. A rejected refresh token is auth_expired.
func (c *Cognito) Refresh(ctx context.Context, clientID, refreshToken string) (*Tokens, error) {
	var out struct {
		AuthenticationResult struct {
			IdToken      string
			RefreshToken string
			ExpiresIn    int
		}
	}
	err := c.call(ctx, "InitiateAuth", map[string]any{
		"AuthFlow":       "REFRESH_TOKEN_AUTH",
		"ClientId":       clientID,
		"AuthParameters": map[string]string{"REFRESH_TOKEN": refreshToken},
	}, &out)
	if err != nil {
		return nil, err
	}
	r := out.AuthenticationResult
	if r.IdToken == "" {
		return nil, clierr.New("auth_refresh_failed", "Cognito returned no ID token")
	}
	exp := time.Now().Add(time.Duration(r.ExpiresIn) * time.Second)
	// Prefer the token's own exp, so clock skew in ExpiresIn can't matter.
	if claims, err := ParseIDToken(r.IdToken); err == nil && !claims.ExpiresAt.IsZero() {
		exp = claims.ExpiresAt
	}
	return &Tokens{IDToken: r.IdToken, ExpiresAt: exp, RefreshToken: r.RefreshToken}, nil
}

// Revoke invalidates a refresh token and the ID and access tokens issued
// from it (Cognito RevokeToken).
func (c *Cognito) Revoke(ctx context.Context, clientID, refreshToken string) error {
	return c.call(ctx, "RevokeToken", map[string]any{
		"ClientId": clientID,
		"Token":    refreshToken,
	}, &struct{}{})
}

// call makes one Cognito request for the session (refresh, revoke) and
// types its service errors for that use.
func (c *Cognito) call(ctx context.Context, action string, in, out any) error {
	err := c.do(ctx, action, "refresh the session", in, out)
	var e *CognitoError
	if !errors.As(err, &e) {
		return err
	}
	switch e.Type {
	case "NotAuthorizedException":
		return clierr.New("auth_expired", "the session has expired or was revoked").
			WithHint("Run 'bronto auth login --browser' to sign in again.")
	case "TooManyRequestsException":
		return clierr.New("rate_limited", "Cognito is rate limiting sign-in requests").WithRetryable()
	}
	return clierr.New("auth_refresh_failed", fmt.Sprintf("Cognito %s failed: %s %s", action, e.Type, e.Message))
}

// CognitoError is a Cognito service error, with the bare exception name
// ("UserNotConfirmedException") as its Type.
type CognitoError struct{ Type, Message string }

func (e *CognitoError) Error() string { return e.Type + ": " + e.Message }

// IsCognitoError reports whether err is the Cognito error of type typ.
func IsCognitoError(err error, typ string) bool {
	var e *CognitoError
	return errors.As(err, &e) && e.Type == typ
}

// do makes one Cognito JSON 1.1 request. Bodies carry passwords' proofs
// and tokens, so neither requests nor responses are ever logged. A service
// error is a *CognitoError; purpose says what a transport error interrupted.
func (c *Cognito) do(ctx context.Context, action, purpose string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	req.Header.Set("X-Amz-Target", "AWSCognitoIdentityProviderService."+action)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return cognitoTransportError(ctx, purpose, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		// A response cut off mid-body (a timeout, a dropped connection) is
		// the same kind of failure as no response at all.
		return cognitoTransportError(ctx, purpose, err)
	}
	if resp.StatusCode == http.StatusOK {
		if out == nil {
			return nil
		}
		return json.Unmarshal(b, out)
	}
	var e struct {
		Type    string `json:"__type"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(b, &e)
	// __type may be namespaced: "com.amazonaws...#NotAuthorizedException".
	typ := e.Type[strings.LastIndex(e.Type, "#")+1:]
	if typ == "" {
		typ = resp.Status
	}
	return &CognitoError{Type: typ, Message: e.Message}
}

// IDClaims are the ID token claims the CLI shows. They are read without
// checking the signature: the token came straight from Cognito over TLS,
// and the API gateway verifies it on every request.
type IDClaims struct {
	Sub       string
	Email     string
	OrgID     string
	ExpiresAt time.Time
}

// ParseIDToken decodes an ID token's payload.
func ParseIDToken(tok string) (*IDClaims, error) {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return nil, errors.New("not a JWT")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, fmt.Errorf("JWT payload: %w", err)
	}
	var raw struct {
		Sub   string  `json:"sub"`
		Email string  `json:"email"`
		OrgID string  `json:"custom:org_id"`
		Exp   float64 `json:"exp"`
	}
	if err := json.Unmarshal(payload, &raw); err != nil {
		return nil, fmt.Errorf("JWT payload: %w", err)
	}
	c := &IDClaims{Sub: raw.Sub, Email: raw.Email, OrgID: raw.OrgID}
	if raw.Exp > 0 {
		c.ExpiresAt = time.Unix(int64(raw.Exp), 0)
	}
	return c, nil
}

// cognitoTransportError types a failed request to Cognito the way the API
// client types its own (api.ClassifyTransportError): a cancelled context
// passes through, a timeout is "timeout" (exit 5), anything else is
// "network_error". Both are retryable, so a command fails with the same
// code whether or not it had to refresh the session first.
func cognitoTransportError(ctx context.Context, purpose string, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	err = api.ClassifyTransportError(ctx, err)
	var ce *clierr.Error
	if errors.As(err, &ce) {
		ce.Message = "could not reach Cognito to " + purpose + ": " + ce.Message
		if ce.Code == "network_error" {
			ce.Hint = "Check your network connection, then retry."
		}
	}
	return err
}
