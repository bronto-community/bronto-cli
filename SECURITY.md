# Security Policy

## Reporting a vulnerability

Please report suspected vulnerabilities **privately** via GitHub's security
advisory flow: [Report a vulnerability](https://github.com/bronto-community/bronto-cli/security/advisories/new).
Do not open a public issue for security reports.

You can expect an initial response within a few business days. Please include
a description, reproduction steps, and the affected version (`bronto --version`).

## Supported versions

Only the latest release receives security fixes. Update with your package
manager or from the [releases page](https://github.com/bronto-community/bronto-cli/releases).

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

- `bronto` stores API keys in the OS keychain where available (file fallback
  with restrictive permissions otherwise); it never transmits keys anywhere
  except the configured Bronto API host.
- The plugin mechanism (`bronto-<name>` on PATH) executes local binaries by
  design; treat plugin installation with the same care as installing any
  executable.
