package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/bronto-community/bronto-cli/internal/secrets"
)

type fakeRefresher struct {
	calls int
	tok   *Tokens
	err   error
}

func (f *fakeRefresher) Refresh(_ context.Context, clientID, rt string) (*Tokens, error) {
	f.calls++
	if clientID != "c1" || rt != "rt" {
		return nil, errors.New("wrong client or refresh token")
	}
	return f.tok, f.err
}

func TestEnsureFresh(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	newExp := now.Add(time.Hour)
	newID := fakeJWT(t, map[string]any{"email": "new@example.com", "custom:org_id": "org-2", "exp": newExp.Unix()})
	cases := []struct {
		name      string
		idToken   string
		expiresAt time.Time
		refresh   bool
	}{
		{"valid", "old", now.Add(time.Hour), false},
		{"just outside margin", "old", now.Add(RefreshMargin + time.Second), false},
		{"inside margin", "old", now.Add(RefreshMargin - time.Second), true},
		{"expired", "old", now.Add(-time.Hour), true},
		{"no id token", "", now.Add(time.Hour), true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := &secrets.Session{ClientID: "c1", RefreshToken: "rt", IDToken: c.idToken, ExpiresAt: c.expiresAt,
				Email: "old@example.com", OrgID: "org-1"}
			r := &fakeRefresher{tok: &Tokens{IDToken: newID, ExpiresAt: newExp}}
			refreshed, err := EnsureFresh(context.Background(), s, r, now)
			if err != nil || refreshed != c.refresh || r.calls != map[bool]int{false: 0, true: 1}[c.refresh] {
				t.Fatalf("refreshed=%v calls=%d err=%v", refreshed, r.calls, err)
			}
			if c.refresh && (s.IDToken != newID || !s.ExpiresAt.Equal(newExp) || s.Email != "new@example.com" ||
				s.OrgID != "org-2" || s.RefreshToken != "rt") {
				t.Fatalf("session not updated: %+v", s)
			}
		})
	}
}

func TestEnsureFreshKeepsRotatedRefreshToken(t *testing.T) {
	s := &secrets.Session{ClientID: "c1", RefreshToken: "rt"}
	r := &fakeRefresher{tok: &Tokens{IDToken: "x.e30.y", ExpiresAt: time.Now().Add(time.Hour), RefreshToken: "rt2"}}
	if _, err := EnsureFresh(context.Background(), s, r, time.Now()); err != nil || s.RefreshToken != "rt2" {
		t.Fatalf("refresh token %q, err %v", s.RefreshToken, err)
	}
}

func TestEnsureFreshError(t *testing.T) {
	s := &secrets.Session{ClientID: "c1", RefreshToken: "rt", IDToken: "old"}
	want := errors.New("revoked")
	refreshed, err := EnsureFresh(context.Background(), s, &fakeRefresher{err: want}, time.Now())
	if !errors.Is(err, want) || refreshed || s.IDToken != "old" {
		t.Fatalf("refreshed=%v err=%v id=%q", refreshed, err, s.IDToken)
	}
}
