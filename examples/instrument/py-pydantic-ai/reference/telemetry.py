"""OpenTelemetry setup the Bronto way. Everything is configured from the environment:

  OTEL_EXPORTER_OTLP_ENDPOINT   https://ingestion.<region>.bronto.io
  OTEL_EXPORTER_OTLP_PROTOCOL   http/protobuf
  OTEL_EXPORTER_OTLP_HEADERS    x-bronto-api-key=<ingestion key>
  OTEL_SERVICE_NAME             <name>
  OTEL_RESOURCE_ATTRIBUTES      e.g. bronto.instrument.run_id=<id>
  OTEL_SEMCONV_STABILITY_OPT_IN gen_ai_latest_experimental
"""
import logging

from opentelemetry import trace
from opentelemetry._logs import set_logger_provider
from opentelemetry.exporter.otlp.proto.http._log_exporter import OTLPLogExporter
from opentelemetry.exporter.otlp.proto.http.trace_exporter import OTLPSpanExporter
from opentelemetry.sdk._logs import LoggerProvider, LoggingHandler
from opentelemetry.sdk._logs.export import BatchLogRecordProcessor
from opentelemetry.sdk.resources import Resource
from opentelemetry.sdk.trace import TracerProvider
from opentelemetry.sdk.trace.export import BatchSpanProcessor
from pydantic_ai import Agent
from pydantic_ai.models.instrumented import InstrumentationSettings


def setup():
    resource = Resource.create()  # service.name and attributes come from the environment

    tracer_provider = TracerProvider(resource=resource)
    tracer_provider.add_span_processor(BatchSpanProcessor(OTLPSpanExporter()))
    trace.set_tracer_provider(tracer_provider)

    logger_provider = LoggerProvider(resource=resource)
    logger_provider.add_log_record_processor(BatchLogRecordProcessor(OTLPLogExporter()))
    set_logger_provider(logger_provider)
    logging.getLogger().addHandler(LoggingHandler(logger_provider=logger_provider))
    logging.getLogger().setLevel(logging.INFO)

    # Pydantic AI's built-in instrumentation; prompts and completions are not captured.
    Agent.instrument_all(InstrumentationSettings(tracer_provider=tracer_provider, include_content=False))

    def shutdown():
        tracer_provider.shutdown()
        logger_provider.shutdown()

    return shutdown
