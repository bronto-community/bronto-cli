# Image for an uninstrumented Python sample: ../<SAMPLE>/app plus runner.py.
# Build context: examples/instrument.
FROM python:3.13-slim
ARG SAMPLE
WORKDIR /app
COPY ${SAMPLE}/requirements.txt /tmp/requirements.txt
RUN pip install --no-cache-dir -q -r /tmp/requirements.txt
COPY ${SAMPLE}/app/ /app/
COPY compose/runner.py /runner.py
ENV PYTHONUNBUFFERED=1 PYDANTIC_AI_NO_BANNER=1
EXPOSE 8000
CMD ["python", "/runner.py"]
