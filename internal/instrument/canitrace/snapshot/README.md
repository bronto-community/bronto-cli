# canitrace snapshot

This directory is embedded into the CLI. It is meant to hold a copy of the
data canitrace publishes, a vendor-neutral project that measures how well
GenAI SDKs and frameworks are instrumented with OpenTelemetry:

- `api/v1/index.json` (schema `canitrace.recipe-index/1`)
- `api/v1/subjects/<id>.json` (schema `canitrace.recipe/1`)

It is empty for now and gets filled from canitrace's published data once
canitrace is public. While it is empty, `bronto setup app` works as it
does without canitrace: no plan step gets a `recipe`, and the agent prompt
has no recipe section.

To try local canitrace output, point `BRONTO_CANITRACE_DIR` at a directory
with the same layout; it replaces this snapshot.
