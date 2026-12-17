#!/usr/bin/env bash
# End-to-end check of `bronto setup compose` on a CI runner (also runs locally).
#
#   examples/instrument/compose/ci-e2e.sh
#
# Builds the CLI and the sample images, copies the example to a scratch dir, and runs
# `bronto setup compose --yes` the way a user does: it patches the file, starts the stack
# (mock LLM, three uninstrumented agent apps, a traffic loop that uses them, an OBI sidecar
# for each, collector) and waits for each service's first spans, a GenAI call from each app.
# Two oracles:
#   (a) local, no credentials: the collector also writes traces to a file (the CI override,
#       docker-compose.override.yml, which plain `docker compose up` merges); every app
#       must have gen_ai chat spans tagged with the run id (OBI, one sidecar per service, is
#       the only instrumentation). Nothing is required of the mock LLM or the traffic loop. Failure fails the run.
#   (b) Bronto: `setup compose --wait 3m` itself, which exits 0 only when each app's first
#       chat span arrived in the test org (the mock LLM and the traffic loop are watched too,
#       but their silence wouldn't fail the wait). Needs BRONTO_IT_MGMT_KEY and
#       BRONTO_IT_INGEST_KEY; without them setup runs with --no-wait and (b) is skipped.
# The run id (the hidden --run-id, CI only) keeps this run's spans apart from other runs'.
# setup runs with --key-from-env: it uses the existing CI ingestion key and never creates one.
# MOCK_TLS=1 runs the same checks with the mock LLM served over HTTPS (throwaway CA, trusted by
# the apps through SSL_CERT_FILE / NODE_EXTRA_CA_CERTS; docker-compose.tls.yml), so OBI has to
# read the calls through the apps' TLS libraries.
# REAL_PROVIDER=openai (manual canary, spends a little money; see .github/workflows/
# setup-instrument-canary.yml) points the LangGraph sample at the real OpenAI API over HTTPS with
# OPENAI_API_KEY, and checks only that service (docker-compose.real.yml).
# E2E_WAIT (default 3m) and E2E_LOCAL_TRIES (default 24, 5 s each) lengthen the waits on a slow machine.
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
if [[ -n "${REAL_PROVIDER:-}" ]]; then
  [[ "$REAL_PROVIDER" == openai && -n "${OPENAI_API_KEY:-}" ]] || { echo "REAL_PROVIDER supports only openai, with OPENAI_API_KEY set" >&2; exit 2; }
  services=(cli-test-instrument-langgraph)
fi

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
  group "app logs"; "${compose[@]}" logs --no-color --tail 40 "${services[@]}" cli-test-instrument-mock-llm; endgroup
  if [[ "${MOCK_TLS:-}" == 1 ]]; then
    group "OBI TLS lines"; "${compose[@]}" logs --no-color bronto-obi-cli-test-instrument-pydantic-ai bronto-obi-cli-test-instrument-langgraph bronto-obi-cli-test-instrument-vercel-ai-sdk 2>&1 | grep -i "ssl\|tls\|openssl" | head -40; endgroup
  fi
  if [[ -s "$work/ex/compose/ci-out/traces.jsonl" ]]; then
    echo "collected trace file: $(wc -l <"$work/ex/compose/ci-out/traces.jsonl") lines"
  fi
}

# shellcheck disable=SC2329 # invoked through the EXIT trap below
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
cp -R "$repo/examples/instrument/." "$work/ex/"
cd "$work/ex/compose" || exit 1
mkdir -m 0777 ci-out

# The collector key: the test org's ingestion key when present, a placeholder otherwise
# (the local oracle does not need Bronto; the export then fails with 401s, which is fine).
have_bronto=0
if [[ -n "${BRONTO_IT_MGMT_KEY:-}" && -n "${BRONTO_IT_INGEST_KEY:-}" ]]; then have_bronto=1; fi
export BRONTO_INGEST_KEY="${BRONTO_IT_INGEST_KEY:-ci-placeholder-key}"
export BRONTO_REGION="$region"
unset BRONTO_INSTRUMENT_RUN_ID
# setup records the last setup next to the CLI config: keep it in the scratch dir.
export BRONTO_CONFIG_DIR="$work/config"
if [[ $have_bronto == 1 ]]; then
  export BRONTO_API_KEY="$BRONTO_IT_MGMT_KEY"
  export BRONTO_BASE_URL="https://api.${region}.bronto.io"
  export BRONTO_INGEST_URL="https://ingestion.${region}.bronto.io"
  export BRONTO_APP_URL="https://app.${region}.bronto.io"
  [[ -z "${BRONTO_IT_ORG_ID:-}" ]] || export BRONTO_ORG_ID="$BRONTO_IT_ORG_ID"
fi

# A project of its own, so parallel runs (the CI matrix, two runs on one machine) never stop
# or replace each other's containers. It wins over the file's `name:`, for setup's docker
# compose too.
export COMPOSE_PROJECT_NAME="cli-test-instrument-${run_id}"
files=(docker-compose.yml)
if [[ "${MOCK_TLS:-}" == 1 ]]; then
  echo "TLS variant: the mock LLM serves HTTPS (docker-compose.tls.yml)"
  files+=(docker-compose.tls.yml)
fi
if [[ -n "${REAL_PROVIDER:-}" ]]; then files+=(docker-compose.real.yml); fi
compose=(docker compose)
for f in "${files[@]}"; do compose+=(-f "$f"); done
# Build first, so the wait below isn't spent building.
group "docker compose build"
"${compose[@]}" build || { fail "compose build"; exit 1; }
endgroup
# The collector's CI part (docker-compose.ci.yml) only works once setup has added the collector,
# hence after the build. setup starts the stack the way the user's own `docker compose up -d`
# would: the plain run puts the CI part in docker-compose.override.yml, which docker compose
# merges with the default file by itself; the variants list every file in COMPOSE_FILE, which
# setup passes on as -f.
if [[ ${#files[@]} == 1 ]]; then
  cp docker-compose.ci.yml docker-compose.override.yml
else
  COMPOSE_FILE="$(IFS=:; echo "${files[*]}"):docker-compose.ci.yml"
  export COMPOSE_FILE
  echo "COMPOSE_FILE=$COMPOSE_FILE"
fi
compose=(docker compose)

# Oracle (b): setup itself waits for every app's first GenAI call in Bronto.
if [[ $have_bronto == 1 ]]; then
  group "bronto setup compose (oracle b: waits for GenAI calls in Bronto)"
  "$bin" setup compose --yes --tier baseline --key-from-env --run-id "$run_id" --wait "${E2E_WAIT:-3m}"
  code=$?
  endgroup
  case $code in
    0) echo "oracle (b): PASS" ;;
    6 | 7) fail "oracle (b): not every app's GenAI calls arrived (exit $code)" ;;
    *) fail "setup compose exited $code"; dump_logs; exit 1 ;;
  esac
else
  group "bronto setup compose"
  "$bin" setup compose --yes --tier baseline --key-from-env --run-id "$run_id" --no-wait || { fail "setup compose"; dump_logs; exit 1; }
  endgroup
  echo "SKIP oracle (b): BRONTO_IT_MGMT_KEY / BRONTO_IT_INGEST_KEY not set; Bronto verification skipped."
fi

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
for _ in $(seq "${E2E_LOCAL_TRIES:-24}"); do
  if check_local >/dev/null 2>&1; then ok=1; break; fi
  sleep 5
done
check_local
if [[ $ok == 1 ]]; then echo "oracle (a): PASS"; else fail "oracle (a): no gen_ai chat spans from OBI for every app"; fi
endgroup

if [[ $rc != 0 ]]; then dump_logs; fi
echo "run id: $run_id"
exit $rc
