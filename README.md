# bronto-cli

[![CI](https://github.com/bronto-community/bronto-cli/actions/workflows/ci.yml/badge.svg)](https://github.com/bronto-community/bronto-cli/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/bronto-community/bronto-cli)](https://github.com/bronto-community/bronto-cli/releases)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)
[![OpenSSF Scorecard](https://api.scorecard.dev/projects/github.com/bronto-community/bronto-cli/badge)](https://scorecard.dev/viewer/?uri=github.com/bronto-community/bronto-cli)
[![OpenSSF Best Practices](https://www.bestpractices.dev/projects/18151/badge)](https://www.bestpractices.dev/projects/18151)

A command-line client for the [Bronto](https://bronto.io) observability platform. One binary wraps Bronto's REST and ingestion APIs: search and tail logs, explore OpenTelemetry traces, send events, and manage resources such as datasets and monitors. It's built for scripts and agents, with JSONL when piped, typed errors, stable exit codes, and `--dry-run` on every mutating call.

bronto-cli is an open-source project from Bronto, maintained as a **community artifact**: free to use and open to contributions, but not covered by Bronto's product support. Questions, bugs, and feature requests go to [GitHub issues](https://github.com/bronto-community/bronto-cli/issues).

## Install

```sh
brew install --cask bronto-community/tap/bronto
```

or

```sh
curl -fsSL https://raw.githubusercontent.com/bronto-community/bronto-cli/main/scripts/install.sh | sh
```

The [install guide](https://docs.bronto.io/cli/getting-started/install) covers Scoop on Windows, aqua, mise, `go install`, Docker images, `.deb`/`.rpm` packages, release archives, and signature verification.

## Quickstart

```sh
bronto auth login          # paste a management API key; stored in the OS keychain
bronto ping                # check the connection
bronto datasets list       # see what data you have
bronto search "status >= 500" -d <dataset> --since 1h
bronto search "status >= 500" -d <dataset> --since 1h | jq .   # JSONL when piped
```

The [quickstart](https://docs.bronto.io/cli/getting-started/quickstart) walks through these steps in more detail.

## Documentation

The full documentation is at **https://docs.bronto.io/cli**:

- [Authentication](https://docs.bronto.io/cli/getting-started/authentication): API keys, regions, profiles
- [Searching](https://docs.bronto.io/cli/guides/searching), [live tail](https://docs.bronto.io/cli/guides/live-tail), and [traces](https://docs.bronto.io/cli/guides/traces)
- [Managing resources](https://docs.bronto.io/cli/guides/resources): the shared `list | get | create | update | delete` pattern
- [Scripting and agents](https://docs.bronto.io/cli/guides/scripting) and [CI/CD](https://docs.bronto.io/cli/guides/ci-cd)
- [Configuration](https://docs.bronto.io/cli/configuration/config-files) and [troubleshooting](https://docs.bronto.io/cli/troubleshooting)
- [Command reference](https://docs.bronto.io/cli/reference/commands), generated from the CLI

For agents, [`skill.md`](./skill.md) is a short orientation and [`llms.txt`](./llms.txt) a 20-line summary. `bronto --help` and `bronto <command> --help` always match the installed binary. Platform concepts (datasets, the query language, monitors) are documented at [docs.bronto.io](https://docs.bronto.io).

## Contributing

```sh
git clone https://github.com/bronto-community/bronto-cli
cd bronto-cli
make build   # -> ./bronto
make test
```

See [CONTRIBUTING.md](./CONTRIBUTING.md) for the architecture map, test and lint expectations, and how to work on the docs.

[GOVERNANCE.md](./GOVERNANCE.md) explains how decisions are made, [MAINTAINERS.md](./MAINTAINERS.md) lists who makes them, and [ROADMAP.md](./ROADMAP.md) says what's planned for the next year. Report vulnerabilities as described in [SECURITY.md](./SECURITY.md).

## Telemetry

The bronto CLI doesn't phone home: it sends no analytics or usage data to Bronto or the maintainers. By default the only network calls it makes are the ones you ask for, to the Bronto API and ingestion endpoints you've configured.

You can opt in to OpenTelemetry tracing of the CLI's own runs. It is off unless you set the standard `OTEL_*` variables, and spans go only to the exporter those variables select. By default, argument values are sanitized before they're recorded; `BRONTO_TELEMETRY_CAPTURE` can turn that off or record nothing. See [Telemetry](https://docs.bronto.io/cli/configuration/telemetry).

## License

MIT, see [LICENSE](./LICENSE).

The Bronto name and logo are trademarks of Bronto, used with permission and **not** covered by the MIT license. See [TRADEMARK.md](./TRADEMARK.md).
