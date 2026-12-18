#!/usr/bin/env bash
# End-to-end check of `bronto setup cluster --pr` against a real, throwaway GitHub
# repository (CI only: the setup-instrument-e2e workflow's pr job).
#
#   GH_TOKEN=<token for that repository only> examples/instrument/cluster/pr-e2e.sh <owner/repo>
#
# The token needs contents: write and pull-requests: write on that one repository (the
# workflow mints a GitHub App installation token scoped to it). No cluster: a kubectl
# stand-in answers detection's read-only calls with the unit tests' fixture, since this
# checks the pull request flow, not detection. It runs setup twice and checks that the
# second run updated the same pull request instead of opening another, then always
# closes the pull request and deletes the branch.
set -uo pipefail

target="${1:?usage: pr-e2e.sh <owner/repo>}"
: "${GH_TOKEN:?GH_TOKEN must be set}"
repo="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
work="$(mktemp -d)"
bin="$work/bronto"
api="${GITHUB_API_URL:-https://api.github.com}"
# One branch per run (the branch is named after the kube context), so runs never collide.
kctx="cli-test-pr-${GITHUB_RUN_ID:-local}-${GITHUB_RUN_ATTEMPT:-1}"
branch="bronto/instrument-cluster-$kctx"
rc=0

fail() { echo "FAIL: $*" >&2; rc=1; }
gh_api() { # method path [json body]
  curl -fsS -X "$1" -H "Authorization: Bearer $GH_TOKEN" -H "Accept: application/vnd.github+json" \
    -H "X-GitHub-Api-Version: 2022-11-28" "$api$2" ${3:+-d "$3"}
}
open_prs() {
  gh_api GET "/repos/$target/pulls?state=open&head=${target%%/*}:$branch" |
    python3 -c 'import json,sys; print(" ".join(str(p["number"]) for p in json.load(sys.stdin)))'
}

# shellcheck disable=SC2329 # runs through the EXIT trap
cleanup() {
  local n
  for n in $(open_prs 2>/dev/null); do
    gh_api PATCH "/repos/$target/pulls/$n" '{"state":"closed"}' >/dev/null && echo "closed pull request #$n"
  done
  gh_api DELETE "/repos/$target/git/refs/heads/$branch" >/dev/null 2>&1 && echo "deleted branch $branch"
  rm -rf "$work"
}
trap cleanup EXIT

(cd "$repo" && CGO_ENABLED=0 go build -o "$bin" ./cmd/bronto) || { echo "build failed" >&2; exit 1; }

# kubectl stand-in: the workloads fixture, no managed platform.
mkdir -p "$work/kbin"
cat >"$work/kbin/kubectl" <<EOF
#!/bin/sh
case "\$*" in
  *api-versions*) echo v1 ;;
  *"get nodes"*) echo '{"items":[{"metadata":{"name":"ci-node"}}]}' ;;
  *"get-contexts"*) echo "$kctx" ;;
  *"get deployments"*) cat "$repo/internal/instrument/testdata/cluster.json" ;;
  *"get crd"*) ;; # no OpenTelemetry Operator
  *) echo "unexpected kubectl \$*" >&2; exit 1 ;;
esac
EOF
chmod +x "$work/kbin/kubectl"
export PATH="$work/kbin:$PATH" BRONTO_REGION="${BRONTO_IT_REGION:-eu}" BRONTO_CONFIG_DIR="$work/config"
unset BRONTO_API_KEY BRONTO_INSTRUMENT_RUN_ID

echo "== plan"
"$bin" setup cluster "$kctx" -n shop --pr="$target" --dry-run || { fail "plan"; exit 1; }

for i in 1 2; do
  echo "== setup cluster --pr, run $i"
  # The fixture runs a collector of its own: amend keeps it (and gives it a step).
  "$bin" setup cluster "$kctx" -n shop --pr="$target" --yes --no-wait --existing amend 2>&1 | tee "$work/run$i.log"
  [[ ${PIPESTATUS[0]} == 0 ]] || { fail "run $i"; exit 1; }
done
grep -q "opened pull request" "$work/run1.log" || fail "run 1 must open a pull request"
grep -q "updated pull request" "$work/run2.log" || fail "run 2 must update the same pull request"
grep -q "no new commit" "$work/run2.log" || fail "run 2 had the same files: no new commit expected"

prs="$(open_prs)"
if [[ $(wc -w <<<"$prs") != 1 ]]; then fail "want one open pull request for $branch, got: $prs"; fi
n="${prs%% *}"
if [[ -n $n ]]; then
  files="$(gh_api GET "/repos/$target/pulls/$n/files" | python3 -c 'import json,sys; print(" ".join(sorted(f["filename"] for f in json.load(sys.stdin))))')"
  echo "pull request #$n files: $files"
  [[ $files == "bronto/collector-values.yaml bronto/obi-values.yaml" ]] || fail "unexpected files: $files"
fi
[[ $rc == 0 ]] && echo "PR e2e: PASS"
exit $rc
