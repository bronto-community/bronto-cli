package auth

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bronto-community/bronto-cli/internal/clierr"
)

// TestSRPSignatureVector pins the SRP math to a vector computed with a
// Python reference that was proven against a live Cognito pool (same fixed
// inputs, run through its logic offline).
func TestSRPSignatureVector(t *testing.T) {
	hexInt := func(s string) *big.Int {
		n, ok := new(big.Int).SetString(s, 16)
		if !ok {
			t.Fatal("bad hex")
		}
		return n
	}
	a := hexInt(strings.Repeat("1f2e3d4c5b6a79880123456789abcdef", 8))
	B := new(big.Int).Exp(srpG, hexInt(strings.Repeat("0fedcba9876543210a1b2c3d4e5f6071", 8)), srpN)
	if got := srpA(a).Text(16); !strings.HasPrefix(got, "ad3d539e52b1459c") {
		t.Fatalf("A = %s...", got[:16])
	}
	sig, err := srpSignature("TestPool1", "3f6c1a2e-0000-4000-8000-00000000abcd", "Correct-Horse-9!",
		"b6f0a1c2d3e4f5061728394a5b6c7d8", // odd length: exercises the padding
		"AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8gISIjJCUmJygpKissLS4vMDEyMzQ1Njc4OTo7PD0+Pw==",
		"Thu Nov 26 09:05:03 UTC 2026", a, B)
	if err != nil {
		t.Fatal(err)
	}
	if want := "894V+oLab0UEA62xuVBfDAAP69s+uTL8NTqMDhV9fFg="; sig != want {
		t.Fatalf("signature = %s, want %s", sig, want)
	}
}

// The salt is a number: leading zeros in its hex don't change the signature,
// as in amazon-cognito-identity-js. Padding the text as sent made a salt
// starting 00 then a byte below 80 sign every attempt wrong.
func TestSRPSaltLeadingZeros(t *testing.T) {
	a := big.NewInt(0).Lsh(big.NewInt(1), 1000)
	B := new(big.Int).Exp(srpG, big.NewInt(98765), srpN)
	sign := func(salt string) string {
		t.Helper()
		sig, err := srpSignature("P", "u", "pw", salt, "AAECAw==", "ts", a, B)
		if err != nil {
			t.Fatal(err)
		}
		return sig
	}
	if sign("0012ab34") != sign("12ab34") || sign("000012ab34") != sign("12ab34") {
		t.Fatal("leading zeros in the salt changed the signature")
	}
	if sign("12ab34") == sign("13ab34") {
		t.Fatal("the salt doesn't reach the signature")
	}
	if _, err := srpSignature("P", "u", "pw", "", "AAECAw==", "ts", a, B); err == nil {
		t.Fatal("accepted an empty salt")
	}
}

func TestSRPRejectsAZeroServerValue(t *testing.T) {
	if _, err := srpSignature("P", "u", "pw", "01", "AA==", "ts", big.NewInt(5), new(big.Int).Set(srpN)); err == nil {
		t.Fatal("accepted B = N (B mod N == 0)")
	}
}

func TestPasswordPoolFor(t *testing.T) {
	p, err := PasswordPoolFor("eu", "eu-west-1_Abc", "client-1")
	if err != nil {
		t.Fatal(err)
	}
	if p.Endpoint() != "https://cognito-idp.eu-west-1.amazonaws.com/" || p.ClientID != "client-1" {
		t.Fatalf("pool = %+v, endpoint %s", p, p.Endpoint())
	}
	for _, tc := range []struct{ region, pool, client, code string }{
		{"mars", "eu-west-1_Abc", "c", "usage_invalid_region"},
		{"eu", "no-underscore", "c", "config_invalid_user_pool"},
		// Half an override is refused, not quietly replaced by the built-in pool.
		{"eu", "eu-west-1_Abc", "", "config_invalid_user_pool"},
		{"eu", "", "client-1", "config_invalid_user_pool"},
		{"eu", "", "", "auth_headless_unavailable"}, // the built-in pool is emptied below
		{"eu", "us-east-1_Abc", "c", "config_invalid_user_pool"},
		{"us", "eu-west-1_Abc", "c", "config_invalid_user_pool"},
		{"eu", "europe-1_Abc", "c", "config_invalid_user_pool"}, // a prefix, not a substring
	} {
		saved := passwordPools["eu"]
		passwordPools["eu"] = PasswordPool{}
		_, err := PasswordPoolFor(tc.region, tc.pool, tc.client)
		passwordPools["eu"] = saved
		var ce *clierr.Error
		if !errors.As(err, &ce) || ce.Code != tc.code {
			t.Errorf("%+v: got %v, want %s", tc, err, tc.code)
		}
	}
}

// Every region has a pool and client, in the pool's own AWS region.
func TestPasswordPoolsAreComplete(t *testing.T) {
	for _, region := range []string{"eu", "us"} {
		p, err := PasswordPoolFor(region, "", "")
		if err != nil {
			t.Fatalf("%s: %v", region, err)
		}
		want := map[string]string{"eu": "eu-west-1", "us": "us-east-1"}[region]
		if p.Region() != want || p.ClientID == "" {
			t.Errorf("%s: pool %+v in %s", region, p, p.Region())
		}
	}
}

// fakeCognito answers the two SRP steps and records what it was sent.
func fakeCognito(t *testing.T, respond func(action string, body map[string]any) (int, any)) *Cognito {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		action := strings.TrimPrefix(r.Header.Get("X-Amz-Target"), "AWSCognitoIdentityProviderService.")
		status, out := respond(action, body)
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(srv.Close)
	return &Cognito{Endpoint: srv.URL, HTTP: srv.Client()}
}

func TestSignInSendsAProofNotThePassword(t *testing.T) {
	pool := PasswordPool{ID: "eu-west-1_Pool1", ClientID: "client-1"}
	var sent []string
	c := fakeCognito(t, func(action string, body map[string]any) (int, any) {
		b, _ := json.Marshal(body)
		sent = append(sent, string(b))
		if body["ClientId"] != "client-1" {
			t.Errorf("%s: ClientId = %v", action, body["ClientId"])
		}
		switch action {
		case "InitiateAuth":
			return 200, map[string]any{"ChallengeName": "PASSWORD_VERIFIER", "ChallengeParameters": map[string]string{
				"SRP_B": new(big.Int).Exp(srpG, big.NewInt(12345), srpN).Text(16), "SALT": "abcd",
				"SECRET_BLOCK": "AAECAw==", "USER_ID_FOR_SRP": "user-1",
			}}
		case "RespondToAuthChallenge":
			return 200, map[string]any{"AuthenticationResult": map[string]any{"IdToken": "id-1"}}
		}
		return 400, map[string]any{"__type": "UnknownOperationException"}
	})
	tok, err := c.SignIn(context.Background(), pool, "ada@example.com", "Secret-Pass-1!")
	if err != nil || tok != "id-1" {
		t.Fatalf("SignIn = %q, %v", tok, err)
	}
	if len(sent) != 2 {
		t.Fatalf("requests = %d", len(sent))
	}
	for _, s := range sent {
		if strings.Contains(s, "Secret-Pass-1!") {
			t.Fatal("the password was sent")
		}
	}
}

// A challenge other than SRP's is refused before any signature is made or
// sent.
func TestSignInRefusesAnUnexpectedChallenge(t *testing.T) {
	var actions []string
	c := fakeCognito(t, func(action string, _ map[string]any) (int, any) {
		actions = append(actions, action)
		return 200, map[string]any{"ChallengeName": "NEW_PASSWORD_REQUIRED", "ChallengeParameters": map[string]string{}}
	})
	_, err := c.SignIn(context.Background(), PasswordPool{ID: "eu-west-1_P", ClientID: "c"}, "a@b.c", "pw")
	var ce *clierr.Error
	if !errors.As(err, &ce) || ce.Code != "auth_signup_failed" || !strings.Contains(ce.Message, "NEW_PASSWORD_REQUIRED") {
		t.Fatalf("err = %v", err)
	}
	if len(actions) != 1 {
		t.Fatalf("requests = %v", actions)
	}
}

func TestSignInTypesCognitoErrors(t *testing.T) {
	c := fakeCognito(t, func(string, map[string]any) (int, any) {
		return 400, map[string]any{"__type": "com.amazonaws#UserNotConfirmedException", "message": "not confirmed"}
	})
	_, err := c.SignIn(context.Background(), PasswordPool{ID: "eu-west-1_P", ClientID: "c"}, "a@b.c", "pw")
	if !IsCognitoError(err, "UserNotConfirmedException") {
		t.Fatalf("err = %v", err)
	}
}

func TestSignUpSendsTheAttributes(t *testing.T) {
	var got map[string]any
	c := fakeCognito(t, func(action string, body map[string]any) (int, any) {
		got = body
		return 200, map[string]any{"UserConfirmed": false}
	})
	err := c.SignUp(context.Background(), PasswordPool{ID: "eu-west-1_P", ClientID: "c"},
		NewUser{Email: "ada@example.com", FirstName: "Ada", LastName: "Lovelace", Org: "Engines"}, "pw")
	if err != nil {
		t.Fatal(err)
	}
	attrs := map[string]string{}
	for _, a := range got["UserAttributes"].([]any) {
		m := a.(map[string]any)
		attrs[m["Name"].(string)] = m["Value"].(string)
	}
	if attrs["email"] != "ada@example.com" || attrs["custom:organization"] != "Engines" || attrs["phone_number"] != DefaultSignupPhone {
		t.Fatalf("attributes = %v", attrs)
	}
	err = c.SignUp(context.Background(), PasswordPool{ID: "eu-west-1_P", ClientID: "c"},
		NewUser{Email: "ada@example.com", Phone: "+353861234567"}, "pw")
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range got["UserAttributes"].([]any) {
		if m := a.(map[string]any); m["Name"] == "phone_number" && m["Value"] != "+353861234567" {
			t.Fatalf("phone_number = %v", m["Value"])
		}
	}
}

func TestIsTriggerError(t *testing.T) {
	err := &CognitoError{Type: "UserLambdaValidationException", Message: "PreSignUp failed with error x."}
	if !IsTriggerError(err, "PreSignUp") || IsTriggerError(err, "PreTokenGeneration") {
		t.Fatal("trigger not told apart")
	}
}
