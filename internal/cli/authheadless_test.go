package cli

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zalando/go-keyring"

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
	mu      sync.Mutex
	created []map[string]any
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
		if r.Header.Get("X-BRONTO-API-KEY") != signupTestKey {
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

// adaSignup is the record a sign-up with headlessArgs keeps, holding password
// or, once its API key is created, key: here one just left by a run that was
// killed.
func adaSignup(password, key string) signupRecord {
	return signupRecord{Email: "ada@example.com", FirstName: "Ada", LastName: "Lovelace",
		Org: "Analytical Engines", Region: "eu", Password: password, Key: key, Created: timeNow().Unix()}
}

func storeSignup(t *testing.T, rec signupRecord) {
	t.Helper()
	if err := saveSignup("default", rec); err != nil {
		t.Fatal(err)
	}
}

func storedSignup(t *testing.T) (signupRecord, bool) {
	t.Helper()
	rec, found, err := loadSignup("default")
	if err != nil {
		t.Fatal(err)
	}
	return rec, found
}

func TestHeadlessSignupStoresAKey(t *testing.T) {
	pool := &fakePool{signIns: []error{
		&auth.CognitoError{Type: "UserNotConfirmedException"},
		&auth.CognitoError{Type: "UserNotConfirmedException"},
		&auth.CognitoError{Type: "UserLambdaValidationException", Message: "PreTokenGeneration failed with error x."},
	}}
	keys := headlessEnv(t, pool)
	stdout, stderr, err := runCLI(t, append(headlessArgs, "-o", "table")...)
	if err != nil {
		t.Fatalf("signup: %v\n%s", err, stderr)
	}
	if got, _, err := secrets.Get("default"); err != nil || got != signupTestKey {
		t.Fatalf("stored credential = %q, %v\nstdout: %s\nstderr: %s", got, err, stdout, stderr)
	}
	if _, _, err := secrets.Get(signupAccount("default")); err == nil {
		t.Error("the generated password is still stored after the key was")
	}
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
	if _, _, err := secrets.Get(signupAccount("default")); err == nil {
		t.Error("kept a password that belongs to no account")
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
	if _, _, err := secrets.Get(signupAccount("default")); err == nil {
		t.Error("kept a password that belongs to no account")
	}
}

// A wait that ends without a sign-in drops the generated password rather
// than leave it for a rerun that may not come, and says how into the account.
func TestHeadlessSignupTimeoutDropsThePassword(t *testing.T) {
	pool := &fakePool{signIns: []error{&auth.CognitoError{Type: "UserNotConfirmedException"}}}
	headlessEnv(t, pool)
	stubVar(t, &signupPollInterval, time.Hour)
	_, _, err := runCLI(t, append(headlessArgs, "--wait", "50ms")...)
	ce := wantCLIErr(t, err, "timeout", 5)
	if _, found := storedSignup(t); found {
		t.Fatal("the password was kept after the wait ended")
	}
	if !strings.Contains(ce.Hint, "Forgot password") || ce.Retryable {
		t.Fatalf("hint %q, retryable %v", ce.Hint, ce.Retryable)
	}
}

// A run killed outright can't clean up: its password is kept, and a rerun
// finds the account (it exists now) and finishes it with that password.
func TestHeadlessSignupResumesAfterAKill(t *testing.T) {
	pool := &fakePool{signUpErr: &auth.CognitoError{Type: "UsernameExistsException"}}
	headlessEnv(t, pool)
	storeSignup(t, adaSignup("killed-runs-password", ""))
	if _, stderr, err := runCLI(t, headlessArgs...); err != nil {
		t.Fatalf("rerun: %v\n%s", err, stderr)
	}
	if pool.passwords[0] != "killed-runs-password" || pool.signInPw[len(pool.signInPw)-1] != "killed-runs-password" {
		t.Fatal("the rerun used a new password")
	}
	if got, _, _ := secrets.Get("default"); got != signupTestKey {
		t.Fatalf("stored credential = %q", got)
	}
}

// A password left by a killed run is kept only for a day: after that, any
// command that reads it deletes it.
func TestHeadlessSignupPasswordExpires(t *testing.T) {
	headlessEnv(t, &fakePool{})
	stale := adaSignup("old", "")
	stale.Created = timeNow().Add(-signupPasswordTTL - time.Minute).Unix()
	storeSignup(t, stale)
	stdout, _, _ := runCLI(t, "auth", "status", "-o", "json")
	if strings.Contains(stdout, "not finished") {
		t.Fatalf("status = %s", stdout)
	}
	if _, _, err := secrets.Get(signupAccount("default")); err == nil {
		t.Fatal("an expired password is still stored")
	}
}

// A password left from an earlier attempt, for an email whose account was
// there already, is refused at sign-in: that's an existing account, not a
// sign-up to finish, so the leftover is dropped instead of retried.
func TestHeadlessSignupDropsAPasswordThatIsntTheAccounts(t *testing.T) {
	pool := &fakePool{
		signUpErr: &auth.CognitoError{Type: "UsernameExistsException"},
		signIns:   []error{&auth.CognitoError{Type: "NotAuthorizedException", Message: "Incorrect username or password."}},
	}
	keys := headlessEnv(t, pool)
	storeSignup(t, adaSignup("left-over", ""))
	_, _, err := runCLI(t, headlessArgs...)
	_ = wantCLIErr(t, err, "auth_account_exists", 3)
	if _, _, err := secrets.Get(signupAccount("default")); err == nil {
		t.Error("kept the leftover password")
	}
	if len(pool.signInPw) != 1 || len(keys.created) != 0 {
		t.Fatalf("sign-ins %d, keys %d", len(pool.signInPw), len(keys.created))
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
	if _, _, err := secrets.Get(signupAccount("default")); err == nil {
		t.Error("stored a password")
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
// and leaves the first one's record alone.
func TestHeadlessSignupRefusesASecondRunInTheProfile(t *testing.T) {
	pool := &fakePool{}
	headlessEnv(t, pool)
	unlock, err := secrets.LockOnce(context.Background(), signupLockName("default"))
	if err != nil {
		t.Fatal(err)
	}
	storeSignup(t, adaSignup("first-runs-password", ""))
	_, _, err = runCLI(t, headlessArgs...)
	_ = wantCLIErr(t, err, "auth_signup_in_progress", 3)
	if rec, _ := storedSignup(t); rec.Password != "first-runs-password" || len(pool.users) != 0 {
		t.Fatalf("record %+v, sign-ups %d", rec, len(pool.users))
	}
	// Once the first run is done, a rerun goes ahead.
	unlock()
	if _, stderr, err := runCLI(t, headlessArgs...); err != nil {
		t.Fatalf("rerun: %v\n%s", err, stderr)
	}
}

// Interrupted after the key was stored, a rerun finishes the sign-up with
// that key: no new account or key. A key the sign-up didn't store still
// makes the profile in use.
func TestHeadlessSignupFinishesWithTheStoredKey(t *testing.T) {
	pool := &fakePool{}
	keys := headlessEnv(t, pool)
	if _, err := secrets.Store("default", "bk_someone_elses"); err != nil {
		t.Fatal(err)
	}
	storeSignup(t, adaSignup("", signupTestKey))
	_, _, err := runCLI(t, headlessArgs...)
	_ = wantCLIErr(t, err, "usage_profile_in_use", 2)

	if _, err := secrets.Store("default", signupTestKey); err != nil {
		t.Fatal(err)
	}
	if _, stderr, err := runCLI(t, headlessArgs...); err != nil {
		t.Fatalf("rerun: %v\n%s", err, stderr)
	}
	if len(pool.users) != 0 || len(pool.signInPw) != 0 || len(keys.created) != 0 {
		t.Fatalf("sign-ups %d, sign-ins %d, keys %d", len(pool.users), len(pool.signInPw), len(keys.created))
	}
	if _, found := storedSignup(t); found {
		t.Error("the sign-up is still remembered once finished")
	}
}

// Interrupted after the key was created and recorded but before the profile
// got it, a rerun stores the recorded key and finishes: no new account or key.
func TestHeadlessSignupFinishesWithARecordedKey(t *testing.T) {
	pool := &fakePool{}
	keys := headlessEnv(t, pool)
	storeSignup(t, adaSignup("", signupTestKey))
	if _, stderr, err := runCLI(t, headlessArgs...); err != nil {
		t.Fatalf("rerun: %v\n%s", err, stderr)
	}
	if stored, _, err := secrets.Get("default"); err != nil || stored != signupTestKey {
		t.Fatalf("the profile didn't get the recorded key: %v", err)
	}
	if len(pool.users) != 0 || len(pool.signInPw) != 0 || len(keys.created) != 0 {
		t.Fatalf("sign-ups %d, sign-ins %d, keys %d", len(pool.users), len(pool.signInPw), len(keys.created))
	}
	if _, found := storedSignup(t); found {
		t.Error("the sign-up is still remembered once finished")
	}
}

// A lockout is also a NotAuthorizedException, but says nothing about whose
// password it is: it's reported as a lockout of this sign-up's account, not
// as someone else's account. Like every ending without a sign-in, it drops
// the password.
func TestHeadlessSignupReportsALockout(t *testing.T) {
	pool := &fakePool{
		signUpErr: &auth.CognitoError{Type: "UsernameExistsException"},
		signIns:   []error{&auth.CognitoError{Type: "NotAuthorizedException", Message: "Password attempts exceeded"}},
	}
	headlessEnv(t, pool)
	storeSignup(t, adaSignup("ours", ""))
	_, _, err := runCLI(t, headlessArgs...)
	ce := wantCLIErr(t, err, "auth_signup_failed", 3)
	if _, found := storedSignup(t); found || !strings.Contains(ce.Hint, "Forgot password") {
		t.Fatalf("record kept %v, hint %q", found, ce.Hint)
	}
}

// A rerun with other details would quietly finish the first sign-up, whose
// account has the first details: it's refused, and the first is kept. With
// --force the first is dropped and the new one starts afresh.
func TestHeadlessSignupRefusesOtherDetailsUnlessForced(t *testing.T) {
	pool := &fakePool{}
	headlessEnv(t, pool)
	storeSignup(t, adaSignup("first", ""))
	other := slices.Clone(headlessArgs)
	other[slices.Index(other, "Analytical Engines")] = "Difference Engines"

	_, _, err := runCLI(t, other...)
	_ = wantCLIErr(t, err, "auth_signup_pending", 3)
	if rec, _ := storedSignup(t); rec.Password != "first" || len(pool.users) != 0 {
		t.Fatalf("record %+v, sign-ups %d", rec, len(pool.users))
	}

	if _, stderr, err := runCLI(t, append(other, "--force")...); err != nil {
		t.Fatalf("forced: %v\n%s", err, stderr)
	}
	if len(pool.users) != 1 || pool.users[0].Org != "Difference Engines" || pool.passwords[0] == "first" {
		t.Fatalf("sign-ups %+v", pool.users)
	}
}

// Logging out of the profile drops an unfinished sign-up and its password,
// saying how to get into that account; status reports it until then.
func TestLogoutDropsAnUnfinishedSignup(t *testing.T) {
	headlessEnv(t, &fakePool{})
	storeSignup(t, adaSignup("pending", ""))

	stdout, _, err := runCLI(t, "auth", "status", "-o", "json")
	ce := wantCLIErr(t, err, "auth_status_not_ok", 3)
	if !strings.Contains(stdout, "sign-up for ada@example.com not finished") || !strings.Contains(ce.Hint, "--headless") {
		t.Fatalf("status = %s, hint %q", stdout, ce.Hint)
	}

	_, stderr, err := runCLI(t, "auth", "logout")
	if err != nil {
		t.Fatalf("logout: %v\n%s", err, stderr)
	}
	if _, found := storedSignup(t); found {
		t.Fatal("logout kept the unfinished sign-up")
	}
	if !strings.Contains(stderr, "Forgot password") || strings.Contains(stderr, "pending") {
		t.Fatalf("stderr = %s", stderr)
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
// verification, and drops the password like any other ending.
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
	if _, found := storedSignup(t); found {
		t.Fatal("the password was kept after the wait ended")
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
// account is printed on stderr when the password is dropped.
func TestHeadlessSignupInterruptSaysHowIntoTheAccount(t *testing.T) {
	headlessEnv(t, &fakePool{signIns: []error{context.Canceled}})
	_, stderr, err := runCLI(t, headlessArgs...)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if _, found := storedSignup(t); found || !strings.Contains(stderr, "Forgot password") {
		t.Fatalf("record kept %v, stderr: %s", found, stderr)
	}
}

// A password record from v0.11.0, which didn't date it, is kept for a day
// from when it's first read, not taken as decades old and deleted.
func TestHeadlessSignupDatesAnUndatedRecord(t *testing.T) {
	headlessEnv(t, &fakePool{})
	old := adaSignup("from-v0.11.0", "")
	old.Created = 0
	storeSignup(t, old)
	stdout, _, _ := runCLI(t, "auth", "status", "-o", "json")
	if !strings.Contains(stdout, "not finished") {
		t.Fatalf("status = %s", stdout)
	}
	if rec, found := storedSignup(t); !found || rec.Password != "from-v0.11.0" || rec.Created == 0 {
		t.Fatalf("record = %+v, found %v", rec, found)
	}
}
