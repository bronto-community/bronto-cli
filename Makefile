.PHONY: build test lint canitrace-snapshot check-spec spec-baseline spec-update lint-workflows check-actions release-dry snapshot repro coverage coverage-baseline it it-local browser demo-traces vuln mutation race fuzz install

build:
	CGO_ENABLED=0 go build -o bronto ./cmd/bronto

# install copies the built binary to $(DESTDIR)$(PREFIX)/bin, following the
# usual conventions: PREFIX picks the location (make install
# PREFIX=$HOME/.local) and DESTDIR stages it for packaging.
PREFIX ?= /usr/local
install: build
	install -d "$(DESTDIR)$(PREFIX)/bin"
	install -m 0755 bronto "$(DESTDIR)$(PREFIX)/bin/bronto"

test:
	go test ./...

# lint keeps the golangci-lint cache inside the checkout (git-ignored
# .local/): the default per-user cache is shared by every git worktree, and
# one worktree then reports another's files. An already-set
# GOLANGCI_LINT_CACHE wins. CI lints through golangci-lint-action, not this
# target.
lint:
	GOLANGCI_LINT_CACHE="$${GOLANGCI_LINT_CACHE:-$(CURDIR)/.local/golangci-lint-cache}" go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.16.0 run

# canitrace-snapshot fills internal/instrument/canitrace/snapshot/api/v1
# from the canitrace data release pinned (tag and sha256) in
# internal/instrument/canitrace/snapshot.pin. To update, change the pin and
# run it again; see scripts/canitrace-snapshot.sh.
canitrace-snapshot:
	scripts/canitrace-snapshot.sh

# check-spec verifies api/openapi.yaml against the digest recorded in
# api/vendored.sha256 (--self-test first proves the gate can go red). This
# is the real spec-integrity gate; see scripts/spec-verify.sh for why
# check-generate could never fail.
check-spec:
	scripts/spec-verify.sh --self-test

# spec-baseline records the current vendored spec digest. Run it (and
# commit the diff) whenever api/openapi.yaml changes on purpose — the
# reviewable governance step, same pattern as coverage-baseline.
spec-baseline:
	scripts/spec-verify.sh --record

# spec-update re-vendors api/openapi.yaml from the published spec and redoes
# everything mechanical that follows:
# both digests, the generated URL templates and the docs reference. It
# prints what is left for a human; see scripts/spec-update.sh.
spec-update:
	scripts/spec-update.sh

# lint-workflows enforces the version-pin policy on CI/release surfaces
# (workflows, Makefile tool invocations, Dockerfiles).
lint-workflows:
	scripts/workflow-lint.sh

# check-actions runs the two GitHub Actions analyzers: actionlint
# (correctness — bad expressions, shellcheck inside run: blocks) and zizmor
# (security — credential persistence, cache poisoning, template injection,
# excessive permissions). actionlint is a pinned Go tool; zizmor is a Rust
# tool developers install once (pipx install zizmor==1.33.1, or see
# https://docs.zizmor.sh). CI's repo-gates job installs the same pinned
# zizmor before running this.
check-actions:
	go run github.com/rhysd/actionlint/cmd/actionlint@v1.7.12
	@command -v zizmor >/dev/null 2>&1 || { echo "zizmor not installed: pipx install zizmor==1.33.1 (https://docs.zizmor.sh)"; exit 1; }
	zizmor .github/workflows/

# coverage runs the full coverage pipeline (unit tests + optional
# integration leg + covdata merge + filtering) and enforces the ratchet
# gate against .github/coverage-baseline.txt.
#
# BRONTO_IT_MGMT_KEY is explicitly neutralized (set to empty) here, even if
# it's exported in the invoking shell: scripts/coverage.sh only runs the
# integration leg when that variable is non-empty, and CI's `coverage` job
# (.github/workflows/ci.yml) never has live credentials. If a developer ran
# this locally with BRONTO_IT_MGMT_KEY set for unrelated reasons (e.g. also
# running `make it`), the gate must still compare against the same
# unit-only number CI reproduces — not a higher, integration-inflated one
# that would then fail in CI. Run `BRONTO_IT_MGMT_KEY=... scripts/coverage.sh`
# directly to include the integration leg on purpose.
coverage:
	BRONTO_IT_MGMT_KEY= scripts/coverage.sh
	scripts/coverage-gate.sh

# coverage-baseline recomputes the filtered total and writes it into
# .github/coverage-baseline.txt. Commit the diff as the reviewable
# governance step when intentionally raising or lowering the bar.
#
# Same BRONTO_IT_MGMT_KEY neutralization as `coverage`, and for the same
# reason: the committed baseline must always be the unit-only number CI
# reproduces on every PR, never a number inflated by whatever integration
# leg happened to run on the machine that computed it.
coverage-baseline:
	BRONTO_IT_MGMT_KEY= scripts/coverage.sh
	go tool cover -func=coverage.filtered.txt | tail -1 | awk '{gsub("%","",$$NF); print $$NF}' > .github/coverage-baseline.txt
	@echo "NOTE: computed with BRONTO_IT_MGMT_KEY unset (unit-only) — this is the number CI's coverage job reproduces on every PR, never live-account-dependent."
	@echo "baseline updated to $$(cat .github/coverage-baseline.txt)%"

# it runs the black-box integration suite. Without BRONTO_IT_MGMT_KEY set,
# every credentialed test skips itself visibly (and the hermetic checks —
# binary builds, --help — still run). With it set, it runs live against a
# Bronto test account (see integration/).
it:
	go test -count=1 -timeout 20m ./integration/

# it-local runs the integration suite against the local test org in
# .env.local (see CONTRIBUTING.md#local-test-environment). It skips
# TestAuthLoginKeyStdin, the one test that runs `auth login`/`logout`:
# on a developer machine that writes the real OS keychain. CI's `make it`
# still runs it.
it-local:
	scripts/test-env go test -count=1 -timeout 20m -skip '^TestAuthLoginKeyStdin$$' ./integration/

# demo-traces sends synthetic shop traces (four services) to the test org
# in .env.local for an hour, so dashboards have data to show. Pass flags
# with ARGS, e.g. make demo-traces ARGS="-for 3h -rate 120".
demo-traces:
	scripts/test-env go run ./internal/tools/demotraces $(ARGS)

# browser starts the test browser (Chrome with its own profile and remote
# debugging) that agents drive through .mcp.json.
browser:
	scripts/test-browser

# GORELEASER is the one goreleaser pin for local builds: release-dry,
# snapshot and repro (through scripts/repro-check.sh). It matches the
# version release.yml runs, so what's validated locally is what the
# release executes (lint-workflows rejects floating versions).
GORELEASER := go run github.com/goreleaser/goreleaser/v2@v2.20.6
export GORELEASER

# release-dry validates the goreleaser config without building anything.
release-dry:
	$(GORELEASER) check

# snapshot runs a full local release build (all platforms) into dist/
# without publishing anything, for verifying packaging end-to-end.
snapshot:
	$(GORELEASER) release --snapshot --clean --skip=publish

# repro builds a snapshot twice and fails if the artifacts differ.
repro:
	scripts/repro-check.sh

# vuln scans all packages against the Go vulnerability database.
vuln:
	go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 ./...

# mutation runs advisory mutation testing (gremlins) over the core-logic
# packages — an estimate of whether tests would CATCH a bug, not just run
# the code. Not a gate; complements the coverage ratchet. See scripts/
# mutation.sh and .gremlins.yaml.
mutation:
	scripts/mutation.sh

# race runs the unit tests under Go's data-race detector (needs cgo).
race:
	go test -race -count=1 ./...

# fuzz runs every native Go fuzz target for FUZZTIME each (go test can fuzz
# only one target per run). A crash leaves its input under the package's
# testdata/fuzz/; commit it so the case stays a regression test.
FUZZTIME ?= 30s
FUZZ_TARGETS := ./internal/query:FuzzParse ./internal/query:FuzzSanitize ./internal/timerange:FuzzResolveSince
fuzz:
	@set -e; for t in $(FUZZ_TARGETS); do \
		echo "==> $${t%%:*} $${t##*:}"; \
		go test "$${t%%:*}" -run '^$$' -fuzz "^$${t##*:}$$" -fuzztime $(FUZZTIME); \
	done

# Docs site (docs/, Mintlify). Each docs concern contributes its
# targets through a fragment in docs/mk/; docs-check is what CI runs.
-include docs/mk/*.mk

.PHONY: docs-check
docs-check: docs-reference-check docs-coverage docs-snippets docs-tapes-check docs-validate
