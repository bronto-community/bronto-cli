#!/usr/bin/env bash
# End-to-end check of `bronto setup compose` on a CI runner (also runs locally).
#
#   examples/instrument/compose/ci-e2e.sh
#
# Builds the CLI, copies the example to a scratch dir, runs `setup compose`, brings the
# stack up (mock LLM, three uninstrumented agent apps, OBI, collector), sends one
# conversation per app, then checks two oracles:
#   (a) local, no credentials: the collector also writes traces to a file; every service
#       must have gen_ai chat spans tagged with the run id (OBI, one sidecar per service, is
#       the only instrumentation). Failure fails the run.
#   (b) Bronto: `bronto setup verify --expect genai` per service. Needs BRONTO_IT_MGMT_KEY and
#       BRONTO_IT_INGEST_KEY (test org); skipped with a message when they are not set.
# Always tears the stack down. Region: BRONTO_IT_REGION (default eu).
set -uo pipefail

repo="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
work="$(mktemp -d)"
bin="$work/bronto"
services=(cli-test-instrument-pydantic-ai cli-test-instrument-langgraph cli-test-instrument-vercel-ai-sdk)
run_id="run-$(date -u +%Y%m%d%H%M%S)-$(od -An -N4 -tx1 /dev/urandom | tr -d ' \n')"
region="${BRONTO_IT_REGION:-eu}"
rc=0
compose=()

group() { if [[ -n "${GITHUB_ACTIONS:-}" ]]; then echo "::group::$*"; else echo "== $*"; fi; }
endgroup() { if [[ -n "${GITHUB_ACTIONS:-}" ]]; then echo "::endgroup::"; fi; }
fail() { echo "FAIL: $*" >&2; rc=1; }

dump_logs() {
  [[ ${#compose[@]} -gt 0 ]] || return 0
  group "docker compose ps"; "${compose[@]}" ps -a; endgroup
  local s
  for s in "${services[@]}"; do
    group "bronto-obi-$s logs"; "${compose[@]}" logs --no-color --tail 200 "bronto-obi-$s"; endgroup
  done
  group "bronto-collector logs"; "${compose[@]}" logs --no-color --tail 200 bronto-collector; endgroup
  group "app logs"; "${compose[@]}" logs --no-color --tail 40 "${services[@]}" mock-llm; endgroup
  if [[ -s "$work/ex/compose/ci-out/traces.jsonl" ]]; then
    echo "collected trace file: $(wc -l <"$work/ex/compose/ci-out/traces.jsonl") lines"
  fi
}

cleanup() {
  if [[ ${#compose[@]} -gt 0 ]]; then
    "${compose[@]}" down -v --remove-orphans >/dev/null 2>&1 || true
  fi
  # ci-out is written by the collector container (other uid); remove through docker if needed.
  rm -rf "$work" 2>/dev/null || true
}
trap cleanup EXIT

group "Environment diagnostics"
uname -srm
echo "BTF: $([[ -e /sys/kernel/btf/vmlinux ]] && echo present || echo MISSING) (/sys/kernel/btf/vmlinux)"
docker info --format 'security options: {{.SecurityOptions}}'$'\n''docker: {{.ServerVersion}}, os: {{.OperatingSystem}}, kernel: {{.KernelVersion}}, arch: {{.Architecture}}'
docker info --format '{{.CgroupVersion}}' 2>/dev/null | sed 's/^/cgroup v/'
endgroup

group "Build bronto CLI"
(cd "$repo" && CGO_ENABLED=0 go build -o "$bin" ./cmd/bronto) || { echo "build failed" >&2; exit 1; }
endgroup

mkdir -p "$work/ex"
cp -r "$repo/examples/instrument/." "$work/ex/"
cd "$work/ex/compose" || exit 1
mkdir -m 0777 ci-out

# The collector key: the test org's ingestion key when present, a placeholder otherwise
# (the local oracle does not need Bronto; the export then fails with 401s, which is fine).
have_bronto=0
if [[ -n "${BRONTO_IT_MGMT_KEY:-}" && -n "${BRONTO_IT_INGEST_KEY:-}" ]]; then have_bronto=1; fi
export BRONTO_INGEST_KEY="${BRONTO_IT_INGEST_KEY:-ci-placeholder-key}"
export BRONTO_REGION="$region"
export BRONTO_INSTRUMENT_RUN_ID="$run_id"

group "bronto setup compose"
"$bin" setup compose --yes --tier baseline || { fail "setup compose"; exit 1; }
endgroup

compose=(docker compose -f docker-compose.yml -f docker-compose.ci.yml)
group "docker compose up"
"${compose[@]}" up -d --build || { fail "compose up"; dump_logs; exit 1; }
endgroup

# OBI attaches asynchronously; early requests can be reset while it toggles its injector.
sleep 30
group "smoke"
smoked=0
for attempt in 1 2 3; do
  if ./smoke.sh; then smoked=1; break; fi
  echo "smoke attempt $attempt failed; retrying" >&2
  sleep 10
done
[[ $smoked == 1 ]] || { fail "smoke did not succeed"; dump_logs; exit 1; }
endgroup

# Oracle (a): gen_ai chat spans per service in the collector's file export.
check_local() {
  python3 - "$work/ex/compose/ci-out/traces.jsonl" "$run_id" "${services[@]}" <<'PY'
import json, sys
path, run_id, wanted = sys.argv[1], sys.argv[2], sys.argv[3:]
chat = {}
try:
    lines = open(path).read().splitlines()
except OSError:
    lines = []
def val(a):
    v = a.get("value", {})
    return next(iter(v.values()), None) if v else None
for line in lines:
    try:
        doc = json.loads(line)
    except ValueError:
        continue
    for rs in doc.get("resourceSpans", []):
        res = {a["key"]: val(a) for a in rs.get("resource", {}).get("attributes", [])}
        svc = res.get("service.name")
        for ss in rs.get("scopeSpans", []):
            for sp in ss.get("spans", []):
                at = {a["key"]: val(a) for a in sp.get("attributes", [])}
                # The collector tags the verify run with its run id.
                if at.get("gen_ai.operation.name") == "chat" and res.get("bronto.instrument.run_id") == run_id:
                    chat.setdefault(svc, []).append(at)
missing = [s for s in wanted if not chat.get(s)]
for s in wanted:
    n = chat.get(s, [])
    models = sorted({str(a.get("gen_ai.request.model")) for a in n})
    print(f"  {s}: {len(n)} chat span(s) with run id {run_id}, models {models}")
others = sorted(k for k in chat if k not in wanted)
if others:
    print("  other services with chat spans:", others)
sys.exit(1 if missing else 0)
PY
}

group "Oracle (a): local trace file"
ok=0
for _ in $(seq 24); do
  if check_local >/dev/null 2>&1; then ok=1; break; fi
  sleep 5
done
check_local
if [[ $ok == 1 ]]; then echo "oracle (a): PASS"; else fail "oracle (a): no gen_ai chat spans from OBI for every service"; fi
endgroup

# Oracle (b): Bronto, test org only.
group "Oracle (b): bronto setup verify"
if [[ $have_bronto == 1 ]]; then
  export BRONTO_API_KEY="$BRONTO_IT_MGMT_KEY"
  export BRONTO_BASE_URL="https://api.${region}.bronto.io"
  export BRONTO_INGEST_URL="https://ingestion.${region}.bronto.io"
  export BRONTO_APP_URL="https://app.${region}.bronto.io"
  [[ -z "${BRONTO_IT_ORG_ID:-}" ]] || export BRONTO_ORG_ID="$BRONTO_IT_ORG_ID"
  for s in "${services[@]}"; do
    echo "--- $s"
    if "$bin" setup verify --service "$s" --run "$run_id" --expect genai --since 1h --wait 3m; then
      echo "oracle (b) $s: PASS"
    else
      fail "oracle (b) $s: verify exited $?"
    fi
  done
else
  echo "SKIP: BRONTO_IT_MGMT_KEY / BRONTO_IT_INGEST_KEY not set; Bronto verification skipped."
fi
endgroup

if [[ $rc != 0 ]]; then dump_logs; fi
echo "run id: $run_id"
exit $rc
