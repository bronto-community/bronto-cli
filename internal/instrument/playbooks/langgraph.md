# Playbook: LangGraph / LangChain (Python)

Read `_common.md` first. Reference implementation: `examples/instrument/py-langgraph/reference/`. Uninstrumented twin: `app/`.

## Detect

- `pyproject.toml` / `requirements*.txt` / `uv.lock` contains `langgraph`, `langchain`, `langchain-core` or `langchain-openai` (also `langchain-anthropic` etc.).
- Imports of `langgraph.graph`, `langgraph.prebuilt` or `langchain.agents` (`create_agent`, `create_react_agent`).
- Not this playbook: Pydantic AI (`pydantic_ai`), Vercel AI SDK (`ai` on npm), LangChain.js.

## Recommended package

`opentelemetry-instrumentation-genai-langchain` (+ `opentelemetry-util-genai`), from the OpenTelemetry project's `opentelemetry-python-genai` repo. It works through LangChain's callback system, so it covers LangGraph agents built on LangChain runnables.

Why (canitrace results for `langchain-python`, researched 2026-12-08, scenarios chat.basic and chat.error):

| Layer | Result |
|---|---|
| L0, nothing added | no GenAI telemetry at all (all checks missing) |
| L1, LangChain's own LangSmith tracing exporting OTel (`LANGSMITH_OTEL_ENABLED`, `LANGSMITH_OTEL_ONLY`, `LANGSMITH_TRACING`) | partial: 4 pass, 2 fail on chat.basic; `gen_ai.system="langchain"` instead of the provider, no response id or finish reasons |
| **L3, `opentelemetry-instrumentation-genai-langchain` 1.3b0** | **all checks pass** (operation, provider `openai`, request/response model, response id, finish reasons, token usage, duration and token metrics) |
| L3-auto, the zero-code bundle (`opentelemetry-bootstrap`) | nothing: it lists no LangChain instrumentation |
| OBI (eBPF from outside) | all pass for the HTTP call, but sees no agent or tool structure |

So: use the explicit instrumentor. Do not rely on `opentelemetry-bootstrap -a install` finding it. Canitrace measures single chat calls; the agent and tool spans below were verified by the sample in this repo.

## Changes

1. Add pinned dependencies (versions that worked together in the sample):
   ```
   opentelemetry-sdk==1.46.1
   opentelemetry-exporter-otlp-proto-http==1.46.1
   opentelemetry-instrumentation-genai-langchain==1.3b0
   opentelemetry-util-genai==1.3b0
   opentelemetry-instrumentation-logging==0.67b1   # LoggingHandler lives here since SDK 1.46
   ```
   Keep the app's existing `langchain`/`langgraph` versions. If the project pins `opentelemetry-sdk` below 1.46, use SDK 1.45.x and import `LoggingHandler` from `opentelemetry.sdk._logs` instead.
2. Add a `telemetry.py` (see the reference): `Resource.create()` (picks up `OTEL_SERVICE_NAME` and `OTEL_RESOURCE_ATTRIBUTES`), `TracerProvider` + `BatchSpanProcessor(OTLPSpanExporter())`, `LoggerProvider` + `BatchLogRecordProcessor(OTLPLogExporter())` + `LoggingHandler` on the root logger, then `LangChainInstrumentor().instrument()`. Return a `shutdown()` that shuts both providers down.
3. In the entry point call `telemetry.setup()` before building or invoking the agent, and `shutdown()` at exit. No change to graph, tools or model code.
4. Document the env vars in `.env.example` / deployment config (below).

Import path is `opentelemetry.instrumentation.genai.langchain` (not `...instrumentation.langchain`, which is a different, third-party package).

## Environment

```
OTEL_EXPORTER_OTLP_ENDPOINT=https://ingestion.<region>.bronto.io
OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf
OTEL_EXPORTER_OTLP_HEADERS=x-bronto-api-key=<ingestion key from a secret>
OTEL_SERVICE_NAME=<service>
OTEL_SEMCONV_STABILITY_OPT_IN=gen_ai_latest_experimental
OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT=no_content
```

`OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT=no_content` is the default; set it explicitly so the intent is visible. Only change it if the person says yes to content capture.

## Known gaps and caveats

- Tested shape: `langchain.agents.create_agent(...)` (a LangGraph graph) with `ChatOpenAI`. Plain `StateGraph` graphs with custom nodes that call models through LangChain get chat spans; node-level spans are not emitted. Say so if the app has no `create_agent`/prebuilt agent.
- Agent span name is `invoke_agent` (no agent name) unless the graph is given one.
- Streaming (`stream`, `astream`) is not covered by the sample; check usage tokens on streamed calls.
- The `httpx` logger writes one INFO line per model request ("HTTP Request: POST ..."); it shows up as a log linked to the chat span. Harmless; lower that logger's level if it is noise.
- The package is a beta (`1.3b0`). Pin it exactly.
- The smoke script sets `OTEL_SEMCONV_STABILITY_OPT_IN=gen_ai_latest_experimental`; the sample was not run without it, so keep it set. The instrumentation already emitted the new `gen_ai.provider.name` / `gen_ai.usage.*` names.
- Do not also enable `opentelemetry-instrumentation-openai-v2` for the same calls: it would add a second client span under each `chat` span. The L3-auto bundle installs it by default, so remove it if the project used the bundle.

## Expected telemetry (as in `examples/instrument/py-langgraph/expected.yaml`)

After your change, bronto runs the app once with Bronto export and checks the telemetry. The change should make that run produce:

- one trace: `invoke_agent` (root) with children `chat <model>` (tool-call turn), `execute_tool <tool>`, `chat <model>` (final turn);
- every `chat` span has `gen_ai.request.model`, `gen_ai.usage.input_tokens`, `gen_ai.usage.output_tokens` (also `gen_ai.provider.name`, `gen_ai.response.id`, `gen_ai.response.finish_reasons`);
- the `execute_tool` span has `gen_ai.tool.name` (also `gen_ai.tool.call.id`, `gen_ai.tool.description`);
- at least one log with a trace id (logs written outside a span have none);
- no `gen_ai.input.messages` / `gen_ai.output.messages` attributes.
