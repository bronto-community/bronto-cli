#!/usr/bin/env bash
# Builds a goreleaser snapshot twice from the same commit and fails if the
# archives, packages or binaries differ (OpenSSF build_repeatable).
# SBOMs, signing and publishing are skipped: they are out of scope.
set -euo pipefail
cd "$(dirname "$0")/.."

: "${GORELEASER:?run this through make repro, which sets the goreleaser pin}"

sums() {
  (cd dist && find . -type f \( -name '*.tar.gz' -o -name '*.zip' -o -name '*.deb' -o -name '*.rpm' \
    -o -path './bronto_*/bronto' -o -path './bronto_*/bronto.exe' \) -print0 | sort -z | xargs -0 shasum -a 256)
}

for run in 1 2; do
  $GORELEASER release --snapshot --clean --skip=publish,sbom,sign >/dev/null
  sums >"/tmp/repro-$run.sums"
  [ -s "/tmp/repro-$run.sums" ] || { echo "no artifacts found in dist/" >&2; exit 1; }
  # Different wall-clock time between builds must not matter.
  if [ "$run" = 1 ]; then sleep 2; fi
done

if diff -u /tmp/repro-1.sums /tmp/repro-2.sums; then
  echo "reproducible: $(wc -l </tmp/repro-1.sums | tr -d ' ') artifacts identical across two builds"
else
  echo "::error::two builds of the same commit differ" >&2
  exit 1
fi
