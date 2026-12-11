package cli

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/bronto-community/bronto-cli/internal/api"
	"github.com/bronto-community/bronto-cli/internal/auth"
	"github.com/bronto-community/bronto-cli/internal/clierr"
	"github.com/bronto-community/bronto-cli/internal/config"
	"github.com/bronto-community/bronto-cli/internal/output"
	"github.com/bronto-community/bronto-cli/internal/secrets"
	"github.com/bronto-community/bronto-cli/internal/termsafe"
	"github.com/bronto-community/bronto-cli/internal/version"
)

// 'bronto auth login --signup --headless' creates a Bronto account with no
// browser on this machine: it signs up with Cognito directly, waits for the
// person to click the verification link (on any device), signs in once with
// a generated password and stores a new API key as the profile.

const signupTermsURL = "https://www.bronto.io/legal/terms"

// headlessWaitDefault is how long to wait for the verification link when
// --wait isn't given: an email takes longer to reach than a browser tab.
const headlessWaitDefault = 30 * time.Minute

var (
	// newSignupCognito returns the Cognito client for a password pool. Seam for tests.
	newSignupCognito = func(p auth.PasswordPool) signupCognito { return auth.NewPoolCognito(p) }
	// signupPollInterval is how often the wait retries the sign-in. Seam for tests.
	signupPollInterval = 3 * time.Second
	// signupProvisionInterval is the gentler retry while the organization is
	// set up.
	signupProvisionInterval = 10 * time.Second
	// signupKeyCheckWait bounds the retries of the new key's first check: a
	// brand-new key can be refused for a moment.
	signupKeyCheckWait = 10 * time.Second
)

type signupCognito interface {
	SignUp(ctx context.Context, p auth.PasswordPool, u auth.NewUser, password string) error
	SignIn(ctx context.Context, p auth.PasswordPool, email, password string) (string, error)
}

type headlessSignupOpts struct {
	user        auth.NewUser
	acceptTerms bool
}

func addHeadlessSignupFlags(cmd *cobra.Command, o *headlessSignupOpts) {
	f := cmd.Flags()
	f.StringVar(&o.user.Email, "email", "", "the email address: with --headless it signs up with it (and gets a verification link); in the browser it's pre-filled")
	f.StringVar(&o.user.FirstName, "first-name", "", "with --headless: your first name")
	f.StringVar(&o.user.LastName, "last-name", "", "with --headless: your last name")
	f.StringVar(&o.user.Org, "org-name", "", "with --headless: the name of the organization to create")
	f.StringVar(&o.user.Phone, "phone", "", "with --headless: a phone number in international format, e.g. +353861234567 (optional)")
	f.BoolVar(&o.acceptTerms, "accept-terms", false, "with --headless: accept the terms of service ("+signupTermsURL+")")
}

// signupRecord is what an unfinished headless sign-up keeps for its profile,
// in the keychain or the owner-only credentials file, so that a run killed
// before it could clean up can be picked up again: the details it was
// started with, its generated password until the first sign-in, then the API
// key until the profile has it. There is one per profile, so 'auth logout'
// and 'auth status' find it, and a rerun with other details is refused
// rather than quietly finishing the first sign-up. It is deleted once the
// sign-up finishes; its password also when the wait ends without one, and
// after signupPasswordTTL when nothing could delete it.
type signupRecord struct {
	Email     string `json:"email"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
	Org       string `json:"org"`
	Phone     string `json:"phone,omitempty"`
	Region    string `json:"region"`
	Password  string `json:"password,omitempty"`
	Key       string `json:"key,omitempty"`
	// Created is when the password was generated, in Unix seconds.
	Created int64 `json:"created"`
}

// signupPasswordTTL is how long a password left by a run that was killed is
// kept for a rerun. Cognito's verification link lasts a day too.
const signupPasswordTTL = 24 * time.Hour

func signupAccount(profile string) string { return profile + "/signup" }

// loadSignup reads the profile's unfinished sign-up. found is false when
// there is none; a record that can't be read is an error.
func loadSignup(profile string) (rec signupRecord, found bool, err error) {
	raw, _, err := secrets.Get(signupAccount(profile))
	if errors.Is(err, secrets.ErrNotFound) {
		return rec, false, nil
	}
	if err != nil {
		return rec, false, err
	}
	if json.Unmarshal([]byte(raw), &rec) != nil || rec.Email == "" {
		return rec, false, clierr.New("auth_signup_unreadable",
			fmt.Sprintf("the unfinished sign-up stored for profile %q can't be read", profile)).
			WithHint("Run 'bronto auth logout' to discard it, then sign up again.")
	}
	// A record from a version that didn't date it (v0.11.0, whose timeout
	// told people to rerun) gets its day from the first time it's read.
	if rec.Password != "" && rec.Created == 0 {
		rec.Created = timeNow().Unix()
		if err := saveSignup(profile, rec); err != nil {
			return signupRecord{}, false, err
		}
	}
	if rec.Password != "" && timeNow().Sub(time.Unix(rec.Created, 0)) > signupPasswordTTL {
		if err := secrets.Delete(signupAccount(profile)); err != nil {
			return signupRecord{}, false, err
		}
		return signupRecord{}, false, nil
	}
	return rec, true, nil
}

func saveSignup(profile string, rec signupRecord) error {
	b, err := json.Marshal(rec) //nolint:gosec // stored only in the keychain or the owner-only credentials file, never printed
	if err != nil {
		return err
	}
	_, err = secrets.Store(signupAccount(profile), string(b))
	return err
}

// matches reports whether a sign-up asks for the account rec was started for.
func (rec signupRecord) matches(u auth.NewUser, region string) bool {
	return strings.EqualFold(rec.Email, u.Email) && rec.FirstName == u.FirstName && rec.LastName == u.LastName &&
		rec.Org == u.Org && rec.Phone == u.Phone && rec.Region == region
}

func runHeadlessSignup(cmd *cobra.Command, b browserLoginOpts, o headlessSignupOpts) (err error) {
	if !b.signup {
		return clierr.New("usage_invalid_flags", "--headless only creates accounts: add --signup").
			WithHint("To sign in to an account that exists, use 'bronto auth login --browser', or a key with --key-stdin.")
	}
	if b.browser || b.noBrowser || b.portSet {
		return clierr.New("usage_conflicting_flags", "--headless can't be combined with --browser, --no-browser or --port")
	}
	if b.wait <= 0 {
		return clierr.New("usage_invalid_flags", "--wait must be positive")
	}
	wait := b.wait
	if !cmd.Flags().Changed("wait") {
		wait = headlessWaitDefault
	}
	// No stored session is loaded or refreshed: a sign-up signs in by itself,
	// and a dry run must not touch Cognito or the credentials.
	app, err := newApp(cmd, appOptions{allowNewProfile: true, noCredentials: true})
	if err != nil {
		return err
	}
	format, err := app.DetectFormat(false)
	if err != nil {
		return err
	}
	machine := format == output.FormatJSON || format == output.FormatJSONL
	profile := profileOrDefault(app.Config.Profile())
	// The profile's key may be one a sign-up for this email stored before it
	// was interrupted: that one is finished, not refused.
	profileInUse := func(email string) error {
		stored, _, gerr := secrets.Get(profile)
		if gerr != nil || b.force || keyStoredBy(profile, email, stored) {
			return nil //nolint:nilerr // no stored credentials: the profile is free
		}
		return clierr.New("usage_profile_in_use", fmt.Sprintf("profile %q already has stored credentials", profile)).
			WithHint("Pass --profile <name> to keep the new account in its own profile, or --force to replace them.")
	}

	interactive := stdinIsTTY() && stdoutIsTTY()
	in := bufio.NewReader(cmd.InOrStdin())
	ask := func(val *string, flag, label string) error {
		if *val != "" {
			return nil
		}
		if !interactive {
			return clierr.New("usage_missing_flag", "--"+flag+" is required when there is no terminal to ask on").
				WithHint("Pass --email, --first-name, --last-name, --org-name, --region and --accept-terms.")
		}
		for {
			_, _ = fmt.Fprint(app.Stderr, label+": ")
			line, err := in.ReadString('\n')
			if s := strings.TrimSpace(line); s != "" {
				*val = s
				return nil
			}
			if err != nil {
				return clierr.New("usage_missing_flag", "--"+flag+" is required")
			}
		}
	}
	u := o.user
	if err := ask(&u.Email, "email", "Email"); err != nil {
		return err
	}
	if at := strings.LastIndex(u.Email, "@"); at < 1 || at == len(u.Email)-1 {
		return clierr.New("usage_invalid_flag", fmt.Sprintf("%q is not an email address", u.Email))
	}
	if err := profileInUse(u.Email); err != nil {
		return err
	}
	for _, q := range []struct {
		val         *string
		flag, label string
	}{
		{&u.FirstName, "first-name", "First name"},
		{&u.LastName, "last-name", "Last name"},
		{&u.Org, "org-name", "Organization name"},
	} {
		if err := ask(q.val, q.flag, q.label); err != nil {
			return err
		}
	}
	if u.Phone != "" && !e164.MatchString(u.Phone) {
		return clierr.New("usage_invalid_flag", fmt.Sprintf("%q is not a phone number in international format", u.Phone)).
			WithHint("Start with + and the country code, with no spaces: +353861234567.")
	}
	// Only an explicit choice counts: an account's region can't be changed,
	// so the built-in default or a profile's region must not pick it.
	region, _ := cmd.Flags().GetString("region")
	if err := ask(&region, "region", "Region, eu or us (it can't be changed later)"); err != nil {
		return err
	}
	region = strings.ToLower(region)
	pool, err := auth.PasswordPoolFor(region, os.Getenv(auth.UserPoolEnv), os.Getenv(auth.UserPoolClientEnv))
	if err != nil {
		return err
	}
	baseURL := "https://api." + region + ".bronto.io"
	if _, ok := app.Config.Get("base_url"); ok {
		baseURL = app.Config.BaseURL()
	}

	// A sign-up is nothing but changes: a dry run stops here, with nothing
	// created, sent or stored.
	if app.DryRun {
		if machine {
			p, err := app.PrinterFor(output.FormatJSONL)
			if err != nil {
				return err
			}
			return p.PrintJSON(map[string]any{"status": "dry_run", "email": u.Email, "region": region, "profile": profile})
		}
		_, _ = fmt.Fprintf(app.Stderr, "Dry run: would create a Bronto account for %s in %s, send a verification email, "+
			"and keep its API key in profile %q. Nothing was created.\n", termsafe.Text(u.Email), region, profile)
		return nil
	}

	if !machine {
		_, _ = fmt.Fprintf(app.Stderr, "\nCreating a Bronto account:\n  Email         %s\n  Name          %s %s\n"+
			"  Organization  %s\n  Region        %s\n\n",
			termsafe.Text(u.Email), termsafe.Text(u.FirstName), termsafe.Text(u.LastName), termsafe.Text(u.Org), region)
	}
	if !o.acceptTerms {
		answer := ""
		if err := ask(&answer, "accept-terms", "Accept the terms of service at "+signupTermsURL+"? [y/N]"); err != nil {
			return err
		}
		if a := strings.ToLower(answer); a != "y" && a != "yes" {
			return clierr.New("usage_confirmation_required", "the terms of service were not accepted")
		}
	}

	ctx := cmd.Context()
	account := signupAccount(profile)
	// One sign-up at a time in a profile: another run could replace or
	// delete the record this one's account needs.
	unlock, err := secrets.LockOnce(ctx, signupLockName(profile))
	if errors.Is(err, secrets.ErrLocked) {
		return clierr.New("auth_signup_in_progress", fmt.Sprintf("a sign-up in profile %q is running already", profile)).
			WithHint("Let it finish, or stop it and run this command again: it picks up where that one stopped.")
	}
	if err != nil {
		return err
	}
	defer unlock()
	if err := profileInUse(u.Email); err != nil {
		return err
	}
	rec, found, err := loadSignup(profile)
	if err != nil {
		return err
	}
	// The account was created with the details it was first given: other
	// details would be ignored, so they're refused, or with --force the
	// unfinished sign-up is dropped and this one starts afresh.
	if found && !rec.matches(u, region) {
		if !b.force {
			return clierr.New("auth_signup_pending", fmt.Sprintf(
				"profile %q has an unfinished sign-up for %s (organization %q, region %s) with other details",
				profile, rec.Email, rec.Org, rec.Region)).
				WithHint("Run the command again with the same details to finish it, pass --profile <name> to sign up " +
					"in another profile, or --force to drop it and start over.")
		}
		if err := secrets.Delete(account); err != nil {
			return err
		}
		found = false
	}
	// Interrupted after its key was created: the record holds it. Store it in
	// the profile if that didn't happen, then finish.
	if found && rec.Key != "" {
		fromFile, err := signupRestoreKey(ctx, profile, rec.Key)
		if err != nil {
			return err
		}
		return finishSignup(ctx, app, machine, profile, u, region, baseURL, rec.Key, fromFile)
	}

	// The password is generated and never shown. It is kept until the first
	// sign-in, so a rerun after an interruption can finish the same sign-up.
	resuming := found && rec.Password != ""
	if !resuming {
		password, err := generatePassword()
		if err != nil {
			return err
		}
		rec = signupRecord{Email: u.Email, FirstName: u.FirstName, LastName: u.LastName, Org: u.Org,
			Phone: u.Phone, Region: region, Password: password, Created: timeNow().Unix()}
		if err := saveSignup(profile, rec); err != nil {
			return err
		}
	}
	password := rec.Password
	// However this run ends without finishing, the generated password goes:
	// it is never left on disk for a rerun that may not come. Only a run
	// killed outright leaves it, until signupPasswordTTL. An account it
	// created stays, reachable through a password reset.
	accountExists := resuming
	defer func() {
		if err == nil {
			return
		}
		if cur, found, lerr := loadSignup(profile); lerr != nil || !found || cur.Password == "" {
			return
		}
		if derr := secrets.Delete(account); derr != nil {
			err = derr
			return
		}
		if !accountExists {
			return
		}
		var ce *clierr.Error
		switch {
		case errors.Is(err, context.Canceled) || ctx.Err() != nil:
			// An interrupt exits 130 without printing the error, so the way
			// into the account is printed here, even with --quiet.
			_, _ = fmt.Fprintln(app.Stderr, "\nSign-up stopped. "+termsafe.Text(signupUnfinishedHint(u.Email)))
		case errors.As(err, &ce):
			ce.Retryable = false
			ce.Hint = signupUnfinishedHint(u.Email)
		}
	}()

	cg := newSignupCognito(pool)
	err = cg.SignUp(ctx, pool, u, password)
	switch {
	case err == nil:
		accountExists = true
		app.Notef("Account created for %s.\n", termsafe.Text(u.Email))
	// An email that has an account is refused with a generic message; other
	// refusals pass through as they are.
	case auth.IsTriggerError(err, "PreSignUp") && !isGenericSignupRefusal(err):
		_ = secrets.Delete(account)
		return clierr.New("auth_signup_failed", auth.TriggerMessage(err, "PreSignUp"))
	case auth.IsCognitoError(err, "UsernameExistsException"), auth.IsTriggerError(err, "PreSignUp"):
		if !resuming {
			_ = secrets.Delete(account)
			return clierr.New("auth_account_exists", "an account for "+u.Email+" may already exist").
				WithHint("Sign in with 'bronto auth login --browser', or with an API key: 'bronto auth login --key-stdin'. " +
					"An account from a headless sign-up that didn't finish has no password you know: set one with " +
					"\"Forgot password\" on the web app's sign-in page first.")
		}
		app.Notef("Picking up the sign-up for %s.\n", termsafe.Text(u.Email))
	default:
		return signupError(err)
	}

	if machine {
		p, err := app.PrinterFor(output.FormatJSONL)
		if err != nil {
			return err
		}
		if err := p.PrintJSON(map[string]any{"status": "awaiting_verification", "email": u.Email}); err != nil {
			return err
		}
	} else {
		_, _ = fmt.Fprintf(app.Stderr, "\nCheck your email: we sent a verification link to %s.\n"+
			"Click it on any device and this command carries on by itself (it waits up to %s).\n\n",
			termsafe.Text(u.Email), shortDuration(wait))
	}
	token, err := signupWait(ctx, app, cg, pool, u.Email, password, wait)
	if errors.Is(err, errSignupNotOurs) {
		// A password left from an earlier attempt that never created this
		// account (it was there already): drop it, and don't try it again.
		_ = secrets.Delete(account)
		return clierr.New("auth_account_exists", "an account for "+u.Email+" may already exist").
			WithHint("Sign in with 'bronto auth login --browser', or sign up with another address.")
	}
	if err != nil {
		return err
	}

	key, fallback, err := signupStoreKey(ctx, profile, rec, b.force, baseURL, token)
	if err != nil {
		return err
	}
	return finishSignup(ctx, app, machine, profile, u, region, baseURL, key, fallback)
}

// signupLockName is the lock a sign-up in profile holds.
func signupLockName(profile string) string {
	return "signup/" + profile
}

// signupRestoreKey stores a marked key in the profile unless it's there.
// Other credentials in the profile were refused already, or --force
// replaces them.
func signupRestoreKey(ctx context.Context, profile, key string) (bool, error) {
	unlock, err := secrets.LockProfile(ctx, profile)
	if err != nil {
		return false, err
	}
	defer unlock()
	if stored, fromFile, err := secrets.Get(profile); err == nil && subtle.ConstantTimeCompare([]byte(stored), []byte(key)) == 1 {
		return fromFile, nil
	}
	return secrets.Store(profile, key)
}

// keyStoredBy reports whether key is the one an unfinished sign-up for email
// stored for profile.
func keyStoredBy(profile, email, key string) bool {
	rec, found, err := loadSignup(profile)
	return err == nil && found && key != "" && rec.Key != "" && strings.EqualFold(rec.Email, email) &&
		subtle.ConstantTimeCompare([]byte(rec.Key), []byte(key)) == 1
}

// finishSignup does what follows storing the new account's key: the
// profile's region and default, and the key check. It forgets the sign-up
// only once all of that is done.
func finishSignup(ctx context.Context, app *App, machine bool, profile string, u auth.NewUser,
	region, baseURL, key string, fallback bool,
) error {
	dir, err := configDir()
	if err != nil {
		return err
	}
	if err := config.SetUserValue(dir, profile, "region", region); err != nil {
		return err
	}
	if err := config.SetDefaultProfile(dir, profile); err != nil {
		return err
	}
	if err := signupCheckKey(ctx, regionCandidate{region: region, baseURL: baseURL}, key); err != nil {
		return err
	}
	_ = secrets.Delete(signupAccount(profile))
	return reportSignup(app, machine, profile, u, region, fallback)
}

// signupWait retries the sign-in until the email is verified and the
// organization exists, and returns the ID token.
func signupWait(ctx context.Context, app *App, cg signupCognito, pool auth.PasswordPool, email, password string,
	wait time.Duration) (string, error) {
	wctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	start := time.Now()
	lastNote := time.Duration(0)
	provisioning := false
	// outage is the last sign-in that failed for a passing reason, cleared
	// by any other answer: a wait that ends during one reports it, not an
	// unverified email.
	var outage error
	timedOut := func() error {
		if outage != nil {
			return signupOutageTimeout(wait, outage)
		}
		return signupTimeout(wait)
	}
	for {
		token, err := cg.SignIn(wctx, pool, email, password)
		if err == nil {
			return token, nil
		}
		interval := signupPollInterval
		passing := false
		switch {
		case ctx.Err() != nil:
			return "", ctx.Err()
		case wctx.Err() != nil:
			return "", timedOut()
		case auth.IsCognitoError(err, "UserNotConfirmedException"):
		case auth.IsTriggerError(err, "PreTokenGeneration"), isTimeoutErr(err):
			// The organization is set up after verification; sign-in fails
			// until it's ready.
			if !provisioning {
				provisioning = true
				app.Notef("Email verified. Setting up your organization (this can take a few minutes)...\n")
			}
			interval = signupProvisionInterval
		case isWrongPassword(err):
			// The stored password isn't this account's: it belongs to an
			// account that existed already, not to this sign-up.
			return "", errSignupNotOurs
		case isPassingSignInErr(err):
			// A network failure, throttling or a Cognito outage says nothing
			// about the sign-up: keep trying until the wait ends.
			if outage == nil {
				app.Notef("Can't sign in right now (%s); retrying...\n", termsafe.Text(err.Error()))
			}
			passing, interval = true, signupProvisionInterval
		default:
			return "", signupError(err)
		}
		if passing {
			outage = err
		} else {
			outage = nil
		}
		if elapsed := time.Since(start); elapsed-lastNote >= time.Minute {
			lastNote = elapsed
			app.Notef("Still waiting (%s)...\n", shortDuration(elapsed.Round(time.Minute)))
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-wctx.Done():
			return "", timedOut()
		case <-time.After(interval):
		}
	}
}

// e164 is the phone number format Cognito accepts.
var e164 = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)

// isGenericSignupRefusal reports the refusal sent for an email that has an
// account.
func isGenericSignupRefusal(err error) bool {
	return strings.Contains(auth.TriggerMessage(err, "PreSignUp"), "issue provisioning your account")
}

// errSignupNotOurs is a sign-in refused with the sign-up's own password.
var errSignupNotOurs = errors.New("the sign-up's password doesn't sign in to this account")

// isWrongPassword reports a sign-in refused for the password itself.
// NotAuthorizedException also covers lockouts ("Password attempts
// exceeded") and disabled users, which say nothing about whose password it
// is: those keep the password, and go to signupError.
func isWrongPassword(err error) bool {
	var e *auth.CognitoError
	return errors.As(err, &e) && e.Type == "NotAuthorizedException" &&
		strings.Contains(strings.ToLower(e.Message), "incorrect username or password")
}

func signupTimeout(wait time.Duration) error {
	return clierr.New("timeout", "the email was not verified within "+shortDuration(wait))
}

func signupOutageTimeout(wait time.Duration, outage error) error {
	return clierr.New("timeout", "couldn't sign in to the new account within "+shortDuration(wait)+": "+outage.Error())
}

// signupUnfinishedHint is the way into an account whose sign-up stopped
// before its API key was stored: its generated password is gone.
func signupUnfinishedHint(email string) string {
	return "The account for " + email + " exists, with a password that was never shown and is now discarded. " +
		"Once its email is verified, set a password with \"Forgot password\" on the web app's sign-in page, " +
		"then run 'bronto auth login'."
}

// isPassingSignInErr reports a sign-in that failed for a reason unrelated to
// the account: no connection, throttling, or a Cognito server error.
func isPassingSignInErr(err error) bool {
	var ce *clierr.Error
	if errors.As(err, &ce) {
		return ce.Retryable
	}
	var e *auth.CognitoError
	if !errors.As(err, &e) {
		return false
	}
	switch e.Type {
	case "TooManyRequestsException", "LimitExceededException", "InternalErrorException":
		return true
	}
	// No error type in the body: the HTTP status, such as "503 Service Unavailable".
	return strings.HasPrefix(e.Type, "5")
}

func isTimeoutErr(err error) bool {
	var ce *clierr.Error
	return errors.As(err, &ce) && ce.Code == "timeout"
}

// signupError turns a Cognito refusal into a CLI error. Cognito's messages
// are written for end users ("Password did not conform with policy"), so
// they pass through.
func signupError(err error) error {
	var e *auth.CognitoError
	if !errors.As(err, &e) {
		return err
	}
	ce := clierr.New("auth_signup_failed", e.Message+" ("+e.Type+")")
	switch e.Type {
	case "TooManyRequestsException", "LimitExceededException":
		ce = ce.WithRetryable().WithHint("Wait a minute and try again.")
	case "NotAuthorizedException":
		ce = ce.WithHint("Too many sign-in attempts can lock the account for a while; wait a few minutes and run this again.")
	}
	return ce
}

// signupCreateKey creates the profile's API key with the new user's ID
// token, with the roles a key made by the account's owner in the web app has.
func signupCreateKey(ctx context.Context, baseURL, idToken string) (string, error) {
	host, _ := os.Hostname()
	if host == "" {
		host = "cli"
	}
	body, _ := json.Marshal(map[string]any{
		"name":  "bronto-cli-" + host,
		"roles": []string{"IngestionApi", "SearchApi", "AdminApi"},
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/api-keys", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{
		Timeout:       30 * time.Second,
		CheckRedirect: api.RefuseCrossHostRedirect,
		Transport: &api.Transport{BearerToken: idToken, UserAgent: api.UserAgent(version.Version),
			MaxRetries: 2, Base: http.DefaultTransport},
	}
	resp, err := api.Do(client, req)
	if err != nil {
		return "", err
	}
	var out struct {
		APIKey string `json:"api_key"`
	}
	if err := json.Unmarshal(resp.Body, &out); err != nil || out.APIKey == "" {
		return "", clierr.New("api_unexpected_response", "the API created a key but did not return its value").
			WithHint("Create a key in the web app and run 'bronto auth login --key-stdin'.")
	}
	return out.APIKey, nil
}

// signupStoreKey creates the profile's API key and stores it, holding the
// profile's lock from the check to the store: another run may have stored
// credentials for the profile while this one waited, and none can in
// between. The key is stored before it's checked, as its value exists
// nowhere else.
func signupStoreKey(ctx context.Context, profile string, rec signupRecord, force bool, baseURL, token string) (key string, fallback bool, err error) {
	unlock, err := secrets.LockProfile(ctx, profile)
	if err != nil {
		return "", false, err
	}
	defer unlock()
	if _, _, err := secrets.Get(profile); err == nil && !force {
		return "", false, clierr.New("usage_profile_in_use",
			fmt.Sprintf("profile %q got stored credentials while this sign-up waited", profile)).
			WithHint("Another sign-in for this profile finished first; no API key was created by this one.")
	}
	// Bounded like every network call made under the lock, so a waiting
	// process always gets it.
	nctx, cancel := context.WithTimeout(ctx, lockedNetworkTimeout)
	defer cancel()
	if key, err = signupCreateKey(nctx, baseURL, token); err != nil {
		if ctx.Err() == nil && nctx.Err() != nil {
			return "", false, clierr.New("timeout", "creating the API key timed out")
		}
		return "", false, err
	}
	// The password is no longer needed. In its place, before the profile
	// gets the key, the record holds the key: a rerun after an interruption
	// at any point from here stores it and finishes. If the record can't be
	// written, the password stays and nothing is stored.
	rec.Password, rec.Key = "", key
	if err := saveSignup(profile, rec); err != nil {
		return "", false, err
	}
	fallback, err = secrets.Store(profile, key)
	return key, fallback, err
}

// signupCheckKey is the 'auth login' key check, retried for a few seconds
// while the new key is still refused.
func signupCheckKey(ctx context.Context, c regionCandidate, key string) error {
	deadline := time.Now().Add(signupKeyCheckWait)
	for {
		err := probeRegion(ctx, c, key)
		if err == nil || !isAuthRejection(err) || time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func reportSignup(app *App, machine bool, profile string, u auth.NewUser, region string, fallback bool) error {
	if machine {
		p, err := app.PrinterFor(output.FormatJSONL)
		if err != nil {
			return err
		}
		return p.PrintJSON(map[string]any{
			"status": "signed_up", "profile": profile, "email": u.Email, "org": u.Org, "region": region,
		})
	}
	where := "OS keychain"
	if fallback {
		where = "credentials file"
	}
	app.Notef("Welcome to Bronto, %s. Organization %s (region %s) is ready, and an API key for it is stored "+
		"in the %s under profile %q.\n\n"+
		"Next: 'bronto setup claude-code' (or codex, cursor) connects your coding agent.\n"+
		"For the web app, set a password with \"Forgot password\" on its sign-in page: the one used here "+
		"was generated and never shown.\n",
		termsafe.Text(u.FirstName), termsafe.Text(u.Org), region, where, profile)
	return nil
}

// signupSpecials are the special characters the web sign-up form accepts.
const signupSpecials = `!"#$%&()*,.:<>?@^{|}`

// generatePassword returns 24 random characters that meet the pool's
// rules: a digit, upper and lower case, and a special character.
func generatePassword() (string, error) {
	const alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz23456789!#%*,.:?@^"
	for {
		b := make([]byte, 24)
		for i := range b {
			n, err := rand.Int(rand.Reader, big.NewInt(int64(len(alphabet))))
			if err != nil {
				return "", err
			}
			b[i] = alphabet[n.Int64()]
		}
		pw := string(b)
		if strings.ContainsAny(pw, "0123456789") && strings.ContainsAny(pw, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") &&
			strings.ContainsAny(pw, "abcdefghijklmnopqrstuvwxyz") && strings.ContainsAny(pw, signupSpecials) {
			return pw, nil
		}
	}
}

// shortDuration prints 30m0s as 30m and 1h0m0s as 1h.
func shortDuration(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}
