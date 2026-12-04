# Browser login for the bronto CLI

Status: draft, 2026-11-08.

Let users sign in to the bronto CLI, or create a Bronto account from it, without an API key. The CLI opens the Bronto web app, the user signs in or signs up there as they would in the browser, and the CLI receives a session. This note covers the changes in the bronto CLI.

| | Sign in | Sign up |
|---|---|---|
| Email and password | yes | yes |
| Google | yes | yes |
| SSO (SAML or OIDC) | yes | no: SSO users are provisioned by their org |

API keys keep working and stay the way to authenticate CI and agents. Browser login needs a user at a browser.

## What the CLI relies on

- **The web app runs every login and signup** at `/cli/authorize`. It accepts only a loopback `redirect_uri`, and sends the browser back to it with the encrypted hand-off described below, or with `error` and `error_description`.
- **The Bronto API accepts a Cognito ID token** as `Authorization: Bearer <token>`, and takes the user's org and roles from it.
- **Cognito's public `InitiateAuth` endpoint** refreshes the session with `REFRESH_TOKEN_AUTH`, using the app client ID from the hand-off. It needs no signature or Bronto API.
- **An org admin turns CLI login on.** When it's off, the sign-in fails in the browser, and refreshing an existing session fails, which ends it within the ID token's 1-hour lifetime.

## Sign in

1. `bronto auth login --browser` (or `bronto login --browser`) picks the region: `--region`, else the profile's, else it asks. It then generates:
   - a P-256 key pair, held in memory only;
   - a random 32-byte `state`;
   - a single-use listener on `127.0.0.1`, on a free port, at `/callback`.
2. It prints the sign-in URL to stderr and opens it:
   `https://app.<region>.bronto.io/cli/authorize?redirect_uri=http://127.0.0.1:<port>/callback&state=<state>&key=<public key, base64url>`
   With `--output json`, it first prints `{"status":"awaiting_browser","url":…}` so a wrapper can show the URL.
3. The user signs in with password, Google or SSO, picks an org if they belong to several, and allows the sign-in.
4. The browser lands on the listener with `state`, `epk`, `iv` and `ct`. The page there says the sign-in is done and the tab can be closed.
5. The CLI checks `state` and decrypts the hand-off. It refreshes once to get an ID token, which also proves the refresh token works. It stores the session and prints `Signed in as <email> (org <org>, region <region>), profile "<profile>".`

### Flags

- **`--browser`** signs in through the web app instead of storing an API key.
- **`--signup`** opens the web app on account creation, then signs in. It implies `--browser`.
- **`--no-browser`** prints the URL instead of opening a browser. It implies `--browser`. The browser you open it in must be able to reach this machine's `127.0.0.1` (the same machine, or an SSH port forward of the listener's port).
- **`--port`** listens on a fixed port (1024-65535) instead of a random one, so `ssh -L <port>:127.0.0.1:<port>` can be set up before signing in from a browser on another machine. It implies `--browser`. With `--no-browser` the CLI also prints that `ssh -L` line, with `<user>@<this-host>` as a placeholder. A port that can't be bound fails with `auth_listener_failed` and a hint.
- **`--wait`** is how long to wait for the browser (default 5 minutes).
- **`--force`** signs in again even when the profile already has a valid session for that region. Without it, the command reports the existing session and exits.
- `--key-stdin` can't be combined with any of the browser flags.

### Errors

| Code | When |
|---|---|
| `auth_listener_failed` | The CLI can't listen on `127.0.0.1`. |
| `auth_login_denied` | The user cancelled or denied the sign-in in the browser. |
| `auth_login_failed` | The web app returned another error, or the hand-off didn't decrypt. |
| `timeout` | The browser sign-in didn't finish within `--wait`. Exits 5. |
| `auth_expired` | A stored session's refresh token was rejected. The hint is `Run 'bronto auth login'`. |
| `usage_region_required` | No region was given, and there's no terminal to ask in. |

## Sign up

`bronto auth login --signup` follows the same steps, but the web app opens on account creation with email and password or Google. Once the account is verified, the web app signs the user in and continues from step 3. A first-time user running plain `--browser` can also reach signup from the sign-in page; `--signup` only changes which screen opens first.

## Hand-off format

- The web app makes its own one-off P-256 key and derives a shared secret with the CLI's public key (ECDH). HKDF-SHA256 (salt `state`, info `bronto-cli-login/v1`) turns that into an AES-256-GCM key. The web app encrypts with a random 12-byte IV and `state` as associated data.
- The plaintext is JSON: `{"v":1,"refresh_token":"…","region":"eu","pool":"primary|sso|oidc|social","client_id":"…","email":"…","org_id":"…"}`.
- Only the refresh token travels, to keep the URL short. The CLI gets its ID token by refreshing.
- The CLI rejects:
  - a wrong `state`;
  - a decryption failure;
  - a `v` it doesn't know;
  - a hand-off for a region other than the one it asked for;
  - any second request to the listener.

The one-off key does what PKCE would: only the process that started the login can use what comes back. PKCE alone can't, because the password sign-in returns tokens directly, with no authorization code for the CLI to exchange.

## Using the session

The CLI sends the ID token as `Authorization: Bearer` and does not swap it for an API key:

- **Permissions stay the user's own.** An API key is its own principal, with whatever permissions it was created with.
- **No key sprawl.** A key per login would leave long-lived, org-wide secrets on laptops.
- **Audit entries name the user,** not a key.
- **Turning CLI login off takes effect** at the next refresh.

The cost: a session ends after 30 days without use (the refresh token's lifetime). Anything that doesn't accept bearer tokens still needs a key.

### Storing and refreshing

- The session is stored as JSON in the profile's existing keychain entry, or the fallback credentials file. A stored value starting with `{` is a session, since API keys never start with `{`.
- The stored session has these fields: `type`, `v`, `region`, `pool`, `client_id`, `refresh_token`, `id_token`, `expires_at`, `email`, `org_id`. Its `String()` method redacts the tokens.
- Before each command, the CLI refreshes the ID token when it's missing or expires within 5 minutes, and writes the refreshed session back.
- `auth login`, `auth logout` and `config` still run on an expired or unreadable session, because they are how it gets replaced.

### Which credential wins

Highest first:

1. `--api-key`
2. `BRONTO_API_KEY`
3. the profile's stored session
4. the profile's stored API key

A profile holds one credential: logging in with a key replaces a session, and a browser login replaces a key.

### Commands that change

- **`auth login` / `login`:** the browser flags above, with help text and examples covering both ways of signing in.
- **`auth logout`:** removes the stored session the same way it removes a key.
- **`auth token`:** a profile signed in through the browser has no API key to print. It fails with `auth_missing_key`, and the hint tells the user to create an API key for scripts. It never prints session tokens.
- **`ping`, `api` and other commands** accept a session wherever they accepted a key.

### Settings

- **`app_url`** (env `BRONTO_APP_URL`) points browser login at another deployment of the web app, such as staging or one running locally. The Cognito region always comes from the Bronto region, never from the web app.
- **Region endpoints** are public and built into the CLI: `eu` uses `app.eu.bronto.io` and `eu-west-1`, and `us` uses `app.us.bronto.io` and `us-east-1`.

## Code

- **`internal/auth`:**
  - `listener.go`: the loopback callback;
  - `handoff.go`: the key pair and decryption;
  - `cognito.go`: refresh and ID-token parsing;
  - `endpoints.go`: region endpoints and the authorize URL;
  - `session.go`: refresh-when-due.
- **`internal/secrets/session.go`:** session encoding and decoding in the existing credential store.
- **`internal/api/transport.go`:** `BearerToken` beside `APIKey`.
- **`internal/cli`:** the login flags and flow (`authbrowser.go`), session loading in `context.go`, and the `auth`, `ping` and `api` changes.
- **`internal/tools/devlogin`:** a local stand-in for the web app's hand-off, for working on the CLI side without a deployment.
- **Docs:**
  - the authentication guide;
  - `make docs-reference`;
  - the exit-codes page;
  - `skill.md`, which tells agents to use API keys because browser login needs a user.

## Testing

- **Unit:**
  - the hand-off round trip against a copy of the web app's WebCrypto steps;
  - `state` mismatch, replay and timeout;
  - refresh-when-due;
  - session encoding;
  - credential order;
  - bearer headers;
  - `auth token` on a session.
- **Live:** a user signs in to the test org by hand. The integration suite stays on API keys, because browser login can't run in CI.
