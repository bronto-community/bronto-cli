#!/usr/bin/env bash
# Runs one conversation against the mock LLM.
#   ./smoke.sh app        uninstrumented, no telemetry (needs no Bronto key)
#   ./smoke.sh reference  instrumented; needs BRONTO_INGEST_KEY and BRONTO_REGION
# Prints the run id on the last line as "run_id=<id>". Needs Node 22+ and npm.
set -euo pipefail
here="$(cd "$(dirname "$0")" && pwd)"
variant="${1:-app}"
port="${MOCK_PORT:-8091}"
[[ -d "$here/node_modules" ]] || (cd "$here" && npm ci --no-audit --no-fund --silent)

python3 "$here/../mock-llm/mock_llm.py" --port "$port" & mock=$!
trap 'kill $mock 2>/dev/null || true' EXIT
for _ in $(seq 50); do curl -fs "http://127.0.0.1:$port/" >/dev/null 2>&1 && break; sleep 0.1; done

export OPENAI_BASE_URL="http://127.0.0.1:$port/v1" OPENAI_API_KEY=mock-key
run_id="${RUN_ID:-$(date +%Y%m%d%H%M%S)-$RANDOM}"
if [[ "$variant" == reference ]]; then
  : "${BRONTO_INGEST_KEY:?set BRONTO_INGEST_KEY}" "${BRONTO_REGION:?set BRONTO_REGION}"
  export OTEL_EXPORTER_OTLP_ENDPOINT="https://ingestion.$BRONTO_REGION.bronto.io"
  export OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf
  export OTEL_EXPORTER_OTLP_HEADERS="x-bronto-api-key=$BRONTO_INGEST_KEY"
  export OTEL_SERVICE_NAME="cli-test-instrument-vercel-ai-sdk-$run_id"
  export OTEL_RESOURCE_ATTRIBUTES="bronto.instrument.run_id=$run_id"
fi
(cd "$here" && npx --no-install tsx "$variant/main.ts")
echo "run_id=$run_id"
