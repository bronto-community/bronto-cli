# Threat model and assurance case

This document explains why the bronto CLI meets its security requirements. It
names what we protect, where trust changes hands, what can go wrong at each
boundary, and what in the code stops it. Every mitigation points at the code or
config that implements it. Where something is not protected, this document
says so.

[SECURITY.md](./SECURITY.md) covers how to report a vulnerability and how to
verify a release. This file is the reasoning behind it.

## Scope and assumptions

- In scope: the `bronto` binary, its local files, its network traffic, and the
  pipeline that builds and ships it.
- Out of scope: the Bronto platform itself (API, web app, Cognito user pools),
  and a machine or user account that is already compromised. Code running as
  your user can read the keychain entry and the credentials file, and can
  replace the binary.
- We trust: the OS keychain, the Go standard library's TLS stack and the system
  CA store, flags and environment variables, and the user's own config file.
- We do not trust: API response bodies, a `.bronto.toml` found by walking up
  from the working directory, redirect targets, and text the web app or an LLM
  sends back.

## Assets

| Asset | Where it lives |
|---|---|
| Management API key | OS keychain via `go-keyring`, or a `0600` credentials file when no keychain is available (`internal/secrets/secrets.go`). Also `BRONTO_API_KEY` or `--api-key` if the user chooses. Never read from a config file. |
| Browser-login session (refresh and ID token) | Same keychain entry as an API key, as JSON (`internal/secrets/session.go`). |
| Keys the CLI mints for agents (MCP key, telemetry key) | Keychain or credentials file (`internal/cli/mcpkey.go`, `internal/cli/otelkeys.go`). An MCP key added with `--auth key` is also written into the agent's MCP config, mode `0600` (`internal/cli/mcp.go`). |
| `bronto ask` LLM key | `BRONTO_ASK_API_KEY` only (`internal/config/config.go`). |
| User log data | Search results and exports, in transit and on stdout or in an export file the user names. |
| Release artifacts | GitHub Release archives, deb/rpm, container images on ghcr.io and Docker Hub, Homebrew cask, Scoop and WinGet manifests. |

## Trust boundaries

1. CLI and the Bronto API (REST and ingestion hosts).
2. CLI and files read from disk (user config, project `.bronto.toml`).
3. CLI and the local credential store.
4. Browser login and sign-up.
5. Code the CLI runs or hands credentials to (plugins, `bronto api`, agent
   helpers).
6. Third-party endpoints (export download URLs, `bronto ask`, OTLP).
7. Source repository, CI and the release pipeline.

## Threats and mitigations

### 1. CLI and the Bronto API

| Threat | Mitigation |
|---|---|
| Eavesdropping or tampering in transit (I, T) | Default endpoints are `https://api.<region>.bronto.io` and `https://ingestion.<region>.bronto.io` (`internal/config/config.go`, `BaseURL`). Clients use `http.DefaultTransport`, so Go verifies certificates against the system store. No `InsecureSkipVerify` exists anywhere in the repo. Container images ship a CA bundle (`Dockerfile`). |
| Key sent to another host by a redirect (I) | The key is a custom header set per attempt in `Transport.RoundTrip`, which `net/http` does not strip on redirect. `RefuseCrossHostRedirect` refuses any redirect to another host or from https to http (`internal/api/transport.go`). It is installed on the API client, the ingestion client (`internal/cli/send.go` reuses `app.HTTPClient`), headless login (`internal/cli/authheadless.go`) and `setup` verification (`internal/cli/setupverify.go`). Test: `internal/api/redirect_test.go`. |
| Region value used to smuggle a host (S, I) | `validateRegion` allows only `^[a-z0-9][a-z0-9-]*$` (`internal/config/config.go`). Test: `TestRegionCannotSmuggleAHost`. |
| Malicious response text controlling the terminal (T) | `internal/termsafe` escapes C0/C1 controls and invalid UTF-8 in human output; used by `internal/output`, `internal/clierr`, `tail`, `repl` and the debug trace. |
| Oversized or hostile error bodies (D) | `ErrorFromStatus` shows at most 300 bytes of an unrecognized body (`internal/api/transport.go`). The debug trace caps bodies at 2048 bytes (`internal/api/debug.go`). |
| Retry storms against the API (D) | Only idempotent requests retry, at most `max_retries`, with `Retry-After` honored and capped at 30 s (`internal/api/transport.go`). |

### 2. Files read from disk

| Threat | Mitigation |
|---|---|
| A cloned repo's `.bronto.toml` redirects the key (S, I). See the [worked example](#worked-example-64). | `projectFileKeys` omits `base_url`, `ingest_url`, `mcp_url`, `app_url` and `ask_url`; only the user's own config, env or flags can set them (`internal/config/config.go`). Tests: `internal/config/config_security_test.go`. |
| A secret committed to a config file (I) | `Load` refuses to start if `api_key` appears in a project or user config file (`config_secret_in_project_file`, `config_secret_in_config_file`). |
| Malformed URL settings (T) | `validateURLSetting` requires an absolute http(s) URL with a host; `base_url` may not carry a query or fragment. Rejected values are echoed with passwords and query strings removed (`redactURLForError`). |

A project file may still set `profile`, so a repo can pick which of the user's
own stored credentials is used. It cannot change where that credential goes:
the host still comes from that profile's user config or the region default.

### 3. Local credential store

| Threat | Mitigation |
|---|---|
| Another local user reads the key (I) | Keychain first. The fallback file is written to a temp file, `chmod 0600` before the secret lands, then renamed (`writeCredentials` in `internal/secrets/secrets.go`). User config is written `0600` (`internal/config/write.go`); lock files `0600` in a `0700` dir (`internal/filelock/lock.go`). |
| A stale credential shadows a new one (an old key survives logout) (E) | `Store` removes the old keychain entry when it falls back to the file, and `Delete` fails if an entry is still readable afterwards (`internal/secrets/secrets.go`). |
| Two processes refresh a rotating token at once (D) | Profile and credentials-file locks (`LockProfile`, `internal/filelock`). They fail open after a timeout. Known gap: #301. |
| Secret printed via `%v` (I) | `Session.String` and `Handoff.String` print `REDACTED` for tokens (`internal/secrets/session.go`, `internal/auth/handoff.go`). |

Not protected: a process running as the same user can read the keychain entry
(subject to OS prompts) and the credentials file. `--api-key` puts the key in
shell history and the process list; the flag help says to prefer the env var
(`internal/cli/root.go`).

### 4. Browser login and sign-up

| Threat | Mitigation |
|---|---|
| Another local process or web page injects a callback (S) | The listener binds `127.0.0.1` only, is single-use, and compares `state` in constant time (`internal/auth/listener.go`). |
| The refresh token is read in transit or from the URL (I) | The web app encrypts the hand-off to an ephemeral P-256 key held only by this process: ECDH, HKDF-SHA256 bound to `state` and a protocol label, AES-256-GCM with `state` as associated data (`internal/auth/handoff.go`). |
| A hand-off points the CLI at another Cognito region (S) | The Cognito region always comes from the Bronto region table, never from the web app's response (`EndpointsFor`, `internal/auth/endpoints.go`). `app_url` cannot come from a project file. |
| Password capture during terminal login (I) | Read with `term.ReadPassword`, no echo (`internal/cli/auth.go`); `--key-stdin` reads a key from a pipe. |

The CLI reads ID token claims without checking the signature
(`ParseIDToken`, `internal/auth/cognito.go`). It uses them only for display.
The API gateway verifies the token on every request.

### 5. Code the CLI runs or hands credentials to

| Threat | Mitigation |
|---|---|
| Plugin name used for path traversal or flag injection (E) | Names must match `^[a-z0-9][a-z0-9-]*$` before any `PATH` lookup, and built-in names can't be shadowed (`internal/cli/plugins.go`). |
| A plugin reads the key (I) | Plugins get the process environment only. They do not get the keychain credential, but they do see `BRONTO_API_KEY` if it is set. Installing a plugin means trusting it, as with any executable. |
| `bronto api` sends the key elsewhere (I) | The path is always prefixed with `/` and appended to the resolved base URL (`internal/cli/apicmd.go`), so it cannot name another host. |
| LLM output runs arbitrary commands via `bronto ask` (E, T) | The model must return a structured plan; it runs through the normal search path, not a shell, after confirmation or `--yes` (`runAskPlan`, `internal/cli/ask.go`). |
| Shell injection from subprocesses (E) | Agent CLIs and the browser opener run with argument vectors, no shell (`internal/cli/mcp.go`, `internal/cli/search.go`). The one `sh -c` runs the agent's own configured helper line, as the agent would (`internal/cli/shellcmd_other.go`). |

### 6. Third-party endpoints

| Threat | Mitigation |
|---|---|
| Key sent to a presigned export URL (I) | Exports download with a separate client that sends no Bronto credentials, and refuse non-https URLs unless the base URL itself is http (`downloadExport`, `checkDownloadURL` in `internal/cli/exports.go`). |
| Truncated or clobbered export file (T) | Download goes to a temp file next to the target and is renamed only when complete. |
| Log data sent to an LLM (I) | `bronto ask` sends only the question and dataset and field names, never events or the Bronto key (help text and `askLLM` in `internal/cli/ask.go`). The endpoint is opt-in and cannot be set by a project file. |
| Secrets in traces (I) | Tracing is off unless an OTLP endpoint is configured (`internal/telemetry/telemetry.go`). Span `url.full` is replaced with a redacted form (`internal/api/urltemplate.go`); headers are not recorded. |

### 7. Repository, CI and release pipeline

| Threat | Mitigation |
|---|---|
| Compromised third-party action (T, E) | All external actions are pinned to a full commit SHA; `scripts/workflow-lint.sh`, actionlint and zizmor run in CI (`make lint-workflows`, `make check-actions`). Dependabot updates gomod, actions and Docker digests (`.github/dependabot.yml`). Base images are pinned by digest. |
| Over-privileged workflow tokens (E) | Every workflow defaults to `contents: read` (Scorecards: `read-all`); jobs widen it explicitly. Checkouts use `persist-credentials: false`. The release job gets `id-token`, `attestations`, `packages` and `contents: write` only, and runs in the `release` environment. The Homebrew/Scoop token is a GitHub App token scoped to those two repos with `contents: write` (`.github/workflows/release.yml`). |
| Exfiltration from a runner (I) | Harden-Runner on Linux jobs, in `audit` mode only. Gap: #345. |
| Vulnerable or malicious dependency (T) | `govulncheck` on every PR and nightly (`make vuln`), dependency-review on PRs, CodeQL (Go) on push, PR and weekly, gosec via golangci-lint (`.golangci.yml`), gitleaks via pre-commit in CI, OpenSSF Scorecard. |
| Bugs in parsers (T, D) | Nightly fuzzing of `internal/query` and `internal/timerange` and a race-detector run (`.github/workflows/nightly.yml`). |
| Tampered release artifact (T) | goreleaser builds with `CGO_ENABLED=0` and `-trimpath`. `checksums.txt` is signed keyless with cosign; SBOMs per archive via syft (`.goreleaser.yaml`). `actions/attest-build-provenance` attests every checksummed artifact, and the bundle ships as `bronto_<version>.intoto.jsonl`. Images are built with BuildKit provenance and SBOM attestations. `verify-release` installs the published release on five platforms and calls the API. |
| Unreviewed change to the pipeline (T) | `CODEOWNERS` requires the maintainer for workflows, `.goreleaser.yaml` and Dockerfiles. Required checks are listed in `.github/required-status-checks.txt`. |
| Container runs with too much privilege (E) | Images run as UID 65532 (`Dockerfile`) or distroless `nonroot` (`Dockerfile.distroless`) on a scratch/static base. |

Known gaps here: builds are not yet reproducible (#340); `verify-release` does
not yet check provenance or SBOMs (#346). Container images carry BuildKit
attestations but no cosign signature. macOS binaries are not Developer-ID
signed or notarized, and the Homebrew cask removes the quarantine attribute
(`.goreleaser.yaml`, decided in #100). Branch protection, tag rules and the
`release` environment's reviewers live in GitHub settings, not in the repo,
so this document cannot vouch for them.

## Worked example: #64

The 2026-07-23 audit found one high-severity chain (fixed in commit `26d4b99`).

1. The CLI walks up from the working directory to find `.bronto.toml`
   (`internal/config/project.go`). Cloning a repo and `cd`-ing into it was
   enough to load an attacker's file.
2. That file could set `base_url` or `ingest_url`, sending every
   authenticated request, key included, to the attacker. It could also set
   `region = "evil.com/"`, which turned `https://api.%s.bronto.io` into a
   request to `api.evil.com`.
3. Even without config, any endpoint answering `302 Location:
   https://attacker/` received the key, because the custom header was re-added
   on each hop.

The fix closes each step separately: project files can no longer name a host
(`projectFileKeys`), `region` must be a slug (`validateRegion`), and
cross-host or downgrading redirects are refused (`RefuseCrossHostRedirect`).
Failing tests were written first and stay as regression guards
(`internal/config/config_security_test.go`, `internal/api/redirect_test.go`).
Green tests pin the intended behavior too: the user config can still set
`base_url`, and same-host redirects still work.

## Secure design principles applied

- **Least privilege.** Workflow tokens default to read-only. Keys the CLI
  mints for agents get only the roles they need (`SearchApi`, `AdminApi` for
  MCP; `IngestionApi` for telemetry) and expire after 30 days
  (`internal/cli/mcpkey.go`, `internal/cli/otelkeys.go`). Images run as
  non-root.
- **Fail-safe defaults.** HTTPS endpoints by default. Unknown redirects,
  invalid regions, malformed URLs and secrets in config files are errors, not
  warnings. `bronto ask` runs nothing without confirmation or `--yes`.
  Mutating commands support `--dry-run`, with secrets redacted in the plan
  (`RedactJSON`, `internal/api/redact.go`).
- **Separation of trust levels.** Config keys are split by source:
  `projectFileKeys` is a strict subset of `userFileKeys`, and secrets come
  only from the keychain, the credentials file or the environment.
- **Complete mediation.** The auth header is attached in one place
  (`Transport.RoundTrip`) and every client that carries it shares one
  redirect policy.
- **Economy of mechanism.** One HTTP layer (`internal/api`), one output
  engine (`internal/output`), one error type (`internal/clierr`).
- **Minimal attack surface.** Static binary with no cgo. No listening socket
  except the one-shot `127.0.0.1` login callback. Tracing off by default.

## Common weaknesses and how they are countered

| Weakness | Counter |
|---|---|
| Command injection (CWE-78) | No shell for user or server input; `exec.Command` with argument vectors. gosec G204 findings are annotated case by case. |
| Path traversal (CWE-22) | Plugin names are slug-checked before lookup. The CLI writes only to paths the user names (`--output`, config and credential paths); no file name is taken from an API response. |
| SSRF via configurable URLs (CWE-918) | Host-naming settings are accepted only from trusted sources; `region` is a slug; `bronto api` paths are always relative to the base URL. |
| Credentials sent over cleartext or to the wrong host (CWE-319, CWE-201) | HTTPS defaults, redirect policy, export URL check. A user can still set an `http://` `base_url` from a trusted source; the CLI does not warn about it. |
| Improper certificate validation (CWE-295) | Go's default verification, never disabled. |
| Secrets in logs and debug output (CWE-532) | `--debug` never prints headers, masks secret-looking query parameters and JSON members (`internal/api/debug.go`, `internal/api/redact.go`). Redaction tests: `internal/api/debug_redact_test.go`. |
| Hard-coded credentials (CWE-798) | gitleaks in pre-commit and CI. |
| Terminal escape injection (CWE-150) | `internal/termsafe`. |
| Insecure file permissions (CWE-276) | `0600` files, `0700`/`0750` dirs for config and secrets. |
| Race conditions (CWE-362) | File locks around credential refresh; nightly `-race` run. |
| Vulnerable dependencies (CWE-1395) | govulncheck, dependency-review, Dependabot. |

## Keeping this current

Update this file in the same pull request when you:

- add or change a trust boundary: a new host the CLI talks to, a new config
  key, a new place a secret is stored or written, a new subprocess, or a
  change to the release or CI pipeline;
- fix a security issue (add it as a worked example if it teaches something);
- close one of the gaps listed above.

The maintainer reviews the whole document at each minor release. The
[Architecture map](./CONTRIBUTING.md#architecture-map) links here so that a
change to a boundary is a prompt to update it.
