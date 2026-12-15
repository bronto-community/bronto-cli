# Roadmap

Written 2026-12. Covers 2027. The maintainers review it at least once a year,
and whenever plans change. The next review is due by 2027-12.

This is a plan, not a promise. Each item links to the issue that tracks it;
the issue has the current state. Priorities can change when the Bronto API
changes or users ask for something else. To propose a change, open an issue.

## What we plan to do

### Supply chain and OpenSSF Silver

Reach the OpenSSF Best Practices Silver badge and keep the Scorecard score from
slipping ([#331](https://github.com/bronto-community/bronto-cli/issues/331)):

- Governance, roadmap, vulnerability process and upgrade docs (#332 to #336).
- A threat model and assurance case (#335).
- Reproducible release builds (#340) and `make install` with `PREFIX` and
  `DESTDIR` (#339).
- A Security section in the release notes (#338).
- An 80% coverage floor (#341), Harden-Runner in block mode (#345), and
  nightly checks that fail when a score drops (#342, #346).

### More install channels

- winget for Windows ([#176](https://github.com/bronto-community/bronto-cli/issues/176)).
  The release workflow already supports it; it waits on the account setup.
- The AUR for Arch Linux ([#175](https://github.com/bronto-community/bronto-cli/issues/175)).
  On hold until AUR account registration reopens.

### Cover more of the Bronto API

- Decide on server-side patterns: compare `POST /patterns` with the client-side
  clustering in `bronto search --patterns`
  ([#190](https://github.com/bronto-community/bronto-cli/issues/190), part of
  [#123](https://github.com/bronto-community/bronto-cli/issues/123)).
- Verify the newer commands against the live API (#282) and resolve the places
  where the live API and the published spec disagree (#270).
- Close the dashboard and metric definition gaps once the API supports them
  (#204, #206, #208).

### Usability

- Group the top-level commands in `bronto --help`
  ([#287](https://github.com/bronto-community/bronto-cli/issues/287)).
- Follow-ups to sign-in and sign-up from the command line (#301, #325).
- Keep the bronto CLI easy for coding agents to use: `skill.md`, `bronto mcp`
  and `bronto setup`.

### Parked

- Exporting this project's own GitHub Actions runs to Bronto as traces
  ([#184](https://github.com/bronto-community/bronto-cli/issues/184)). The
  design is written down; it waits for a decision on where the data goes and
  whether the command belongs in the CLI.

### 1.0

There's no date for 1.0. It comes once the commands, flags and JSON output
have gone a few releases without a breaking change. Until then, the
[breaking-change policy](https://docs.bronto.io/cli/getting-started/install#upgrade)
for 0.x releases applies.

## What we won't do

- **Endpoints with a better CLI equivalent or no CLI use:** `/live-tail`
  (`bronto tail` polls search instead), `/users/all` (overlaps with
  `bronto users list`), switching the active org through the access API, and
  the AI endpoints `explain-error` and `widget-creation-assistant`. All of them
  stay reachable with `bronto api`. See [#123](https://github.com/bronto-community/bronto-cli/issues/123).
- **Features the Bronto API doesn't offer.** The CLI wraps the API; it doesn't
  add server-side behavior of its own.
- **Usage analytics.** The CLI sends no telemetry to Bronto or the maintainers,
  and won't start.
- **A general shell or CI tracer.** Other open-source tools already do this
  well (#184).
- **Fixes for older releases.** Only the latest release gets fixes; see
  [SECURITY.md](./SECURITY.md#supported-versions).
- **The OpenSSF Gold badge** in 2027. It needs a second reviewer on most
  changes and contributors independent of Bronto, which the project doesn't
  have yet.
