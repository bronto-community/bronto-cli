// Package auth implements browser login: the bronto CLI opens the Bronto
// web app, the person signs in there, and the web app hands a refresh
// token back to a one-off listener on 127.0.0.1, encrypted to a key only
// this process holds. See .design/specs/2026-11-08-cli-browser-login.md.
package auth

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
)

// hkdfInfo binds the derived key to this protocol and version.
const hkdfInfo = "bronto-cli-login/v1"

// Pools a hand-off may name: the user pool, and so the app client, that
// issued the refresh token.
var pools = map[string]bool{"primary": true, "sso": true, "oidc": true, "social": true}

// Handoff is the plaintext the web app encrypts to the CLI.
type Handoff struct {
	V            int    `json:"v"`
	RefreshToken string `json:"refresh_token"`
	Region       string `json:"region"`
	Pool         string `json:"pool"`
	ClientID     string `json:"client_id"`
	Email        string `json:"email"`
	OrgID        string `json:"org_id"`
}

// String keeps the refresh token out of %v and debug output.
func (h Handoff) String() string {
	return fmt.Sprintf("auth.Handoff{v:%d region:%s pool:%s email:%s refresh_token:REDACTED}", h.V, h.Region, h.Pool, h.Email)
}

// Sealed is the encrypted hand-off as it arrives in the callback query.
// All three fields are unpadded base64url.
type Sealed struct {
	EPK string // the web app's one-off P-256 public key, uncompressed point
	IV  string // 12-byte AES-GCM nonce
	CT  string // ciphertext with the GCM tag appended
}

var b64 = base64.RawURLEncoding

// NewKey generates the CLI's one-off key pair. It lives in memory only.
func NewKey() (*ecdh.PrivateKey, error) { return ecdh.P256().GenerateKey(rand.Reader) }

// PublicKeyParam encodes the public key for the authorize URL's key
// parameter: the uncompressed point, as WebCrypto's exportKey("raw")
// produces and importKey("raw") expects.
func PublicKeyParam(k *ecdh.PrivateKey) string { return b64.EncodeToString(k.PublicKey().Bytes()) }

// NewState returns 32 random bytes as unpadded base64url.
func NewState() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return b64.EncodeToString(b), nil
}

// deriveKey runs ECDH and HKDF-SHA256 (salt and info as in the spec) to
// get the AES-256-GCM key. state is used as the UTF-8 bytes of its
// base64url text, exactly as it appears in the URL.
func deriveKey(priv *ecdh.PrivateKey, pub *ecdh.PublicKey, state string) ([]byte, error) {
	shared, err := priv.ECDH(pub)
	if err != nil {
		return nil, err
	}
	return hkdf.Key(sha256.New, shared, []byte(state), hkdfInfo, 32)
}

// ErrBadHandoff covers every way a hand-off can fail to open or validate.
// The cause is deliberately not more specific: it reaches the browser.
var ErrBadHandoff = errors.New("the sign-in response could not be read")

// Open decrypts and validates a hand-off sealed to priv for this state.
func Open(priv *ecdh.PrivateKey, state string, s Sealed) (*Handoff, error) {
	epk, err1 := b64.DecodeString(s.EPK)
	iv, err2 := b64.DecodeString(s.IV)
	ct, err3 := b64.DecodeString(s.CT)
	if err := errors.Join(err1, err2, err3); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrBadHandoff, err)
	}
	pub, err := ecdh.P256().NewPublicKey(epk)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrBadHandoff, err)
	}
	key, err := deriveKey(priv, pub, state)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrBadHandoff, err)
	}
	gcm, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	if len(iv) != gcm.NonceSize() {
		return nil, fmt.Errorf("%w: iv must be %d bytes", ErrBadHandoff, gcm.NonceSize())
	}
	plain, err := gcm.Open(nil, iv, ct, []byte(state))
	if err != nil {
		return nil, fmt.Errorf("%w: decryption failed", ErrBadHandoff)
	}
	var h Handoff
	if err := json.Unmarshal(plain, &h); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrBadHandoff, err)
	}
	switch {
	case h.V != 1:
		return nil, fmt.Errorf("%w: unknown version %d", ErrBadHandoff, h.V)
	case h.RefreshToken == "", h.ClientID == "":
		return nil, fmt.Errorf("%w: missing refresh_token or client_id", ErrBadHandoff)
	case !pools[h.Pool]:
		return nil, fmt.Errorf("%w: unknown pool %q", ErrBadHandoff, h.Pool)
	}
	return &h, nil
}

// Seal is the web app's side of the exchange, in Go: it encrypts h to the
// CLI's public key (the authorize URL's key parameter). The CLI never
// calls it; it pins the format for tests and for local mock servers.
func Seal(cliPublicKey, state string, h Handoff) (Sealed, error) {
	raw, err := b64.DecodeString(cliPublicKey)
	if err != nil {
		return Sealed{}, err
	}
	cliPub, err := ecdh.P256().NewPublicKey(raw)
	if err != nil {
		return Sealed{}, err
	}
	eph, err := NewKey()
	if err != nil {
		return Sealed{}, err
	}
	key, err := deriveKey(eph, cliPub, state)
	if err != nil {
		return Sealed{}, err
	}
	gcm, err := newGCM(key)
	if err != nil {
		return Sealed{}, err
	}
	iv := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(iv); err != nil {
		return Sealed{}, err
	}
	plain, err := json.Marshal(h) // #nosec G117 -- the hand-off exists to carry the refresh token, encrypted below
	if err != nil {
		return Sealed{}, err
	}
	return Sealed{
		EPK: b64.EncodeToString(eph.PublicKey().Bytes()),
		IV:  b64.EncodeToString(iv),
		CT:  b64.EncodeToString(gcm.Seal(nil, iv, plain, []byte(state))),
	}, nil
}

func newGCM(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}
