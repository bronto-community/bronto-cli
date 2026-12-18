// OpenTelemetry setup the Bronto way. Everything is configured from the environment:
//
//   OTEL_EXPORTER_OTLP_ENDPOINT   https://ingestion.<region>.bronto.io
//   OTEL_EXPORTER_OTLP_PROTOCOL   http/protobuf
//   OTEL_EXPORTER_OTLP_HEADERS    x-bronto-api-key=<ingestion key>
//   OTEL_SERVICE_NAME             <name>
//   OTEL_RESOURCE_ATTRIBUTES      e.g. bronto.instrument.run_id=<id>
//
// Import this module before anything else in the entry file.
import { OpenTelemetry } from "@ai-sdk/otel";
import { logs, SeverityNumber } from "@opentelemetry/api";
import { OTLPLogExporter } from "@opentelemetry/exporter-logs-otlp-proto";
import { OTLPTraceExporter } from "@opentelemetry/exporter-trace-otlp-proto";
import { BatchLogRecordProcessor } from "@opentelemetry/sdk-logs";
import { NodeSDK } from "@opentelemetry/sdk-node";
import { registerTelemetry } from "ai";

// service.name and resource attributes come from the environment.
const sdk = new NodeSDK({
  traceExporter: new OTLPTraceExporter(),
  logRecordProcessors: [new BatchLogRecordProcessor({ exporter: new OTLPLogExporter() })],
});
sdk.start();

// AI SDK 7: spans come from the @ai-sdk/otel integration (GenAI semantic conventions).
// recordInputs/recordOutputs false keeps prompts and completions out of telemetry.
registerTelemetry(new OpenTelemetry());

export const telemetryOptions = { recordInputs: false, recordOutputs: false } as const;

// Node has no console-to-OTel bridge: send application logs through the Logs API.
// The active span's trace and span ids are attached automatically.
const logger = logs.getLogger("support-agent");
export function log(body: string) {
  console.log(body);
  logger.emit({ severityNumber: SeverityNumber.INFO, severityText: "INFO", body });
}

export const shutdown = () => sdk.shutdown();
