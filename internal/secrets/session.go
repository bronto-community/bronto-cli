package secrets

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/bronto-community/bronto-cli/internal/clierr"
)

// Session is a browser-login credential. It is stored as JSON in the same
// keychain entry (or fallback-file entry) an API key would use, so a
// profile holds one credential: logging in either way replaces the other.
// API keys never start with "{", which is how the two are told apart.
type Session struct {
	Type         string    `json:"type"` // always "session"
	V            int       `json:"v"`
	Region       string    `json:"region"`
	Pool         string    `json:"pool"`
	ClientID     string    `json:"client_id"`
	RefreshToken string    `json:"refresh_token"`
	IDToken      string    `json:"id_token"`
	ExpiresAt    time.Time `json:"expires_at"` // of the ID token
	Email        string    `json:"email,omitempty"`
	OrgID        string    `json:"org_id,omitempty"`
}

const sessionType = "session"

// String keeps tokens out of %v and debug output.
func (s Session) String() string {
	return fmt.Sprintf("secrets.Session{region:%s pool:%s email:%s tokens:REDACTED}", s.Region, s.Pool, s.Email)
}

// IsSession reports whether a stored credential is a Session rather than
// an API key.
func IsSession(stored string) bool { return strings.HasPrefix(stored, "{") }

// EncodeSession serializes s for Store.
func EncodeSession(s Session) (string, error) {
	s.Type, s.V = sessionType, 1
	b, err := json.Marshal(s) // #nosec G117 -- serialized only for the keychain or the 0600 credentials file
	return string(b), err
}

// ParseSession decodes a stored credential that IsSession accepted.
func ParseSession(stored string) (*Session, error) {
	var s Session
	if err := json.Unmarshal([]byte(stored), &s); err != nil || s.Type != sessionType {
		return nil, clierr.New("config_parse_error", "the stored browser-login session is unreadable").
			WithHint("Run 'bronto auth login --browser' to sign in again.")
	}
	if s.V != 1 {
		return nil, clierr.New("config_parse_error",
			fmt.Sprintf("the stored session has version %d, which this bronto CLI does not support", s.V)).
			WithHint("Upgrade the bronto CLI, or run 'bronto auth login --browser' to sign in again.")
	}
	return &s, nil
}
