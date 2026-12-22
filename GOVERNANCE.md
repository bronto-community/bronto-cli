# Governance

bronto-cli is an open-source project sponsored by [Bronto](https://bronto.io) and
run in the open on GitHub under the `bronto-community` organization. It is a
community artifact: Bronto pays for the maintainers' time, but the bronto CLI is
not covered by Bronto's product support. This document says who decides what,
and how the project keeps going if a maintainer is unavailable.

## Roles

- **Users** run the bronto CLI, report bugs and ask questions in
  [GitHub issues](https://github.com/bronto-community/bronto-cli/issues).
- **Contributors** open issues and pull requests. Anyone can contribute; see
  [CONTRIBUTING.md](./CONTRIBUTING.md).
- **Maintainers** review and merge pull requests, triage issues, handle
  security reports and cut releases. They are listed in
  [MAINTAINERS.md](./MAINTAINERS.md).
- **The lead maintainer** is a maintainer who also sets the
  [roadmap](./ROADMAP.md), approves releases and settles disagreements that
  maintainers can't resolve themselves.

## How decisions are made

- Day-to-day changes are decided in pull requests. A pull request merges when
  all required checks pass and every review thread is resolved. Maintainers
  merge with squash or rebase; there are no merge commits.
- Larger changes (a new command group, a breaking change, a new install
  channel, a change to this document) start as an issue, so the design is
  agreed before code is written.
- Maintainers aim for consensus. If they can't reach it, the lead maintainer
  decides and writes the reason in the issue or pull request.
- Product scope follows the Bronto API: the bronto CLI wraps what the API
  offers. Requests that need a new API come to the CLI after the API ships.

## Releases

Only maintainers push release tags. A tag starts the release workflow, which
waits in the `release` GitHub environment until a maintainer approves it. Today
the lead maintainer is the only approver. Release notes are generated from
Conventional Commit messages; see [Upgrading](https://docs.bronto.io/cli/getting-started/install#upgrade)
for how breaking changes are called out.

## Security reports

Vulnerabilities are reported privately and handled as described in
[SECURITY.md](./SECURITY.md). Maintainers and repository admins can see and
work on private security advisories.

## Conduct

Everyone in the project follows the [Code of Conduct](./CODE_OF_CONDUCT.md).
Maintainers enforce it.

## Becoming a maintainer

A contributor becomes a maintainer after a sustained record of good pull
requests and reviews, usually over several months. An existing maintainer
proposes them in an issue, and the lead maintainer decides. A maintainer who
steps down, or is inactive for six months, moves to an emeritus list in
[MAINTAINERS.md](./MAINTAINERS.md) and loses write access.

## Continuity

The project must keep shipping fixes if a maintainer is gone for a week or
more. The plan:

- **Repository and organization admin:** besides the maintainers, several
  Bronto staff hold admin rights on the repository and the `bronto-community`
  organization. They can grant access to a new maintainer.
- **Releases:** an admin can add a maintainer as a required reviewer of the
  `release` environment, so releases can go on without the lead maintainer.
- **Publishing credentials:** the tokens and keys the release workflow uses are
  stored as GitHub environment and organization secrets, never in the
  repository or on one person's machine. If a maintainer leaves or is
  unavailable, an admin rotates every credential that maintainer could read
  and updates the secrets.
- **Package namespaces:** the Homebrew tap and Scoop bucket are repositories in
  the `bronto-community` organization. The container images are published
  under the organization on ghcr.io and under Bronto's account on Docker Hub.

TODO(maintainers): confirm that every publishing credential belongs to a Bronto-owned account or app rather than a personal account, and move any that don't.

TODO(maintainers): name the person who holds backup admin and release approval when the lead maintainer is unavailable, and add them as a second reviewer of the `release` environment.

The bus factor is 1 today: only the lead maintainer has the context and access
to cut a release alone. Adding a second maintainer with release approval is the
first step to raise it.

## Changing this document

Changes to this document go through a pull request that the lead maintainer
approves.
