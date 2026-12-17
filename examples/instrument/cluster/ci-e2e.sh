#!/usr/bin/env bash
# End-to-end check of `bronto setup cluster` on a kind cluster (CI; also runs locally).
#
#   examples/instrument/cluster/ci-e2e.sh
#
# Builds the CLI and the sample images, creates a kind cluster with its own kubeconfig
# (never the user's), deploys the mock LLM, three uninstrumented agent apps and a traffic
# loop (manifests.yaml), and runs `bronto setup cluster <context> -n cli-test-instrument
# --apply --yes` the way a user does: it scopes OBI to the apps' namespace, detects the apps,
# stores the ingestion key as a secret, installs the OBI and collector charts with helm and
# waits for each workload's first spans, a GenAI call from each app. Two oracles:
#   (b) Bronto: `setup cluster --wait 3m` itself, which exits 0 only when each app's first
#       chat span arrived in the test org (the mock LLM is watched too, but its silence
#       wouldn't fail the wait). Needs BRONTO_IT_MGMT_KEY and BRONTO_IT_INGEST_KEY;
#       without them setup runs with --no-wait and (b) is skipped.
#   (a) local, no credentials: the collector release is upgraded with ci-collector-values.yaml
#       (traces also to the debug exporter); every app must have gen_ai chat spans in the
#       collector's log, and the traffic loop (its own namespace, no AI) none: OBI is scoped
#       to the apps' namespace.
# Always deletes the cluster. Region: BRONTO_IT_REGION (default eu). Cluster name:
# KIND_CLUSTER (default cli-test-instrument-ci).
set -uo pipefail

repo="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
ex="$repo/examples/instrument"
work="$(mktemp -d)"
bin="$work/bronto"
cluster="${KIND_CLUSTER:-cli-test-instrument-ci}"
kctx="kind-$cluster"
services=(cli-test-instrument-pydantic-ai cli-test-instrument-langgraph cli-test-instrument-vercel-ai-sdk)
run_id="run-$(date -u +%Y%m%d%H%M%S)-$(od -An -N4 -tx1 /dev/urandom | tr -d ' \n')"
region="${BRONTO_IT_REGION:-eu}"
rc=0
created=0

# The cluster's own kubeconfig: kind, kubectl and helm (also when bronto runs them)
# never see the user's.
export KUBECONFIG="$work/kubeconfig"

group() { if [[ -n "${GITHUB_ACTIONS:-}" ]]; then echo "::group::$*"; else echo "== $*"; fi; }
endgroup() { if [[ -n "${GITHUB_ACTIONS:-}" ]]; then echo "::endgroup::"; fi; }
fail() { echo "FAIL: $*" >&2; rc=1; }
k() { kubectl --context "$kctx" "$@"; }

dump_logs() {
  [[ $created == 1 ]] || return 0
  group "pods"; k get pods -A -o wide; endgroup
  group "bronto-obi logs"; k -n bronto logs daemonset/bronto-obi --tail 200; endgroup
  group "bronto-collector logs (tail)"; k -n bronto logs deployment/bronto-collector --tail 100; endgroup
  group "app logs"
  local s
  for s in "${services[@]}" cli-test-instrument-mock-llm; do k -n cli-test-instrument logs "deployment/$s" --tail 20; done
  k -n cli-test-instrument-traffic logs deployment/cli-test-instrument-traffic --tail 20
  endgroup
}

# shellcheck disable=SC2329 # runs through the EXIT trap
cleanup() {
  if [[ $created == 1 ]]; then
    kind delete cluster --name "$cluster" >/dev/null 2>&1 || true
  fi
  rm -rf "$work"
}
trap cleanup EXIT

for tool in docker kubectl helm; do
  command -v "$tool" >/dev/null || { echo "$tool isn't on PATH" >&2; exit 1; }
done
if ! command -v kind >/dev/null; then
  group "Install kind"
  GOBIN="$work/bin" go install sigs.k8s.io/kind@v0.33.0 || { echo "kind install failed" >&2; exit 1; }
  export PATH="$work/bin:$PATH"
  endgroup
fi

group "Environment diagnostics"
uname -srm
echo "BTF: $([[ -e /sys/kernel/btf/vmlinux ]] && echo present || echo 'not visible here (checked in the kind node below)')"
kind version
helm version --short
endgroup

group "Build bronto CLI"
(cd "$repo" && CGO_ENABLED=0 go build -o "$bin" ./cmd/bronto) || { echo "build failed" >&2; exit 1; }
endgroup

group "Build sample images"
build() { docker build -q -t "$1" -f "$ex/compose/$2" "${@:3}" "$ex" >/dev/null || { echo "docker build $1 failed" >&2; exit 1; }; }
build cli-test-instrument/mock-llm:ci mock-llm.Dockerfile
build cli-test-instrument/pydantic-ai:ci python.Dockerfile --build-arg SAMPLE=py-pydantic-ai
build cli-test-instrument/langgraph:ci python.Dockerfile --build-arg SAMPLE=py-langgraph
build cli-test-instrument/vercel-ai-sdk:ci node.Dockerfile
endgroup

group "Create kind cluster $cluster"
if grep -qx "$cluster" <<<"$(kind get clusters 2>/dev/null)"; then
  echo "a kind cluster named $cluster exists already: delete it or set KIND_CLUSTER" >&2
  exit 1
fi
# A busy Docker host can boot the node too slowly for kind's first check: try twice.
created=1
kind create cluster --name "$cluster" --wait 2m || kind create cluster --name "$cluster" --wait 2m ||
  { echo "kind create cluster failed" >&2; exit 1; }
docker exec "$cluster-control-plane" sh -c 'uname -r; test -e /sys/kernel/btf/vmlinux && echo "BTF: present" || echo "BTF: MISSING"'
for img in mock-llm pydantic-ai langgraph vercel-ai-sdk; do
  kind load docker-image --name "$cluster" "cli-test-instrument/$img:ci" >/dev/null || { fail "kind load $img"; exit 1; }
done
endgroup

group "Deploy the samples"
k apply -f "$ex/cluster/manifests.yaml" >/dev/null || { fail "kubectl apply"; exit 1; }
for d in cli-test-instrument-mock-llm "${services[@]}"; do
  k -n cli-test-instrument rollout status "deployment/$d" --timeout 5m || { fail "rollout $d"; dump_logs; exit 1; }
done
k -n cli-test-instrument-traffic rollout status deployment/cli-test-instrument-traffic --timeout 3m || { fail "rollout traffic"; dump_logs; exit 1; }
endgroup

# The collector's key: the test org's ingestion key when present, a placeholder otherwise
# (oracle (a) doesn't need Bronto; the export then fails with 401s, which is fine).
have_bronto=0
if [[ -n "${BRONTO_IT_MGMT_KEY:-}" && -n "${BRONTO_IT_INGEST_KEY:-}" ]]; then have_bronto=1; fi
export BRONTO_INGEST_KEY="${BRONTO_IT_INGEST_KEY:-ci-placeholder-key}"
export BRONTO_REGION="$region"
unset BRONTO_INSTRUMENT_RUN_ID
export BRONTO_CONFIG_DIR="$work/config"
if [[ $have_bronto == 1 ]]; then
  export BRONTO_API_KEY="$BRONTO_IT_MGMT_KEY"
  export BRONTO_BASE_URL="https://api.${region}.bronto.io"
  export BRONTO_INGEST_URL="https://ingestion.${region}.bronto.io"
  export BRONTO_APP_URL="https://app.${region}.bronto.io"
  [[ -z "${BRONTO_IT_ORG_ID:-}" ]] || export BRONTO_ORG_ID="$BRONTO_IT_ORG_ID"
fi

mkdir -p "$work/out"
# --key-from-env: the CI ingestion key (or the placeholder); setup creates no key.
setup=("$bin" setup cluster "$kctx" -n cli-test-instrument --out "$work/out" --apply --yes --key-from-env --run-id "$run_id")
if [[ $have_bronto == 1 ]]; then
  group "bronto setup cluster (oracle b: waits for GenAI calls in Bronto)"
  "${setup[@]}" --wait 3m
  code=$?
  endgroup
  case $code in
    0) echo "oracle (b): PASS" ;;
    1 | 6 | 7) fail "oracle (b): not every app's GenAI calls arrived (exit $code)" ;;
    *) fail "setup cluster exited $code"; dump_logs; exit 1 ;;
  esac
else
  group "bronto setup cluster"
  "${setup[@]}" --no-wait || { fail "setup cluster"; dump_logs; exit 1; }
  endgroup
  echo "SKIP oracle (b): BRONTO_IT_MGMT_KEY / BRONTO_IT_INGEST_KEY not set; Bronto verification skipped."
fi

group "OBI scope"
k -n bronto get configmap -o yaml | grep -A4 'discovery:' || true
endgroup

group "Oracle (a): collector debug exporter"
helm upgrade bronto-collector opentelemetry-collector --repo https://open-telemetry.github.io/opentelemetry-helm-charts \
  --version "$(helm --kube-context "$kctx" -n bronto list -f '^bronto-collector$' -o json | python3 -c 'import json,sys; print(json.load(sys.stdin)[0]["chart"].rsplit("-",1)[1])')" \
  --kube-context "$kctx" -n bronto --reuse-values -f "$ex/cluster/ci-collector-values.yaml" --wait --timeout 3m >/dev/null ||
  { fail "helm upgrade with the debug exporter"; dump_logs; exit 1; }

check_local() {
  k -n bronto logs deployment/bronto-collector --tail -1 2>/dev/null | python3 -c '
import re, sys
wanted, unwanted = sys.argv[1:-1], sys.argv[-1]
chat, svc, seen = {}, None, set()
for line in sys.stdin:
    m = re.search(r"-> service\.name: Str\((.*)\)$", line.rstrip())
    if m:
        svc = m.group(1); seen.add(svc); continue
    if "-> gen_ai.operation.name: Str(chat)" in line and svc:
        chat[svc] = chat.get(svc, 0) + 1
for s in wanted:
    print(f"  {s}: {chat.get(s, 0)} chat span(s)")
print("  services seen:", sorted(seen))
bad = unwanted in seen
if bad:
    print(f"  {unwanted} was instrumented: OBI must stay in the apps namespace")
sys.exit(1 if bad or any(not chat.get(s) for s in wanted) else 0)
' "${services[@]}" cli-test-instrument-traffic
}
ok=0
for _ in $(seq 24); do
  if check_local >/dev/null 2>&1; then ok=1; break; fi
  sleep 5
done
check_local
if [[ $ok == 1 ]]; then echo "oracle (a): PASS"; else fail "oracle (a): no gen_ai chat spans from OBI for every app, or OBI went beyond their namespace"; fi
endgroup

if [[ $rc != 0 ]]; then dump_logs; fi
echo "run id: $run_id"
exit $rc
