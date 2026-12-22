# Playbook: Pydantic AI (Python)

Read `_common.md` first. Reference implementation: `examples/instrument/py-pydantic-ai/reference/`. Uninstrumented twin: `app/`.

## Detect

- `pydantic-ai` or `pydantic-ai-slim` (with extras such as `anthropic`, `openai`) in `pyproject.toml` / `requirements*.txt` / `uv.lock`.
- Imports of `pydantic_ai` (`Agent`, `Agent.run_sync`, `@agent.tool`, `@agent.tool_plain`).
- Not this playbook: LangGraph/LangChain, plain `openai` / `anthropic` clients with no framework.

## Recommended package

Pydantic AI's built-in OpenTelemetry instrumentation: `Agent.instrument_all(InstrumentationSettings(...))`. No extra instrumentation package.

Why (canitrace `pydantic-ai-python`, researched 2026-12-08): the framework instruments itself on the OpenTelemetry API, off by default (L0 emits nothing). There is no community instrumentation for it in `opentelemetry-python-genai` or `-contrib`, and the zero-code bundle (`opentelemetry-bootstrap`) lists only the deprecated `opentelemetry-instrumentation-openai-v2`, nothing for Pydantic AI. Logfire (`logfire.instrument_pydantic_ai()`) is the vendor route but requires `opentelemetry-sdk` < 1.46 and adds a dependency; use it only if the project already uses Logfire.

## Changes

1. Add pinned dependencies (versions the sample used):
   ```
   opentelemetry-sdk==1.45.3
   opentelemetry-exporter-otlp-proto-http==1.45.3
   ```
   Keep the app's own `pydantic-ai` pin.
2. Add `telemetry.py` (see the reference): `Resource.create()`, `TracerProvider` + `BatchSpanProcessor(OTLPSpanExporter())`, `LoggerProvider` + `BatchLogRecordProcessor(OTLPLogExporter())` + `LoggingHandler` (from `opentelemetry.sdk._logs` in SDK 1.45; if the project already pins SDK 1.46 or later, take it from `opentelemetry-instrumentation-logging` as the export rules say) on the root logger, then
   `Agent.instrument_all(InstrumentationSettings(tracer_provider=tracer_provider, include_content=False))`. Return a `shutdown()` that shuts both providers down.
3. Entry point: `telemetry.setup()` before running any agent, `shutdown()` at exit.
4. Document env vars in `.env.example`.

## Environment

```
OTEL_EXPORTER_OTLP_ENDPOINT=https://ingestion.<region>.bronto.io
OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf
OTEL_EXPORTER_OTLP_HEADERS=x-bronto-api-key=<ingestion key from a secret>
OTEL_SERVICE_NAME=<service>
```

## Known gaps and caveats (prototype findings)

- **Duplicate client spans (observed, not fully explained).** In the prototype run each `chat` span had a child `anthropic.messages.create` client span, with only Pydantic AI's instrumentation set up in the reference. The Anthropic client's own tracing (or any `opentelemetry-instrumentation-anthropic` / `-openai-v2` the project already has) is the usual cause of this stacked case; the cause was not isolated for the reference sample. Keep Pydantic AI's `chat` span (agent context and tokens). Do not install or enable a provider-client instrumentation next to it, and if the project has one, disable it for this app and say so in your summary. bronto's check after your change shows the model spans; tell the person that `anthropic.messages.create` / `openai.*` duplicates may show up there, instead of hiding them.
- **"Content off" is not "no message attributes".** `include_content=False` still emits `gen_ai.input.messages` / `gen_ai.output.messages` with structure only (roles and part types, no text). The verify rule "no content" therefore means no text in those attributes, not that the attributes are absent. Report this to the person.
- **`OTEL_SEMCONV_STABILITY_OPT_IN` is ignored.** Pydantic AI's `version` setting chooses its message format; it is not the semconv opt-in. Do not rely on the env var for this framework; the smoke script sets it harmlessly.
- **Streaming.** Pydantic AI 2.x always streams from Anthropic, so a mock or gateway must support SSE (the repo's mock does).
- Without `tracer_provider=` the settings use the global provider; passing it explicitly is safest when the app sets up OTel elsewhere.
- `Agent.instrument_all` is process-wide. For a single agent use `Agent(..., instrument=settings)` instead.

## Expected telemetry (as in `examples/instrument/py-pydantic-ai/expected.yaml`)

After your change, bronto runs the app once with Bronto export and checks the telemetry. The change should make that run produce:

- one trace: `invoke_agent` (root) with two `chat <model>` children (tool-call turn, final turn) and one `execute_tool <tool>`; `anthropic.messages.create` child spans are tolerated (see the duplicate-span caveat) but must be reported;
- every `chat` span has `gen_ai.request.model`, `gen_ai.usage.input_tokens`, `gen_ai.usage.output_tokens`;
- the tool span has `gen_ai.tool.name` and `gen_ai.operation.name=execute_tool`;
- at least one log with a trace id (the two logs outside any span have none);
- no message text.
