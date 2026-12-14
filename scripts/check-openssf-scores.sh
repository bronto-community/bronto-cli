#!/usr/bin/env bash
# check-openssf-scores.sh — fail when the OpenSSF Scorecard or the Best
# Practices badge level falls below the floors in .github/openssf-floors.json.
# Run nightly by the scores-nightly job; raise the floors as the scores go up.
#
# Usage: scripts/check-openssf-scores.sh [floors.json]
# Env:   SCORECARD_URL, BESTPRACTICES_URL override the endpoints (testing).
set -euo pipefail
cd "$(dirname "$0")/.."

floors=${1:-.github/openssf-floors.json}
scorecard_url=${SCORECARD_URL:-https://api.securityscorecards.dev/projects/github.com/bronto-community/bronto-cli}
bp_url=${BESTPRACTICES_URL:-https://www.bestpractices.dev/projects/18151.json}

command -v jq >/dev/null || { echo "check-openssf-scores: jq is required" >&2; exit 2; }
[ -f "$floors" ] || { echo "check-openssf-scores: floors file not found: $floors" >&2; exit 2; }

fetch() { # fetch <url> <label>
  curl -fsS --retry 3 --retry-delay 5 --max-time 60 "$1" ||
    { echo "check-openssf-scores: could not fetch $2 from $1" >&2; exit 2; }
}

scorecard=$(fetch "$scorecard_url" "the Scorecard")
bp=$(fetch "$bp_url" "the Best Practices project")

fail=0
note() { printf 'FAIL: %s\n' "$*" >&2; fail=1; }

overall=$(jq -er '.score' <<<"$scorecard") ||
  { echo "check-openssf-scores: no .score in the Scorecard response" >&2; exit 2; }
overall_floor=$(jq -er '.scorecard.overall' "$floors")
if jq -en --argjson s "$overall" --argjson f "$overall_floor" '$s < $f' >/dev/null; then
  note "Scorecard overall $overall is below the floor $overall_floor"
else
  echo "ok: Scorecard overall $overall (floor $overall_floor)"
fi

while IFS=$'\t' read -r name floor; do
  got=$(jq -r --arg n "$name" '[.checks[] | select(.name == $n) | .score][0] // "missing"' <<<"$scorecard")
  if [ "$got" = "missing" ]; then
    note "Scorecard check $name is missing from the response"
  elif [ "$got" -lt "$floor" ]; then
    note "Scorecard check $name is $got, below the floor $floor"
  else
    echo "ok: $name $got (floor $floor)"
  fi
done < <(jq -r '.scorecard.checks | to_entries[] | [.key, .value] | @tsv' "$floors")

# Badge levels in ascending order; a missing or unknown level ranks below all.
rank() { jq -nr --arg l "$1" '["in_progress","passing","silver","gold"] | index($l) // -1'; }
level=$(jq -er '.badge_level' <<<"$bp") ||
  { echo "check-openssf-scores: no .badge_level in the Best Practices response" >&2; exit 2; }
level_floor=$(jq -er '.best_practices.badge_level' "$floors")
if [ "$(rank "$level")" -lt "$(rank "$level_floor")" ]; then
  note "Best Practices badge level is $level, below the floor $level_floor"
else
  echo "ok: Best Practices badge level $level (floor $level_floor)"
fi

if [ "$fail" -ne 0 ]; then
  echo "check-openssf-scores: FAILED; fix the regression, or lower $floors deliberately" >&2
  exit 1
fi
echo "check-openssf-scores: ok"
