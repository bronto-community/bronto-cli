#!/usr/bin/env bash
# docs-links-external.sh — fail when a link to https://docs.bronto.io/ in
# docs/cli/ or docs/reference-links.yaml points at a page that 404s.
# `mint broken-links` only checks internal links.
#
# The official docs repo (brontoio/bronto-docs) is private, so its docs.json
# is out of reach for CI and for most contributors; this asks the live site
# with a HEAD request per page instead, following redirects so a moved
# page must still land somewhere real.
#
# Skipped: /api-reference/ (generated from the OpenAPI spec). #anchors and
# ?queries are stripped before the check.
#
# Usage: scripts/docs-links-external.sh
set -euo pipefail
cd "$(dirname "$0")/.."

urls=$(grep -rhoE --include='*.md' --include='*.mdx' --include='reference-links.yaml' \
    'https://docs\.bronto\.io[^][:space:])"'"'"'<>]*' docs/cli docs/reference-links.yaml |
  sed -E 's/[#?].*$//; s#/+$##' |
  grep -vE '^https://docs\.bronto\.io/api-reference(/|$)' | sort -u || true)

fail=0 n=0
for url in $urls; do
  n=$((n + 1))
  code=$(curl -sIL --max-redirs 5 -o /dev/null -w '%{http_code}' --retry 3 --retry-delay 3 --max-time 30 "$url") || code=000
  case $code in
    2??|3??) ;;
    *) printf 'FAIL: %s returned %s\n' "$url" "$code" >&2; fail=1 ;;
  esac
done
echo "docs-links-external: checked $n links"
exit $fail
