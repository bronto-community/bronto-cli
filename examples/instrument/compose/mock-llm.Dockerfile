# The mock LLM (Anthropic and OpenAI compatible, plain HTTP). Build context: examples/instrument.
FROM python:3.13-slim
COPY mock-llm/mock_llm.py /mock_llm.py
EXPOSE 8080
CMD ["python", "/mock_llm.py", "--host", "0.0.0.0", "--port", "8080"]
