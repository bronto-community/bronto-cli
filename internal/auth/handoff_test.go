package auth

import (
	"crypto/ecdh"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"
)

func validHandoff() Handoff {
	return Handoff{V: 1, RefreshToken: "rt-secret", Region: "eu", Pool: "primary",
		ClientID: "client-1", Email: "a@example.com", OrgID: "org-1"}
}

func TestSealOpenRoundTrip(t *testing.T) {
	priv, err := NewKey()
	if err != nil {
		t.Fatal(err)
	}
	state, _ := NewState()
	s, err := Seal(PublicKeyParam(priv), state, validHandoff())
	if err != nil {
		t.Fatal(err)
	}
	h, err := Open(priv, state, s)
	if err != nil {
		t.Fatal(err)
	}
	if *h != validHandoff() {
		t.Fatalf("got %+v", *h)
	}
}

func TestOpenRejects(t *testing.T) {
	priv, _ := NewKey()
	other, _ := NewKey()
	state, _ := NewState()
	seal := func(h Handoff) Sealed {
		s, err := Seal(PublicKeyParam(priv), state, h)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	good := seal(validHandoff())
	tampered := good
	tampered.CT = good.CT[:len(good.CT)-2] + "AA"
	h := validHandoff()
	h.V = 2
	badVersion := seal(h)
	h = validHandoff()
	h.Pool = "web"
	badPool := seal(h)
	h = validHandoff()
	h.RefreshToken = ""
	noToken := seal(h)

	cases := []struct {
		name  string
		key   *ecdh.PrivateKey
		state string
		s     Sealed
	}{
		{"wrong state", priv, state + "x", good},
		{"wrong key", other, state, good},
		{"tampered ciphertext", priv, state, tampered},
		{"short iv", priv, state, Sealed{EPK: good.EPK, IV: "AAAA", CT: good.CT}},
		{"not base64", priv, state, Sealed{EPK: "!!", IV: good.IV, CT: good.CT}},
		{"bad point", priv, state, Sealed{EPK: "AAAA", IV: good.IV, CT: good.CT}},
		{"unknown version", priv, state, badVersion},
		{"unknown pool", priv, state, badPool},
		{"missing refresh token", priv, state, noToken},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := Open(c.key, c.state, c.s); !errors.Is(err, ErrBadHandoff) {
				t.Fatalf("want ErrBadHandoff, got %v", err)
			}
		})
	}
}

func TestNewStateIsRandomBase64URL(t *testing.T) {
	a, _ := NewState()
	b, _ := NewState()
	if a == b {
		t.Fatal("two states are equal")
	}
	if !regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`).MatchString(a) {
		t.Fatalf("state %q is not 32 bytes of unpadded base64url", a)
	}
}

func TestPublicKeyParamIsUncompressedPoint(t *testing.T) {
	priv, _ := NewKey()
	raw, err := b64.DecodeString(PublicKeyParam(priv))
	if err != nil || len(raw) != 65 || raw[0] != 0x04 {
		t.Fatalf("len %d, prefix %x, err %v", len(raw), raw[:1], err)
	}
}

func TestHandoffStringRedactsToken(t *testing.T) {
	h := validHandoff()
	for _, s := range []string{fmt.Sprint(h), fmt.Sprintf("%v", &h), fmt.Sprintf("%+v", h)} {
		if strings.Contains(s, "rt-secret") {
			t.Fatalf("token leaked: %s", s)
		}
	}
}
