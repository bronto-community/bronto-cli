"""OpenTelemetry setup the Bronto way. Everything is configured from the environment:

  OTEL_EXPORTER_OTLP_ENDPOINT   https://ingestion.<region>.bronto.io
  OTEL_EXPORTER_OTLP_PROTOCOL   http/protobuf
  OTEL_EXPORTER_OTLP_HEADERS    x-bronto-api-key=<ingestion key>
  OTEL_SERVICE_NAME             <name>
  OTEL_RESOURCE_ATTRIBUTES      e.g. bronto.instrument.run_id=<id>
  OTEL_SEMCONV_STABILITY_OPT_IN gen_ai_latest_experimental
  OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT  no_content (default; content capture off)
"""
import logging

from opentelemetry import trace
from opentelemetry._logs import set_logger_provider
from opentelemetry.exporter.otlp.proto.http._log_exporter import OTLPLogExporter
from opentelemetry.exporter.otlp.proto.http.trace_exporter import OTLPSpanExporter
from opentelemetry.instrumentation.genai.langchain import LangChainInstrumentor
from opentelemetry.instrumentation.logging.handler import LoggingHandler
from opentelemetry.sdk.logs import LoggerProvider
from opentelemetry.sdk.logs.export import BatchLogRecordProcessor
from opentelemetry.sdk.resources import Resource
from opentelemetry.sdk.trace import TracerProvider
from opentelemetry.sdk.trace.export import BatchSpanProcessor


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

    # opentelemetry-instrumentation-genai-langchain: hooks LangChain/LangGraph callbacks.
    LangChainInstrumentor().instrument()  # uses the global providers set above

    def shutdown():
        tracer_provider.shutdown()
        logger_provider.shutdown()

    return shutdown
