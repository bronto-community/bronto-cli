#!/usr/bin/env bash
# Zero-token end-to-end check of `bronto setup app --agent claude` (CI and local).
#
#   examples/instrument/agent-replay/ci-replay.sh [sample|negative...]   # default: all of them
#
# Claude Code runs for real, but ANTHROPIC_BASE_URL points it at the mock LLM in replay mode
# (mock-llm/mock_llm.py --replay), which plays back <sample>.jsonl: the model's side of one
# recorded agent run (read the files, edit main, add the telemetry module, run the smoke
# command, a final summary). The tool calls execute for real, so this exercises the runner's
# flags and permission rules, denial detection, the smoke run with Bronto export, setup's wait
# and verify against the test org, and the summary. It doesn't test what a real model would
# write: that's the agent eval (real model, not in CI yet).
#
# Per sample: a fresh git repository under /tmp (a symlink to /private/tmp on macOS, so the
# agent's resolved working directory differs from the path given; the throwaway repository
# commits unsigned) laid out like examples/instrument: the uninstrumented sample (app/, manifest,
# smoke.sh; no reference/) as the target, with mock-llm/ next to it, which smoke.sh starts from
# ../mock-llm (the smoke runs' temporary copies hold the whole repository). The scripts run the
# smoke command as {{SMOKE}}: the pinned copy the agent may run, wherever setup put it. Then
# setup runs with a dummy ANTHROPIC_API_KEY, and the test checks: exit 0 and verify healthy, the mock
# served every step with no error, the changed files are exactly the script's edits, the
# changes are committed on bronto/setup-instrumentation, no Bronto key in any file, $0 spent.
# Then one negative case: negative-outside-target.jsonl edits outside the target, which must
# be denied and end in instrument_agent_failed with nothing written.
#
# Needs: Go, python3, uv (Python samples), Node 22+ and npm (the AI SDK sample), claude
# (Claude Code CLI) on PATH, and the test org: BRONTO_IT_MGMT_KEY, BRONTO_IT_INGEST_KEY,
# BRONTO_IT_ORG_ID (optional), BRONTO_IT_REGION (default eu); locally run it through scripts/test-env.
# The negative case needs no Bronto credentials. REPLAY_PORT (default 8095) is the mock's port;
# BRONTO_BIN skips building the CLI.
#
# Recording a script (spends model tokens, about $0.15 per sample with Sonnet): REPLAY_RECORD=1
# runs the same flow with the mock as a recording proxy (--record) in front of the real API,
# using Claude Code's own credentials (ANTHROPIC_API_KEY, or the logged-in account), and writes
# the sample's .jsonl here. Only response bodies are stored; review the diff before committing.
set -uo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
repo="$(cd "$here/../../.." && pwd)"
examples="$repo/examples/instrument"
port="${REPLAY_PORT:-8095}"
region="${BRONTO_IT_REGION:-eu}"
record="${REPLAY_RECORD:-}"
# /tmp on purpose: on macOS it's a symlink, which the agent's edit rules must survive.
work="$(mktemp -d /tmp/cli-test-agent-replay.XXXXXX)"
rc=0
fails=0
mock_pid=

group() { if [[ -n "${GITHUB_ACTIONS:-}" ]]; then echo "::group::$*"; else echo "== $*"; fi; }
endgroup() { if [[ -n "${GITHUB_ACTIONS:-}" ]]; then echo "::endgroup::"; fi; }
fail() { echo "FAIL: $*" >&2; rc=1; fails=$((fails + 1)); }

stop_mock() {
  if [[ -n "$mock_pid" ]]; then kill "$mock_pid" 2>/dev/null; wait "$mock_pid" 2>/dev/null; mock_pid=; fi
}
# shellcheck disable=SC2329 # invoked through the EXIT trap below
cleanup() { stop_mock; rm -rf "$work"; }
trap cleanup EXIT

samples=("$@")
[[ ${#samples[@]} -gt 0 ]] || samples=(py-pydantic-ai py-langgraph ts-vercel-ai-sdk negative)

have_bronto=0
if [[ -n "${BRONTO_IT_MGMT_KEY:-}" && -n "${BRONTO_IT_INGEST_KEY:-}" ]]; then have_bronto=1; fi

# Claude Code must not inherit a parent Claude Code session's settings (when run from one),
# and gets no real Anthropic credentials in replay mode.
while IFS= read -r v; do unset "$v"; done < <(compgen -e | grep -E '^(CLAUDECODE|CLAUDE_CODE_|ANTHROPIC_BASE_URL$)')
if [[ -z "$record" ]]; then
  unset ANTHROPIC_AUTH_TOKEN
  export ANTHROPIC_API_KEY=replay-dummy-key
fi
export ANTHROPIC_BASE_URL="http://127.0.0.1:$port"
export CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1 DISABLE_AUTOUPDATER=1
# setup records the last setup next to the CLI config: keep it in the scratch dir.
export BRONTO_CONFIG_DIR="$work/config"
unset BRONTO_PROFILE BRONTO_INSTRUMENT_RUN_ID
if [[ $have_bronto == 1 ]]; then
  export BRONTO_API_KEY="$BRONTO_IT_MGMT_KEY" BRONTO_REGION="$region"
  # Optional: without it the CLI resolves the org from the API key (CI sets no variable).
  [[ -z "${BRONTO_IT_ORG_ID:-}" ]] || export BRONTO_ORG_ID="$BRONTO_IT_ORG_ID"
  export BRONTO_BASE_URL="https://api.${region}.bronto.io"
  export BRONTO_INGEST_URL="https://ingestion.${region}.bronto.io"
  export BRONTO_APP_URL="https://app.${region}.bronto.io"
fi

group "Versions"
claude --version || { echo "claude (Claude Code) isn't on PATH" >&2; exit 1; }
python3 --version
endgroup

bin="${BRONTO_BIN:-}"
if [[ -z "$bin" ]]; then
  group "Build bronto CLI"
  bin="$work/bronto"
  (cd "$repo" && CGO_ENABLED=0 go build -o "$bin" ./cmd/bronto) || { echo "build failed" >&2; exit 1; }
  endgroup
fi

# start_mock <mode args...>: the mock on $port, logging to $work/mock.log.
start_mock() {
  python3 "$examples/mock-llm/mock_llm.py" --port "$port" "$@" 2>"$work/mock.log" &
  mock_pid=$!
  if [[ -n "$record" ]]; then sleep 1; return 0; fi # GET / would go upstream
  for _ in $(seq 50); do
    if curl -fs "http://127.0.0.1:$port/" >/dev/null 2>&1; then return 0; fi
    sleep 0.1
  done
  echo "the mock didn't start:" >&2; cat "$work/mock.log" >&2; return 1
}

# mock_check <script>: the replay served every step and saw no error.
mock_check() {
  curl -fsS "http://127.0.0.1:$port/_replay/status" | python3 -c '
import json, sys
s = json.load(sys.stdin)
served, steps, side = len(s["served"]), s["steps"], s["side_calls"]
print(f"  mock: served {served}/{steps} steps, side calls {side}")
for e in s["errors"]:
    print(f"  mock error: {e}")
sys.exit(1 if s["errors"] or served != steps else 0)'
}

# new_target <sample> <name>: a fresh, committed git repository <name> holding the uninstrumented
# sample and mock-llm/ next to it (smoke.sh starts the mock from ../mock-llm); prints the sample's
# directory, the target.
new_target() {
  local src="$examples/$1" repo="$work/$2" dir="$work/$2/$1"
  mkdir -p "$dir"
  cp -R "$src/." "$dir/"
  rm -rf "$dir/reference" "$dir/.venv" "$dir/node_modules"
  cp -R "$examples/mock-llm" "$repo/mock-llm"
  cp "$examples/.gitignore" "$repo/.gitignore"
  git -C "$repo" init -q -b main
  git -C "$repo" config user.name "cli-test" && git -C "$repo" config user.email "cli-test@example.invalid"
  git -C "$repo" config commit.gpgsign false # a throwaway repository: unsigned commits
  git -C "$repo" add -A && git -C "$repo" commit -q -m "uninstrumented sample" || return 1
  echo "$dir"
}

for sample in "${samples[@]}"; do
  [[ $sample != negative ]] || continue
  script="$here/$sample.jsonl"
  suffix="$(date -u +%H%M%S)-$(od -An -N3 -tx1 /dev/urandom | tr -d ' \n')"
  run_id="run-$(date -u +%Y%m%d)-$suffix"
  # A fixed service name (one dataset, not one per run); the run id keeps runs apart.
  service="cli-test-agent-replay-${sample#*-}"
  before=$fails
  group "$sample: setup app --agent claude (${record:+recording, }run $run_id)"
  target="$(new_target "$sample" "cli-test-agent-replay-$sample")" || { fail "$sample: couldn't prepare the target"; endgroup; continue; }
  if [[ -n "$record" ]]; then
    start_mock --record "$script" || { fail "$sample: mock"; endgroup; continue; }
  else
    [[ -f "$script" ]] || { fail "$sample: no script $script"; endgroup; continue; }
    start_mock --replay "$script" || { fail "$sample: mock"; endgroup; continue; }
  fi
  if [[ $have_bronto == 1 ]]; then
    BRONTO_INGEST_KEY="$BRONTO_IT_INGEST_KEY" "$bin" setup app "$target" --agent claude --yes \
      --run-id "$run_id" --service-name "$service" --wait "${E2E_WAIT:-3m}" -o json >"$work/summary.json"
    code=$?
  else
    echo "BRONTO_IT_MGMT_KEY and BRONTO_IT_INGEST_KEY are needed (run through scripts/test-env)" >&2
    code=2
  fi
  endgroup
  sed 's/^/  /' "$work/mock.log"
  if [[ -n "$record" ]]; then
    stop_mock
    echo "$sample: setup exited $code; recorded $(wc -l <"$script" | tr -d ' ') steps to $script"
    # shellcheck disable=SC2016 # Python, not shell
    python3 -c 'import json,sys; a=json.load(open(sys.argv[1])).get("agent",{}); t, c = a.get("turns"), a.get("cost_usd", 0); print(f"  agent: {t} turns, ${c:.4f}")' "$work/summary.json" 2>/dev/null
    [[ $code == 0 ]] || fail "$sample: setup exited $code while recording"
    continue
  fi
  mock_check "$script" || fail "$sample: the replay didn't run as scripted"
  stop_mock
  [[ $code == 0 ]] || { fail "$sample: setup exited $code"; continue; }
  # The changed files are exactly the files the script edits or writes; verify healthy; $0.
  python3 - "$work/summary.json" "$script" <<'PY' || fail "$sample: summary checks"
import json, sys
s = json.load(open(sys.argv[1]))
want = set()
for line in open(sys.argv[2]):
    for b in json.loads(line)["content"] if line.strip() else []:
        if b.get("type") == "tool_use" and b["name"] in ("Edit", "Write") and not b.get("expect_error"):
            want.add(b["input"]["file_path"].removeprefix("{{TARGET}}/"))
got = set(s.get("changed_files") or [])
verify = (s.get("verify") or {}).get("status")
agent = s.get("agent") or {}
print(f"  changed: {sorted(got)}; verify: {verify}; agent: {agent.get('turns')} turns, {agent.get('tool_calls')} tool calls, ${agent.get('cost_usd')}")
ok = True
if got != want:
    print(f"  changed files {sorted(got)}, the script edits {sorted(want)}"); ok = False
if verify != "healthy":
    print(f"  verify status {verify}, want healthy"); ok = False
if agent.get("cost_usd"):
    print(f"  the agent reported ${agent['cost_usd']}: replay should spend nothing"); ok = False
if agent.get("denied_edits"):
    print(f"  denied edits: {agent['denied_edits']}"); ok = False
sys.exit(0 if ok else 1)
PY
  # Committed on setup's branch: exactly the changed files (the smoke run's .venv or
  # node_modules may stay untracked).
  branch="$(git -C "$target" branch --show-current)"
  committed="$(git -C "$target" diff --relative --name-only main...HEAD | LC_ALL=C sort | tr '\n' ' ')"
  changed="$(python3 -c 'import json,sys; print(" ".join(sorted(json.load(open(sys.argv[1]))["changed_files"])))' "$work/summary.json")"
  if [[ "$branch" != bronto/setup-instrumentation || "$committed" != "$changed " || -n "$(git -C "$target" status --porcelain --untracked-files=no)" ]]; then
    fail "$sample: on branch $branch, committed: $committed; changed: $changed"
  fi
  if grep -rqF --exclude-dir=.venv --exclude-dir=node_modules --exclude-dir=.git -- "$BRONTO_IT_INGEST_KEY" "$target"; then
    fail "$sample: the ingestion key is in a file"
  fi
  [[ $fails == "$before" ]] && echo "$sample: PASS"
done

if [[ -z "$record" && " ${samples[*]} " == *" negative "* ]]; then
  # Negative: an edit outside the target is denied, and setup fails before any smoke run.
  before=$fails
  group "negative: an edit outside the target"
  target="$(new_target py-pydantic-ai cli-test-agent-replay-negative)" || fail "negative: couldn't prepare the target"
  outside="$(dirname "$target")/cli-test-outside.py"
  start_mock --replay "$here/negative-outside-target.jsonl"
  BRONTO_INGEST_KEY="${BRONTO_IT_INGEST_KEY:-replay-placeholder}" "$bin" setup app "$target" --agent claude --yes \
    --service-name cli-test-agent-replay-negative -o json >/dev/null 2>"$work/negative.err"
  code=$?
  endgroup
  sed 's/^/  /' "$work/mock.log"
  mock_check || fail "negative: the replay didn't run as scripted"
  stop_mock
  err="$(python3 -c 'import json,sys
for l in open(sys.argv[1]):
    try: print(json.loads(l)["error"]["code"]); break
    except (ValueError, KeyError, TypeError): pass' "$work/negative.err")"
  echo "  exit $code, error code ${err:-none}"
  if [[ $code == 0 || "$err" != instrument_agent_failed ]]; then
    fail "negative: want instrument_agent_failed, got exit $code ($err)"; sed 's/^/  /' "$work/negative.err"
  fi
  grep -q "denied" "$work/negative.err" || fail "negative: the error doesn't name the denied edit"
  [[ ! -e "$outside" ]] || fail "negative: $outside was written"
  [[ $fails == "$before" ]] && echo "negative: PASS"
fi

exit $rc
