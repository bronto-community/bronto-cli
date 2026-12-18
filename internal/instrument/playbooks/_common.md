# Bronto export rules (all frameworks)

Apply these in every full-tier playbook. Facts are from the Bronto OTLP docs and the prototype runs against the test org.

## Where the data goes

| Setting | Value | Notes |
|---|---|---|
| Endpoint | `OTEL_EXPORTER_OTLP_ENDPOINT=https://ingestion.<region>.bronto.io` | `<region>` is `eu` or `us`, taken from the account (`bronto` auth/config), never guessed. Give the base URL: the SDK appends `/v1/traces` and `/v1/logs`. |
| Protocol | `OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf` | Bronto accepts OTLP/HTTP only. Never gRPC. In Node use the `-proto` exporter packages; in Python the `-proto-http` ones; in Go the `otlp*http` exporters. In .NET and Java set the protocol explicitly (the .NET exporter defaults to gRPC). |
| Auth | `OTEL_EXPORTER_OTLP_HEADERS=x-bronto-api-key=<ingestion key>` | Ingestion-role key. Read it from the environment or a secret store. **Never write the key into source, a committed `.env`, compose files or the plan.** Write only the variable name and a placeholder. |
| Service | `OTEL_SERVICE_NAME=<meaningful name>` | Logs are routed to a dataset by `service.name` (and a collection by `service.namespace`). Traces and metrics are not in datasets. Keep the app's existing service name if it has one. |
| GenAI semconv | `OTEL_SEMCONV_STABILITY_OPT_IN=gen_ai_latest_experimental` | Not every framework honours it. Each playbook says whether it matters. |
| Content | off | Do not capture prompts, completions or tool arguments unless the person explicitly says yes. See the per-framework switch. |
| Metrics | `OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE=delta` if metrics are exported | Bronto does not support exponential histograms. |
| Limits | 10 MB per payload, 256 KB per entry | Defaults are fine. |

Put these in the app's existing configuration mechanism (`.env.example`, compose `environment:`, Helm values, deployment docs), with the key as a reference to a secret. Do not invent a new config system.

## Logs

Bridge the language's standard logging into OTel logs so each log line carries the trace and span ids of the active span:

- Python: a `LoggingHandler` on the root logger, with `LoggerProvider` + `OTLPLogExporter` + `BatchLogRecordProcessor`. Its import depends on the `opentelemetry-sdk` version the project pins (or you add):
  - SDK 1.46 and later: `LoggingHandler` is no longer in the SDK (`from opentelemetry.sdk._logs import LoggingHandler` fails). Add `opentelemetry-instrumentation-logging` at the release that matches the SDK (it pins the same `opentelemetry-semantic-conventions`: SDK 1.46.1 with 0.67b1, 1.46.2 with 0.67b2) and use `from opentelemetry.instrumentation.logging.handler import LoggingHandler`. Import `LoggerProvider` from `opentelemetry.sdk.logs` and `BatchLogRecordProcessor` from `opentelemetry.sdk.logs.export` (the `_logs` modules are deprecated aliases).
  - SDK 1.45 and earlier: `from opentelemetry.sdk._logs import LoggerProvider, LoggingHandler` and `from opentelemetry.sdk._logs.export import BatchLogRecordProcessor`.
- Node: no console bridge exists. Emit through the OTel Logs API (`logs.getLogger(...).emit(...)` from `@opentelemetry/api`), or use a logger with an OTel transport (pino, winston) if the app already uses one.
- Go: a contrib log bridge for the app's logger (`otelslog` for `log/slog`, `otelzap`, `otellogrus`) on a `LoggerProvider` with the `otlploghttp` exporter.
- Java: the Java agent bridges Logback and Log4j itself; with the SDK, add the OpenTelemetry appender for the app's logging library.
- .NET: `AddOpenTelemetry` on the `ILogger` builder (or `WithLogging`) with the OTLP exporter.
- Ruby: the logs SDK with the OTLP logs exporter; bridge the app's `Logger` where an instrumentation exists for it.

Logs written outside any span have no trace id. That is expected.

## Do and don't

- Add dependencies by pinning exact versions in the project's own manifest (`requirements.txt`, `pyproject.toml`, `package.json`, `go.mod`, `pom.xml`, `build.gradle`, a `.csproj`, `Gemfile`). Don't run an install yourself unless the prompt allows that command: bronto installs the manifest when it runs or builds the app.
- Flush on exit: call `shutdown()` on the tracer, meter and logger providers (short-lived scripts lose their last batch otherwise).
- Avoid double spans: if a framework integration already traces the model call, do not also enable a provider-client instrumentation (OpenAI, Anthropic) for the same calls. See the playbook.
- Do not change application behaviour. Keep the diff to telemetry setup, dependencies, env documentation and, where the framework needs it, one option on the agent or call.
- Do not run `bronto auth login`, `logout` or `switch`, and do not create, update or delete API keys.
