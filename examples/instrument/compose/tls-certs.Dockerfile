# One-shot image that writes the TLS test certificates (TLS variant of the e2e only).
# Build context: examples/instrument.
FROM alpine:3.21
RUN apk add --no-cache openssl
COPY mock-llm/gen-certs.sh /gen-certs.sh
ENTRYPOINT ["/gen-certs.sh"]
