# Playbook: Vercel AI SDK (TypeScript / JavaScript)

Read `_common.md` first. Reference implementation: `examples/instrument/ts-vercel-ai-sdk/reference/`. Uninstrumented twin: `app/`.

## Detect

- `package.json` depends on `ai` (and usually `@ai-sdk/openai`, `@ai-sdk/anthropic`, ...).
- Imports of `generateText`, `streamText`, `generateObject`, `ToolLoopAgent` from `"ai"`.
- Read the installed major version of `ai` first: the telemetry API differs (below). Next.js apps already have an `instrumentation.ts`; extend it instead of adding a second entry point.

## Recommended package

The SDK's own OpenTelemetry integration; no third-party instrumentation.

- **`ai` 7.x: `@ai-sdk/otel`** (`registerTelemetry(new OpenTelemetry())`). Emits GenAI semantic-convention spans: `invoke_agent`, `step N`, `chat <model>`, `execute_tool <tool>`.
- **`ai` 5.x / 6.x: built in.** Turn on with `experimental_telemetry: { isEnabled: true, recordInputs: false, recordOutputs: false, functionId }` on every call. Spans are named `ai.generateText`, `ai.generateText.doGenerate`, `ai.toolCall` and carry mostly `ai.*` attributes plus some `gen_ai.*`; not verified in the sample, so check what arrives and tell the person if token or tool attributes are missing. Upgrading to 7 gives the better shape; do not upgrade the app's major version on your own, offer it.

Canitrace has no subject for the Vercel AI SDK (checked `subjects/` 2026-12-10), so there is no measured comparison; the choice follows the SDK's documentation. The sample run against Bronto is the evidence for 7.x.

## Changes (`ai` 7.x)

1. Add exact-pinned dependencies and update the lockfile with the project's package manager:
   `@ai-sdk/otel`, `@opentelemetry/sdk-node`, `@opentelemetry/exporter-trace-otlp-proto`, `@opentelemetry/exporter-logs-otlp-proto`, `@opentelemetry/sdk-logs`, `@opentelemetry/api`. Versions in the sample's `package.json` worked together. Use the `-proto` exporters (OTLP/HTTP protobuf), not `-http` (JSON) or `-grpc`.
2. Add `instrumentation.ts` (see the reference), imported first in the entry file (Next.js: `register()` in `instrumentation.ts`):
   - `new NodeSDK({ traceExporter: new OTLPTraceExporter(), logRecordProcessors: [new BatchLogRecordProcessor({ exporter: new OTLPLogExporter() })] })`, then `sdk.start()`. Service name and resource attributes come from env. Note: `BatchLogRecordProcessor` takes `{ exporter }` in `@opentelemetry/sdk-logs` 3.x.
   - `registerTelemetry(new OpenTelemetry())`.
   - A logging helper that emits through `logs.getLogger(...)` imported from **`@opentelemetry/api`** (see caveats).
   - `await sdk.shutdown()` before exit in scripts and serverless handlers.
3. On each AI SDK call, add `telemetry: { recordInputs: false, recordOutputs: false, functionId: "<name>" }`. Telemetry is on by default once an integration is registered; the two `record*` flags are what keep content out. Do not leave any call without them.
4. Where the app logs with `console.*`, route the lines worth keeping through the helper (or an OTel transport for pino/winston). Do not rewrite all logging.
5. Document env vars in `.env.example`.

## Environment

```
OTEL_EXPORTER_OTLP_ENDPOINT=https://ingestion.<region>.bronto.io
OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf
OTEL_EXPORTER_OTLP_HEADERS=x-bronto-api-key=<ingestion key from a secret>
OTEL_SERVICE_NAME=<service>
```

`OTEL_SEMCONV_STABILITY_OPT_IN` is not needed: `@ai-sdk/otel` already emits the latest GenAI names.

## Known gaps and caveats

- **Logs API moved.** With `@opentelemetry/sdk-node` 0.302 the global logs provider is registered on `@opentelemetry/api` 1.10. A `logs.getLogger()` imported from the legacy `@opentelemetry/api-logs` package silently emits nothing (no error, no export). Import `logs` and `SeverityNumber` from `@opentelemetry/api` and do not add `@opentelemetry/api-logs`.
- Extra `step N` spans sit between `invoke_agent` and `chat`/`execute_tool`: one per loop step. Expected, not duplicates.
- The agent root is named `invoke_agent <model>` by default; `OpenTelemetry({ agentSpanName: 'functionId' })` names it after `functionId`.
- Content off: with `recordInputs`/`recordOutputs` false the sample emitted no `gen_ai.input.messages` or `gen_ai.output.messages` at all, and no raw provider bodies.
- Tested with `generateText` and the OpenAI chat provider (`openai.chat(model)`, which uses `/v1/chat/completions`). `openai(model)` in AI SDK 5+ defaults to the Responses API; with a gateway or mock that lacks it, use `.chat`. `streamText`, `ToolLoopAgent` and other providers are untested.
- Short scripts and serverless functions lose data without `sdk.shutdown()` / a flush before returning.
- Edge/browser runtimes cannot use `NodeSDK`; this playbook is for Node.

## Verify (must match `examples/instrument/ts-vercel-ai-sdk/expected.yaml`)

One smoke run must produce:

- one trace: `invoke_agent` (root) -> `step 1` -> `chat <model>`, `execute_tool <tool>`; `step 2` -> `chat <model>`;
- every `chat` span has `gen_ai.request.model`, `gen_ai.usage.input_tokens`, `gen_ai.usage.output_tokens` (also `gen_ai.provider.name`, `gen_ai.response.id`, `gen_ai.response.finish_reasons`);
- the `execute_tool` span has `gen_ai.tool.name` (also `gen_ai.tool.call.id`, `gen_ai.tool.type`);
- `bronto.instrument.run_id` is a resource attribute on every span;
- at least one log with a trace id (the log written inside a tool is linked; logs outside any span are not);
- no message-content attributes.
