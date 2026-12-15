package cli

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zalando/go-keyring"

	"github.com/bronto-community/bronto-cli/internal/api"
	"github.com/bronto-community/bronto-cli/internal/auth"
	"github.com/bronto-community/bronto-cli/internal/clierr"
	"github.com/bronto-community/bronto-cli/internal/secrets"
)

const signupTestKey = "bk_signup_test_key_0123456789"

// fakePool stands in for the user pool: SignUp records the account, and
// SignIn answers each call with the next of its scripted errors, then a
// token.
type fakePool struct {
	mu        sync.Mutex
	signUpErr error
	signIns   []error // answered in turn; a token once they run out
	users     []auth.NewUser
	passwords []string
	signInPw  []string
	onSignIn  func() // runs on each sign-in, outside the lock
}

func (f *fakePool) SignUp(_ context.Context, _ auth.PasswordPool, u auth.NewUser, pw string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.users = append(f.users, u)
	f.passwords = append(f.passwords, pw)
	return f.signUpErr
}

func (f *fakePool) SignIn(_ context.Context, _ auth.PasswordPool, _, pw string) (string, error) {
	if f.onSignIn != nil {
		f.onSignIn()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.signInPw = append(f.signInPw, pw)
	if len(f.signIns) > 0 {
		err := f.signIns[0]
		f.signIns = f.signIns[1:]
		return "", err
	}
	return "id-token-for-ada", nil
}

// fakeKeyAPI is the Bronto API: it creates one key for the ID token and
// accepts that key on the region probe.
type fakeKeyAPI struct {
	mu        sync.Mutex
	created   []map[string]any
	rejectKey bool // refuses the created key on the check
}

func (a *fakeKeyAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/api-keys":
		if r.Header.Get("Authorization") != "Bearer id-token-for-ada" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		a.mu.Lock()
		a.created = append(a.created, body)
		a.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"api_key": signupTestKey})
	case r.URL.Path == "/logs":
		a.mu.Lock()
		reject := a.rejectKey
		a.mu.Unlock()
		if reject || r.Header.Get("X-BRONTO-API-KEY") != signupTestKey {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"events":[]}`))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func headlessEnv(t *testing.T, pool *fakePool) *fakeKeyAPI {
	t.Helper()
	keyring.MockInit()
	stubVar(t, &secretLookup, secrets.Get)
	for _, v := range []string{"BRONTO_API_KEY", "BRONTO_PROFILE", "BRONTO_OUTPUT", "BRONTO_REGION", "BRONTO_APP_URL"} {
		t.Setenv(v, "")
	}
	t.Setenv("BRONTO_CONFIG_DIR", t.TempDir())
	t.Setenv(auth.UserPoolEnv, "eu-west-1_TestPool")
	t.Setenv(auth.UserPoolClientEnv, "test-client")
	keys := &fakeKeyAPI{}
	srv := httptest.NewServer(keys)
	t.Cleanup(srv.Close)
	t.Setenv("BRONTO_BASE_URL", srv.URL)
	stubVar(t, &newSignupCognito, func(auth.PasswordPool) signupCognito { return pool })
	stubVar(t, &signupPollInterval, time.Millisecond)
	stubVar(t, &signupProvisionInterval, time.Millisecond)
	stubVar(t, &stdinIsTTY, func() bool { return false })
	return keys
}

var headlessArgs = []string{"auth", "login", "--signup", "--headless", "--email", "ada@example.com",
	"--first-name", "Ada", "--last-name", "Lovelace", "--org-name", "Analytical Engines", "--region", "eu", "--accept-terms"}

// withoutKeychain makes the keychain fail, as on a machine without one: all
// that's stored then goes to the credentials file, where
// wantPasswordNotStored can read it.
func withoutKeychain(t *testing.T) {
	t.Helper()
	keyring.MockInitWithError(errors.New("no keychain here"))
	t.Cleanup(keyring.MockInit)
}

// wantPasswordNotStored fails if a generated password was written to any
// file under the config directory: it is only ever held in memory.
func wantPasswordNotStored(t *testing.T, pool *fakePool) {
	t.Helper()
	if len(pool.passwords) == 0 {
		t.Fatal("no sign-up was made, so there is no password to look for")
	}
	var stored []byte
	err := filepath.WalkDir(os.Getenv("BRONTO_CONFIG_DIR"), func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(path) //nolint:gosec // a file in the test's own temp dir
		stored = append(stored, b...)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, pw := range pool.passwords {
		if bytes.Contains(stored, []byte(pw)) {
			t.Fatal("the generated password was written to disk")
		}
	}
}

func TestHeadlessSignupStoresAKey(t *testing.T) {
	pool := &fakePool{signIns: []error{
		&auth.CognitoError{Type: "UserNotConfirmedException"},
		&auth.CognitoError{Type: "UserNotConfirmedException"},
		&auth.CognitoError{Type: "UserLambdaValidationException", Message: "PreTokenGeneration failed with error x."},
	}}
	keys := headlessEnv(t, pool)
	withoutKeychain(t)
	stdout, stderr, err := runCLI(t, append(headlessArgs, "-o", "table")...)
	if err != nil {
		t.Fatalf("signup: %v\n%s", err, stderr)
	}
	if got, _, err := secrets.Get("default"); err != nil || got != signupTestKey {
		t.Fatalf("stored credential = %q, %v\nstdout: %s\nstderr: %s", got, err, stdout, stderr)
	}
	wantPasswordNotStored(t, pool)
	if len(pool.users) != 1 || pool.users[0].Org != "Analytical Engines" || pool.users[0].FirstName != "Ada" {
		t.Fatalf("sign-ups = %+v", pool.users)
	}
	for _, pw := range pool.signInPw {
		if pw != pool.passwords[0] {
			t.Fatal("signed in with a different password from the one signed up with")
		}
	}
	if len(keys.created) != 1 {
		t.Fatalf("keys created = %v", keys.created)
	}
	if roles, _ := keys.created[0]["roles"].([]any); len(roles) != 3 {
		t.Errorf("key roles = %v", keys.created[0]["roles"])
	}
	all := stdout + stderr
	for _, secret := range []string{pool.passwords[0], signupTestKey, "id-token-for-ada"} {
		if strings.Contains(all, secret) {
			t.Fatalf("output shows a secret:\n%s", all)
		}
	}
	for _, want := range []string{"Check your email", "Setting up your organization", "Welcome to Bronto, Ada"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr lacks %q:\n%s", want, stderr)
		}
	}
}

func TestHeadlessSignupMachineOutput(t *testing.T) {
	headlessEnv(t, &fakePool{})
	stdout, stderr, err := runCLI(t, append(headlessArgs, "-o", "json")...)
	if err != nil {
		t.Fatalf("signup: %v\n%s", err, stderr)
	}
	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], `"awaiting_verification"`) || !strings.Contains(lines[1], `"signed_up"`) {
		t.Fatalf("stdout = %q", stdout)
	}
}

func TestHeadlessSignupExistingEmail(t *testing.T) {
	pool := &fakePool{signUpErr: &auth.CognitoError{Type: "UserLambdaValidationException",
		Message: "PreSignUp failed with error There was an issue provisioning your account."}}
	keys := headlessEnv(t, pool)
	_, _, err := runCLI(t, headlessArgs...)
	_ = wantCLIErr(t, err, "auth_account_exists", 3)
	if len(pool.signInPw) != 0 || len(keys.created) != 0 {
		t.Fatal("signed in or created a key for an account that was there before")
	}
	if _, _, err := secrets.Get("default"); err == nil {
		t.Error("stored a credential")
	}
}

// A refusal that says why (an email domain the environment doesn't accept)
// is shown as it is, not as an account that exists.
func TestHeadlessSignupRefusedDomain(t *testing.T) {
	pool := &fakePool{signUpErr: &auth.CognitoError{Type: "UserLambdaValidationException",
		Message: "PreSignUp failed with error Cannot register users with username ada@example.com. Visit app.bronto.io for public access."}}
	headlessEnv(t, pool)
	_, _, err := runCLI(t, headlessArgs...)
	ce := wantCLIErr(t, err, "auth_signup_failed", 3)
	if !strings.HasPrefix(ce.Message, "Cannot register users with username ada@example.com.") {
		t.Errorf("message = %q", ce.Message)
	}
}

// A wait that ends without a sign-in leaves nothing of the password behind,
// and says how into the account.
func TestHeadlessSignupTimeoutKeepsNoPassword(t *testing.T) {
	pool := &fakePool{signIns: []error{&auth.CognitoError{Type: "UserNotConfirmedException"}}}
	headlessEnv(t, pool)
	withoutKeychain(t)
	stubVar(t, &signupPollInterval, time.Hour)
	_, _, err := runCLI(t, append(headlessArgs, "--wait", "50ms")...)
	ce := wantCLIErr(t, err, "timeout", 5)
	wantPasswordNotStored(t, pool)
	if !strings.Contains(ce.Hint, "Forgot password") || ce.Retryable {
		t.Fatalf("hint %q, retryable %v", ce.Hint, ce.Retryable)
	}
}

func TestHeadlessSignupRefusesAProfileInUse(t *testing.T) {
	pool := &fakePool{}
	headlessEnv(t, pool)
	if _, err := secrets.Store("default", "bk_existing"); err != nil {
		t.Fatal(err)
	}
	_, _, err := runCLI(t, headlessArgs...)
	_ = wantCLIErr(t, err, "usage_profile_in_use", 2)
	if len(pool.users) != 0 {
		t.Fatal("signed up anyway")
	}
}

// With --force, the profile's credentials are replaced only once the new
// key exists: a sign-up that doesn't finish leaves them as they were.
func TestHeadlessSignupForceReplacesOnlyWhenDone(t *testing.T) {
	unverified := make([]error, 10000)
	for i := range unverified {
		unverified[i] = &auth.CognitoError{Type: "UserNotConfirmedException"}
	}
	pool := &fakePool{signIns: unverified}
	headlessEnv(t, pool)
	if _, err := secrets.Store("default", "bk_existing"); err != nil {
		t.Fatal(err)
	}
	forced := append(append([]string{}, headlessArgs...), "--force")

	_, _, err := runCLI(t, append(forced, "--wait", "50ms")...)
	_ = wantCLIErr(t, err, "timeout", 5)
	if got, _, err := secrets.Get("default"); err != nil || got != "bk_existing" {
		t.Fatalf("after an unfinished sign-up the profile holds %q, %v", got, err)
	}

	pool.mu.Lock()
	pool.signIns = nil // the email is verified now
	pool.mu.Unlock()
	if _, stderr, err := runCLI(t, forced...); err != nil {
		t.Fatalf("finishing the sign-up: %v\n%s", err, stderr)
	}
	if got, _, err := secrets.Get("default"); err != nil || got != signupTestKey {
		t.Fatalf("after the sign-up finished the profile holds %q, %v", got, err)
	}
}

// Credentials stored for the profile while the sign-up waited (another run
// finished first) stop this one before it creates a key.
func TestHeadlessSignupProfileTakenWhileWaiting(t *testing.T) {
	pool := &fakePool{onSignIn: func() { _, _ = secrets.Store("default", "bk_other_run") }}
	keys := headlessEnv(t, pool)
	_, _, err := runCLI(t, headlessArgs...)
	_ = wantCLIErr(t, err, "usage_profile_in_use", 2)
	if len(keys.created) != 0 {
		t.Fatalf("created a key anyway: %v", keys.created)
	}
	if got, _, _ := secrets.Get("default"); got != "bk_other_run" {
		t.Fatalf("profile holds %q", got)
	}
}

// The key is created under the profile's lock: while another process holds
// it, no key is created, and the sign-up only goes ahead once it's free.
func TestHeadlessSignupCreatesTheKeyUnderTheProfileLock(t *testing.T) {
	keys := headlessEnv(t, &fakePool{})
	unlock, err := secrets.LockProfile(context.Background(), "default")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, _, err := runCLI(t, headlessArgs...)
		done <- err
	}()
	time.Sleep(300 * time.Millisecond)
	keys.mu.Lock()
	early := len(keys.created)
	keys.mu.Unlock()
	unlock()
	if err := <-done; err != nil {
		t.Fatalf("signup: %v", err)
	}
	if early != 0 {
		t.Fatal("created a key while another process held the profile's lock")
	}
	if len(keys.created) != 1 {
		t.Fatalf("keys created = %d", len(keys.created))
	}
}

func TestHeadlessSignupUsage(t *testing.T) {
	headlessEnv(t, &fakePool{})
	for _, tc := range []struct {
		args []string
		code string
	}{
		{[]string{"auth", "login", "--headless"}, "usage_invalid_flags"},
		{[]string{"auth", "login", "--email", "ada@example.com"}, "usage_invalid_flags"},
		{[]string{"auth", "login", "--signup", "--headless", "--no-browser"}, "usage_conflicting_flags"},
		{[]string{"auth", "login", "--signup", "--headless", "--email", "ada@example.com"}, "usage_missing_flag"},
		{[]string{"auth", "login", "--signup", "--headless", "--email", "ada", "--first-name", "A"}, "usage_invalid_flag"},
		{headlessArgs[:len(headlessArgs)-1], "usage_missing_flag"}, // no --accept-terms and no terminal
		{[]string{"auth", "login", "--phone", "+353861234567"}, "usage_invalid_flags"},
		{append(append([]string{}, headlessArgs...), "--phone", "086 123 4567"), "usage_invalid_flag"},
	} {
		_, _, err := runCLI(t, tc.args...)
		_ = wantCLIErr(t, err, tc.code, 2)
	}
}

func TestShortDuration(t *testing.T) {
	for d, want := range map[time.Duration]string{
		30 * time.Minute: "30m", time.Hour: "1h", 90 * time.Second: "1m30s", 45 * time.Second: "45s",
	} {
		if got := shortDuration(d); got != want {
			t.Errorf("shortDuration(%v) = %q, want %q", d, got, want)
		}
	}
}

// A dry run creates no account, sends no email and stores nothing.
func TestHeadlessSignupDryRunChangesNothing(t *testing.T) {
	pool := &fakePool{}
	keys := headlessEnv(t, pool)
	stdout, stderr, err := runCLI(t, append(headlessArgs, "--dry-run", "-o", "json")...)
	if err != nil {
		t.Fatalf("dry run: %v\n%s", err, stderr)
	}
	if len(pool.users) != 0 || len(pool.signInPw) != 0 || len(keys.created) != 0 {
		t.Fatalf("sign-ups %d, sign-ins %d, keys %d", len(pool.users), len(pool.signInPw), len(keys.created))
	}
	if _, _, err := secrets.Get("default"); err == nil {
		t.Error("stored a credential")
	}
	if !strings.Contains(stdout, `"dry_run"`) {
		t.Errorf("stdout = %s", stdout)
	}
	// Without --dry-run, the same command signs up.
	if _, stderr, err := runCLI(t, headlessArgs...); err != nil || len(pool.users) != 1 {
		t.Fatalf("sign-up: %v, %d sign-ups\n%s", err, len(pool.users), stderr)
	}
}

// A second sign-up in the same profile while one runs is refused at once,
// before it creates an account.
func TestHeadlessSignupRefusesASecondRunInTheProfile(t *testing.T) {
	pool := &fakePool{}
	headlessEnv(t, pool)
	unlock, err := secrets.LockOnce(context.Background(), signupLockName("default"))
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = runCLI(t, headlessArgs...)
	_ = wantCLIErr(t, err, "auth_signup_in_progress", 3)
	if len(pool.users) != 0 {
		t.Fatalf("sign-ups %d", len(pool.users))
	}
	// Once the first run is done, a rerun goes ahead.
	unlock()
	if _, stderr, err := runCLI(t, headlessArgs...); err != nil {
		t.Fatalf("rerun: %v\n%s", err, stderr)
	}
}

// A sign-in refused after the account was created ends the wait, keeps no
// password, and says how into the account.
func TestHeadlessSignupReportsALockout(t *testing.T) {
	pool := &fakePool{
		signIns: []error{&auth.CognitoError{Type: "NotAuthorizedException", Message: "Password attempts exceeded"}},
	}
	headlessEnv(t, pool)
	withoutKeychain(t)
	_, _, err := runCLI(t, headlessArgs...)
	ce := wantCLIErr(t, err, "auth_signup_failed", 3)
	wantPasswordNotStored(t, pool)
	if !strings.Contains(ce.Hint, "Forgot password") {
		t.Fatalf("hint %q", ce.Hint)
	}
}

// An email that has an account isn't taken over: a rerun after a sign-up
// that didn't finish is refused, and says how into that account.
func TestHeadlessSignupRerunFindsTheAccount(t *testing.T) {
	pool := &fakePool{signUpErr: &auth.CognitoError{Type: "UsernameExistsException"}}
	keys := headlessEnv(t, pool)
	_, _, err := runCLI(t, headlessArgs...)
	ce := wantCLIErr(t, err, "auth_account_exists", 3)
	if len(pool.signInPw) != 0 || len(keys.created) != 0 || !strings.Contains(ce.Hint, "Forgot password") {
		t.Fatalf("sign-ins %d, keys %d, hint %q", len(pool.signInPw), len(keys.created), ce.Hint)
	}
}

// A network failure, throttling or a Cognito outage while waiting is
// retried until the wait ends; the sign-up then finishes as usual.
func TestHeadlessSignupWaitsOutAnOutage(t *testing.T) {
	pool := &fakePool{signIns: []error{
		clierr.New("network_error", "connection reset").WithRetryable(),
		&auth.CognitoError{Type: "TooManyRequestsException", Message: "Rate exceeded"},
		&auth.CognitoError{Type: "503 Service Unavailable"},
		&auth.CognitoError{Type: "UserNotConfirmedException"},
	}}
	headlessEnv(t, pool)
	_, stderr, err := runCLI(t, headlessArgs...)
	if err != nil {
		t.Fatalf("signup: %v\n%s", err, stderr)
	}
	if got, _, _ := secrets.Get("default"); got != signupTestKey || len(pool.signInPw) != 5 {
		t.Fatalf("stored %q after %d sign-ins", got, len(pool.signInPw))
	}
	if strings.Count(stderr, "Can't sign in right now") != 1 {
		t.Errorf("stderr = %s", stderr)
	}
}

// A wait that ends during an outage says so, rather than blaming the email
// verification.
func TestHeadlessSignupTimeoutDuringAnOutage(t *testing.T) {
	outage := make([]error, 1000)
	for i := range outage {
		outage[i] = &auth.CognitoError{Type: "503 Service Unavailable"}
	}
	headlessEnv(t, &fakePool{signIns: outage})
	_, _, err := runCLI(t, append(headlessArgs, "--wait", "50ms")...)
	ce := wantCLIErr(t, err, "timeout", 5)
	if !strings.Contains(ce.Message, "503 Service Unavailable") {
		t.Fatalf("message = %q", ce.Message)
	}
}

// Refusals about the account itself still end the wait at once.
func TestHeadlessSignupStopsOnAnAccountRefusal(t *testing.T) {
	pool := &fakePool{signIns: []error{&auth.CognitoError{Type: "UserNotFoundException", Message: "User does not exist."}}}
	headlessEnv(t, pool)
	_, _, err := runCLI(t, headlessArgs...)
	_ = wantCLIErr(t, err, "auth_signup_failed", 3)
	if len(pool.signInPw) != 1 {
		t.Fatalf("sign-ins = %d", len(pool.signInPw))
	}
}

// An interrupt exits without printing its error, so the way into the
// account is printed on stderr.
func TestHeadlessSignupInterruptSaysHowIntoTheAccount(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The sign-in fails with an ordinary error: only the cancelled command
	// context says this is an interrupt.
	pool := &fakePool{signIns: []error{errors.New("connection reset")}, onSignIn: cancel}
	headlessEnv(t, pool)
	withoutKeychain(t)
	_, stderr, err := runCLIContext(t, ctx, headlessArgs...)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	wantPasswordNotStored(t, pool)
	if !strings.Contains(stderr, "Forgot password") {
		t.Fatalf("stderr: %s", stderr)
	}
}

// Any failure after the account exists says so, not only a typed one: here
// the credentials file can't take the key.
func TestHeadlessSignupUntypedFailureKeepsTheRecoveryHint(t *testing.T) {
	pool := &fakePool{onSignIn: func() {
		// A directory where the credentials file goes: reading it fails, as
		// does writing the key into it.
		_ = os.MkdirAll(filepath.Join(os.Getenv("BRONTO_CONFIG_DIR"), "bronto", "credentials"), 0o700)
	}}
	headlessEnv(t, pool)
	withoutKeychain(t)
	_, _, err := runCLI(t, headlessArgs...)
	ce := wantCLIErr(t, err, "signup_unfinished", 1)
	if !strings.Contains(ce.Hint, "Forgot password") || !strings.Contains(ce.Hint, "ada@example.com") {
		t.Fatalf("hint %q", ce.Hint)
	}
	if ce.Message == "" || errors.Unwrap(ce) == nil || errors.Unwrap(ce).Error() != ce.Message {
		t.Fatalf("the cause is lost: %q, %v", ce.Message, errors.Unwrap(ce))
	}
}

// A bare "429 Too Many Requests" from a throttle or gateway is retried like
// a 5xx.
func TestHeadlessSignupRetriesABareTooManyRequests(t *testing.T) {
	throttled := make([]error, 1000)
	for i := range throttled {
		throttled[i] = &auth.CognitoError{Type: "429 Too Many Requests"}
	}
	headlessEnv(t, &fakePool{signIns: throttled})
	_, stderr, err := runCLI(t, append(headlessArgs, "--wait", "50ms")...)
	ce := wantCLIErr(t, err, "timeout", 5)
	if !strings.Contains(ce.Message, "429 Too Many Requests") || !strings.Contains(stderr, "retrying") {
		t.Fatalf("message %q\nstderr: %s", ce.Message, stderr)
	}
}

// A certificate that isn't trusted can't be fixed by waiting: the wait stops
// at once.
func TestHeadlessSignupStopsOnAPermanentNetworkError(t *testing.T) {
	cause := &url.Error{Op: "Post", URL: "https://cognito-idp.example", Err: x509.UnknownAuthorityError{}}
	failing := make([]error, 1000)
	for i := range failing {
		failing[i] = api.ClassifyTransportError(context.Background(), cause)
	}
	pool := &fakePool{signIns: failing}
	headlessEnv(t, pool)
	_, _, err := runCLI(t, append(headlessArgs, "--wait", "1m")...)
	ce := wantCLIErr(t, err, "network_error", 1)
	if ce.Retryable || !strings.Contains(ce.Hint, "Forgot password") {
		t.Fatalf("%#v", ce)
	}
	if len(pool.signInPw) != 1 {
		t.Fatalf("%d sign-ins, want 1", len(pool.signInPw))
	}
}

// A request that times out is an outage like any other: it's retried, it
// doesn't claim the email was verified, and a wait that ends during it says
// so.
func TestHeadlessSignupTreatsRequestTimeoutsAsAnOutage(t *testing.T) {
	timeouts := make([]error, 1000)
	for i := range timeouts {
		timeouts[i] = clierr.New("timeout", "request timed out").WithRetryable()
	}
	headlessEnv(t, &fakePool{signIns: timeouts})
	_, stderr, err := runCLI(t, append(headlessArgs, "--wait", "50ms")...)
	ce := wantCLIErr(t, err, "timeout", 5)
	if !strings.Contains(ce.Message, "request timed out") || strings.Contains(stderr, "Email verified") {
		t.Fatalf("message %q\nstderr: %s", ce.Message, stderr)
	}
}

// Once the key is stored the profile works: a failure after that, such as
// the key check, doesn't send anyone to reset the password.
func TestHeadlessSignupNoResetHintOnceTheKeyIsStored(t *testing.T) {
	pool := &fakePool{}
	keys := headlessEnv(t, pool)
	keys.rejectKey = true
	stubVar(t, &signupKeyCheckWait, 10*time.Millisecond)
	_, stderr, err := runCLI(t, headlessArgs...)
	if err == nil {
		t.Fatal("the refused key passed its check")
	}
	if got, _, _ := secrets.Get("default"); got != signupTestKey {
		t.Fatalf("stored credential = %q", got)
	}
	var ce *clierr.Error
	if (errors.As(err, &ce) && strings.Contains(ce.Hint, "Forgot password")) || strings.Contains(stderr, "Forgot password") {
		t.Fatalf("hint %v\nstderr: %s", ce, stderr)
	}
}
