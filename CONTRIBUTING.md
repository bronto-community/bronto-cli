# Contributing to bronto-cli

## 5-minute path

```sh
git clone https://github.com/bronto-community/bronto-cli
cd bronto-cli
make build   # -> ./bronto (CGO_ENABLED=0 go build -o bronto ./cmd/bronto)
make test    # go test ./...
make lint    # golangci-lint run
./bronto --help
```

`make install` copies the built binary to `$(DESTDIR)$(PREFIX)/bin` (`PREFIX` defaults to `/usr/local`; for example `make install PREFIX=$HOME/.local`).

No code generation, network access, or Bronto account is needed to build and run the test suite — `internal/*_test.go` files exercise a fake `httptest.Server` rather than the real API.

## Architecture map

- **`internal/cli`** — the Cobra command tree (`root.go` builds it; one file per command or command family). This is where flag parsing, plugin-exec dispatch (`bronto-<name>` on `PATH`), and wiring between config/auth/output happen. Most new features touch this package.
- **`internal/bronto`** — the typed client for the two things almost every command needs: running a search (`search.go`) and polling for new events (`tail.go`), built on top of `internal/api`'s generated transport.
- **`internal/traces`** — the trace explorer: span model, field literals, and the aggregation/waterfall/shape algorithms that turn raw `.traces`-logset search results into `traces show|list|services|operations|aggregate|shape` output. Field literals and formulas intentionally match the v1 CLI exactly (see `.design/specs/2026-07-07-v1-traces-extraction.md`).
- **`internal/ingest`** — sends events to Bronto's ingestion host, which is a separate host from the REST API: NDJSON request bodies, routing headers, optional gzip. Backs `bronto send`.
- **`internal/secrets`** — stores API keys in the OS keychain (macOS Keychain, Linux Secret Service, Windows Credential Manager) with a `0600` credentials-file fallback for headless environments. Backs `bronto auth login|logout|token|status`.
- **`internal/config`** — resolves configuration with precedence flags > env > project `.bronto.toml` > user config > defaults, tracking the source of every value so `bronto config list` can show its provenance. `api_key` is deliberately excluded from both file formats; secrets only ever come from the keychain or `BRONTO_API_KEY`. Host-naming keys (`base_url`, `ingest_url`) are further restricted to trusted sources — `projectFileKeys` omits them so a discovered `.bronto.toml` can't redirect where the key is sent — and `region` is validated as a slug for the same reason (`validateRegion`). See `config_security_test.go`.
- **`internal/output`** — the single output engine used by every command: format detection (table on a TTY, JSONL when piped, or an explicit `-o`), the `--fields` column/key filter, and `--jq` (gojq) post-processing. If a command needs to print anything, it goes through this package rather than rolling its own formatting.
- **`internal/timerange`** — converts the CLI's relative/absolute time flags (`--since`, `--from`/`--to`) into the search API's mutually-exclusive `time_range` string or `from_ts`/`to_ts` unix-millisecond bounds.
- **`internal/clierr`** — typed errors: stable machine-readable codes, human-facing hints, and the exit-code contract (0 success, 1 unexpected, 2 usage/config, 3 auth, 4 not found, 5 retryable). Every user-facing error in the codebase should be a `*clierr.Error`, not a bare `fmt.Errorf`.
- **`internal/api`** — the hand-written HTTP layer: the retrying auth transport (`transport.go`), `--debug` tracing (`debug.go`), and status-to-typed-error mapping. The vendored OpenAPI spec (`api/openapi.yaml`) is a conformance/drift reference for `resourcespec_test.go` and spec-sync. The only code generated from it is the table of path templates that names HTTP spans (`urltemplates_gen.go`).

## Adding a resource command

Most Bronto management resources (`datasets`, `monitors`, `dashboards`, `parsers`, `exports`, `api-keys`, `saved-searches`) share one shape: `list | get <id> | create | update <id> | delete <id>`. Rather than hand-writing five near-identical commands per resource, `internal/cli/resources.go` has a single generic factory driven by a descriptor registry.

To add a new one:

1. Add an entry to `resourceRegistry` in `internal/cli/resources.go` — a `resourceDesc{Name, Base, ...}` giving the subcommand name and its collection path (e.g. `/monitors`), plus any overrides (`IDBase`, `CreatePath`, `UpdateMethod`, `Columns`, `NoCreate`/`NoUpdate`/`NoDelete`/`NoGet` for partial resources).
2. Run `go test ./internal/cli/...` — `resourcespec_test.go` parses `api/openapi.yaml` and asserts your descriptor's `Base`/`CreatePath`/`IDBase` correspond to real paths in the vendored spec. A typo or a stale endpoint fails the build instead of silently 404ing at runtime. If your resource genuinely deviates from the vendored spec snapshot (a real, documented endpoint the spec doesn't capture), add it to `specCreatePathExceptions` with a comment explaining why.
3. Add a short registration test alongside `resources_test.go` if the resource has any non-default behavior (custom columns, disabled verbs).
4. Add the new resource's name to `skill.md`'s resource list and to the resource table in `docs/cli/guides/resources.mdx` — `TestSkillDocCoversAllCommands` fails the build if a registered command is absent from `skill.md`, and `TestDocsGuideCoverage` fails it if no docs page teaches the command (see [Documentation](#documentation)). (An earlier "only document workhorse commands" policy let eleven resources ship undocumented; the test now prevents that.)

## Documentation

The docs are a [Mintlify](https://mintlify.com) project in `docs/`. A Mintlify dev site deploys it from `main`, and maintainers copy `docs/cli/` into the official docs at https://docs.bronto.io/cli for each release (`scripts/sync-official-docs.sh`). `docs/AGENTS.md` is the full contributor contract; the short version:

- Hand-written pages live in `docs/cli/` (guides, configuration, reference pages) and appear in the sidebar once listed in `docs/cli/navigation.json`. The command reference under `docs/cli/reference/commands/` is generated from the cobra tree: never edit it by hand, run `make docs-reference` and commit the result. Page icons and SEO descriptions come from `commandIcons` and `pageDescriptions` in `internal/tools/docgen/main.go`. Preview with `make docs-dev`.
- Bronto is the product; this is the bronto CLI. In prose write `` `bronto` `` or "the bronto CLI", never bare "bronto" (see "Naming" in `docs/AGENTS.md`). This applies to every document in the repo, not only the docs site.
- The docs cover *using the CLI*. Platform concepts (datasets, the query language, monitors, API keys) get one sentence and a link to https://docs.bronto.io.
- Examples that should keep working use a ` ```console ` block, which is always tested (options such as `{/* test: tty */}` go on the line above): `$ ` lines are commands, the lines after them are expected stdout, and `...` matches any number of lines. They run against a deterministic mock Bronto org (see "The docs mock world" in `docs/AGENTS.md`). Use ` ```sh ` for illustrative examples with `<placeholders>`. Every `bronto <command>` in either kind must be a real command; the doc-rot guard fails the build otherwise.
- Every non-CRUD command must be taught somewhere in the hand-written pages (`TestDocsGuideCoverage`). A new subcommand without a docs mention fails CI.

```sh
make docs-dev        # local dev server with live reload
make docs-reference  # regenerate the command reference after changing commands, flags, or help text
make docs-tapes      # re-record the terminal videos (needs vhs and ttyd)
make docs-check      # everything the docs CI job runs
```

A new guide gets a terminal recording unless there's a reason not to, for example it would show real users or credentials, or it is mostly configuration. Tapes live in `docs/tapes/<name>.tape` (input files they read in `docs/tapes/files/`), their text goldens in `docs/tapes/golden/`, and the rendered videos and posters in `docs/cli/tapes/`. Render with `make docs-tapes TAPES=<name>` and check with `make docs-tapes-check TAPES=<name>`; both run against the docs mock, so extend its fixtures in `docs/testdata/mock/` when a tape needs data.

PRs that change user-facing CLI behavior must update the docs in the same PR; the `docs-required` CI job checks this. If a change needs no docs (an internal refactor, a test-only fix), add the `no-docs-needed` label.

## TDD and lint expectations

Write the failing test first. Every package in `internal/` has a corresponding `_test.go` file exercising it against fakes (`httptest.Server` for HTTP, an injectable `Getenv`/`WorkDir` for config, etc.) — no test in this repo talks to the real Bronto API. Match that pattern for new code: red test, minimal implementation, green, then simplify.

Run `make lint` (config in `.golangci.yml`) before opening a PR — CI enforces it.

Coverage is ratcheted (`make coverage`, gate against `.github/coverage-baseline.txt`) with a hard floor of 80%. A PR that lowers the baseline file fails the `coverage-baseline` check unless it carries the `coverage-drop` label, so a lower bar is always a visible decision. Coverage only proves code *ran*, not that a wrong result would be *caught*. `make mutation` runs [gremlins](https://github.com/go-gremlins/gremlins) mutation testing over the core-logic packages: it injects small bugs (flip a `<`, negate a condition, change `+` to `-`) and reports how many your tests *kill*. A surviving mutant means a line is covered but under-asserted — tighten the assertion (a golden/exact-value check, not just "no error"). This is **advisory**, surfaced in the nightly run summary; it is deliberately not a gate (its timeout behaviour is too flaky, and mutation scores of ~65–85% are normal). Config lives in `.gremlins.yaml`; fuzz-bearing packages (`timerange`, `query`) and the large `cli` command layer are skipped for speed.

The nightly workflow also runs `make race` (unit tests under the race detector) and `make fuzz` (each native fuzz target for five minutes; PR runs only replay the seed corpora). If a fuzz run finds a crash, the job uploads the failing input: add it under the package's `testdata/fuzz/` with the fix, so it stays a regression test. A new fuzz target goes into `FUZZ_TARGETS` in the Makefile.

## The live integration suite

`integration/` black-box tests the built binary against a **real** Bronto account (`make it`; CI's `integration` job on every PR, plus the nightly run). Nothing else in the repo needs credentials — without them every live test `t.Skip()`s visibly and the hermetic checks still run.

Two API keys drive it, with deliberately different scopes:

| Secret | Roles it needs | Why |
| --- | --- | --- |
| `BRONTO_IT_MGMT_KEY` | `AdminApi` + `SearchApi` + `IngestionApi` | resource CRUD, every search/fields/tail/export, **and** the shared seed fixture's own NDJSON send |
| `BRONTO_IT_INGEST_KEY` | `IngestionApi` **only** | proves an ingestion-scoped key can write but not read |

`BRONTO_IT_INGEST_KEY`'s narrowness is load-bearing, not incidental: `TestAuthNegative_IngestionKeyOnReadEndpoint` asserts that `datasets list` with it exits 3 (`auth_insufficient_role`), so granting it `SearchApi` turns a passing suite red. Both keys must belong to the region in the `BRONTO_IT_REGION` repo variable (default `eu`). Bronto shows a key's full value once at creation; `roles` goes in as an array, e.g. `{"name": "bronto-ci-ingest", "roles": ["IngestionApi"]}`.

```sh
BRONTO_IT_MGMT_KEY=... BRONTO_IT_INGEST_KEY=... make it
```

**Be frugal with the shared account.** A full run makes about 320 API requests (measured 2026-10-21, with the dashboard, metric definition and template tests), and the suite should stay under 350. A new test that would push it past that needs a reason in its PR. To measure, point `BRONTO_IT_BIN` at a wrapper that runs the real binary with `--debug` and counts its `* GET` / `* POST` / … lines. The rules that keep the count down:

- Reuse the seed fixture (`seededData` / `seededLogID` / `seededProbes` in `seed_test.go`) instead of seeding and waiting on your own data. One batch is seeded per test binary, its `log_id` is resolved once, and one readiness poll covers the batch plus the ride-along probe events.
- Poll through `PollUntil` (`harness.go`) so your wait inherits the shared backoff (first delay, then ×1.5 up to a 20s ceiling). Fixed short cadences against Bronto's ingest-to-search eventual consistency spend most of their requests asking a question that cannot yet be answered — an earlier flat-5s version of these polls, plus a flat-3s `exports --wait`, was most of a ~300-request run.

**`bronto setup app --agent claude`** is tested without model tokens: the `agent-replay` job in `setup-instrument-e2e.yml` runs the real Claude Code CLI (pinned version) with `ANTHROPIC_BASE_URL` pointed at the mock LLM in replay mode, which plays back one recorded agent run per sample (`examples/instrument/agent-replay/*.jsonl`). The tool calls run for real, so the permission rules, the smoke run, the wait and verify against the test org, and the summary are all exercised, plus a negative case where an edit outside the target must be denied. Run it locally with `scripts/test-env examples/instrument/agent-replay/ci-replay.sh`. When a Claude Code bump changes its tools, or a playbook change means the scripts no longer fit, re-record with `REPLAY_RECORD=1` (about $0.15 per sample; see the script's header). An eval with a real model, which checks what the agent writes, isn't set up yet.

## Local test environment

To try a change against a real Bronto org, through the CLI or the web app, use a **test org**: one where creating and deleting things is fine. That's the shared CI test org (ask a maintainer for access) or a [free-trial org](https://bronto.io) of your own. Never your production org.

1. **Credentials:** `cp .env.local.example .env.local` and fill it in. `.env.local` is gitignored. It needs the org's region and id, plus a management key (`AdminApi` + `SearchApi` + `IngestionApi`). The ingestion-only key is optional.
2. **CLI and integration tests:** prefix commands with `scripts/test-env`, which points the bronto CLI at the test org whatever your shell or config says:
   ```sh
   scripts/test-env bronto dashboards list
   make it-local            # the integration suite against the test org
   ```
   It pins the API key, region, org id, and the API, ingestion and app URLs to `.env.local` through environment variables, which take precedence over any saved profile, so it never reads or writes the OS keychain. `make it-local` skips the one integration test that runs `auth login`, since locally that writes your real keychain.
3. **Web app:** `make browser` starts Chrome with its own profile (`.local/chrome-test`, gitignored) and remote debugging on `127.0.0.1:9222`. Log into the test org in that window once; the session is kept across restarts. To log in again without typing, store the password in your OS keychain once and run `scripts/test-browser-login` (details in its header). Only a person runs it: when the session has expired, an agent asks you to, e.g. as `! scripts/test-browser-login` in Claude Code. Coding agents drive this window through the Chrome DevTools MCP server configured in `.mcp.json` (Claude Code asks you to approve it the first time). It's separate from your everyday browser, so an agent only ever sees the test org.

4. **Data:** `make demo-traces` sends synthetic traces for a small shop (`storefront-web`, `checkout-api`, `catalog-api`, `payments-gateway`, each its own `.traces` dataset) for an hour, about 2% of them failed payments. Bronto stamps spans with their arrival time, so it keeps running to give charts a shape; `ARGS="-for 3h -rate 120"` changes duration and rate.

[`AGENTS.md`](./AGENTS.md) lists the rules for working in the test org. They apply to people too.

## Deferred work gets a fix or an issue — never a sentence

When you notice something out of scope while working, it goes one of two ways: **fix it now**, or **open an issue**. Never a third way — a "not done" note in a PR description, a "we should probably…" line in a review comment, a `TODO` with no ticket. Those read as diligence and behave as forgetting: PR bodies are unsearchable in practice, and nobody re-reads a merged one.

The choice is usually easy. If the fix is small and lands in code the PR already touches, do it — filing and later re-loading context costs more than the diff. Otherwise `gh issue create` it, link the issue from the PR, and move on. A one-line issue that turns out not to matter is cheap to close; work that was only ever mentioned in prose is not recoverable.

## Conventional commits

Commit subjects follow [Conventional Commits](https://www.conventionalcommits.org/): `feat:`, `fix:`, `test:`, `docs:`, `chore:`, `refactor:`, etc., e.g. `feat: config resolution with precedence, source tracking, profiles`. The release changelog (`.goreleaser.yaml`) groups `feat:`/`fix:` commits into their own sections, puts commits with the `security` scope (`fix(security): ...`) in a Security section at the top and excludes `docs:`/`test:`/`chore:` entirely, so an inaccurate prefix will misfile (or hide) your change in release notes.

## The vendored spec

`api/openapi.yaml` is a vendored snapshot of Bronto's published OpenAPI spec (`api/upstream.sha256` records which). It is mostly a *reference*: `resourcespec_test.go` asserts every registry path still exists in it, and the weekly spec-sync workflow diffs it against upstream and opens a re-vendor pull request with a CLI-impact digest. The one thing generated from it is `internal/api/urltemplates_gen.go`, the path templates that name the CLI's [HTTP client spans](https://docs.bronto.io/cli/configuration/telemetry). After any spec change, run `go generate ./internal/api`; `TestURLTemplatesUpToDate` fails until you do. The spec also drives the generated [API coverage](docs/cli/reference/api-coverage.mdx) page: `TestAPICoverage` fails until every operation in it is mapped in `internal/cli/apicoverage.go`: to the command that calls it (registry resources are mapped automatically), to a command that offers the same capability through another endpoint, or to a short description of what the CLI doesn't support yet, which the page lists under "Not supported yet". `TestAPICoverageMatchesRequests` checks the map against the requests each command makes in its `endpointProbes` run, both ways: a command must request the operations it's listed under, and a command that requests an operation listed as not supported (or as offered elsewhere) fails until you move the operation to `apiOperationCommands`. Then run `make docs-reference`.

**Re-vendoring.** `make spec-update` (`scripts/spec-update.sh`) does everything mechanical: it downloads the upstream file whole over `api/openapi.yaml`, records `api/upstream.sha256` and `api/vendored.sha256`, runs `go generate ./internal/api` and rebuilds the docs reference. The vendored spec is the upstream file byte for byte: never edit it or hand-splice path blocks into the old snapshot. What it leaves to you:

- **Operations the coverage map doesn't know.** The script prints them and exits 2 with the spec already re-vendored. For each, build a command or list it in `apiOperationsNotCovered`, then run `make docs-reference`. The script doesn't add placeholder entries itself: that would turn `TestAPICoverage` green and publish "Not supported yet" without anyone having decided it.
- **Modified endpoints behind existing commands.** Re-check their request and response shapes (the spec-sync digest lists them), then run `go test ./...`.

The weekly spec-sync workflow runs the same script when the published spec has drifted and opens a pull request (branch `spec-sync/<upstream sha>`, label `spec-sync`) whose body is the CLI-impact digest; it is a draft while the coverage map still needs decisions. Push the commands or coverage-map entries it needs onto that branch; the workflow never rewrites it, and a newer upstream state gets a new pull request that names the one it supersedes. When the script fails, the workflow files a drift issue with the script's output instead. The pull request is opened by the Bronto Community Bot app so that CI runs on it (it is installed on this repository with Contents and Pull requests set to read & write; the org secrets `BRONTO_COMMUNITY_BOT_APP_ID` and `BRONTO_COMMUNITY_BOT_PRIVATE_KEY`, shared with the release workflow).

CI does not accept a broken spec. `resourcespec_test.go` parses `api/openapi.yaml` as YAML before any conformance check runs, and fails the build on invalid YAML, duplicate keys, a missing `openapi: 3.x` header or `paths` map, or an internal `$ref` that resolves to nothing. `TestParseSpecRejectsMalformed` proves each of those cases goes red. (The parse gate replaced a line-based path scan that accepted a hand-spliced spec with an unterminated quote.)

`make check-spec` (CI: `repo-gates`) guards the vendored spec: `api/openapi.yaml` must match the digest recorded in `api/vendored.sha256`. A re-vendor (`make spec-update`, which records the digest) must commit the updated record in the same PR — that diff is the reviewable governance step, same pattern as the coverage baseline. `make lint-workflows` (same CI job) enforces exact version pins in workflows, the Makefile's tool invocations, and Dockerfile base images.

**Required status checks.** `.github/required-status-checks.txt` mirrors the branch-protection ruleset's required checks, and the `cichecks` tripwire (in the `test` job) fails if any entry names a job that no workflow under `.github/workflows/` produces on pull requests any more (jobs in schedule-, tag- or `workflow_call`-only workflows don't count). When you rename or remove a CI job that is a required check — or change which checks the ruleset requires — update **both** the ruleset and this file in the same change. This is what prevents a renamed job from silently wedging every PR on a required context that never reports (as `generate-clean` → `repo-gates` once did).
