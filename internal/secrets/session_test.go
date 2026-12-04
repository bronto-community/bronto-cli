package secrets

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/zalando/go-keyring"
)

func testSession() Session {
	return Session{Region: "eu", Pool: "social", ClientID: "c1", RefreshToken: "rt-secret",
		IDToken: "id-secret", ExpiresAt: time.Unix(1900000000, 0).UTC(), Email: "a@example.com", OrgID: "o1"}
}

func TestSessionRoundTripKeychainAndFile(t *testing.T) {
	for _, keychainWorks := range []bool{true, false} {
		t.Run(fmt.Sprintf("keychain=%v", keychainWorks), func(t *testing.T) {
			if keychainWorks {
				keyring.MockInit()
			} else {
				keyring.MockInitWithError(errors.New("no keychain"))
			}
			dir := t.TempDir()
			t.Setenv("BRONTO_CONFIG_DIR", dir)
			enc, err := EncodeSession(testSession())
			if err != nil {
				t.Fatal(err)
			}
			fb, err := Store("p", enc)
			if err != nil || fb == keychainWorks {
				t.Fatalf("store: fb=%v err=%v", fb, err)
			}
			got, _, err := Get("p")
			if err != nil || !IsSession(got) {
				t.Fatalf("get: %v", err)
			}
			s, err := ParseSession(got)
			if err != nil {
				t.Fatal(err)
			}
			want := testSession()
			want.Type, want.V = "session", 1
			if *s != want {
				t.Fatalf("got %+v", *s)
			}
			if !keychainWorks && runtime.GOOS != "windows" { // no unix modes on Windows
				info, err := os.Stat(filepath.Join(dir, "bronto", "credentials"))
				if err != nil || info.Mode().Perm() != 0o600 {
					t.Fatalf("credentials file: %v %v", info.Mode(), err)
				}
			}
		})
	}
}

func TestIsSession(t *testing.T) {
	if IsSession("bk_live_abc") {
		t.Fatal("an API key is not a session")
	}
	enc, _ := EncodeSession(testSession())
	if !IsSession(enc) {
		t.Fatal("encoded session not recognised")
	}
}

func TestParseSessionRejects(t *testing.T) {
	for _, s := range []string{`{`, `{"type":"other","v":1}`, `{"type":"session","v":2}`} {
		if _, err := ParseSession(s); err == nil {
			t.Errorf("%s: want error", s)
		}
	}
}

func TestSessionStringRedacts(t *testing.T) {
	s := testSession()
	out := fmt.Sprintf("%v %+v %s", s, &s, s)
	if strings.Contains(out, "rt-secret") || strings.Contains(out, "id-secret") {
		t.Fatalf("token leaked: %s", out)
	}
}
