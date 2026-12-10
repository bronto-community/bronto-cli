#!/usr/bin/env bash
# Runs one conversation through each app of the compose stack (they call the mock LLM).
#   docker compose up -d --build && ./smoke.sh
set -euo pipefail
for port in 18001 18002 18003; do
  for _ in $(seq 60); do curl -fs "http://127.0.0.1:$port/" >/dev/null 2>&1 && break; sleep 1; done
  printf '%s: ' "$port"
  curl -fsS -X POST "http://127.0.0.1:$port/run"
done
