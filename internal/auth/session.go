package auth

import (
	"context"
	"time"

	"github.com/bronto-community/bronto-cli/internal/secrets"
)

// RefreshMargin is how close to expiry a stored ID token gets refreshed
// before use, so it can't expire mid-command.
const RefreshMargin = 5 * time.Minute

// Refresher exchanges a refresh token for fresh tokens. *Cognito is one.
type Refresher interface {
	Refresh(ctx context.Context, clientID, refreshToken string) (*Tokens, error)
}

// EnsureFresh refreshes s in place when its ID token is missing or
// expires within RefreshMargin of now. refreshed reports whether s
// changed and must be stored again.
func EnsureFresh(ctx context.Context, s *secrets.Session, r Refresher, now time.Time) (refreshed bool, err error) {
	if s.IDToken != "" && now.Add(RefreshMargin).Before(s.ExpiresAt) {
		return false, nil
	}
	t, err := r.Refresh(ctx, s.ClientID, s.RefreshToken)
	if err != nil {
		return false, err
	}
	ApplyTokens(s, t)
	return true, nil
}

// ApplyTokens copies a refresh result into s, taking email and org from
// the new ID token: switching org changes custom:org_id at refresh.
func ApplyTokens(s *secrets.Session, t *Tokens) {
	s.IDToken, s.ExpiresAt = t.IDToken, t.ExpiresAt
	if t.RefreshToken != "" {
		s.RefreshToken = t.RefreshToken
	}
	if c, err := ParseIDToken(t.IDToken); err == nil {
		if c.Email != "" {
			s.Email = c.Email
		}
		if c.OrgID != "" {
			s.OrgID = c.OrgID
		}
	}
}
