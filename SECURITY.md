# Security Policy

## Reporting a vulnerability

Please report suspected vulnerabilities **privately** via GitHub's security
advisory flow: [Report a vulnerability](https://github.com/bronto-community/bronto-cli/security/advisories/new).
Do not open a public issue for security reports.

Please include a description, reproduction steps, and the affected version
(`bronto --version`).

## How we handle a report

1. **Acknowledge.** A maintainer replies on the advisory to confirm we received
   the report.
2. **Triage.** We reproduce the problem, decide whether it is a vulnerability
   in the bronto CLI, and rate its severity with CVSS. If it isn't ours (for
   example, a problem in the Bronto platform or a dependency), we say so and
   help you reach the right people.
3. **Fix in private.** We develop the fix in a private fork of the GitHub
   security advisory, so nothing is public before a release. We invite you to
   the advisory to review the fix if you like.
4. **Release.** We publish a new release with the fix. Its release notes point
   to the advisory.
5. **Disclose.** We publish the advisory and request a CVE through GitHub
   where one applies. We agree the publication date with you.

### Response times

| Step | Target |
| --- | --- |
| First response | 3 business days |
| Triage result (accepted or not, with a severity) | 10 business days |
| Fixed release for critical and high severity | 30 days after triage |
| Fixed release for medium and low severity | 90 days after triage |

These are targets for a small team, not guarantees. If we'll miss one, we tell
you on the advisory and say why. We ask you to keep the report private until
the advisory is published or 90 days have passed, whichever comes first.

### Credit

We name reporters in the advisory and the release notes, unless you ask us not
to. Tell us the name or handle you want us to use.

Past reporters:

- None yet.

## Supported versions

Only the latest release receives security fixes. Update with your package
manager or from the [releases page](https://github.com/bronto-community/bronto-cli/releases).
[Upgrade the bronto CLI](https://docs.bronto.io/cli/getting-started/install#upgrade)
covers each install method and how breaking changes are announced.

| Version | Supported |
| --- | --- |
| latest release | yes |
| older releases | no |

## Verifying releases

Release checksums are signed with [cosign](https://docs.sigstore.dev/) (keyless):

```sh
cosign verify-blob \
  --bundle checksums.txt.sigstore.json \
  --certificate-identity-regexp 'github.com/bronto-community/bronto-cli' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  checksums.txt
sha256sum --check --ignore-missing checksums.txt
```

Releases up to v0.12.0 have no bundle, only `checksums.txt.sig` and `checksums.txt.pem`.
Verify those with:

```sh
cosign verify-blob \
  --certificate checksums.txt.pem \
  --signature checksums.txt.sig \
  --certificate-identity-regexp 'github.com/bronto-community/bronto-cli' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  checksums.txt
```

The [Setup bronto CLI](https://github.com/bronto-community/setup-bronto-cli) GitHub Action runs
this verification on every install, with a stricter identity: the certificate must come from
`release.yml` running for exactly the requested tag.

Release archives and packages also carry signed [SLSA build provenance](https://slsa.dev/).
Verify that an artifact was built by this repo's release workflow with:

```sh
gh attestation verify bronto_<version>_<os>_<arch>.tar.gz --repo bronto-community/bronto-cli
```

Each release also attaches the same provenance as `bronto_<version>.intoto.jsonl`.
To verify without network access, save the trust roots while online, then pass
both files:

```sh
gh attestation trusted-root > trusted_root.jsonl
gh attestation verify bronto_<version>_<os>_<arch>.tar.gz --repo bronto-community/bronto-cli \
  --bundle bronto_<version>.intoto.jsonl --custom-trusted-root trusted_root.jsonl
```

SPDX SBOMs for every archive are attached to each release. Container images
on ghcr.io and Docker Hub (`brontoio/bronto-cli`, the same digests) carry
BuildKit provenance and SBOM attestations, and from releases after v0.12.0
also the signed build provenance above:

```sh
gh attestation verify oci://ghcr.io/bronto-community/bronto-cli:<version> --repo bronto-community/bronto-cli
```

## Scope notes

[THREAT_MODEL.md](./THREAT_MODEL.md) describes the threats the bronto CLI
defends against and how. In short:

### What the bronto CLI protects

- **Stored credentials.** `bronto` stores API keys and browser sessions in the
  OS keychain where available (file fallback with restrictive permissions
  otherwise). It never transmits keys anywhere except the configured Bronto
  API host. A project `.bronto.toml` can't change which host that is.
- **Traffic to Bronto.** The default API and ingestion endpoints use HTTPS, and
  the CLI refuses a redirect from HTTPS to plain HTTP.
- **Secrets in output.** `--debug` and `--dry-run` redact API keys and other
  secrets.
- **The release itself.** Releases are signed and carry build provenance and
  SBOMs; see [Verifying releases](#verifying-releases).

### What it doesn't protect against

- **A compromised local account or machine.** Anyone who can run code as your
  user can read the keychain entry or the fallback file, and can replace the
  `bronto` binary.
- **Plugins.** The plugin mechanism (`bronto-<name>` on `PATH`) executes local
  binaries by design; treat plugin installation with the same care as
  installing any executable.
- **Keys you pass on the command line or in the environment.** `--api-key` can
  show up in your shell history and process list; `BRONTO_API_KEY` is visible
  to every process you start. Prefer `bronto auth login` on a workstation.
- **Endpoints you point it at.** If you set `base_url` or `ingest_url` to a
  host you don't control, or to plain HTTP, that host sees your API key.
- **The Bronto platform.** Vulnerabilities in Bronto's API or web app are out
  of scope here. If you aren't sure where a problem lies, report it here and
  we'll pass it on.
